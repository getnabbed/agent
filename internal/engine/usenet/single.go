package usenet

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"runtime"
	"slices"
	"strings"

	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/par2"
	"github.com/getnabbed/agent/internal/postproc/rarmap"
)

// The single pass.
//
// A release download that starts from nothing first fetches the first and
// last article of every file: the probe. What those articles hold decides
// how the rest is handled, whatever the files are called:
//
//   - A PAR2 file is recognised by its packet magic. One that carries
//     recovery slices is deferred like a volume named .volNN+MM.par2; an
//     index is fetched in full at once, because its slice size is needed
//     to hash the other files while they are written (par2.Hasher), which
//     spares verification from reading them back.
//   - RAR volumes are parsed (rarmap). When they form one set of stored
//     files, every later article of a volume is written straight into the
//     file it is part of: see direct.go. A volume whose headers cannot be
//     read, because an article that holds them is missing, is downloaded
//     as a file of its own, and so are the volumes whose place in the
//     files then cannot be told; the rest are still written once.
//
// Probe articles are written to disk like any other, so nothing is held
// in memory beyond the few being parsed, and a release that turns out to
// be anything else has lost nothing. A resumed run does not probe: it has
// no hashing to continue, so its files are read back as before, and it
// keeps writing a set once only if the checkpoint says that it was.
//
// Each of these is a fast path of its own (internal/fast): hashing while
// writing, writing a set once, and the count of damaged blocks that stops
// a release early (blocks.go). The probe runs when any of them is on.
// With all three off there is no probe: the articles are fetched in the
// NZB's order and recovery volumes are told by their names, as before
// any of this existed.

const (
	// probeRounds bounds how often the probe goes back for more articles
	// of a RAR volume whose headers reach past the ones it has.
	probeRounds = 8
	// maxInterleave bounds the files fetched side by side. A file's MD5 is
	// one stream on one core, so a release is hashed as fast as it arrives
	// only when several files arrive at once.
	maxInterleave = 8
	// maxIndexBytes bounds the PAR2 index read for the slice size.
	maxIndexBytes = 32 << 20
	// maxProofs bounds the finished downloads whose proof is kept for
	// assembly, which normally takes it at once.
	maxProofs = 8
	// maxDirectFiles bounds the files of a RAR set written once: each
	// stays open until the download ends. A release is one or a few
	// large files; a set of thousands is extracted the ordinary way.
	maxDirectFiles = 64
)

// span is where one probed article went in its file.
type span struct {
	seg    int
	off, n int64
}

// deferred is a recovery volume the probe recognised and left for repair.
type deferred struct {
	name   string
	blocks int
}

type fileClass int

const (
	classUnknown fileClass = iota
	classOther
	classIndex
	classVolume
	classRAR
	// classRARPending is a RAR volume whose headers need more articles.
	classRARPending
)

type probeFile struct {
	class fileClass
	// unread marks a file that may be a RAR volume whose headers cannot be
	// read: its first article is missing, so nothing tells what it is, or
	// an article that holds headers of the volume is.
	unread bool
}

type probe struct {
	d        *download
	included []int
	files    map[int]*probeFile
	asked    map[[2]int]bool

	layout *rarmap.Layout
	// volFile maps a volume number to the NZB file that is that volume.
	volFile map[int]int
	// last is set once the set's last volume has been read.
	last bool
	// refused is why the release's RAR volumes are not written once, or
	// "" while they may be.
	refused string
}

// noteSpan records where a probed article went.
func (d *download) noteSpan(it workItem, off, n int64) {
	d.spansMu.Lock()
	defer d.spansMu.Unlock()

	if d.spans == nil {
		d.spans = map[int][]span{}
	}

	d.spans[it.file] = append(d.spans[it.file], span{seg: it.seg, off: off, n: n})
}

// spansOf returns file i's probed articles by offset.
func (d *download) spansOf(i int) []span {
	d.spansMu.Lock()
	defer d.spansMu.Unlock()

	out := slices.Clone(d.spans[i])
	slices.SortFunc(out, func(a, b span) int { return cmp.Compare(a.off, b.off) })

	return out
}

