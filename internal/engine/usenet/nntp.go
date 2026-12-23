package usenet

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// maxArticleBytes bounds a dot-unstuffed article body before decoding.
const maxArticleBytes = 24 << 20

// readBufBytes is the size of a connection's read buffer. Articles are
// decoded straight out of it, so it bounds how much one read can deliver.
const readBufBytes = 64 << 10

var (
	// ErrArticleNotFound is NNTP 430: the provider does not have it.
	ErrArticleNotFound = errors.New("nntp: article not found")
	// ErrAuth means the provider rejected the credentials.
	ErrAuth = errors.New("nntp: authentication failed")
)

// Provider is a usenet server account.
type Provider struct {
	Host        string
	Port        int
	TLS         bool
	Username    string
	Password    string
	Connections int
	// Backup providers are used only for articles the primaries lack or
	// serve damaged, as with block accounts billed per byte.
	Backup bool
	// Pipeline is how many article requests one connection may have in
	// flight, from 1 (each waits for the reply before it) to maxPipeline.
	// Zero lets the pool choose: defaultPipeline, and more on a link where
	// that leaves connections waiting.
	Pipeline int
	// TLSConfig overrides the default verification, for tests.
	TLSConfig *tls.Config
	// Dial, when set, opens the TCP connection, for example through the
	// netguard LAN policy for providers the control plane configured.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// String describes the provider without its password.
func (p Provider) String() string {
	scheme := "nntp"
	if p.TLS {
		scheme = "nntps"
	}

	s := fmt.Sprintf("%s://%s@%s:%d (%d connections)", scheme, p.Username, p.Host, p.Port, p.Connections)
	if p.Backup {
		s += " backup"
	}

	return s
}

// LogValue keeps the password out of logs, should a Provider be logged
// whole. Callers still log the fields they need: static analysis treats
// any value built from a Provider as carrying its password.
func (p Provider) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("host", p.Host),
		slog.Int("port", p.Port),
		slog.Bool("tls", p.TLS),
		slog.String("username", p.Username),
		slog.Int("connections", p.Connections),
		slog.Bool("backup", p.Backup),
	)
}

// ParseProviderURL parses nntps://user:pass@host:563?connections=8. The
// query may also set backup=true and pipeline=N, the article requests one
// connection has in flight (1 turns pipelining off).
func ParseProviderURL(raw string) (Provider, error) {
	u, err := url.Parse(raw)
	if err != nil {
		// url.Parse errors quote the whole URL, password included: never wrap.
		return Provider{}, errors.New("invalid nntp url: check that special characters in the user name and password are percent-encoded")
	}

	p := Provider{Host: u.Hostname(), Connections: 8}

	switch u.Scheme {
	case "nntps":
		p.TLS, p.Port = true, 563
	case "nntp":
		p.Port = 119
	default:
		return Provider{}, fmt.Errorf("nntp url scheme must be nntp or nntps, got %q", u.Scheme)
	}

	if p.Host == "" {
		return Provider{}, errors.New("nntp url has no host")
	}

	if port := u.Port(); port != "" {
		if p.Port, err = strconv.Atoi(port); err != nil {
			return Provider{}, fmt.Errorf("invalid nntp port: %w", err)
		}
	}

	if u.User != nil {
		p.Username = u.User.Username()
		p.Password, _ = u.User.Password()
	}

	if !p.TLS && p.Username != "" && !isLoopbackHost(p.Host) {
		return Provider{}, errors.New("refusing to send usenet credentials over plaintext nntp://; use nntps://")
	}

	if c := u.Query().Get("connections"); c != "" {
		if p.Connections, err = strconv.Atoi(c); err != nil || p.Connections < 1 || p.Connections > 100 {
			return Provider{}, errors.New("connections must be 1-100")
		}
	}

	if n := u.Query().Get("pipeline"); n != "" {
		if p.Pipeline, err = strconv.Atoi(n); err != nil || p.Pipeline < 1 || p.Pipeline > maxPipeline {
			return Provider{}, fmt.Errorf("pipeline must be 1-%d", maxPipeline)
		}
	}

	if b := u.Query().Get("backup"); b != "" {
		if p.Backup, err = strconv.ParseBool(b); err != nil {
			return Provider{}, errors.New("backup must be true or false")
		}
	}

	return p, nil
}

