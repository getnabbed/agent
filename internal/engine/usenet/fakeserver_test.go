package usenet

import (
	"bytes"
	"io"
	"net"
	"net/textproto"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fault is a way the fake server misbehaves when asked for one article.
type fault int

const (
	// faultHangUp ends the connection in place of the reply. Replies
	// already sent still reach the client: the server only stops sending.
	faultHangUp fault = iota + 1
	// faultHangUpMidBody sends the status line and half the body, then ends
	// the connection the same way.
	faultHangUpMidBody
	// faultAbort closes the socket at once, as a crashed server or a reset
	// would. Replies the client has not read yet may be lost with it.
	faultAbort
	// faultStall never replies, so the client's read times out.
	faultStall
	// faultError replies "400 try again later" and carries on.
	faultError
	// faultGarbage replies with a line that is not an NNTP status.
	faultGarbage
	// faultNotFound replies 430 although the article exists.
	faultNotFound
	// faultSkip takes the command and never answers it: the next reply the
	// client reads is the one to the command behind it, as from a provider
	// that dropped a request sent ahead.
	faultSkip
)

// Ways a fake server fails to handle pipelined commands.
const (
	// pipeDiscard throws away whatever the client sent behind a command
	// before the reply to it, as RFC 3977 section 3.5 lets a server do
	// after a command that must not be pipelined.
	pipeDiscard = iota + 1
	// pipeClose closes the connection when a command arrives with another
	// already behind it.
	pipeClose
)

// fakeNNTP serves yEnc articles from memory. It reads one command at a
// time and answers in order, so pipelined commands work as RFC 3977
// section 3.5 requires, unless noPipe says otherwise.
//
// Tests set rtt, noPipe, noPipeAfter, noEcho and errAfter as plain fields,
// before they ask for the server's address with provider. Each connection
// reads them once, under mu, when it starts: see settings.
type fakeNNTP struct {
	ln       net.Listener
	user     string
	pass     string
	mu       sync.Mutex
	articles map[string][]byte
	wire     map[string]wireBody
	bodies   atomic.Int64

	// maxConns, when set, refuses connections beyond it the way providers
	// do: "502 Too many connections" at the greeting.
	maxConns int
	active   int
	peak     int
	accepted int

	// rtt delays every byte by half of it in each direction.
	rtt time.Duration
	// noPipe is pipeDiscard or pipeClose for a server that cannot take
	// pipelined commands; noPipeAfter, when positive, makes it one only
	// after that many BODY commands in all. noEcho leaves the message id
	// out of 222 replies.
	noPipe      int
	noPipeAfter int64
	noEcho      bool
	// errAfter, when positive, answers every BODY after that many on one
	// connection with "502 command limit reached".
	errAfter int
	// faults holds the faults still to inject for each message id.
	faults map[string][]fault
	// requests counts BODY commands and served complete 222 replies, per
	// message id. order lists the ids as they were asked for.
	requests map[string]int
	served   map[string]int
	order    []string
	// replying is held shared while a reply is written and counted, so
	// counts can wait for the replies a client has already read in full.
	replying sync.RWMutex
	// conns holds the connections being served.
	conns map[net.Conn]struct{}
	// ahead is the most commands seen waiting behind the one being
	// answered: a lower bound on the client's pipeline depth, less one.
	ahead int
	// held names an article whose BODY command stays unanswered until so
	// many commands wait behind it: see hold.
	held map[string]int
	// stalled is closed to release connections held by faultStall.
	stalled chan struct{}
	// stalling gets a value for each request that faultStall holds, when
	// the request arrives.
	stalling chan struct{}
}

// wireBody caches an article in the form sent on the wire.
type wireBody struct {
	src  []byte
	wire []byte
}

func newFakeNNTP(t testing.TB, user, pass string) *fakeNNTP {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	s := &fakeNNTP{
		ln: ln, user: user, pass: pass,
		articles: map[string][]byte{}, wire: map[string]wireBody{},
		faults: map[string][]fault{}, requests: map[string]int{}, served: map[string]int{},
		conns:   map[net.Conn]struct{}{},
		stalled: make(chan struct{}), stalling: make(chan struct{}, 64),
	}

	t.Cleanup(func() {
		_ = ln.Close()
		close(s.stalled)
	})

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			go s.serve(c)
		}
	}()

	return s
}

func (s *fakeNNTP) provider(user, pass string, conns int) Provider {
	// The fields a test set before this call are written before mu is
	// released here, and every connection takes mu before it reads them.
	// Without that the accept loop, started before the test set them,
	// would hand them to connections with nothing to order the two.
	s.mu.Lock()
	defer s.mu.Unlock()

	addr := s.ln.Addr().(*net.TCPAddr)

	return Provider{Host: "127.0.0.1", Port: addr.Port, Username: user, Password: pass, Connections: conns}
}

