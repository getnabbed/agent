package usenet

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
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

// ParseProviderURL parses nntps://user:pass@host:563?connections=8.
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

	if b := u.Query().Get("backup"); b != "" {
		if p.Backup, err = strconv.ParseBool(b); err != nil {
			return Provider{}, errors.New("backup must be true or false")
		}
	}

	return p, nil
}

// conn is one authenticated NNTP connection.
type conn struct {
	nc      net.Conn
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

	if err := c.handshake(p); err != nil {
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

	return &conn{nc: nc, tp: tp, timeout: timeout, articles: newArticleReader()}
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

func (c *conn) cmd(format string, args ...any) (int, string, error) {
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

func (c *conn) close() error {
	_ = c.nc.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = c.tp.Cmd("QUIT")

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
}

func (c *lineLimitConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)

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