// conn is one authenticated NNTP connection.
type conn struct {
	// ahead holds the commands sent by sendBody whose replies have not
	// been read, oldest first. cmd reads the reply to the oldest instead
	// of sending its command again.
	ahead []string
	// probeWait, when positive, shortens the wait for a reply to a command
	// sent ahead, while the pool is finding out whether the provider
	// answers such commands at all.
	probeWait time.Duration
	// reused is set by the pool when it hands out the connection after it
	// sat idle: the provider may have closed it since. It is cleared by the
	// first reply read to its end, which shows it has not.
	reused bool
	// replyWait is how long the last reply to a command sent ahead took to
	// start arriving, from when it was asked for.
	replyWait time.Duration

	nc net.Conn
	// in is what tp reads from. It remembers whether a read has failed.
	in      *lineLimitConn
	tp      *textproto.Conn
	timeout time.Duration
	// articles decodes the bodies read from tp's buffer.
	articles *articleReader
}

// dial connects, reads the greeting and authenticates.
func dial(ctx context.Context, p Provider, timeout time.Duration) (*conn, error) {
	addr := net.JoinHostPort(p.Host, strconv.Itoa(p.Port))
	dialTCP := p.Dial
	if dialTCP == nil {
		dialTCP = (&net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}).DialContext
	}

	dctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	nc, err := dialTCP(dctx, "tcp", addr)
	if err != nil {
		return nil, err
	}

	if p.TLS {
		cfg := p.TLSConfig
		if cfg == nil {
			cfg = &tls.Config{ServerName: p.Host, MinVersion: tls.VersionTLS12}
		}

		tc := tls.Client(nc, cfg)
		if err := tc.HandshakeContext(dctx); err != nil {
			_ = nc.Close()
			return nil, err
		}

		nc = tc
	}

	c := newConn(nc, timeout)

	// The greeting and the login have no context of their own: closing the
	// socket is what ends them when ctx does. Their time is bounded by the
	// connection's deadlines, not by dctx.
	stop := context.AfterFunc(ctx, func() { _ = nc.Close() })
	err = c.handshake(p)

	if !stop() {
		err = ctx.Err()
	}

	if err != nil {
		_ = c.close()
		return nil, err
	}

	return c, nil
}

// newConn wraps a connected socket. Status lines and article bodies are
// read through one large buffer over the line limit.
func newConn(nc net.Conn, timeout time.Duration) *conn {
	limited := &lineLimitConn{Conn: nc}

	tp := textproto.NewConn(limited)
	tp.R = bufio.NewReaderSize(limited, readBufBytes)

	return &conn{nc: nc, in: limited, tp: tp, timeout: timeout, articles: newArticleReader()}
}

func (c *conn) handshake(p Provider) error {
	c.deadline()

	if _, _, err := c.tp.ReadCodeLine(20); err != nil { // 200 or 201
		var pe *textproto.Error
		if errors.As(err, &pe) && isCapacity(pe.Code, pe.Msg) {
			return fmt.Errorf("%w: %d %s", errCapacity, pe.Code, pe.Msg)
		}

		return fmt.Errorf("nntp greeting: %w", err)
	}

	if p.Username == "" {
		return nil
	}

	code, msg, err := c.cmd("AUTHINFO USER %s", p.Username)
	if err != nil {
		return err
	}

	if code == 381 {
		code, msg, err = c.cmd("AUTHINFO PASS %s", p.Password)
		if err != nil {
			return err
		}
	}

	if code != 281 && isCapacity(code, msg) {
		return fmt.Errorf("%w: %d %s", errCapacity, code, msg)
	}

	if code != 281 {
		return fmt.Errorf("%w (code %d)", ErrAuth, code)
	}

	return nil
}