func (s *fakeNNTP) add(id string, body []byte) {
	s.mu.Lock()
	s.articles[id] = body
	s.mu.Unlock()
}

// inject makes the next BODY commands for id fail in the given ways, one
// fault per command, before the article is served normally again.
func (s *fakeNNTP) inject(id string, faults ...fault) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.faults[id] = append(s.faults[id], faults...)
}

// counts returns how often id was asked for and how often it was served
// in full.
func (s *fakeNNTP) counts(id string) (requests, served int) {
	// A client can have read a whole reply before its handler counts it.
	s.replying.Lock()
	defer s.replying.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.requests[id], s.served[id]
}

// asked returns the message ids in the order they were asked for.
func (s *fakeNNTP) asked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]string(nil), s.order...)
}

// dropConns closes every connection from the server's side, as a provider
// does with connections it finds idle.
func (s *fakeNNTP) dropConns() {
	s.mu.Lock()
	defer s.mu.Unlock()

	for c := range s.conns {
		_ = c.Close()
	}
}

// activeConns returns how many connections are being served.
func (s *fakeNNTP) activeConns() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.active
}

// maxAhead returns the most commands seen waiting behind another.
func (s *fakeNNTP) maxAhead() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.ahead
}

// hold makes the server answer the next request for article id only once
// n more commands wait behind it, and starts the count of maxAhead afresh.
// The client has no reply to wait for in the meantime, so the commands
// arrive if and only if it sent them ahead: what maxAhead then says does
// not depend on when the server happened to read. A client that sends
// fewer never gets its reply and gives the connection up.
func (s *fakeNNTP) hold(id string, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.held, s.ahead = map[string]int{id: n}, 0
}

// takeHold returns how many commands the request for article id is to
// wait for. A request is held once.
func (s *fakeNNTP) takeHold(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	n := s.held[id]
	delete(s.held, id)

	return n
}

// lookup records a BODY command for id and returns the article in wire
// form, whether it exists, and the fault to inject, if any.
func (s *fakeNNTP) lookup(id string) ([]byte, bool, fault) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.requests[id]++
	s.order = append(s.order, id)

	var f fault
	if q := s.faults[id]; len(q) > 0 {
		f, s.faults[id] = q[0], q[1:]
	}

	body, ok := s.articles[id]
	if !ok {
		return nil, false, f
	}

	// Tests replace articles in place, so the cache is keyed by the slice.
	w, cached := s.wire[id]
	if !cached || len(w.src) != len(body) || (len(body) > 0 && &w.src[0] != &body[0]) {
		w = wireBody{src: body, wire: dotStuff(body)}
		s.wire[id] = w
	}

	return w.wire, true, f
}

// dotStuff returns body as a multi-line block: lines that start with a dot
// get a second one, and ".\r\n" ends it.
func dotStuff(body []byte) []byte {
	out := make([]byte, 0, len(body)+len(body)/64+8)

	for len(body) > 0 {
		line := body
		if i := bytes.IndexByte(body, '\n'); i >= 0 {
			line = body[:i+1]
		}

		body = body[len(line):]

		if line[0] == '.' {
			out = append(out, '.')
		}

		out = append(out, bytes.TrimRight(line, "\r\n")...)
		out = append(out, '\r', '\n')
	}

	return append(out, '.', '\r', '\n')
}

// settings is what a test set on a fakeNNTP as plain fields.
type settings struct {
	rtt         time.Duration
	noPipe      int
	noPipeAfter int64
	noEcho      bool
	errAfter    int
}

