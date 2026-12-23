package engine

import (
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
)

// CodeFastPaths is the code of the note that names the fast paths a stage
// of a download took and the ones it gave up (design 0008).
const CodeFastPaths = "fast.paths"

// Paths collects, for one stage of one download, which of the
// experimental fast paths (internal/fast) it took, and which it was
// set to take and gave up, with the reason. Note turns it into a note for
// the download's timeline. A nil *Paths discards everything. It is safe
// for concurrent use.
type Paths struct {
	mu      sync.Mutex
	used    []string
	details map[string]string
	gaveUp  []string
	reasons []string
	failed  bool
}

// Used records that the stage took the fast path name. detail, which may
// be empty, says how: the kernel, the depth.
func (p *Paths) Used(name, detail string) {
	if p == nil {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if !slices.Contains(p.used, name) {
		p.used = append(p.used, name)
	}

	if detail != "" {
		if p.details == nil {
			p.details = map[string]string{}
		}

		p.details[name] = detail
	}
}

// GaveUp records that the stage was set to take the fast path name and
// did not, or not all the way, and why.
func (p *Paths) GaveUp(name, reason string) {
	if p == nil {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if !slices.Contains(p.gaveUp, name) {
		p.gaveUp = append(p.gaveUp, name)
	}

	p.reasons = append(p.reasons, name+": "+reason)
}

// Failed is GaveUp for a path given up because something is wrong: a
// kernel that computes wrongly, a layout that cannot be written. It makes
// the note a warning.
func (p *Paths) Failed(name, reason string) {
	if p == nil {
		return
	}

	p.GaveUp(name, reason)

	p.mu.Lock()
	p.failed = true
	p.mu.Unlock()
}

// Note adds the fast.paths note to n and logs the same at info, unless
// the stage took no fast path and gave none up: a download handled the
// ordinary way says nothing. The note is informational unless a path
// failed.
func (p *Paths) Note(n *Notes, log *slog.Logger) {
	if p == nil {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if len(p.used) == 0 && len(p.gaveUp) == 0 {
		return
	}

	parts := make([]string, 0, len(p.used))

	for _, name := range p.used {
		if d := p.details[name]; d != "" {
			name = fmt.Sprintf("%s (%s)", name, d)
		}

		parts = append(parts, name)
	}

	msg := "Fast paths used: " + strings.Join(parts, ", ")
	if len(p.used) == 0 {
		msg = "No fast path used"
	}

	attrs := []any{"used", strings.Join(p.used, ",")}

	// One attribute per detail, bounded with the rest by the limit on a
	// note's attributes: used, gave_up and reasons sort after most names
	// and are the ones to keep, so details are capped here.
	for i, name := range slices.Sorted(maps.Keys(p.details)) {
		if i < maxNoteAttrs-3 {
			attrs = append(attrs, "detail."+name, p.details[name])
		}
	}

	if len(p.gaveUp) == 0 {
		n.Info(CodeFastPaths, msg, attrs...)

		if log != nil {
			log.Info("fast paths for this download", attrs...)
		}

		return
	}

	msg += "; gave up " + strings.Join(p.reasons, "; ")
	attrs = append(attrs, "gave_up", strings.Join(p.gaveUp, ","), "reasons", strings.Join(p.reasons, "; "))

	if p.failed {
		n.Warn(CodeFastPaths, msg, attrs...)
	} else {
		n.Info(CodeFastPaths, msg, attrs...)
	}

	if log != nil {
		log.Info("fast paths for this download", attrs...)
	}
}
