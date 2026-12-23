package nntpd_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getnabbed/agent/bench/articles"
	"github.com/getnabbed/agent/bench/gen"
	"github.com/getnabbed/agent/bench/nntpd"
	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/engine/usenet"
	"github.com/getnabbed/agent/internal/fast/fasttest"
)

const articleBytes = 20_000

// fixture is a posted release and the server serving it.
type fixture struct {
	root     string // the server's directory
	dir      string // the release
	nzb      *usenet.NZB
	nzbPath  string
	contents map[string][]byte
	srv      *nntpd.Server
	addr     string
}

// post writes a release named name under root: three files, with the
// second article of the first one withheld when drop is set.
func post(t *testing.T, root, name string, seed uint64, drop bool) (string, map[string][]byte) {
	t.Helper()

	src := t.TempDir()
	dir := filepath.Join(root, name)

	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	rng := rand.NewChaCha8([32]byte{byte(seed)})
	contents := map[string][]byte{}

	var files []gen.PostFile

	for i, size := range []int{5*articleBytes + 123, articleBytes, 77} {
		fname := fmt.Sprintf("%s.part%02d.rar", name, i+1)
		data := make([]byte, size)
		_, _ = rng.Read(data)

		path := filepath.Join(src, fname)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}

		pf := gen.PostFile{Path: path, Name: fname}
		if i == 0 && drop {
			pf.Drop = map[int]bool{2: true}
		}

		contents[fname] = data
		files = append(files, pf)
	}

	posted, err := gen.Post(dir, files, gen.PostOptions{
		Title: name, SubjectPrefix: name, ArticleBytes: articleBytes, LineLength: 128,
		Group: "alt.binaries.test", Poster: "t <t@example.invalid>", Seed: seed, Date: time.Unix(1_700_000_000, 0),
	})
	if err != nil {
		t.Fatal(err)
	}

	return posted.NZB, contents
}

func newFixture(t *testing.T, cfg nntpd.Config, drop bool) *fixture {
	t.Helper()

	f := &fixture{root: t.TempDir()}
	f.nzbPath, f.contents = post(t, f.root, "rel", 1, drop)
	f.dir = filepath.Join(f.root, "rel")

	nf, err := os.Open(f.nzbPath)
	if err != nil {
		t.Fatal(err)
	}

	f.nzb, err = usenet.ParseNZB(nf)
	_ = nf.Close()

	if err != nil {
		t.Fatal(err)
	}

	cfg.Dir = f.root
	cfg.Log = slog.New(slog.DiscardHandler)

	f.srv, err = nntpd.New(cfg)
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	f.addr = ln.Addr().String()

	go func() { _ = f.srv.Serve(ln) }()

	t.Cleanup(func() { _ = f.srv.Close() })

	return f
}

// client is a minimal test client.
type client struct {
	t  *testing.T
	c  net.Conn
	tp *textproto.Reader
}

func dial(t *testing.T, addr string) *client {
	t.Helper()

	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))

	return &client{t: t, c: c, tp: textproto.NewReader(bufio.NewReader(c))}
}

// line reads one reply line and checks its status code.
func (c *client) line(code string) string {
	c.t.Helper()

	l, err := c.tp.ReadLine()
	if err != nil {
		c.t.Fatalf("read reply: %v", err)
	}

	if !strings.HasPrefix(l, code+" ") {
		c.t.Fatalf("got reply %q, want code %s", l, code)
	}

	return l
}

func (c *client) send(format string, args ...any) {
	c.t.Helper()

	if _, err := fmt.Fprintf(c.c, format+"\r\n", args...); err != nil {
		c.t.Fatalf("send: %v", err)
	}
}

// block reads a dot-terminated block, unstuffed, with LF line ends.
func (c *client) block() []byte {
	c.t.Helper()

	b, err := io.ReadAll(c.tp.DotReader())
	if err != nil {
		c.t.Fatalf("read block: %v", err)
	}

	return b
}

func (c *client) login() {
	c.t.Helper()

	c.line("200")
	c.send("AUTHINFO USER bench")
	c.line("381")
	c.send("AUTHINFO PASS bench")
	c.line("281")
}