// cmd sends a command and reads the first line of its reply. If commands
// were sent ahead with sendBody, it reads the reply to the oldest of them
// instead, and the command must be that one: a provider answers in the
// order it was asked (RFC 3977 section 3.5).
func (c *conn) cmd(format string, args ...any) (int, string, error) {
	if len(c.ahead) > 0 {
		return c.reply(fmt.Sprintf(format, args...))
	}

	c.deadline()

	id, err := c.tp.Cmd(format, args...)
	if err != nil {
		return 0, "", err
	}

	c.tp.StartResponse(id)
	defer c.tp.EndResponse(id)

	code, msg, err := c.tp.ReadCodeLine(0)
	var protoErr *textproto.Error
	if errors.As(err, &protoErr) {
		return protoErr.Code, protoErr.Msg, nil
	}

	return code, msg, err
}

// body fetches an article and decodes it: dot-unstuffed, size-capped and
// checked. An article that arrived whole but does not decode is returned
// as errDamaged, and the connection stays usable.
func (c *conn) body(messageID string) (*Part, error) {
	code, msg, err := c.cmd("BODY <%s>", messageID)
	if err != nil {
		return nil, err
	}

	switch code {
	case 222:
	case 430, 423:
		return nil, ErrArticleNotFound
	case 480, 481:
		return nil, ErrAuth
	default:
		return nil, fmt.Errorf("nntp BODY: %d %s", code, msg)
	}

	c.deadline()

	return readArticle(c.tp.R, c.articles)
}

func (c *conn) deadline() { _ = c.nc.SetDeadline(time.Now().Add(c.timeout)) }

// quitReplyBytes bounds what close reads while it waits for the provider
// to end the connection: the reply to QUIT is one short line.
const quitReplyBytes = 4 << 10

// close ends the connection. Where the provider can still be expected to
// answer, it says QUIT and waits, for closeTimeout at most, until the
// provider has closed its end (RFC 3977 section 5.4: the server
// acknowledges QUIT and then closes). Only then is the provider sure to
// have stopped counting the connection against the account, so the pool
// keeps the connection's place under the limit until close returns.
//
// It does not wait on a connection with replies still due, where the
// provider would send every one of them before it reached a QUIT, nor on
// one whose reads have failed: the provider closed it already, or does not
// answer. Those are closed at once.
func (c *conn) close() error {
	wait := closeTimeout
	if c.timeout > 0 {
		wait = min(wait, c.timeout)
	}

	_ = c.nc.SetDeadline(time.Now().Add(wait))

	if len(c.ahead) == 0 && !c.in.failed {
		if _, err := c.tp.Cmd("QUIT"); err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(c.tp.R, quitReplyBytes))
		}
	}

	return c.tp.Close()
}

// maxLineBytes bounds any single line from the server. yEnc lines are ~130
// bytes and status lines are short; textproto itself has no limit.
const maxLineBytes = 64 << 10

var errLineTooLong = errors.New("nntp: server sent an overlong line")

// lineLimitConn fails reads once a line exceeds maxLineBytes, so a hostile
// server cannot make the client buffer unbounded data.
type lineLimitConn struct {
	net.Conn

	run int
	// failed is set once a read has returned an error. It is read and
	// written by whoever reads the connection, one goroutine at a time.
	failed bool
}

func (c *lineLimitConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		c.failed = true
	}

	for b := p[:n]; len(b) > 0; {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			i = len(b)
		}

		// b starts with i bytes that are not LF.
		if i > 0 && c.run+i > maxLineBytes {
			c.run = maxLineBytes + 1
			return 0, errLineTooLong
		}

		if i == len(b) {
			c.run += i
			break
		}

		c.run = 0
		b = b[i+1:]

		// No line inside what is left can be too long: skip to the last one.
		if len(b) <= maxLineBytes {
			last := bytes.LastIndexByte(b, '\n')
			c.run = len(b) - 1 - last

			break
		}
	}

	return n, err
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

