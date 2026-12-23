package usenet

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/netguard"
	pb "github.com/getnabbed/agent/pkg/proto/nabbed/agent/v2"
)

// yieldAfter is how many articles a download fetches on a connection before
// it gives the connection to another download that is waiting for one.
// Giving it up costs a round trip with nothing in flight, so not too often.
const yieldAfter = 16

// task is one article on its way through the route.
type task struct {
	it workItem
	// at is the index in the route of the provider to ask next. attempts
	// counts the connection errors charged to the article there.
	at, attempts int
	// ahead is set while the request is in flight if it was sent before
	// the reply to the one before it had been read.
	ahead bool
	// What the providers asked so far said: the last error, whether any
	// primary could be asked at all, and why one could not.
	lastErr    error
	primaryOK  bool
	primaryErr error
}

// sched gives the articles of one run to the connections of the providers
// in its route. Every article starts at the first provider and moves to
// the next when a provider lacks it, serves it damaged or cannot be used.
//
// Each provider has up to its connection limit of driver goroutines. A
// driver holds one connection and keeps up to the pool's pipeline depth of
// requests in flight on it, reading the replies in the order it asked. An
// article belongs to exactly one place at a time: the work list, one
// provider's queue, or one driver, as a request in flight on its
// connection or as the one to ask for first on its next. It leaves a
// driver only by being written, by moving to the next provider, or, when
// the connection fails before its reply is complete, by going back on the
// queue. So no article is lost and none is written twice.
type sched struct {
	d     *download
	ctx   context.Context
	fatal context.CancelCauseFunc
	// wait ends with ctx, and also once every article is finished, which
	// releases drivers still waiting for a connection nobody needs.
	wait context.Context

	// getting counts each provider's drivers waiting for a connection.
	getting []atomic.Int32

	mu sync.Mutex
	// work holds the articles not yet asked for, in NZB order from next
	// on. They are the first provider's.
	work []workItem
	next int
	// queue holds, for each provider, the articles to ask it for that have
	// been asked for before: those the provider before it could not
	// supply, and those a failed connection left unanswered. They go
	// before new work.
	queue   [][]*task
	drivers []int
	// left counts each file's unfinished articles, open all of them.
	left   map[int]int
	open   int
	done   chan struct{}
	closed bool
	wg     sync.WaitGroup
}

// fetchAll fetches the articles of work and writes them. It returns once
// every article is written or given up as missing, or ctx ends. A failure
// that stops the run is reported through fatal, which must cancel ctx.
func (d *download) fetchAll(ctx context.Context, fatal context.CancelCauseFunc, work []workItem) {
	if len(work) == 0 || len(d.route) == 0 {
		return
	}

	wait, release := context.WithCancel(ctx)
	defer release()

	s := &sched{
		d: d, ctx: ctx, fatal: fatal, wait: wait,
		getting: make([]atomic.Int32, len(d.route)),
		work:    work,
		queue:   make([][]*task, len(d.route)),
		drivers: make([]int, len(d.route)),
		left:    map[int]int{},
		open:    len(work),
		done:    make(chan struct{}),
	}

	for _, it := range work {
		s.left[it.file]++
	}

	s.mu.Lock()
	s.spawn(0)
	s.mu.Unlock()

	select {
	case <-s.done:
	case <-ctx.Done():
	}

	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()

	release()
	s.wg.Wait()
}

// spawn starts drivers for provider i while it has more articles waiting
// than drivers, up to its connection limit. Call with mu held.
func (s *sched) spawn(i int) {
	limit := min(max(s.d.route[i].p.Connections, 1), maxTransfers)

	for !s.closed && s.drivers[i] < min(limit, s.waiting(i)) {
		s.drivers[i]++
		s.wg.Add(1)

		go s.driver(i)
	}
}

// waiting returns how many articles wait to be asked of provider i. Call
// with mu held.
func (s *sched) waiting(i int) int {
	n := len(s.queue[i])
	if i == 0 {
		n += len(s.work) - s.next
	}

	return n
}

// stay reports whether a driver of provider i has anything to do. When it
// has not, the driver is counted out and must return.
func (s *sched) stay(i int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.closed && s.waiting(i) > 0 {
		return true
	}

	s.drivers[i]--

	return false
}

// leave counts out a driver of provider i that returns without stay
// having said so.
func (s *sched) leave(i int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.drivers[i]--
}

// take returns the next article to ask provider i for, or nil.
func (s *sched) take(i int) *task {
	s.mu.Lock()
	defer s.mu.Unlock()

	if q := s.queue[i]; len(q) > 0 {
		t := q[0]
		s.queue[i] = q[1:]

		return t
	}

	if i == 0 && s.next < len(s.work) {
		t := &task{it: s.work[s.next]}
		s.next++

		return t
	}

	return nil
}