// gap records that no provider has article seg of file i, which has the
// given number and encoded size. The file's hashing stops there:
// verification reads the file from that point.
func (d *download) gap(i, seg, number int, bytes int64) {
	if d.probing.Load() {
		d.spansMu.Lock()
		if d.gaps == nil {
			d.gaps = map[int]span{}
		}

		g := d.gaps[i]
		d.gaps[i] = span{seg: g.seg + 1, n: g.n + bytes}
		d.probeLost = append(d.probeLost, [2]int{i, seg})
		d.spansMu.Unlock()
	}

	d.blocks.missing(i, seg)

	if d.feeds == nil {
		return
	}

	// Where the article would have been is a guess from its number: right
	// when every article but the last is as long as the first, as posts
	// are made, and harmless when not (see par2.FileHasher.Gap).
	if fh := d.feeds[i]; fh != nil && d.partLen[i] > 0 {
		fh.Gap(int64(number-1) * d.partLen[i])
	}
}

// single runs the probe on a run that starts from nothing and sets up
// hashing and, for a stored RAR set, direct layout. It returns the
// articles still to fetch, the files the run still covers, and the
// recovery volumes it deferred.
func (d *download) single(ctx context.Context, fatal context.CancelCauseFunc, included []int) ([]workItem, []int, []deferred) {
	p := &probe{
		d: d, included: included,
		files: map[int]*probeFile{}, asked: map[[2]int]bool{},
		layout: rarmap.NewLayout(), volFile: map[int]int{},
	}

	for _, i := range included {
		p.files[i] = &probeFile{}
	}

	round := p.first()

	d.probing.Store(true)

	for range probeRounds {
		if len(round) == 0 {
			break
		}

		d.fetchAll(ctx, fatal, round)

		if ctx.Err() != nil {
			break
		}

		round = p.classify()
	}

	d.probing.Store(false)

	if ctx.Err() != nil {
		return nil, included, nil
	}

	if len(round) > 0 {
		p.refuse("a volume's headers reach past %d rounds of articles", probeRounds)

		// What the last round asked for was never fetched: it is left to
		// the rest of the download.
		for _, it := range round {
			delete(p.asked, [2]int{it.file, it.seg})
		}
	}

	set, only := p.recoverySet()

	var sliceSize int64
	if set != nil {
		sliceSize = set.SliceSize
	}

	put := p.deferVolumes(sliceSize)

	if only && d.e.on(fast.StopEarly) {
		p.startTally(set)
	}

	p.startDirect()

	if d.e.on(fast.HashWhileWriting) {
		p.startHasher(sliceSize)
	}

	return p.rest(), p.included, put
}

// refuse records why the release's RAR volumes take the ordinary path.
func (p *probe) refuse(format string, args ...any) {
	if p.refused == "" {
		p.refused = fmt.Sprintf(format, args...)
	}
}

// ask returns the work items for segments of file i not asked for yet.
func (p *probe) ask(i int, segs ...int) []workItem {
	var out []workItem

	for _, s := range segs {
		if key := [2]int{i, s}; !p.asked[key] {
			p.asked[key] = true
			out = append(out, workItem{file: i, seg: s, segment: p.d.nzb.Files[i].Segments[s]})
		}
	}

	return out
}

// first is the first round: the first and the last article of every
// file. A RAR volume's headers are at both ends, and RAR 4 keeps the
// volume number at the very end.
func (p *probe) first() []workItem {
	var out []workItem

	for _, i := range p.included {
		if n := len(p.d.nzb.Files[i].Segments); n > 0 {
			out = append(out, p.ask(i, 0, n-1)...)
		}
	}

	return out
}

// read returns the bytes of a probed article from the file they went to.
func (p *probe) read(i int, s span) ([]byte, error) {
	if s.n <= 0 || s.n > maxPartBytes {
		return nil, fmt.Errorf("article of %d bytes", s.n)
	}

	f, err := p.d.data.Open(p.d.nzb.Files[i].Name)
	if err != nil {
		return nil, err
	}

	defer func() { _ = f.Close() }()

	buf := make([]byte, s.n)
	if _, err := f.ReadAt(buf, s.off); err != nil {
		return nil, err
	}

	return buf, nil
}

