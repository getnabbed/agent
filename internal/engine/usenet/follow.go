package usenet

import (
	"path"
	"sync"
)

// A Follower is told when a release download starts writing its files the
// ordinary way, one file each, so it can work on those that are complete
// while the others are still on their way. Assembly is one: it starts
// extracting a RAR set before its last volume has arrived.
type Follower interface {
	// Follow is called once per download, from the download's goroutine,
	// and must return at once. The Watch stays valid after the download.
	Follow(w *Watch)
}

// SetFollower sets the Follower of every download started from now on.
// Nil stops following.
func (e *Engine) SetFollower(f Follower) {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.follower = f
}

// A Watch is a Follower's view of one download while it runs.
//
// It says which files are complete, and nothing about their content: a
// complete file holds every article the NZB lists for it, as received.
// Whether that is the file the release meant is for verification to say
// once the download is over. Work done ahead of that is a guess to be
// kept or thrown away then.
type Watch struct {
	d     *download
	files map[string]int
	names []string

	done chan struct{}
	mu   sync.Mutex
	ok   bool
	// next is, per file, the first article not yet seen written.
	next map[int]int
}

// follow starts the engine's Follower on d, whose files are those of the
// NZB at the indexes included. It returns nil when there is no Follower.
func (e *Engine) follow(d *download, included []int) *Watch {
	e.mu.Lock()
	f := e.follower
	e.mu.Unlock()

	if f == nil {
		return nil
	}

	w := &Watch{d: d, files: map[string]int{}, done: make(chan struct{}), next: map[int]int{}}

	for _, i := range included {
		name := path.Join(dataDir, d.nzb.Files[i].Name)

		// Two files of the NZB under one name are written into one file,
		// which is then complete only when both are: not followed.
		if _, twice := w.files[name]; twice {
			return nil
		}

		w.files[name] = i
		w.names = append(w.names, name)
	}

	f.Follow(w)

	return w
}

// succeeded records that the download finished and its files are about
// to be handed to assembly.
func (w *Watch) succeeded() {
	if w == nil {
		return
	}

	w.mu.Lock()
	w.ok = true
	w.mu.Unlock()
}

// end tells the Follower the download is over, however it went.
func (w *Watch) end() {
	if w != nil {
		close(w.done)
	}
}

// Dir returns the download's work directory.
func (w *Watch) Dir() string { return w.d.dir }

// Files returns the files the download is fetching, as paths in the work
// directory.
func (w *Watch) Files() []string { return w.names }

// Written reports whether every article of the named file has been
// written to it, and the size the articles give the file. The file may
// still be longer than that on disk: it is cut to size when the download
// ends. A file with an article missing is never written.
func (w *Watch) Written(name string) (size int64, ok bool) {
	i, known := w.files[name]
	if !known {
		return 0, false
	}

	// An article once written stays written, so each is looked at once.
	w.mu.Lock()
	defer w.mu.Unlock()

	for n := len(w.d.nzb.Files[i].Segments); w.next[i] < n; w.next[i]++ {
		if !w.d.ckpt.isDone(i, w.next[i]) {
			return 0, false
		}
	}

	size = w.d.ckpt.size(i)

	return size, size > 0
}

// Done is closed when the download is over. Nothing more is written then.
func (w *Watch) Done() <-chan struct{} { return w.done }

// Succeeded reports, once Done is closed, whether the download finished
// and went on to assembly. After a failed or cancelled download nothing
// will come for what a Follower made.
func (w *Watch) Succeeded() bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.ok
}
