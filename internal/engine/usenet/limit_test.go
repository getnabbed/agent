package usenet

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// heldDialer is a Provider.Dial that connects as net.Dialer does and then
// holds the dials numbered in hold, from 1, with the connection made and
// the provider counting it. A held dial returns the connection once
// release is closed. If its context ends first it drops the connection and
// fails, which is what net.Dialer and the TLS handshake do when they are
// cancelled part of the way.
type heldDialer struct {
	hold    map[int]bool
	n       atomic.Int32
	held    chan struct{}
	release chan struct{}
}

func newHeldDialer(hold ...int) *heldDialer {
	h := &heldDialer{hold: map[int]bool{}, held: make(chan struct{}, 16), release: make(chan struct{})}
	for _, n := range hold {
		h.hold[n] = true
	}

	return h
}

func (h *heldDialer) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer

	nc, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}

	if !h.hold[int(h.n.Add(1))] {
		return nc, nil
	}

	h.held <- struct{}{}

	select {
	case <-h.release:
		return nc, nil
	case <-ctx.Done():
		_ = nc.Close()
		return nil, ctx.Err()
	}
}

// awaitHeld fails the test unless a dial is being held within a few
// seconds.
func (h *heldDialer) awaitHeld(t *testing.T) {
	t.Helper()

	select {
	case <-h.held:
	case <-time.After(10 * time.Second):
		t.Fatal("no dial reached the provider")
	}
}

// A download asks for its articles in batches: the first and last of each
// file, then the rest. A connection still being dialled when a batch ends
// used to be given up, although the provider had accepted it and counted
// it, and its place under the limit was free at once for a new one. That
// is one connection more than the limit for as long as the provider takes
// to notice. The dial now belongs to the pool and is finished.
func TestDialInFlightIsKeptWhenABatchEnds(t *testing.T) {
	s := newFakeNNTP(t, "", "")
	h := newHeldDialer(1)

	p := s.provider("", "", 2)
	p.Dial = h.dial

	e := newTestEngine(t, p)

	// The first dial is held, so the second connection fetches everything
	// while the first is still on its way.
	job, files := buildJob(t, s, map[string][]byte{"a.bin": randBytes(60_000)}, 2_000, nil)

	res, err := e.Download(context.Background(), job, nil)
	if err != nil {
		t.Fatal(err)
	}

	checkFiles(t, job, res, files)
	h.awaitHeld(t)

	if _, accepted := s.stats(); accepted != 2 {
		t.Fatalf("got %d connections dialled by one download, want 2: the one held and the one that worked", accepted)
	}

	close(h.release)

	// The held connection is there for the next download.
	job, files = buildJob(t, s, map[string][]byte{"b.bin": randBytes(60_000)}, 2_000, nil)

	res, err = e.Download(context.Background(), job, nil)
	if err != nil {
		t.Fatal(err)
	}

	checkFiles(t, job, res, files)

	if peak, accepted := s.stats(); peak > 2 || accepted != 2 {
		t.Fatalf("got %d connections at once and %d in all, want the 2 configured and no more", peak, accepted)
	}
}

// The same for a caller of the pool itself, and for a health check: the
// caller leaves at once, the connection arrives later and is used.
func TestDialOutlivesTheCallerThatAskedForIt(t *testing.T) {
	asks := map[string]func(*pool, context.Context) error{
		"get": func(pl *pool, ctx context.Context) error {
			c, err := pl.get(ctx)
			if err == nil {
				pl.put(c, true)
			}

			return err
		},
		"check": (*pool).check,
	}

	for name, ask := range asks {
		t.Run(name, func(t *testing.T) {
			s := newFakeNNTP(t, "", "")
			h := newHeldDialer(1)

			p := s.provider("", "", 1)
			p.Dial = h.dial

			pl := newPool(p, 10*time.Second, slog.New(slog.DiscardHandler))
			defer pl.close()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			left := make(chan error, 1)
			go func() { left <- ask(pl, ctx) }()

			h.awaitHeld(t)
			cancel()

			select {
			case err := <-left:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("got %v from a caller that gave up, want context.Canceled", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the caller that gave up is still waiting for the dial")
			}

			// The slot is still taken: nothing else is dialled meanwhile.
			pl.mu.Lock()
			open := pl.open
			pl.mu.Unlock()

			if open != 1 {
				t.Fatalf("got %d connections counted while the dial is in flight, want 1", open)
			}

			close(h.release)

			c, err := pl.get(context.Background())
			if err != nil {
				t.Fatal(err)
			}

			if _, err := c.body("none@test"); !errors.Is(err, ErrArticleNotFound) {
				t.Fatalf("got %v from the connection, want it usable", err)
			}

			pl.put(c, true)

			if peak, accepted := s.stats(); peak != 1 || accepted != 1 {
				t.Fatalf("got %d connections at once and %d in all, want the 1 that was being dialled", peak, accepted)
			}
		})
	}
}

// A connection being closed keeps its place under the limit until the
// provider has ended it. The provider here hears of anything 30 ms after
// it was sent, so a connection dialled as soon as the old one's close was
// sent would reach it while it still counts the old one.
func TestClosedConnectionKeepsItsSlotUntilTheProviderEndsIt(t *testing.T) {
	age := func(pl *pool) {
		pl.mu.Lock()
		defer pl.mu.Unlock()

		for i := range pl.idle {
			pl.idle[i].used = time.Now().Add(-2 * idleTimeout)
		}
	}

	download := func(pl *pool) error {
		c, err := pl.get(context.Background())
		if err == nil {
			pl.put(c, true)
		}

		return err
	}

	check := func(pl *pool) error {
		// A check passes on the word of open connections; make it dial.
		pl.mu.Lock()
		pl.health = Health{}
		pl.mu.Unlock()

		return pl.check(context.Background())
	}

	// Each way the one connection leaves the pool, and who dials next.
	cases := []struct {
		name  string
		leave func(*pool, *conn)
		dial  func(*pool) error
	}{
		{"unhealthy, then a download", func(pl *pool, c *conn) { pl.put(c, false) }, download},
		{"unhealthy, then a health check", func(pl *pool, c *conn) { pl.put(c, false) }, check},
		{"idle too long, found by the next download", func(pl *pool, c *conn) {
			pl.put(c, true)
			age(pl)
		}, download},
		{"idle too long, found by the janitor, then a download", func(pl *pool, c *conn) {
			pl.put(c, true)
			age(pl)
			pl.closeIdle()
		}, download},
		{"idle too long, found by the janitor, then a health check", func(pl *pool, c *conn) {
			pl.put(c, true)
			age(pl)
			pl.closeIdle()
		}, check},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newFakeNNTP(t, "", "")
			s.rtt = 60 * time.Millisecond
			s.limit(1)

			pl := newPool(s.provider("", "", 1), 10*time.Second, slog.New(slog.DiscardHandler))
			defer pl.close()

			var capped atomic.Bool
			pl.onCapped = func(int, int) { capped.Store(true) }

			c, err := pl.get(context.Background())
			if err != nil {
				t.Fatal(err)
			}

			tc.leave(pl, c)

			if err := tc.dial(pl); err != nil {
				t.Fatal(err)
			}

			// The provider refuses a connection beyond its limit, and counts
			// every one that reached it, refused or not.
			if _, accepted := s.stats(); accepted != 2 {
				t.Fatalf("got %d connections dialled, want 2: the provider refused one dialled while it still counted the first", accepted)
			}

			pl.mu.Lock()
			defer pl.mu.Unlock()

			if capped.Load() || pl.learned || pl.failures != 0 {
				t.Fatalf("got capped = %v, learned = %v, failures = %d, want no refusal by the provider", capped.Load(), pl.learned, pl.failures)
			}
		})
	}
}