// ParseProviderList parses whitespace-separated provider URLs. Order is
// priority: earlier providers are tried first.
func ParseProviderList(raw string) ([]Provider, error) {
	var out []Provider

	for i, f := range strings.Fields(raw) {
		p, err := ParseProviderURL(f)
		if err != nil {
			return nil, fmt.Errorf("provider %d: %w", i+1, err)
		}

		out = append(out, p)
	}

	return out, nil
}

// isCapacity reports whether a refusal means "too many connections" rather
// than bad credentials. Providers disagree on codes (400, 481, 482, 502),
// so the message decides, except for 400 which RFC 3977 reserves for a
// service temporarily unavailable.
func isCapacity(code int, msg string) bool {
	if code == 400 {
		return true
	}

	m := strings.ToLower(msg)

	return strings.Contains(m, "too many") || strings.Contains(m, "connection limit") || strings.Contains(m, "max connections")
}

var (
	// errOutOfOrder means a command was issued while replies to other
	// commands were still due. It is a bug in the caller, not in the
	// provider.
	errOutOfOrder = errors.New("nntp: command out of order with those sent ahead")
	// errOutOfStep means the provider answered a request sent ahead with
	// another article: it dropped a request, and its replies no longer
	// match what was asked.
	errOutOfStep = errors.New("nntp: reply is for another article than the one asked for")
)

// sendBody queues the command that body(messageID) sends, without waiting
// for the replies to earlier ones; flush sends what is queued. Each call
// must be followed, in the same order, by a body call that reads its reply.
//
// Only article requests are sent ahead. AUTHINFO (RFC 4643 section 2.3.1),
// MODE READER and STARTTLS must not be pipelined, and the handshake sends
// its commands one at a time before any request. Message ids come from the
// NZB parser, which drops any that could end the line.
func (c *conn) sendBody(messageID string) {
	line := fmt.Sprintf("BODY <%s>", messageID)
	c.ahead = append(c.ahead, line)

	// The writer keeps the first error for flush to return.
	_, _ = c.tp.W.WriteString(line)
	_, _ = c.tp.W.WriteString("\r\n")
}

// flush sends the commands queued by sendBody in one write.
func (c *conn) flush() error {
	c.deadline()

	return c.tp.W.Flush()
}

// reply reads the first line of the reply to the oldest command sent
// ahead, which must be line.
func (c *conn) reply(line string) (int, string, error) {
	if c.ahead[0] != line {
		// The line may hold a password; never quote it.
		return 0, "", errOutOfOrder
	}

	// A provider that drops a request answers this one with the reply to a
	// later one, which can only be in flight if something is behind this.
	behind := len(c.ahead) > 1
	c.ahead = c.ahead[1:]

	wait := c.timeout
	if c.probeWait > 0 {
		wait = min(wait, c.probeWait)
	}

	start := time.Now()
	_ = c.nc.SetDeadline(start.Add(wait))

	code, msg, err := c.tp.ReadCodeLine(0)
	c.replyWait = time.Since(start)

	var protoErr *textproto.Error
	if errors.As(err, &protoErr) {
		return protoErr.Code, protoErr.Msg, nil
	}

	if err == nil && behind && code/100 == 2 && !sameArticle(line, msg) {
		return 0, "", errOutOfStep
	}

	return code, msg, err
}

// sameArticle reports whether a 2xx reply names the article the command
// asked for. Replies read "222 0 <message-id>" (RFC 3977 section 6.2.3);
// one that names no article cannot be checked and passes.
func sameArticle(command, reply string) bool {
	asked, got := bracketed(command), bracketed(reply)

	return got == "" || strings.EqualFold(asked, got)
}

// bracketed returns the first <...> of s, or "".
func bracketed(s string) string {
	i := strings.IndexByte(s, '<')
	if i < 0 {
		return ""
	}

	j := strings.IndexByte(s[i:], '>')
	if j < 0 {
		return ""
	}

	return s[i : i+j+1]
}