// requeue puts articles a connection of provider i left unanswered back at
// the head of its queue, in their order.
func (s *sched) requeue(i int, tasks []*task) {
	if len(tasks) == 0 {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	q := make([]*task, 0, len(tasks)+len(s.queue[i]))

	for _, t := range tasks {
		t.ahead = false
		q = append(q, t)
	}

	s.queue[i] = append(q, s.queue[i]...)
	s.spawn(i)
}

// driver fetches provider i's articles on one connection at a time until
// none are waiting.
func (s *sched) driver(i int) {
	defer s.wg.Done()

	pl := s.d.route[i]

	// again is the article whose reply was due when the last connection
	// failed. The driver keeps it and asks for it first on the next one.
	var again *task

	for again != nil || s.stay(i) {
		s.getting[i].Add(1)
		c, err := pl.get(s.wait)
		s.getting[i].Add(-1)

		if err != nil && s.wait.Err() != nil {
			s.leave(i)
			return
		}

		if err != nil {
			// The provider cannot be used now. One article moves on, as if
			// it had asked for the connection itself; the next asks again.
			t := again
			if again = nil; t == nil {
				t = s.take(i)
			}

			if t != nil {
				s.failed(t, pl, err)
			}

			continue
		}

		// The transfer slot is taken with a connection in hand, never the
		// other way round. Every slot holder then has a connection and is
		// moving data, so the wait ends, and a busy or down provider cannot
		// hold slots another download's provider could use.
		release, err := s.d.e.transferSlot(s.wait)
		if err != nil {
			pl.put(c, true)
			s.leave(i)

			return
		}

		var reuse, yield bool

		reuse, yield, again = s.pipeline(pl, i, c, again)

		release()

		if reuse && yield {
			pl.yield(c)
		} else {
			pl.put(c, reuse)
		}
	}
}

// pipeline fetches provider i's articles on c, first before any other:
// it keeps up to the pool's depth of requests in flight and reads their
// replies in order, until no article is waiting, the connection fails, or
// another download should have the connection. reuse reports whether c is
// still usable; yield, that it was given up for another download; again
// is the article to ask for first on the driver's next connection.
func (s *sched) pipeline(pl *pool, i int, c *conn, first *task) (reuse, yield bool, again *task) {
	// Closing the socket unblocks a read stuck on a cancelled run.
	stop := context.AfterFunc(s.ctx, func() { _ = c.nc.Close() })
	defer func() { reuse = stop() && reuse }()

	var (
		flight  []*task // asked and not yet answered, oldest first
		replies int
	)

	for {
		// A run that has ended asks for nothing more, not even while its
		// connections are still being closed.
		if s.ctx.Err() != nil {
			return false, false, nil
		}

		depth, probeWait := pl.pipeDepth(c)

		if !yield && replies >= yieldAfter && s.contended(pl, i) {
			yield = true
		}

		// While the provider has yet to answer a request sent ahead, the
		// probe is one pair and nothing follows it: if the provider dropped
		// the second request, no later reply can be taken for its own. A
		// connection being yielded asks for nothing more either.
		if yield || (probeWait > 0 && len(flight) > 0) {
			depth = 0
		}

		sent := false

		for len(flight) < depth {
			t := first
			if first = nil; t == nil {
				t = s.take(i)
			}

			if t == nil {
				break
			}

			t.ahead = len(flight) > 0
			flight = append(flight, t)
			c.sendBody(t.it.segment.MessageID)
			sent = true
		}

		if len(flight) == 0 {
			return true, yield, nil
		}

		var err error
		if sent {
			err = c.flush()
		}

		t := flight[0]

		if err == nil {
			c.probeWait = 0
			if t.ahead {
				c.probeWait = probeWait
			}

			var part *Part

			start := time.Now()

			part, err = c.body(t.it.segment.MessageID)
			if t.ahead && (err == nil || errors.Is(err, ErrArticleNotFound)) {
				pl.pipeOK(c.replyWait, time.Since(start)-c.replyWait)
			}

			// The part's memory goes back to the pool once it is written:
			// write must not keep part.Data.
			if err == nil {
				err = s.d.write(part, t.it)
				part.Release()
			}
		}

		var de *diskError

		switch {
		case err == nil:
			s.wrote(t, pl)

			// The article may be the one that says where a run of missing
			// ones ends.
			if s.d.blocksGrew.Swap(false) {
				if f := s.d.beyondRepairBlocks(s.d.missing.Load(), s.d.checked.Load()); f != nil {
					s.fatal(f)
					return false, false, nil
				}
			}
		case errors.Is(err, ErrArticleNotFound), errors.Is(err, errDamaged):
			// The reply was read to its end: the connection is in step.
			s.failed(t, pl, err)
		case errors.As(err, &de):
			s.fatal(engine.Fail(pb.FailureClass_FAILURE_CLASS_DISK, true, "write: %v", de.err))
			return false, false, nil
		case s.ctx.Err() != nil:
			return false, false, nil
		default:
			return false, false, s.broken(pl, i, c, flight, replies, err)
		}

		flight = flight[1:]
		replies++
		c.reused = false
	}
}

// contended reports whether another download waits for a connection of pl
// or for a transfer slot.
func (s *sched) contended(pl *pool, i int) bool {
	e := s.d.e

	return len(e.transfers) == cap(e.transfers) || pl.contended(int(s.getting[i].Load()))
}

// broken handles a connection of provider i that failed with flight
// unanswered: after replies good replies, on reading the reply to the
// oldest or on sending. Every article in flight is asked for again, and
// none of them was written, so none is lost or fetched twice.
//
// The error is charged to the oldest article only, the one whose reply was
// due: after segmentAttempts of them it moves to the next provider. So
// each failure uses up one attempt of one article and the run cannot go
// round for ever. An idle connection that fails on first use is the
// exception: the provider most likely closed it in the meantime, which
// says nothing about the article, and each such connection fails once.
//
// The oldest article is returned, unless it moved on, for the driver to
// ask for first on its next connection. On the queue it could become the
// request at which another worn connection fails, and so use up its
// attempts on a provider that ends connections after so many commands
// without ever being the cause. The others go back on the queue.
func (s *sched) broken(pl *pool, i int, c *conn, flight []*task, replies int, err error) *task {
	head := flight[0]
	stale := c.reused && replies == 0

	s.d.e.log.Debug("usenet connection failed; asking again", "provider", pl.p.Host,
		"message_id", head.it.segment.MessageID, "in_flight", len(flight), "stale", stale, "err", err)

	if !stale {
		if len(flight) > 1 || head.ahead {
			pl.pipeFailed(c, err)
		}

		head.attempts++
	}

	s.requeue(i, flight[1:])

	if head.attempts >= segmentAttempts {
		s.failed(head, pl, err)
		return nil
	}

	head.ahead = false

	return head
}

// wrote finishes an article that pl supplied.
func (s *sched) wrote(t *task, pl *pool) {
	if n := s.d.served[pl]; n != nil {
		n.Add(1)
	}

	s.d.checked.Add(1)
	s.finish(t)
}

// failed records that pl could not supply t's article and queues it for
// the next provider in the route. With none left the article is missing,
// unless the reason stops the download.
func (s *sched) failed(t *task, pl *pool, err error) {
	d := s.d

	switch {
	case errors.Is(err, ErrAuth) && !pl.p.Backup:
		s.fatal(engine.Fail(pb.FailureClass_FAILURE_CLASS_CLIENT, false, "usenet provider %s rejected the credentials", pl.p.Host))
		return
	case errors.Is(err, netguard.ErrBlocked) && !pl.p.Backup:
		s.fatal(engine.Fail(pb.FailureClass_FAILURE_CLASS_CLIENT, false, "usenet provider %s is on a local network address, which sources from the web app may not use unless network.allowed_ranges in the agent's config allows it", pl.p.Host))
		return
	case errors.Is(err, ErrAuth), errors.Is(err, netguard.ErrBlocked), errors.Is(err, ErrProviderDown), errors.Is(err, errPoolClosed):
		// Unusable provider: try the next. A down primary only fails the
		// download once every primary is down.
		if !pl.p.Backup {
			t.primaryErr = err
		}
	default:
		if !pl.p.Backup {
			t.primaryOK = true
		}

		if errors.Is(err, errDamaged) {
			d.e.log.Debug("damaged article; trying next provider", "message_id", t.it.segment.MessageID, "provider", pl.p.Host, "err", err)
		}
	}

	t.lastErr = err
	t.at++
	t.attempts = 0

	if t.at < len(d.route) {
		s.mu.Lock()
		s.queue[t.at] = append(s.queue[t.at], t)
		s.spawn(t.at)
		s.mu.Unlock()

		return
	}

	if !t.primaryOK && t.primaryErr != nil && d.allPrimariesDown() {
		s.fatal(engine.Fail(pb.FailureClass_FAILURE_CLASS_CLIENT, true, "cannot reach any usenet provider: %v", t.primaryErr))
		return
	}

	if !errors.Is(err, ErrArticleNotFound) {
		d.e.log.Warn("giving up on article", "message_id", t.it.segment.MessageID, "err", err)
	}

	checked := d.checked.Add(1)
	missing := d.missing.Add(1)

	d.gap(t.it.file, t.it.seg, t.it.segment.Number, t.it.segment.Bytes)

	if f := d.beyondRepair(missing, d.missingBytes.Add(t.it.segment.Bytes), checked); f != nil {
		s.fatal(f)
		return
	}

	if f := d.beyondRepairBlocks(missing, checked); f != nil {
		s.fatal(f)
		return
	}

	s.finish(t)
}

// finish counts t's article as dealt with: written, or missing from every
// provider.
func (s *sched) finish(t *task) {
	s.mu.Lock()

	s.left[t.it.file]--
	last := s.left[t.it.file] == 0

	if s.open--; s.open == 0 {
		close(s.done)
	}

	s.mu.Unlock()

	if last {
		s.d.fileDone(t.it.file)
	}
}