// quietServer greets and then answers nothing, like a provider that has
// stopped responding. It returns the address to dial.
func quietServer(t *testing.T) Provider {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}

			go func() {
				defer func() { _ = c.Close() }()

				_, _ = io.WriteString(c, "200 quiet\r\n")
				_, _ = io.Copy(io.Discard, c)
			}()
		}
	}()

	return Provider{Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, Connections: 1}
}

// Waiting for the provider to end a connection is bounded, and is not
// tried where the provider cannot be expected to answer.
func TestCloseWaitsForTheProviderOnlySoLong(t *testing.T) {
	p := quietServer(t)

	// The connection's own timeout is the bound when it is the shorter.
	c, err := dial(context.Background(), p, 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	_ = c.close()

	if took := time.Since(start); took < 250*time.Millisecond || took > closeTimeout {
		t.Fatalf("got a close of %v on a provider that does not answer QUIT, want it to wait the 300 ms the connection allows", took)
	}

	// With a reply still due, QUIT would be answered after it: no waiting.
	c, err = dial(context.Background(), p, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	c.sendBody("a@test")

	if err := c.flush(); err != nil {
		t.Fatal(err)
	}

	start = time.Now()
	_ = c.close()

	if took := time.Since(start); took > closeTimeout/2 {
		t.Fatalf("got a close of %v with a reply due, want it at once", took)
	}

	// After a failed read the provider is gone or silent: no waiting.
	c, err = dial(context.Background(), p, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := c.body("a@test"); err == nil {
		t.Fatal("got an article from a provider that answers nothing")
	}

	c.timeout = 30 * time.Second
	start = time.Now()
	_ = c.close()

	if took := time.Since(start); took > closeTimeout/2 {
		t.Fatalf("got a close of %v after a read that timed out, want it at once", took)
	}
}

// A provider that ends connections after a number of commands is dialled
// again and again while downloads run. With its limit enforced at the
// door, as providers do, none of those dials may come while it still
// counts the connection being replaced: it would refuse the new one, and
// the pool would take that for a lower limit and keep to it.
func TestReconnectsStayWithinAnEnforcedLimit(t *testing.T) {
	s := newFakeNNTP(t, "", "")
	s.errAfter = 5
	s.rtt = 4 * time.Millisecond
	s.limit(2)

	// One request at a time: the provider's error reply is then the last
	// thing due on the connection, and the close can be a QUIT.
	e := pipeEngine(t, 0, piped(s, 2, 1))

	var capped atomic.Bool
	e.pool("p0").onCapped = func(int, int) { capped.Store(true) }

	job, files := buildJob(t, s, map[string][]byte{"a.bin": randBytes(120_000)}, 2_000, nil)

	res, err := e.Download(context.Background(), job, nil)
	if err != nil {
		t.Fatal(err)
	}

	checkOnce(t, job, res, files)

	peak, accepted := s.stats()
	if peak > 2 || accepted < 60/5 {
		t.Fatalf("got %d connections at once and %d in all, want at most 2 at once over at least %d", peak, accepted, 60/5)
	}

	pl := e.pool("p0")

	pl.mu.Lock()
	defer pl.mu.Unlock()

	if capped.Load() || pl.learned || pl.failures != 0 {
		t.Fatalf("got capped = %v, learned = %v, failures = %d, want no connection refused by the provider", capped.Load(), pl.learned, pl.failures)
	}
}
