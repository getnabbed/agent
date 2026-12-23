package usenet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/getnabbed/agent/internal/netguard"
)

const (
	// idleTimeout closes connections nobody has used for this long. Providers
	// count idle connections against the account limit, so holding them
	// would starve the user's other clients.
	idleTimeout = 60 * time.Second
	// closeTimeout bounds how long closing a connection waits for the
	// provider to end it, and so how long a closed connection can keep its
	// place under the limit.
	closeTimeout = 2 * time.Second
	// maxDialFailures consecutive failed dials mark a provider down for
	// downCooldown, so downloads fail fast instead of each retrying alone.
	maxDialFailures = 5
	downCooldown    = time.Minute
	maxDialBackoff  = 30 * time.Second

	// probeTimeout bounds the wait for the first reply to a request sent
	// ahead of another, on a provider that has not answered one yet. A
	// provider that drops such requests would otherwise hold a connection
	// for the whole read timeout.
	probeTimeout = 15 * time.Second
	// pipeStrikes failures with requests sent ahead, with no run of
	// pipeCleanRun good replies between them, turn pipelining off on a
	// provider that handled it before. Failures within strikeWindow count
	// once: a network fault breaks every connection together.
	pipeStrikes  = 3
	pipeCleanRun = 100
	strikeWindow = 2 * time.Second
	// A provider that fails this way gets one request at a time for
	// pipeOffMin, doubling up to pipeOffMax each time it fails again.
	pipeOffMin = 5 * time.Minute
	pipeOffMax = 24 * time.Hour

	// A reply to a request sent ahead should already be arriving when the
	// one before it has been read. When the connection had to wait for it
	// longer than dryWait plus an eighth of the time the article then took
	// to arrive, the pipeline ran dry: the round trip is long against the
	// time an article takes, and a deeper pipeline would hide it. When a
	// quarter of pipeSample replies in a row were like that, the pool adds
	// one to its depth.
	dryWait    = 2 * time.Millisecond
	pipeSample = 32
)

const (
	// defaultPipeline is how many article requests a connection has in
	// flight when the provider's URL does not say: the one being read and
	// one sent ahead, so the provider starts on the next article while the
	// last bytes of this one are still on their way. SABnzbd's "articles
	// per request" has the same default. From there the pool deepens the
	// pipeline, up to maxAutoPipeline, while replies still keep the
	// connections waiting: see pool.pipeOK.
	defaultPipeline = 2
	maxAutoPipeline = 8
	// maxPipeline bounds a configured depth. Requests are about 60 bytes
	// and at most maxTextBytes each, so a full pipeline always fits the
	// socket buffers and sending never waits on the provider reading
	// (RFC 3977 section 3.5 on deadlock).
	maxPipeline = 16
)

var (
	// ErrProviderDown means the provider could not be reached after
	// repeated attempts.
	ErrProviderDown = errors.New("nntp: provider unreachable")
	// errCapacity means the provider refused a connection because the
	// account has too many open. The pool lowers its limit and waits.
	errCapacity   = errors.New("nntp: provider connection limit reached")
	errPoolClosed = errors.New("nntp: pool closed")
)

// pool shares one provider's connections between every download, so the
// provider's connection limit applies to the agent as a whole.
//
// The limit is kept from the provider's point of view. A connection has its
// place in open from before it is dialled until it is closed and, where the
// provider can still say so, the provider has ended it too. So a new one is
// never dialled while the provider may still count an old one, and no dial
// is given up half way: see dialSlot and discard.
type pool struct {
	p       Provider
	timeout time.Duration
	log     *slog.Logger
	dial    func(context.Context) (*conn, error)
	backoff func(failures int) time.Duration

	// life ends when the pool is closed. Dials run on it, not on the
	// context of the caller that asked for the connection.
	life context.Context
	end  context.CancelFunc

	mu       sync.Mutex
	idle     []idleConn
	open     int // in use, idle, being dialled or being closed
	closing  int // of open: being closed
	limit    int
	failures int       // consecutive failed dials
	retryAt  time.Time // no dials before this
	fatalErr error     // sticky: bad credentials or a blocked address do not fix themselves
	learned  bool      // limit was lowered from the configured value
	health   Health
	// onChange is called, without mu held, after health changes. It must not
	// block.
	onChange func()
	// onCapped is called, without mu held, when the provider refuses
	// connections below the configured number; onFull once the pool first
	// holds the configured number. Either may be nil.
	onCapped func(configured, using int)
	onFull   func()
	fullSeen bool
	dialing  int // slots in open still being dialled
	closed   bool
	changed  chan struct{}

	// waiting counts callers blocked in get. reserved counts the idle
	// connections yielded to them: a caller that has not waited leaves
	// those alone, so a download cannot take straight back what it gave up.
	waiting  int
	reserved int

	pipe      pipeState
	probeWait time.Duration
}

