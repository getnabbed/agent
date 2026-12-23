package usenet

import (
	"fmt"
	"time"

	"github.com/getnabbed/agent/internal/fast"
)

// pipeline returns the most requests the pool now sends ahead on a
// connection, and whether it has turned sending ahead off because the
// provider failed at it.
func (pl *pool) pipeline() (depth int, off bool) {
	pl.mu.Lock()
	defer pl.mu.Unlock()

	if time.Now().Before(pl.pipe.offUntil) {
		return 1, true
	}

	return max(pl.pipe.depth, 1), false
}

// notePaths records which fast paths the run took and which it gave up,
// for the fast.paths note of the download's timeline, and adds the note.
// Only a release download says so: a fetch of recovery volumes is part of
// assembly.
func (d *download) notePaths(resumed bool) {
	if !d.main {
		return
	}

	e := d.e

	if e.fast.Has(fast.YEnc) {
		d.paths.Used(fast.YEnc.String(), kernelName(e.kern))
	}

	// A failed kernel is said whether or not the fast path chose it: it
	// may have been named for diagnosis.
	for _, name := range e.kernFailed {
		d.paths.Failed(fast.YEnc.String(), fmt.Sprintf("kernel %s failed its self-test", name))
	}

	if e.fast.Has(fast.Pipelining) {
		deepest := 1

		for _, pl := range d.route {
			depth, off := pl.pipeline()
			if off {
				d.paths.GaveUp(fast.Pipelining.String(), fmt.Sprintf("%s failed with requests sent ahead", d.ids[pl]))
			}

			deepest = max(deepest, depth)
		}

		if deepest > 1 {
			d.paths.Used(fast.Pipelining.String(), fmt.Sprintf("depth %d", deepest))
		}
	}

	if e.noHasher && e.fast.Has(fast.HashWhileWriting) {
		d.paths.Failed(fast.HashWhileWriting.String(), "the md5 kernel failed its self-test")
	}

	if e.noHasher && e.fast.Has(fast.WriteOnce) {
		d.paths.Failed(fast.WriteOnce.String(), "it needs files hashed while they are written")
	}

	// A resumed run does not probe, so it has no hashing to continue and
	// no recovery set to count blocks against.
	if resumed && d.hasher == nil && e.on(fast.HashWhileWriting) {
		d.paths.GaveUp(fast.HashWhileWriting.String(), "the download was resumed")
	}

	if resumed && d.blocks == nil && e.on(fast.StopEarly) {
		d.paths.GaveUp(fast.StopEarly.String(), "the download was resumed")
	}

	if d.hasher != nil {
		d.paths.Used(fast.HashWhileWriting.String(), "")
	}

	if d.direct != nil {
		d.paths.Used(fast.WriteOnce.String(), "")
	}

	if d.blocks != nil {
		d.paths.Used(fast.StopEarly.String(), "")
	}

	d.paths.Note(d.notes, e.log)
}
