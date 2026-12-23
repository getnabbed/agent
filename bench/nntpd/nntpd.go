// Package nntpd is the bench rig's NNTP server. It serves the article
// stores under one directory to any number of clients with as little CPU
// as it can, so the client under test is what a run measures: articles
// are stored in wire form and written straight from the mapped pack.
//
// It speaks the reader subset download clients use (RFC 3977 and
// RFC 4643): CAPABILITIES, MODE READER, AUTHINFO USER/PASS, GROUP, STAT,
// HEAD, BODY and ARTICLE by message-id, DATE and QUIT. Pipelined commands
// are answered in order.
package nntpd

import (
	"bufio"
	"bytes"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getnabbed/agent/bench/articles"
)

// Config configures a Server.
type Config struct {
	// Dir holds one release directory per release.
	Dir string
	// User and Pass, when User is set, are the only credentials accepted,
	// and commands that read articles need them first.
	User, Pass string
	// MaxConns bounds connections at once; more are refused with 502, as
	// providers do. 0 means no limit.
	MaxConns int
	// RTT delays every reply by a fixed time after its command arrived,
	// imitating a distant server. Pipelined commands each wait one RTT
	// from their own arrival, not one after another.
	RTT time.Duration
	// Rate caps what the server sends, in bytes per second over all
	// connections together, imitating a link of that speed. 0 means no
	// cap.
	Rate int64
	// Rescan is how often Dir is checked for new releases. Default 2s.
	Rescan time.Duration
	Log    *slog.Logger
}

// Stats counts what a Server has served.
type Stats struct {
	Conns    int64
	Commands int64
	Articles int64
	Missing  int64
	Bytes    int64
}

// Server serves article stores over NNTP.
type Server struct {
	cfg Config
	log *slog.Logger

	// index maps message-id to article across every release. It is
	// replaced, never changed, so lookups take no lock.
	index atomic.Pointer[map[string]articles.Article]

	mu       sync.Mutex
	releases map[string]*loaded
	lns      []net.Listener
	conns    map[net.Conn]struct{}
	closed   bool

	active   atomic.Int64
	accepted atomic.Int64
	commands atomic.Int64
	served   atomic.Int64
	missing  atomic.Int64
	bytes    atomic.Int64

	// link is nil when nothing caps the send rate.
	link *link

	stop chan struct{}
	wg   sync.WaitGroup
}

// loaded is an opened release and the index file it was opened from.
type loaded struct {
	rel   *articles.Release
	stamp time.Time
	size  int64
}

// New loads the releases under cfg.Dir and returns a Server. Call Serve
// with each listener, and Close when done.
func New(cfg Config) (*Server, error) {
	if cfg.Rescan <= 0 {
		cfg.Rescan = 2 * time.Second
	}

	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}

	s := &Server{
		cfg: cfg, log: cfg.Log, releases: map[string]*loaded{},
		conns: map[net.Conn]struct{}{}, stop: make(chan struct{}),
	}

	if cfg.Rate > 0 {
		s.link = newLink(cfg.Rate)
	}

	empty := map[string]articles.Article{}
	s.index.Store(&empty)

	if err := s.scan(); err != nil {
		return nil, err
	}

	s.wg.Go(s.rescan)

	return s, nil
}