func (s *fakeNNTP) serve(nc net.Conn) {
	s.mu.Lock()
	s.accepted++
	full := s.maxConns > 0 && s.active >= s.maxConns
	if !full {
		s.active++
		s.peak = max(s.peak, s.active)
		s.conns[nc] = struct{}{}
	}
	set := settings{rtt: s.rtt, noPipe: s.noPipe, noPipeAfter: s.noPipeAfter, noEcho: s.noEcho, errAfter: s.errAfter}
	s.mu.Unlock()

	c := nc

	var dc *delayConn
	if set.rtt > 0 {
		dc = newDelayConn(nc, set.rtt/2)
		c = dc
	}

	defer func() { _ = c.Close() }()

	tp := textproto.NewConn(c)

	if full {
		_ = tp.PrintfLine("502 Too many connections")
		return
	}

	defer func() {
		s.mu.Lock()
		s.active--
		delete(s.conns, nc)
		s.mu.Unlock()
	}()

	_ = tp.PrintfLine("200 fake ready")

	// hangUp stops sending and waits for the client to close, so every
	// reply sent before it still arrives.
	hangUp := func() {
		if dc != nil {
			dc.closeWrite()
		} else if tc, ok := nc.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}

		_, _ = io.Copy(io.Discard, c)
	}

	authed := s.user == ""
	commands := 0

	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}

		verb, arg, _ := strings.Cut(line, " ")

		if strings.EqualFold(verb, "BODY") {
			awaitAhead(tp, s.takeHold(strings.Trim(arg, "<>")))
		}

		// Commands already received behind this one were pipelined.
		if ahead := bytes.Count(peekBuffered(tp), []byte("\n")); ahead > 0 {
			s.mu.Lock()
			s.ahead = max(s.ahead, ahead)
			s.mu.Unlock()

			if set.noPipe == pipeClose && s.bodies.Load() >= set.noPipeAfter {
				return
			}
		}

		switch strings.ToUpper(verb) {
		case "AUTHINFO":
			kind, val, _ := strings.Cut(arg, " ")
			switch strings.ToUpper(kind) {
			case "USER":
				if val == s.user {
					_ = tp.PrintfLine("381 password required")
				} else {
					_ = tp.PrintfLine("481 bad user")
				}
			case "PASS":
				s.mu.Lock()
				ok := val == s.pass
				s.mu.Unlock()

				if ok {
					authed = true
					_ = tp.PrintfLine("281 ok")
				} else {
					_ = tp.PrintfLine("481 bad pass")
				}
			}
		case "BODY":
			if !authed {
				_ = tp.PrintfLine("480 auth required")
				continue
			}

			commands++

			if s.bodies.Add(1) > set.noPipeAfter && set.noPipe == pipeDiscard {
				discardInput(nc, dc, tp)
			}

			id := strings.Trim(arg, "<>")
			body, ok, f := s.lookup(id)

			if set.errAfter > 0 && commands > set.errAfter {
				_ = tp.PrintfLine("502 command limit reached")
				continue
			}

			switch f {
			case faultHangUp:
				hangUp()
				return
			case faultHangUpMidBody:
				_ = tp.PrintfLine("222 0 %s", arg)
				_, _ = tp.W.Write(body[:len(body)/2])
				_ = tp.W.Flush()

				hangUp()

				return
			case faultAbort:
				_ = nc.Close()
				return
			case faultStall:
				select {
				case s.stalling <- struct{}{}:
				default:
				}

				<-s.stalled

				return
			case faultError:
				_ = tp.PrintfLine("400 try again later")
				continue
			case faultGarbage:
				_ = tp.PrintfLine("what?")
				continue
			case faultNotFound:
				ok = false
			case faultSkip:
				continue
			}

			if !ok {
				_ = tp.PrintfLine("430 no such article")
			} else {
				if set.noEcho {
					arg = "body follows"
				}

				_, _ = tp.W.WriteString("222 0 " + arg + "\r\n")
				_, _ = tp.W.Write(body)

				s.replying.RLock()

				if err := tp.W.Flush(); err == nil {
					s.mu.Lock()
					s.served[id]++
					s.mu.Unlock()
				}

				s.replying.RUnlock()
			}
		case "QUIT":
			_ = tp.PrintfLine("205 bye")
			return
		default:
			_ = tp.PrintfLine("500 unknown")
		}
	}
}

// peekBuffered returns the input read from the connection and not yet
// consumed.
func peekBuffered(tp *textproto.Conn) []byte {
	b, _ := tp.R.Peek(tp.R.Buffered())

	return b
}

// awaitAhead blocks until n commands wait behind the one just read, or the
// client ends the connection.
func awaitAhead(tp *textproto.Conn, n int) {
	for bytes.Count(peekBuffered(tp), []byte("\n")) < n {
		if _, err := tp.R.Peek(tp.R.Buffered() + 1); err != nil {
			return
		}
	}
}

// discardInput throws away everything the client has sent so far.
func discardInput(nc net.Conn, dc *delayConn, tp *textproto.Conn) {
	// Give commands sent together with the one being answered time to land.
	time.Sleep(20 * time.Millisecond)

	if dc != nil {
		dc.in.drop()
	} else {
		_ = nc.SetReadDeadline(time.Now().Add(time.Millisecond))
		_, _ = io.Copy(io.Discard, nc)
		_ = nc.SetReadDeadline(time.Time{})
	}

	_, _ = tp.R.Discard(tp.R.Buffered())
}

func (s *fakeNNTP) stats() (peak, accepted int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.peak, s.accepted
}

func (s *fakeNNTP) limit(n int) {
	s.mu.Lock()
	s.maxConns = n
	s.mu.Unlock()
}

// setPass changes the password the server accepts, as when a user renews
// an account.
func (s *fakeNNTP) setPass(pass string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.pass = pass
}

// delayWindow bounds the bytes in flight in one direction of a delayConn,
// as a TCP window does.
const delayWindow = 4 << 20