func TestConversation(t *testing.T) {
	f := newFixture(t, nntpd.Config{User: "bench", Pass: "bench"}, true)
	c := dial(t, f.addr)
	first := f.nzb.Files[0]
	have, gone := first.Segments[0].MessageID, first.Segments[1].MessageID

	c.line("200")

	c.send("CAPABILITIES")
	c.line("101")

	if caps := string(c.block()); !strings.Contains(caps, "READER\n") || !strings.Contains(caps, "AUTHINFO USER\n") {
		t.Fatalf("capabilities lack READER or AUTHINFO USER:\n%s", caps)
	}

	c.send("MODE READER")
	c.line("200")

	c.send("BODY <%s>", have)
	c.line("480")

	c.send("AUTHINFO USER bench")
	c.line("381")
	c.send("AUTHINFO PASS wrong")
	c.line("481")
	c.send("STAT <%s>", have)
	c.line("480")

	c.send("AUTHINFO USER bench")
	c.line("381")
	c.send("authinfo pass bench")
	c.line("281")

	c.send("GROUP alt.binaries.test")

	if l := c.line("211"); !strings.HasSuffix(l, " alt.binaries.test") {
		t.Fatalf("got GROUP reply %q, want the group name last", l)
	}

	c.send("STAT <%s>", have)

	if l := c.line("223"); !strings.HasSuffix(l, "<"+have+">") {
		t.Fatalf("got STAT reply %q, want the message-id last", l)
	}

	c.send("STAT <%s>", gone)
	c.line("430")
	c.send("BODY <%s>", gone)
	c.line("430")
	c.send("ARTICLE <not-posted@example.invalid>")
	c.line("430")
	c.send("BODY 12345")
	c.line("412")

	c.send("HEAD <%s>", have)
	c.line("221")

	head := string(c.block())
	if !strings.Contains(head, "Message-ID: <"+have+">\n") || !strings.Contains(head, "Newsgroups: alt.binaries.test\n") {
		t.Fatalf("HEAD lacks the message-id or newsgroups:\n%s", head)
	}

	c.send("BODY <%s>", have)
	c.line("222")

	body := c.block()

	p, err := usenet.DecodeYEnc(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("decode BODY: %v", err)
	}

	if want := f.contents[first.Name][:articleBytes]; !bytes.Equal(p.Data, want) {
		t.Fatalf("BODY does not decode to the first %d bytes posted", articleBytes)
	}

	c.send("ARTICLE <%s>", have)
	c.line("220")

	if art := c.block(); !bytes.Equal(art, append([]byte(head+"\n"), body...)) {
		t.Fatalf("ARTICLE is not HEAD, a blank line and BODY")
	}

	c.send("DATE")

	if l := c.line("111"); len(l) != len("111 20060102150405") {
		t.Fatalf("got DATE reply %q", l)
	}

	c.send("NONSENSE")
	c.line("500")

	c.send("QUIT")
	c.line("205")

	if _, err := c.tp.ReadLine(); err == nil {
		t.Fatalf("connection still open after QUIT")
	}
}

func TestPipelinedCommandsAreAnsweredInOrder(t *testing.T) {
	f := newFixture(t, nntpd.Config{User: "bench", Pass: "bench"}, true)
	c := dial(t, f.addr)
	c.login()

	// Every article of the release, a missing one included, and a STAT
	// between each, all sent before anything is read.
	var (
		batch bytes.Buffer
		segs  []usenet.Segment
		names []string
	)

	for _, nf := range f.nzb.Files {
		for _, s := range nf.Segments {
			fmt.Fprintf(&batch, "BODY <%s>\r\nSTAT <%s>\r\n", s.MessageID, s.MessageID)
			segs = append(segs, s)
			names = append(names, nf.Name)
		}
	}

	if _, err := c.c.Write(batch.Bytes()); err != nil {
		t.Fatal(err)
	}

	for i, s := range segs {
		l, err := c.tp.ReadLine()
		if err != nil {
			t.Fatal(err)
		}

		if names[i] == f.nzb.Files[0].Name && s.Number == 2 {
			if !strings.HasPrefix(l, "430 ") {
				t.Fatalf("got %q for the withheld article, want 430", l)
			}

			c.line("430")

			continue
		}

		if l != "222 0 <"+s.MessageID+">" {
			t.Fatalf("reply %d is %q, want 222 for %s", i, l, s.MessageID)
		}

		p, err := usenet.DecodeYEnc(bytes.NewReader(c.block()))
		if err != nil {
			t.Fatalf("reply %d: %v", i, err)
		}

		if want := f.contents[names[i]][p.Begin-1 : p.End]; !bytes.Equal(p.Data, want) {
			t.Fatalf("reply %d does not hold bytes %d-%d of %s", i, p.Begin, p.End, names[i])
		}

		if l := c.line("223"); !strings.HasSuffix(l, "<"+s.MessageID+">") {
			t.Fatalf("got STAT reply %q after body %d", l, i)
		}
	}
}