// scan opens releases that appeared under Dir since the last scan, and
// opens again any whose index was replaced, as when a release is generated
// anew. A replaced release's old pack stays mapped, since a reply being
// written may still point into it.
func (s *Server) scan() error {
	entries, err := os.ReadDir(s.cfg.Dir)
	if err != nil {
		return fmt.Errorf("read releases: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	added := false

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}

		dir := filepath.Join(s.cfg.Dir, e.Name())

		fi, err := os.Stat(filepath.Join(dir, articles.IndexName))
		if err != nil {
			continue // not a release, or still being generated
		}

		if old := s.releases[e.Name()]; old != nil && old.stamp.Equal(fi.ModTime()) && old.size == fi.Size() {
			continue
		}

		r, err := articles.Open(dir)
		if errors.Is(err, articles.ErrNoIndex) {
			continue // not a release, or still being generated
		}

		if err != nil {
			s.log.Warn("skipping release", "name", e.Name(), "err", err)
			continue
		}

		s.releases[e.Name()] = &loaded{rel: r, stamp: fi.ModTime(), size: fi.Size()}
		added = true

		s.log.Info("serving release", "name", e.Name(), "articles", r.Len())
	}

	if !added {
		return nil
	}

	merged := map[string]articles.Article{}

	names := make([]string, 0, len(s.releases))
	for name := range s.releases {
		names = append(names, name)
	}

	sort.Strings(names)

	for _, name := range names {
		r := s.releases[name].rel

		for _, id := range r.IDs() {
			a, _ := r.Lookup(id)
			merged[id] = a
		}
	}

	s.index.Store(&merged)

	return nil
}

func (s *Server) rescan() {
	t := time.NewTicker(s.cfg.Rescan)
	defer t.Stop()

	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			if err := s.scan(); err != nil {
				s.log.Warn("rescan", "err", err)
			}
		}
	}
}

// Articles returns the number of articles being served.
func (s *Server) Articles() int { return len(*s.index.Load()) }

// Stats returns the counters so far.
func (s *Server) Stats() Stats {
	return Stats{
		Conns: s.accepted.Load(), Commands: s.commands.Load(), Articles: s.served.Load(),
		Missing: s.missing.Load(), Bytes: s.bytes.Load(),
	}
}

// Serve accepts connections on ln until Close. It returns nil after
// Close.
func (s *Server) Serve(ln net.Listener) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = ln.Close()

		return nil
	}

	s.lns = append(s.lns, ln)
	s.mu.Unlock()

	for {
		c, err := ln.Accept()
		if err != nil {
			select {
			case <-s.stop:
				return nil
			default:
				return err
			}
		}

		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = c.Close()

			return nil
		}

		s.conns[c] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()

		go func() {
			defer s.wg.Done()

			s.handle(c)

			s.mu.Lock()
			delete(s.conns, c)
			s.mu.Unlock()
		}()
	}
}

// Close stops the listeners, closes every connection and unmaps the
// releases.
func (s *Server) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}

	s.closed = true
	close(s.stop)

	for _, ln := range s.lns {
		_ = ln.Close()
	}

	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()

	s.wg.Wait()

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, r := range s.releases {
		_ = r.rel.Close()
	}

	return nil
}

// maxCommandBytes bounds a command line. RFC 3977 allows 512.
const maxCommandBytes = 1024

// Fixed replies.
var (
	replyGreeting    = []byte("200 benchnntp ready\r\n")
	replyTooMany     = []byte("502 Too many connections\r\n")
	replyAuthNeeded  = []byte("480 Authentication required\r\n")
	replyPassNeeded  = []byte("381 Password required\r\n")
	replyAuthOK      = []byte("281 Authentication accepted\r\n")
	replyAuthBad     = []byte("481 Authentication failed\r\n")
	replyAuthOrder   = []byte("482 Authentication commands issued out of sequence\r\n")
	replyNoArticle   = []byte("430 No such article\r\n")
	replyUnknown     = []byte("500 Unknown command\r\n")
	replySyntax      = []byte("501 Syntax error\r\n")
	replyModeReader  = []byte("200 Reader mode, posting prohibited\r\n")
	replyBye         = []byte("205 Bye\r\n")
	replyNoGroup     = []byte("412 No newsgroup selected\r\n")
	replyDot         = []byte(".\r\n")
	replyCaps        = []byte("101 Capability list:\r\nVERSION 2\r\nREADER\r\nAUTHINFO USER\r\nIMPLEMENTATION benchnntp\r\n.\r\n")
	replyHelp        = []byte("100 Help\r\nARTICLE BODY HEAD STAT GROUP DATE CAPABILITIES AUTHINFO MODE QUIT\r\n.\r\n")
	replyLineTooLong = []byte("501 Line too long\r\n")
)

// session is one connection's state.
type session struct {
	s       *Server
	user    string
	authed  bool
	scratch []byte
}