// delayConn delays every byte by d in each direction, like a link with a
// round-trip time of 2d whose bandwidth is not the limit.
type delayConn struct {
	net.Conn

	in, out *delayLine
	rest    []byte
}

func newDelayConn(nc net.Conn, d time.Duration) *delayConn {
	c := &delayConn{Conn: nc, in: newDelayLine(d), out: newDelayLine(d)}

	go func() {
		for {
			buf := make([]byte, 64<<10)

			n, err := nc.Read(buf)
			if n > 0 {
				_ = c.in.push(buf[:n], nil)
			}

			if err != nil {
				c.in.end(err)
				return
			}
		}
	}()

	go func() {
		for {
			b, fn, err := c.out.pop()
			if err != nil {
				return
			}

			if fn != nil {
				fn()
				continue
			}

			if _, err := nc.Write(b); err != nil {
				c.out.end(err)
				return
			}
		}
	}()

	return c
}

func (c *delayConn) Read(p []byte) (int, error) {
	if len(c.rest) == 0 {
		b, _, err := c.in.pop()
		if err != nil {
			return 0, err
		}

		c.rest = b
	}

	n := copy(p, c.rest)
	c.rest = c.rest[n:]

	return n, nil
}

func (c *delayConn) Write(p []byte) (int, error) {
	if err := c.out.push(bytes.Clone(p), nil); err != nil {
		return 0, err
	}

	return len(p), nil
}

// Close closes the connection once everything written has been sent.
func (c *delayConn) Close() error {
	err := c.out.push(nil, func() {
		_ = c.Conn.Close()
		c.out.end(net.ErrClosed)
	})
	if err != nil {
		return c.Conn.Close()
	}

	return nil
}

// closeWrite stops sending once everything written has been sent.
func (c *delayConn) closeWrite() {
	_ = c.out.push(nil, func() {
		if tc, ok := c.Conn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	})
}

// delayLine is a FIFO whose entries become readable d after they were
// pushed.
type delayLine struct {
	d time.Duration

	mu    sync.Mutex
	cond  *sync.Cond
	q     []delayed
	bytes int
	err   error
}

type delayed struct {
	due time.Time
	b   []byte
	fn  func()
}

func newDelayLine(d time.Duration) *delayLine {
	l := &delayLine{d: d}
	l.cond = sync.NewCond(&l.mu)

	return l
}

// push queues b or fn. It blocks while the line holds delayWindow bytes.
func (l *delayLine) push(b []byte, fn func()) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	for l.bytes >= delayWindow && l.err == nil {
		l.cond.Wait()
	}

	if l.err != nil {
		return l.err
	}

	l.q = append(l.q, delayed{due: time.Now().Add(l.d), b: b, fn: fn})
	l.bytes += len(b)
	l.cond.Broadcast()

	return nil
}

// pop returns the oldest entry once it is due. After end, it returns the
// entries still queued and then the error.
func (l *delayLine) pop() ([]byte, func(), error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for {
		for len(l.q) == 0 {
			if l.err != nil {
				return nil, nil, l.err
			}

			l.cond.Wait()
		}

		wait := time.Until(l.q[0].due)
		if wait <= 0 {
			break
		}

		// Only pop removes single entries, and each line has one reader, so
		// the head can only vanish through drop.
		l.mu.Unlock()
		time.Sleep(wait)
		l.mu.Lock()
	}

	e := l.q[0]
	l.q = l.q[1:]
	l.bytes -= len(e.b)
	l.cond.Broadcast()

	return e.b, e.fn, nil
}

// end makes push fail with err, and pop too once the line is empty.
func (l *delayLine) end(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.err == nil {
		l.err = err
	}

	l.cond.Broadcast()
}

// drop discards everything queued, due or not.
func (l *delayLine) drop() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.q, l.bytes = nil, 0
	l.cond.Broadcast()
}

// stallServer accepts connections and never greets, like a provider that
// hangs. close drops every connection it accepted.
type stallServer struct {
	ln       net.Listener
	accepted chan struct{}

	mu    sync.Mutex
	conns []net.Conn
}

func newStallServer(t *testing.T) *stallServer {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	s := &stallServer{ln: ln, accepted: make(chan struct{}, 1)}
	t.Cleanup(s.close)

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			s.mu.Lock()
			s.conns = append(s.conns, c)
			s.mu.Unlock()

			select {
			case s.accepted <- struct{}{}:
			default:
			}
		}
	}()

	return s
}

func (s *stallServer) provider(conns int) Provider {
	return Provider{Host: "127.0.0.1", Port: s.ln.Addr().(*net.TCPAddr).Port, Connections: conns}
}

func (s *stallServer) close() {
	_ = s.ln.Close()

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, c := range s.conns {
		_ = c.Close()
	}
}