// pipeState is what the pool knows about the provider's handling of
// requests sent ahead of earlier replies. RFC 3977 section 3.5 requires
// servers to accept them, but the pool checks: one connection tries it
// first, and a provider that then fails gets one request at a time.
type pipeState struct {
	// depth is the most requests in flight on one connection; 1 turns
	// pipelining off. auto lets the pool raise it up to maxAutoPipeline;
	// dry and wet count the replies of the current sample that did and did
	// not keep a connection waiting.
	depth    int
	auto     bool
	dry, wet int
	// proven is set once the provider has answered a request sent ahead.
	// Until then only prober sends any.
	proven bool
	prober *conn
	// strikes counts failures with requests sent ahead since the last run
	// of clean replies.
	strikes    int
	clean      int
	lastStrike time.Time
	// offUntil is when to try again after turning pipelining off for
	// offFor.
	offUntil time.Time
	offFor   time.Duration
}

type idleConn struct {
	c    *conn
	used time.Time
}

func newPool(p Provider, timeout time.Duration, log *slog.Logger) *pool {
	pl := &pool{
		p: p, timeout: timeout, log: log.With("provider", p.Host),
		limit:   max(p.Connections, 1),
		backoff: dialBackoff,
		changed: make(chan struct{}),

		pipe:      pipeState{depth: defaultPipeline, auto: true},
		probeWait: min(probeTimeout, timeout),
	}

	pl.life, pl.end = context.WithCancel(context.Background())

	if p.Pipeline > 0 {
		pl.pipe.depth, pl.pipe.auto = min(p.Pipeline, maxPipeline), false
	}

	pl.dial = func(ctx context.Context) (*conn, error) { return dial(ctx, p, timeout) }

	return pl
}

// get returns a connection, reusing an idle one or dialling a new one when
// under the limit. It blocks while the pool is full.
func (pl *pool) get(ctx context.Context) (*conn, error) {
	waited := false

	for {
		// A dial outlives its caller, so a caller that has already gone
		// must not start one.
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		pl.mu.Lock()

		c, wait, err := pl.tryGet(waited)
		if c != nil || err != nil {
			pl.mu.Unlock()
			return c, err
		}

		if wait == nil {
			// A dial slot is ours.
			pl.mu.Unlock()

			c, err := pl.dialSlot(ctx)
			if c != nil || err != nil {
				return c, err
			}

			continue
		}

		// Waiting out a dial back-off needs a timer: nothing signals its end.
		delay := time.Until(pl.retryAt)
		if pl.open >= pl.limit {
			delay = 0
		}

		pl.waiting++
		pl.mu.Unlock()

		err = waitFor(ctx, wait, delay)

		pl.mu.Lock()
		pl.waiting--

		if err != nil {
			// A connection kept for this caller is now free for the others.
			pl.signal()
		}
		pl.mu.Unlock()

		if err != nil {
			return nil, err
		}

		waited = true
	}
}

// tryGet must be called with mu held. It returns a connection, an error,
// a channel to wait on, or none of these when the caller may dial. waited
// says the caller has been through a wait in get already.
func (pl *pool) tryGet(waited bool) (*conn, <-chan struct{}, error) {
	switch {
	case pl.closed:
		return nil, nil, errPoolClosed
	case pl.fatalErr != nil:
		return nil, nil, pl.fatalErr
	}

	now := time.Now()

	if pl.failures >= maxDialFailures {
		if now.Before(pl.retryAt) {
			return nil, nil, fmt.Errorf("%w: %s", ErrProviderDown, pl.p.Host)
		}

		// The cooldown is over: let one dial probe the provider.
		pl.failures = maxDialFailures - 1
	}

	if pl.waiting == 0 {
		pl.reserved = 0
	}

	for len(pl.idle) > 0 {
		pl.reserved = min(pl.reserved, len(pl.idle))

		if !waited && pl.reserved == len(pl.idle) {
			// What is idle was yielded to callers that came first.
			break
		}

		ic := pl.idle[len(pl.idle)-1]
		pl.idle = pl.idle[:len(pl.idle)-1]

		if now.Sub(ic.used) > idleTimeout {
			pl.discard(ic.c)
			continue
		}

		if waited && pl.reserved > 0 {
			pl.reserved--
		}

		ic.c.reused = true

		return ic.c, nil, nil
	}

	if pl.open < pl.limit && !now.Before(pl.retryAt) {
		pl.open++
		pl.dialing++

		return nil, nil, nil
	}

	return nil, pl.changed, nil
}