func (s *Server) handle(c net.Conn) {
	defer func() { _ = c.Close() }()

	s.accepted.Add(1)

	n := s.active.Add(1)
	defer s.active.Add(-1)

	out := newReplier(c, s.cfg.RTT, s.link)
	defer out.close()

	if s.cfg.MaxConns > 0 && n > int64(s.cfg.MaxConns) {
		out.send(time.Now(), replyTooMany)
		return
	}

	out.send(time.Now(), replyGreeting)

	sess := &session{s: s, authed: s.cfg.User == "", scratch: make([]byte, 0, 256)}
	br := bufio.NewReaderSize(c, 4096)

	for {
		line, err := readCommand(br)
		arrived := time.Now()

		if errors.Is(err, errLineTooLong) {
			out.send(arrived, replyLineTooLong)
			return
		}

		if err != nil {
			return
		}

		s.commands.Add(1)

		status, data, quit := sess.command(line)
		if !out.send(arrived, status, data) || quit {
			return
		}
	}
}

var errLineTooLong = errors.New("command line too long")

// readCommand returns the next command line without its line end. The
// slice is valid until the next read.
func readCommand(br *bufio.Reader) ([]byte, error) {
	line, err := br.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) || len(line) > maxCommandBytes {
		return nil, errLineTooLong
	}

	if err != nil {
		return nil, err
	}

	return bytes.TrimRight(line, "\r\n"), nil
}

// command runs one command and returns its reply as a status part and an
// optional data part, which is a slice of a mapped pack.
func (se *session) command(line []byte) (status, data []byte, quit bool) {
	verb, arg, _ := bytes.Cut(line, []byte(" "))
	arg = bytes.TrimSpace(arg)

	switch {
	case bytes.EqualFold(verb, []byte("BODY")):
		return se.article(arg, 222, func(a articles.Article) []byte { return a.Body })
	case bytes.EqualFold(verb, []byte("ARTICLE")):
		return se.article(arg, 220, func(a articles.Article) []byte { return a.Full })
	case bytes.EqualFold(verb, []byte("STAT")):
		return se.article(arg, 223, func(articles.Article) []byte { return nil })
	case bytes.EqualFold(verb, []byte("HEAD")):
		status, data, _ = se.article(arg, 221, func(a articles.Article) []byte { return a.Head })
		if data != nil {
			// The head is stored without a terminator; add one.
			status = append(append(status, data...), replyDot...)
			data = nil
		}

		return status, data, false
	case bytes.EqualFold(verb, []byte("AUTHINFO")):
		return se.authinfo(arg), nil, false
	case bytes.EqualFold(verb, []byte("GROUP")):
		if !se.authed {
			return replyAuthNeeded, nil, false
		}

		if len(arg) == 0 {
			return replySyntax, nil, false
		}

		n := len(*se.s.index.Load())

		return fmt.Appendf(se.scratch[:0], "211 %d 1 %d %s\r\n", n, max(n, 1), arg), nil, false
	case bytes.EqualFold(verb, []byte("MODE")):
		if bytes.EqualFold(arg, []byte("READER")) {
			return replyModeReader, nil, false
		}

		return replySyntax, nil, false
	case bytes.EqualFold(verb, []byte("CAPABILITIES")):
		return replyCaps, nil, false
	case bytes.EqualFold(verb, []byte("DATE")):
		return fmt.Appendf(se.scratch[:0], "111 %s\r\n", time.Now().UTC().Format("20060102150405")), nil, false
	case bytes.EqualFold(verb, []byte("HELP")):
		return replyHelp, nil, false
	case bytes.EqualFold(verb, []byte("QUIT")):
		return replyBye, nil, true
	}

	return replyUnknown, nil, false
}