func TestRTTDelaysEachCommandOnce(t *testing.T) {
	const rtt = 80 * time.Millisecond

	f := newFixture(t, nntpd.Config{RTT: rtt}, false)
	id := f.nzb.Files[0].Segments[0].MessageID

	start := time.Now()
	c := dial(t, f.addr)
	c.line("200")

	if d := time.Since(start); d < rtt {
		t.Fatalf("greeting arrived after %v, want at least %v", d, rtt)
	}

	// One at a time: each waits one RTT.
	start = time.Now()

	for range 3 {
		c.send("STAT <%s>", id)
		c.line("223")
	}

	if d := time.Since(start); d < 3*rtt {
		t.Fatalf("3 commands sent one at a time took %v, want at least %v", d, 3*rtt)
	}

	// Pipelined: all are answerable one RTT after they arrived together.
	start = time.Now()

	c.send("%s", strings.TrimSuffix(strings.Repeat("STAT <"+id+">\r\n", 8), "\r\n"))

	for range 8 {
		c.line("223")
	}

	d := time.Since(start)
	if d < rtt || d > 4*rtt {
		t.Fatalf("8 pipelined commands took %v, want about one RTT of %v", d, rtt)
	}
}

func TestMaxConns(t *testing.T) {
	f := newFixture(t, nntpd.Config{MaxConns: 2}, false)

	a, b := dial(t, f.addr), dial(t, f.addr)
	a.line("200")
	b.line("200")

	c := dial(t, f.addr)

	if l := c.line("502"); !strings.Contains(strings.ToLower(l), "too many") {
		t.Fatalf("got refusal %q, want it to say too many connections", l)
	}

	if _, err := c.tp.ReadLine(); err == nil {
		t.Fatalf("refused connection was left open")
	}

	// A slot frees when a client leaves.
	a.send("QUIT")
	a.line("205")

	deadline := time.Now().Add(5 * time.Second)

	for {
		nc, err := net.Dial("tcp", f.addr)
		if err != nil {
			t.Fatal(err)
		}

		l, _ := bufio.NewReader(nc).ReadString('\n')
		_ = nc.Close()

		if strings.HasPrefix(l, "200 ") {
			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("still refused after a client left: %q", l)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

func TestTLSListener(t *testing.T) {
	f := newFixture(t, nntpd.Config{}, false)

	cfg, pemBytes, err := nntpd.SelfSigned()
	if err != nil {
		t.Fatal(err)
	}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	if err != nil {
		t.Fatal(err)
	}

	go func() { _ = f.srv.Serve(ln) }()

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemBytes) {
		t.Fatal("the certificate PEM does not parse")
	}

	c, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{RootCAs: pool, ServerName: "localhost", MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatalf("dial with the certificate trusted: %v", err)
	}

	defer func() { _ = c.Close() }()

	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReader(c)

	if l, _ := r.ReadString('\n'); !strings.HasPrefix(l, "200 ") {
		t.Fatalf("got greeting %q", l)
	}

	_, _ = fmt.Fprintf(c, "STAT <%s>\r\n", f.nzb.Files[0].Segments[0].MessageID)

	if l, _ := r.ReadString('\n'); !strings.HasPrefix(l, "223 ") {
		t.Fatalf("got STAT reply %q over TLS", l)
	}
}

func TestNewAndReplacedReleasesAreServed(t *testing.T) {
	f := newFixture(t, nntpd.Config{Rescan: 10 * time.Millisecond}, false)

	stat := func(id string) string {
		c := dial(t, f.addr)
		c.line("200")
		c.send("STAT <%s>", id)

		l, err := c.tp.ReadLine()
		if err != nil {
			t.Fatal(err)
		}

		_ = c.c.Close()

		return l[:3]
	}

	firstID := func(nzbPath string) string {
		nf, err := os.Open(nzbPath)
		if err != nil {
			t.Fatal(err)
		}

		defer func() { _ = nf.Close() }()

		nzb, err := usenet.ParseNZB(nf)
		if err != nil {
			t.Fatal(err)
		}

		return nzb.Files[0].Segments[0].MessageID
	}

	wait := func(id, why string) {
		deadline := time.Now().Add(5 * time.Second)
		for stat(id) != "223" {
			if time.Now().After(deadline) {
				t.Fatalf("%s: article is not served", why)
			}

			time.Sleep(10 * time.Millisecond)
		}
	}

	// A second release appears while the server runs.
	nzb2, _ := post(t, f.root, "later", 2, false)
	wait(firstID(nzb2), "new release")

	// The first release is generated again with other message-ids.
	old := f.nzb.Files[0].Segments[0].MessageID

	time.Sleep(20 * time.Millisecond) // a new modification time for the index

	nzb1, _ := post(t, f.root, "rel", 3, false)
	wait(firstID(nzb1), "replaced release")

	if got := stat(old); got != "430" {
		t.Fatalf("got %s for an article of the replaced release, want 430", got)
	}
}

// TestAgentEngineDownloadsRelease fetches the release with the agent's own
// usenet engine: its NNTP client, connection pool and yEnc decoder.
func TestAgentEngineDownloadsRelease(t *testing.T) {
	f := newFixture(t, nntpd.Config{User: "bench", Pass: "bench", MaxConns: 8}, true)

	host, port, _ := net.SplitHostPort(f.addr)

	// Plaintext credentials are accepted by the agent for a loopback host only.
	p, err := usenet.ParseProviderURL("nntp://bench:bench@" + net.JoinHostPort(host, port) + "?connections=8")
	if err != nil {
		t.Fatal(err)
	}

	// With the agent's fast paths on, pipelining among them, or with none,
	// as NABBED_USENET_FAST says.
	e := usenet.New(slog.New(slog.DiscardHandler), usenet.WithFast(fasttest.Set()))
	defer func() { _ = e.Close() }()

	e.SetProvider("local:1", p)

	work := t.TempDir()

	raw, err := os.ReadFile(f.nzbPath)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(work, "payload.nzb"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	res, err := e.Download(ctx, engine.Job{ID: "t", Dir: work, PayloadPath: filepath.Join(work, "payload.nzb")}, func(engine.Progress) {})
	if err != nil {
		t.Fatalf("download: %v", err)
	}

	if res.MissingArticles != 1 || len(res.Files) != len(f.contents) {
		t.Fatalf("got %d missing articles and %d files, want 1 and %d", res.MissingArticles, len(res.Files), len(f.contents))
	}

	for name, want := range f.contents {
		got, err := os.ReadFile(filepath.Join(work, "data", name))
		if err != nil {
			t.Fatal(err)
		}

		// The withheld article leaves a hole of zeros in the first file.
		if name == f.nzb.Files[0].Name {
			want = bytes.Clone(want)
			clear(want[articleBytes : 2*articleBytes])
		}

		if !bytes.Equal(got, want) {
			t.Fatalf("%s: the engine wrote other bytes than were posted", name)
		}
	}

	if st := f.srv.Stats(); st.Missing < 1 || st.Articles < int64(len(f.nzb.Files[0].Segments)) {
		t.Fatalf("server counted %d articles and %d missing", st.Articles, st.Missing)
	}
}

func TestStoreRejectsBrokenIndex(t *testing.T) {
	dir := t.TempDir()

	if _, err := articles.Open(dir); err == nil {
		t.Fatalf("opened a directory with no index")
	}

	w, err := articles.Create(dir)
	if err != nil {
		t.Fatal(err)
	}

	if err := w.Add("a@b", []byte("Subject: x\r\n"), []byte("body\r\n")); err != nil {
		t.Fatal(err)
	}

	if err := w.Add("bad id", nil, nil); err == nil {
		t.Fatalf("stored a message-id with a space")
	}

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// An index entry that points past the pack must not be served.
	idx := filepath.Join(dir, articles.IndexName)
	if err := os.WriteFile(idx, []byte("a@b\t0\t12\t999999\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := articles.Open(dir); err == nil {
		t.Fatalf("opened an index that points outside the pack")
	}
}

// TestRateCapsAllConnectionsTogether fetches the same articles over two
// connections at once and checks that together they took as long as the
// capped link needs for the bytes, and not much longer.
func TestRateCapsAllConnectionsTogether(t *testing.T) {
	const (
		rate   = 2 << 20
		rounds = 6
	)

	f := newFixture(t, nntpd.Config{Rate: rate}, false)
	segs := f.nzb.Files[0].Segments

	var (
		wg    sync.WaitGroup
		total atomic.Int64
	)

	clients := []*client{dial(t, f.addr), dial(t, f.addr)}
	for _, c := range clients {
		c.line("200")
	}

	start := time.Now()

	for _, c := range clients {
		wg.Go(func() {
			for range rounds {
				for _, s := range segs {
					c.send("BODY <%s>", s.MessageID)
					c.line("222")
					total.Add(int64(len(c.block())))
				}
			}
		})
	}

	wg.Wait()

	// The bucket starts full, so one burst of 64 KiB is free.
	took := time.Since(start)
	sent := total.Load()
	floor := time.Duration(float64(sent-64<<10) / rate * float64(time.Second))

	if took < floor {
		t.Fatalf("%d bytes took %v, want at least %v at %d bytes a second", sent, took, floor, rate)
	}

	if took > 3*floor+2*time.Second {
		t.Fatalf("%d bytes took %v, want about %v at %d bytes a second", sent, took, floor, rate)
	}
}