// dialSlot dials for a slot already counted in open. A nil connection and
// nil error mean the caller should try again.
//
// The dial belongs to the pool, not to the caller. When ctx ends first the
// caller leaves with its error and the dial goes on: the connection joins
// the idle ones, a failure is counted like any other. Giving the dial up
// instead would drop a connection the provider has already accepted and
// still counts for a moment, while the slot it had is free for a new one.
// It would also throw away a connection the download wants again as soon
// as its next batch of articles starts.
func (pl *pool) dialSlot(ctx context.Context) (*conn, error) {
	type result struct {
		c   *conn
		err error
	}

	done := make(chan result)

	go func() {
		c, err := pl.dialed(pl.dial(pl.life))

		select {
		case done <- result{c, err}:
		case <-ctx.Done():
			if c != nil {
				pl.put(c, true)
			}
		}
	}()

	select {
	case r := <-done:
		return r.c, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// dialed records the outcome of a dial for a slot counted in open, and
// returns what dialSlot returns for it.
func (pl *pool) dialed(c *conn, err error) (*conn, error) {
	// Registered first so it runs after the unlock below.
	changed, full, capped := false, false, 0
	defer func() {
		if changed {
			pl.notify()
		}

		pl.reportLimit(full, capped)
	}()

	pl.mu.Lock()
	defer pl.mu.Unlock()
	defer pl.signal()

	pl.dialing--

	if err == nil {
		pl.failures = 0
		changed = pl.setHealth(Health{State: HealthOK})

		if !pl.learned && !pl.fullSeen && pl.open-pl.dialing-pl.closing >= pl.p.Connections {
			pl.fullSeen, full = true, true
		}

		return c, nil
	}

	pl.open--

	switch {
	case pl.life.Err() != nil:
		return nil, errPoolClosed
	case errors.Is(err, ErrAuth), errors.Is(err, netguard.ErrBlocked):
		pl.fatalErr = err
		changed = pl.setHealth(Health{State: HealthFailing, Detail: Describe(err)})
		pl.log.Warn("usenet provider unusable", "err", err)

		return nil, err
	case errors.Is(err, errCapacity) && pl.open > 0:
		// The account allows fewer connections than configured, or another
		// client shares it. Keep what works.
		if !pl.learned || pl.open < pl.limit {
			pl.log.Warn("usenet provider allows fewer connections than configured; using fewer",
				"configured", pl.p.Connections, "using", pl.open)
			capped = pl.open
		}

		pl.limit, pl.learned = pl.open, true
		pl.retryAt = time.Now().Add(time.Second)

		return nil, nil
	}

	pl.failures++
	pl.retryAt = time.Now().Add(pl.backoff(pl.failures))

	if pl.failures >= maxDialFailures {
		pl.retryAt = time.Now().Add(downCooldown)
		changed = pl.setHealth(Health{State: HealthFailing, Detail: Describe(err)})
		pl.log.Warn("usenet provider unreachable", "err", err)

		return nil, fmt.Errorf("%w: %s: %w", ErrProviderDown, pl.p.Host, err)
	}

	pl.log.Debug("usenet dial failed; retrying", "err", err, "failures", pl.failures)

	return nil, nil
}

func dialBackoff(failures int) time.Duration {
	return min(time.Duration(1<<min(failures-1, 5))*time.Second, maxDialBackoff)
}

// put returns a connection. Unhealthy ones, whose protocol state is
// unknown, are closed.
func (pl *pool) put(c *conn, healthy bool) { pl.release(c, healthy, false) }

// yield returns a healthy connection for the callers already waiting in
// get: the next caller that has not waited will not take it.
func (pl *pool) yield(c *conn) { pl.release(c, true, true) }

func (pl *pool) release(c *conn, healthy, forWaiters bool) {
	pl.mu.Lock()
	defer pl.mu.Unlock()
	defer pl.signal()

	if pl.pipe.prober == c {
		pl.pipe.prober = nil
	}

	if !healthy || pl.closed || pl.open-pl.closing > pl.limit {
		pl.discard(c)
		return
	}

	pl.idle = append(pl.idle, idleConn{c: c, used: time.Now()})

	if forWaiters && pl.waiting > 0 {
		pl.reserved++
	}
}

// contended reports whether callers other than own of the asker's are
// waiting in get for a connection.
func (pl *pool) contended(own int) bool {
	pl.mu.Lock()
	defer pl.mu.Unlock()

	return pl.waiting > own
}

// pipeDepth returns how many requests c may have in flight now, and the
// wait to allow for a reply to one sent ahead when the provider has not
// answered such a request yet (zero otherwise).
func (pl *pool) pipeDepth(c *conn) (int, time.Duration) {
	pl.mu.Lock()
	defer pl.mu.Unlock()

	ps := &pl.pipe

	switch {
	case ps.depth <= 1, time.Now().Before(ps.offUntil):
		return 1, 0
	case ps.proven:
		return ps.depth, 0
	case c != nil && c.reused:
		// The provider may have closed a connection that sat idle, and a
		// failure on its first use is put down to that. It would say nothing
		// about requests sent ahead, so the connection answers one request
		// before it may be the one to try them.
	case ps.prober == nil || ps.prober == c:
		ps.prober = c

		return 2, pl.probeWait
	}

	return 1, 0
}

// pipeOK records that the provider answered a request sent ahead. wait is
// how long the reply took to start arriving once the connection was ready
// for it, and took how long the rest of it then needed.
func (pl *pool) pipeOK(wait, took time.Duration) {
	pl.mu.Lock()
	defer pl.mu.Unlock()

	ps := &pl.pipe
	ps.proven, ps.prober = true, nil

	if ps.clean++; ps.clean >= pipeCleanRun {
		ps.strikes, ps.offFor = 0, 0
	}

	if !ps.auto || ps.depth >= maxAutoPipeline {
		return
	}

	if wait > dryWait+took/8 {
		ps.dry++
	} else {
		ps.wet++
	}

	if ps.dry+ps.wet < pipeSample {
		return
	}

	if 4*ps.dry >= pipeSample {
		ps.depth++
		pl.log.Debug("usenet connections wait for replies; sending requests further ahead", "depth", ps.depth)
	}

	ps.dry, ps.wet = 0, 0
}

// pipeFailed records that c failed with requests sent ahead. A provider
// that never answered one, or keeps failing this way, gets one request at
// a time for a while.
func (pl *pool) pipeFailed(c *conn, err error) {
	pl.mu.Lock()
	defer pl.mu.Unlock()

	ps := &pl.pipe
	now := time.Now()

	if ps.prober == c {
		ps.prober = nil
	}

	ps.clean = 0

	if now.Before(ps.offUntil) || (ps.proven && now.Sub(ps.lastStrike) < strikeWindow) {
		return
	}

	ps.lastStrike = now

	if ps.strikes++; ps.proven && ps.strikes < pipeStrikes {
		return
	}

	ps.offFor = min(max(2*ps.offFor, pipeOffMin), pipeOffMax)
	ps.offUntil = now.Add(ps.offFor)
	ps.proven, ps.strikes = false, 0

	pl.log.Info("usenet provider failed with requests sent ahead; sending one at a time", "for", ps.offFor, "err", err)
}

// down reports whether the provider is unusable right now. A closed pool
// counts: its provider was replaced or removed, and the download should be
// retried with the new configuration rather than lose its articles.
func (pl *pool) down() bool {
	pl.mu.Lock()
	defer pl.mu.Unlock()

	return pl.closed || pl.fatalErr != nil || (pl.failures >= maxDialFailures && time.Now().Before(pl.retryAt))
}

// closeIdle closes connections idle for longer than idleTimeout.
func (pl *pool) closeIdle() {
	pl.mu.Lock()
	defer pl.mu.Unlock()

	now := time.Now()
	kept := pl.idle[:0]

	for _, ic := range pl.idle {
		if now.Sub(ic.used) > idleTimeout {
			pl.discard(ic.c)
			continue
		}

		kept = append(kept, ic)
	}

	pl.idle = kept
}

// close closes idle connections and makes in-use ones close on return.
func (pl *pool) close() {
	pl.mu.Lock()
	defer pl.mu.Unlock()
	defer pl.signal()

	pl.closed = true
	pl.end()

	for _, ic := range pl.idle {
		pl.discard(ic.c)
	}

	pl.idle = nil
}

// discard closes c, which must be out of use and off the idle list. Call
// with mu held. The connection keeps its place in open until the close has
// returned, which is after the provider ended the connection where it
// still answers (see conn.close): until then the provider may count it, and
// a connection dialled in its place could be one more than the account
// allows.
func (pl *pool) discard(c *conn) {
	pl.closing++

	go func() {
		_ = c.close()

		pl.mu.Lock()
		defer pl.mu.Unlock()

		pl.open--
		pl.closing--
		pl.signal()
	}()
}

// signal wakes waiters. Call with mu held.
func (pl *pool) signal() {
	close(pl.changed)
	pl.changed = make(chan struct{})
}

// waitFor blocks until wake closes, delay passes (when positive) or ctx
// ends.
func waitFor(ctx context.Context, wake <-chan struct{}, delay time.Duration) error {
	var timer <-chan time.Time
	if delay > 0 {
		t := time.NewTimer(delay)
		defer t.Stop()
		timer = t.C
	}

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-wake:
	case <-timer:
	}

	return nil
}

// reportLimit calls the limit hooks. Call it without mu held.
func (pl *pool) reportLimit(full bool, capped int) {
	if full && pl.onFull != nil {
		pl.onFull()
	}

	if capped > 0 && pl.onCapped != nil {
		pl.onCapped(pl.p.Connections, capped)
	}
}