// classify looks at what the round fetched and returns the articles to
// fetch next: the rest of each PAR2 index, and the articles that hold the
// headers a RAR volume's first and last article did not.
func (p *probe) classify() []workItem {
	var more []workItem

	for _, i := range p.included {
		if c := p.files[i].class; c == classUnknown || c == classRARPending {
			more = append(more, p.classifyFile(i)...)
		}
	}

	// A release whose every PAR2 file carries recovery slices still needs
	// one of them to verify with: the smallest.
	if !p.has(classIndex) && p.has(classVolume) {
		best := -1

		for _, i := range p.included {
			if p.files[i].class == classVolume && (best < 0 || p.d.nzb.Files[i].Bytes() < p.d.nzb.Files[best].Bytes()) {
				best = i
			}
		}

		p.files[best].class = classIndex
		more = append(more, p.ask(best, allSegments(&p.d.nzb.Files[best])...)...)
	}

	return more
}

func (p *probe) has(c fileClass) bool {
	for _, f := range p.files {
		if f.class == c {
			return true
		}
	}

	return false
}

func allSegments(f *NZBFile) []int {
	out := make([]int, len(f.Segments))
	for s := range out {
		out[s] = s
	}

	return out
}

func (p *probe) classifyFile(i int) []workItem {
	f := &p.d.nzb.Files[i]
	pf := p.files[i]
	spans := p.d.spansOf(i)

	var head []byte

	if len(spans) > 0 && spans[0].seg == 0 && spans[0].off == 0 {
		head, _ = p.read(i, spans[0])
	}

	if pf.class == classUnknown {
		switch kind := par2.Sniff(head); {
		case kind == par2.Volume:
			pf.class = classVolume
			return nil
		case kind == par2.Index, strings.EqualFold(path.Ext(f.Name), ".par2"):
			pf.class = classIndex
			return p.ask(i, allSegments(f)...)
		}
	}

	// Without its first article a file cannot be told apart. It may be a
	// volume of the set: one that PAR2 has to repair before its headers
	// can be read.
	if head == nil {
		pf.class, pf.unread = classOther, true
		return nil
	}

	frags := &rarmap.Fragments{}
	frags.Add(0, head)

	for _, s := range spans[1:] {
		data, err := p.read(i, s)
		if err != nil {
			p.refuse("read %s: %v", f.Name, err)
			pf.class = classRAR

			return nil
		}

		frags.Add(s.off, data)
	}

	v, err := rarmap.Parse(frags, p.d.ckpt.size(i))

	var need *rarmap.NeedError

	switch {
	case errors.Is(err, rarmap.ErrNotRAR):
		pf.class = classOther
		return nil
	case errors.As(err, &need):
		// An article that holds headers is missing, or is not where the
		// rule of covering puts it: the volume is read after repair.
		more, ok := p.covering(i, need, spans[0].n)
		if !ok {
			pf.class, pf.unread = classRAR, true
			return nil
		}

		pf.class = classRARPending

		return more
	}

	pf.class = classRAR

	switch {
	case err != nil:
		p.refuse("%s: %v", f.Name, err)
	case !v.Eligible():
		p.refuse("%s: %v", f.Name, v.Reason())
	default:
		if err := p.layout.Add(v); err != nil {
			p.refuse("%s: %v", f.Name, err)
			return nil
		}

		if other, taken := p.volFile[v.Number]; taken {
			p.refuse("%s and %s are both volume %d", p.d.nzb.Files[other].Name, f.Name, v.Number)
			return nil
		}

		p.volFile[v.Number] = i
		p.last = p.last || v.Last
	}

	return nil
}

// covering returns the articles of file i, not asked for yet, that hold
// the range a parse asked for, taking every article but the last to be as
// long as the first, as posts are made. It reports false when one of them
// is not in the NZB, or when all were asked for already: then one is
// missing, or it was not where that rule put it.
func (p *probe) covering(i int, need *rarmap.NeedError, partLen int64) ([]workItem, bool) {
	if partLen <= 0 || need.Len <= 0 {
		return nil, false
	}

	f := &p.d.nzb.Files[i]

	var segs []int

	for k := need.Off / partLen; k <= (need.Off+need.Len-1)/partLen; k++ {
		s := slices.IndexFunc(f.Segments, func(seg Segment) bool { return int64(seg.Number) == k+1 })
		if s < 0 {
			return nil, false
		}

		segs = append(segs, s)
	}

	more := p.ask(i, segs...)

	return more, len(more) > 0
}