func (se *session) authinfo(arg []byte) []byte {
	kind, value, _ := bytes.Cut(arg, []byte(" "))

	switch {
	case bytes.EqualFold(kind, []byte("USER")):
		se.user = string(value)

		if se.s.cfg.User == "" {
			se.authed = true
			return replyAuthOK
		}

		return replyPassNeeded
	case bytes.EqualFold(kind, []byte("PASS")):
		if se.s.cfg.User == "" {
			se.authed = true
			return replyAuthOK
		}

		if se.user == "" {
			return replyAuthOrder
		}

		userOK := subtle.ConstantTimeCompare([]byte(se.user), []byte(se.s.cfg.User))
		passOK := subtle.ConstantTimeCompare(value, []byte(se.s.cfg.Pass))

		if userOK&passOK != 1 {
			return replyAuthBad
		}

		se.authed = true

		return replyAuthOK
	}

	return replySyntax
}

// article answers ARTICLE, HEAD, BODY and STAT for a message-id.
func (se *session) article(arg []byte, code int, part func(articles.Article) []byte) (status, data []byte, quit bool) {
	if !se.authed {
		return replyAuthNeeded, nil, false
	}

	if len(arg) < 3 || arg[0] != '<' || arg[len(arg)-1] != '>' {
		// Article numbers need a group's numbering, which the rig has not.
		if len(arg) == 0 || arg[0] != '<' {
			return replyNoGroup, nil, false
		}

		return replySyntax, nil, false
	}

	a, ok := (*se.s.index.Load())[string(arg[1:len(arg)-1])]
	if !ok {
		se.s.missing.Add(1)
		return replyNoArticle, nil, false
	}

	data = part(a)
	if code != 223 {
		se.s.served.Add(1)
		se.s.bytes.Add(int64(len(data)))
	}

	return fmt.Appendf(se.scratch[:0], "%d 0 %s\r\n", code, arg), data, false
}

// replier writes replies in order. With an RTT it holds each reply until
// one RTT after its command arrived; commands keep being read meanwhile,
// so a pipelined batch is answered one RTT after it arrived, as on a real
// link.
type replier struct {
	c    net.Conn
	rtt  time.Duration
	link *link

	queue chan reply
	done  chan struct{}
	fail  atomic.Bool
}

type reply struct {
	due          time.Time
	status, data []byte
}

func newReplier(c net.Conn, rtt time.Duration, l *link) *replier {
	r := &replier{c: c, rtt: rtt, link: l}
	if rtt <= 0 {
		return r
	}

	r.queue = make(chan reply, 4096)
	r.done = make(chan struct{})

	go r.run()

	return r
}

// send queues or writes one reply. It reports false once the connection
// has failed.
func (r *replier) send(arrived time.Time, parts ...[]byte) bool {
	var status, data []byte

	status = parts[0]
	if len(parts) > 1 {
		data = parts[1]
	}

	if r.queue == nil {
		return r.write(status, data)
	}

	if r.fail.Load() {
		return false
	}

	// The status may live in the session's scratch buffer, which the next
	// command reuses.
	r.queue <- reply{due: arrived.Add(r.rtt), status: bytes.Clone(status), data: data}

	return true
}

func (r *replier) run() {
	defer close(r.done)

	for rep := range r.queue {
		if r.fail.Load() {
			continue
		}

		if d := time.Until(rep.due); d > 0 {
			time.Sleep(d)
		}

		if !r.write(rep.status, rep.data) {
			r.fail.Store(true)
			// Unblock the reader, which may be waiting for a command.
			_ = r.c.Close()
		}
	}
}

func (r *replier) write(status, data []byte) bool {
	if r.link != nil {
		return r.link.write(r.c, status) && r.link.write(r.c, data)
	}

	if len(data) == 0 {
		_, err := r.c.Write(status)
		return err == nil
	}

	bufs := net.Buffers{status, data}
	_, err := bufs.WriteTo(r.c)

	return err == nil
}

// close flushes queued replies and stops the writer.
func (r *replier) close() {
	if r.queue == nil {
		return
	}

	close(r.queue)
	<-r.done
}

// DescribeAddr renders a listener address for logs and messages.
func DescribeAddr(ln net.Listener) string {
	return strings.TrimPrefix(ln.Addr().String(), "[::]")
}

var _ io.Closer = (*Server)(nil)