// recoverySet returns the release's recovery set as the first PAR2 index
// that reads describes it, or nil. It reports whether that is the one set
// verification will go by: every PAR2 index of the release was read whole
// and describes the same set.
func (p *probe) recoverySet() (set *par2.Set, only bool) {
	only = true

	for _, i := range p.included {
		name := p.d.nzb.Files[i].Name

		if p.files[i].class != classIndex {
			// A file named as an index that could not be told to be one
			// may hold another set.
			if p.files[i].class != classVolume && strings.EqualFold(path.Ext(name), ".par2") {
				only = false
			}

			continue
		}

		s := p.readIndex(i)
		if s == nil {
			only = false
			continue
		}

		if set == nil {
			set = s
		}

		if s.ID != set.ID || s.SliceSize != set.SliceSize {
			only = false
		}
	}

	return set, only && set != nil
}

// readIndex parses PAR2 index i, or returns nil when not every article of
// it is on disk or it does not describe a set.
func (p *probe) readIndex(i int) *par2.Set {
	if !p.complete(i) {
		return nil
	}

	f, err := p.d.data.Open(p.d.nzb.Files[i].Name)
	if err != nil {
		return nil
	}

	parser := par2.NewParser()
	err = parser.Read(io.LimitReader(f, maxIndexBytes))
	_ = f.Close()

	if err != nil {
		return nil
	}

	set, err := parser.Set()
	if err != nil {
		return nil
	}

	return set
}

// complete reports whether every article of file i is on disk.
func (p *probe) complete(i int) bool {
	for s := range p.d.nzb.Files[i].Segments {
		if !p.d.ckpt.isDone(i, s) {
			return false
		}
	}

	return true
}

// deferVolumes takes the recovery volumes the probe recognised out of the
// run: their probed articles are deleted and they are left for repair to
// fetch, as volumes named .volNN+MM.par2 are.
func (p *probe) deferVolumes(sliceSize int64) []deferred {
	d := p.d

	var (
		out  []deferred
		kept []int
	)

	for _, i := range p.included {
		if p.files[i].class != classVolume {
			kept = append(kept, i)
			continue
		}

		f := &d.nzb.Files[i]
		put := deferred{name: f.Name}

		// A recovery slice takes its size and a 68 byte header. The
		// volume's copies of the set's other packets make this an
		// overestimate at times, which costs repair another round.
		if size := d.ckpt.size(i); sliceSize > 0 && size > 0 {
			put.blocks = int(max(1, size/(sliceSize+68)))
		}

		for s, seg := range f.Segments {
			if d.ckpt.isDone(i, s) {
				d.doneBytes.Add(-seg.Bytes)
			}
		}

		// Its missing articles do not count against the release either.
		d.spansMu.Lock()
		g := d.gaps[i]
		d.spansMu.Unlock()

		d.missing.Add(-int64(g.seg))
		d.checked.Add(-int64(g.seg))
		d.missingBytes.Add(-g.n)

		d.total.Add(-f.Bytes())
		d.discard(i)

		out = append(out, put)
	}

	p.included = kept

	return out
}

// discard deletes what was downloaded of file i and forgets it.
func (d *download) discard(i int) {
	d.filesMu.Lock()
	if o, ok := d.files[i]; ok {
		_ = o.f.Close()
		delete(d.files, i)
	}
	d.filesMu.Unlock()

	if err := d.data.Remove(d.nzb.Files[i].Name); err != nil {
		d.e.log.Debug("remove probed articles", "file", d.nzb.Files[i].Name, "err", err)
	}

	d.ckpt.forget(i)

	d.sizesMu.Lock()
	delete(d.sizes, i)
	d.sizesMu.Unlock()

	d.spansMu.Lock()
	delete(d.spans, i)
	d.spansMu.Unlock()
}

// startDirect lays the release's RAR set out for writing once, if it is
// one set of stored files: all of it when every volume's headers were
// read, and otherwise the volumes whose place the headers that were read
// determine.
func (p *probe) startDirect() {
	d := p.d

	if !d.e.on(fast.WriteOnce) || p.layout.Len() == 0 {
		return
	}

	m, files, staged := p.resolve()

	if p.refused != "" {
		d.e.log.Info("rar set takes the ordinary path", "reason", p.refused)
		d.paths.GaveUp(fast.WriteOnce.String(), p.refused)

		return
	}

	if err := d.setupDirect(m, files, staged); err != nil {
		d.e.log.Warn("cannot lay the rar set out for writing once; it takes the ordinary path", "err", err)
		d.paths.Failed(fast.WriteOnce.String(), fmt.Sprintf("cannot lay the set out: %v", err))

		return
	}

	d.e.log.Info("writing rar set once", "volumes", len(m.Volumes), "files", len(m.Files), "format", m.Format.String())

	if m.Partial {
		d.e.log.Info("staging the rar volumes whose headers cannot be read", "written_once", len(files), "staged", len(staged))
	}
}

// resolve returns the mapping to write the set under, the NZB file that
// is each volume it places, and the NZB files that may be the volumes it
// does not place. It records in p.refused why there is none.
func (p *probe) resolve() (m *rarmap.Mapping, files map[int]int, staged []int) {
	if p.refused != "" {
		return nil, nil, nil
	}

	var err error

	if p.layout.Complete() {
		m, err = p.layout.Resolve()
	} else {
		m, staged, err = p.resolvePartial()
	}

	if err != nil {
		p.refuse("%v", err)
		return nil, nil, nil
	}

	files = map[int]int{}

	for n := range m.Volumes {
		i, known := p.volFile[n]

		switch {
		case m.Volumes[n].State == rarmap.VolumeMapped && !known:
			p.refuse("no file is volume %d", n)
			return nil, nil, nil
		case m.Volumes[n].State == rarmap.VolumeMapped:
			files[n] = i
		case known:
			// Its headers were read, but where its payload goes hangs on
			// a volume that was not.
			staged = append(staged, i)
		}
	}

	if !m.Partial && len(p.volFile) != len(m.Volumes) {
		p.refuse("%d files for %d volumes", len(p.volFile), len(m.Volumes))
	}

	if len(m.Files) > maxDirectFiles {
		p.refuse("the set holds %d files, more than the %d kept open at once", len(m.Files), maxDirectFiles)
	}

	return m, files, staged
}

// resolvePartial maps the set around the volumes whose headers could not
// be read, when the release has files that may be those volumes: then
// PAR2 can restore them, and their payload is copied into place after.
// It returns the mapping and those files.
func (p *probe) resolvePartial() (*rarmap.Mapping, []int, error) {
	var unread []int

	for _, i := range p.included {
		if p.files[i].unread {
			unread = append(unread, i)
		}
	}

	// A volume below the highest one read, and one more when the set's
	// last volume was not read.
	missing := len(p.layout.Missing())
	if !p.last {
		missing++
	}

	if len(unread) < missing {
		return nil, nil, fmt.Errorf("not every volume's headers could be read (missing %v) and only %d files may be those volumes",
			p.layout.Missing(), len(unread))
	}

	m, err := p.layout.ResolvePartial()
	if err != nil {
		return nil, nil, err
	}

	if !slices.ContainsFunc(m.Volumes, func(v rarmap.VolumeMap) bool { return v.State == rarmap.VolumeMapped }) {
		return nil, nil, errors.New("no volume's place is determined by the headers that could be read")
	}

	return m, unread, nil
}

// startHasher starts hashing the files as they are written, slice by
// slice. The probed articles are already in the files: each is read back
// when the slice it lies in is hashed.
func (p *probe) startHasher(sliceSize int64) {
	d := p.d

	if sliceSize <= 0 {
		return
	}

	// The goroutines that write are the ones that read the connections.
	// They hand each article over and go on; the hasher's goroutines hash.
	d.hasher = par2.NewSliceHasher(sliceSize, 0)
	d.feeds = make([]*par2.FileHasher, len(d.nzb.Files))
	d.partLen = make([]int64, len(d.nzb.Files))

	for _, i := range p.included {
		if p.files[i].class == classIndex {
			continue
		}

		fh := d.hasher.File(path.Join(dataDir, d.nzb.Files[i].Name))
		fh.ReadBack(d.readBack(i))
		d.feeds[i] = fh

		for _, s := range d.spansOf(i) {
			// The first article's length says where the others begin.
			if s.off == 0 {
				d.partLen[i] = s.n
			}

			fh.Stored(s.off, s.n, nil)
		}
	}
}

// readBack returns a reader of what has been written of file i: from the
// files a volume written once holds, or from the file itself.
func (d *download) readBack(i int) io.ReaderAt {
	if d.direct.holds(i) {
		return d.direct.volumes[d.direct.vol[i]]
	}

	return fileReader{d: d, i: i}
}

// fileReader reads NZB file i back through the download's open files.
type fileReader struct {
	d *download
	i int
}

// ReadAt implements io.ReaderAt.
func (r fileReader) ReadAt(p []byte, off int64) (int, error) {
	o, err := r.d.file(r.i)
	if err != nil {
		return 0, err
	}

	defer o.users.Add(-1)

	return o.f.ReadAt(p, off)
}

// rest lists the articles the probe did not ask for. With hashing on,
// several files are fetched side by side, an article of each in turn;
// otherwise in the NZB's order.
func (p *probe) rest() []workItem {
	d := p.d

	side := 1
	if d.hasher != nil {
		side = min(runtime.GOMAXPROCS(0), maxInterleave)
	}

	type cursor struct{ file, seg int }

	var (
		out    []workItem
		active []cursor
		next   int
	)

	for {
		for len(active) < side && next < len(p.included) {
			active = append(active, cursor{file: p.included[next]})
			next++
		}

		if len(active) == 0 {
			return out
		}

		keep := active[:0]

		for _, c := range active {
			segs := d.nzb.Files[c.file].Segments

			for c.seg < len(segs) && (p.asked[[2]int{c.file, c.seg}] || d.ckpt.isDone(c.file, c.seg)) {
				c.seg++
			}

			if c.seg >= len(segs) {
				continue
			}

			out = append(out, workItem{file: c.file, seg: c.seg, segment: segs[c.seg]})
			c.seg++
			keep = append(keep, c)
		}

		active = keep
	}
}

// Proof is what a finished download knows about its files that is not on
// disk. Assembly uses it to skip reading them back; without it, as after
// a restart, assembly reads them as it always did.
type Proof struct {
	dir string
	// Hasher holds the hashing done while the files were written, under
	// their paths in the work directory. It may be nil.
	Hasher *par2.Hasher
	// Mapping is the layout of the RAR set written once, if there is one,
	// and Tallies the checksums of what was written to each of its files,
	// indexed like Mapping.Files.
	Mapping *rarmap.Mapping
	Tallies []*rarmap.Tally
}

func (d *download) proof() *Proof {
	p := &Proof{dir: d.dir, Hasher: d.hasher}

	if d.direct != nil && d.direct.tallies != nil {
		p.Mapping, p.Tallies = d.direct.m, d.direct.tallies
	}

	if p.Hasher == nil && p.Tallies == nil {
		return nil
	}

	return p
}

func (e *Engine) putProof(p *Proof) {
	if p == nil {
		return
	}

	e.proofMu.Lock()
	defer e.proofMu.Unlock()

	e.proofs = append(e.proofs, p)
	if len(e.proofs) > maxProofs {
		e.proofs = e.proofs[len(e.proofs)-maxProofs:]
	}
}

func (e *Engine) dropProof(dir string) {
	e.proofMu.Lock()
	defer e.proofMu.Unlock()

	e.proofs = slices.DeleteFunc(e.proofs, func(p *Proof) bool { return p.dir == dir })
}

// TakeProof returns what the finished download in the work directory dir
// knew about its files, or nil, and forgets it: it describes the files as
// the download left them, and assembly changes them.
func (e *Engine) TakeProof(dir string) *Proof {
	e.proofMu.Lock()
	defer e.proofMu.Unlock()

	for i, p := range e.proofs {
		if p.dir == dir {
			e.proofs = slices.Delete(e.proofs, i, i+1)
			return p
		}
	}

	return nil
}
