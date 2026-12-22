package par2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"
	"sync/atomic"
)

const (
	// defaultMemory bounds repair buffers when RepairOptions.Memory is 0.
	defaultMemory = 256 << 20
	// minChunk is the smallest part of a slice processed per pass.
	minChunk = 4 << 10
	// spareRows are recovery slices offered beyond the minimum, so a
	// combination that happens to be singular can be swapped out.
	spareRows = 32
)

var (
	// ErrNotEnoughRecovery means the damage needs more recovery slices than
	// were read.
	ErrNotEnoughRecovery = errors.New("par2: not enough recovery slices")
	// ErrSingular means the recovery slices at hand cannot rebuild the
	// missing slices, because they are not independent.
	ErrSingular = errors.New("par2: recovery slices cannot solve the damage")
	// ErrTooLarge means repair would need more memory than allowed.
	ErrTooLarge = errors.New("par2: repair too large")
	// ErrMismatch means a repaired file does not match its MD5, so the
	// recovery data or the data assumed good was wrong.
	ErrMismatch = errors.New("par2: repaired file does not match its checksum")
)

// RepairOptions configure Repair.
type RepairOptions struct {
	// Target returns the path to create a missing file at. It is required
	// when any file is missing.
	Target func(*File) string
	// Memory bounds the slice buffers and matrix repair holds, in bytes; 0
	// means 256 MiB. More memory means fewer passes over the input.
	Memory int64
	// Progress, if set, is called after each pass over the input.
	Progress func(done, total int)
	// Workers is how many goroutines compute and read; 0 means GOMAXPROCS.
	Workers int
}

// slot is one input slice of the recovery set.
type slot struct {
	path   string
	file   *File
	index  int // within the file
	global int // within the recovery set: selects its constant
}

// repairJob is a repair being carried out.
type repairJob struct {
	ctx   context.Context
	root  *os.Root
	g     *field
	size  int64 // slice size
	have  []slot
	lost  []slot
	rows  []RecoverySlice // chosen recovery slices, one per equation
	inv   [][]uint16      // inv[m][p]: factor of equation p in lost slice m
	chunk int64
	// batch is how many slices are read, and how many rebuilt, at a time.
	batch   int
	workers int
	kernel  *kernel
	acc     [][]byte    // one accumulator per equation, chunk bytes each
	spare   [2][][]byte // two sets of batch buffers, chunk bytes each
}

// Repair rebuilds the damaged and missing files in rep, which Verify
// returned for set, writing only inside root. Damaged files are repaired
// where they were found; missing files are created at RepairOptions.Target.
// Every repaired file is truncated to its declared size and must then match
// its MD5, or Repair returns ErrMismatch.
//
// Recovery slices are read from set.Recovery, so the volumes must have been
// read with Parser.ReadFile using paths relative to root. Only bytes that
// belong in a slice are ever written, so an interrupted repair can be run
// again after verifying anew.
func Repair(ctx context.Context, root *os.Root, set *Set, rep *Report, o RepairOptions) error {
	byID := map[ID]FileResult{}
	for _, r := range rep.Files {
		byID[r.File.ID] = r
	}

	j := &repairJob{ctx: ctx, root: root, g: gf(), size: set.SliceSize, workers: o.Workers, kernel: active}
	if j.workers <= 0 {
		j.workers = defaultWorkers()
	}

	var fix []FileResult // files to rewrite, with the path to use

	global := 0
	for _, f := range set.Files {
		r, ok := byID[f.ID]
		if !ok {
			return fmt.Errorf("par2: report does not cover %q", f.Name)
		}

		n := f.SliceCount(set.SliceSize)
		if global+n > maxInputSlices {
			return fmt.Errorf("%w: more than %d", ErrTooManySlices, maxInputSlices)
		}

		if r.Status == Missing {
			if o.Target == nil {
				return fmt.Errorf("par2: no target for missing file %q", f.Name)
			}

			r.Found = o.Target(f)
			r.Bad = allSlices(f, set.SliceSize)
		}

		bad := make([]bool, n)
		for _, i := range r.Bad {
			if i >= 0 && i < n {
				bad[i] = true
			}
		}

		for i := range n {
			s := slot{path: r.Found, file: f, index: i, global: global + i}
			if bad[i] {
				j.lost = append(j.lost, s)
			} else {
				j.have = append(j.have, s)
			}
		}

		if r.Status != OK {
			fix = append(fix, r)
		}

		global += n
	}

	if len(fix) == 0 {
		return nil
	}

	memory := o.Memory
	if memory <= 0 {
		memory = defaultMemory
	}

	if err := j.plan(set.Recovery, memory); err != nil {
		return err
	}

	for _, r := range fix {
		if r.Status != Missing {
			continue
		}

		// Never replace a file that appeared under the name since Verify.
		f, err := root.OpenFile(r.Found, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return fmt.Errorf("create %s: %w", r.Found, err)
		}

		if err := f.Close(); err != nil {
			return fmt.Errorf("create %s: %w", r.Found, err)
		}
	}

	if len(j.lost) > 0 {
		j.allocate()

		passes := int((j.size + j.chunk - 1) / j.chunk)

		for pass := range passes {
			if err := j.pass(int64(pass) * j.chunk); err != nil {
				return err
			}

			if o.Progress != nil {
				o.Progress(pass+1, passes)
			}
		}
	}

	// Each file's MD5 is one stream; the files are hashed side by side.
	return forEach(ctx, len(fix), j.workers, func(ctx context.Context, i int) error {
		return finish(ctx, root, fix[i].Found, fix[i].File)
	})
}

// plan chooses recovery slices for the lost slices, inverts their matrix
// and sizes the buffers within memory.
func (j *repairJob) plan(recovery []RecoverySlice, memory int64) error {
	k := len(j.lost)
	if k == 0 {
		return nil
	}

	if len(recovery) < k {
		return fmt.Errorf("%w: %d slices are damaged and %d recovery slices are available", ErrNotEnoughRecovery, k, len(recovery))
	}

	rows := recovery[:min(len(recovery), k+spareRows)]

	matrix := int64(len(rows)) * int64(k) * 2
	if matrix > memory/2 {
		return fmt.Errorf("%w: %d damaged slices", ErrTooLarge, k)
	}

	cols := make([]int, k)
	for m, s := range j.lost {
		cols[m] = s.global
	}

	inv, chosen, err := solve(j.ctx, j.g, cols, rows)
	if err != nil {
		return err
	}

	j.inv, j.rows = inv, chosen

	// k accumulators and two batches of buffers: one being read while the
	// other is used, and later the rebuilt slices. Whole slices in one pass
	// if they fit, with smaller batches if need be; otherwise full batches
	// of as much of each slice as fits, down to the minimum.
	avail := memory - matrix
	j.batch = maxBatch

	if fit := avail/j.size - int64(k); fit >= 2 {
		j.batch = int(min(fit/2, maxBatch))
		j.chunk = j.size

		return nil
	}

	chunk := (avail / int64(k+2*j.batch)) &^ 3
	if chunk < minChunk {
		chunk, j.batch = minChunk, 1
	}

	j.chunk = min(chunk, j.size)

	return nil
}

// allocate makes the buffers plan sized.
func (j *repairJob) allocate() {
	j.acc = buffers(len(j.rows), j.chunk)
	j.spare[0] = buffers(j.batch, j.chunk)
	j.spare[1] = buffers(j.batch, j.chunk)
}

func buffers(n int, size int64) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = make([]byte, size)
	}

	return out
}

// solve inverts the matrix of the lost slices' constants raised to the
// recovery exponents, A[p][m] = c_cols[m] ^ e_p. It picks k independent rows
// among rows and returns the inverse with the rows it used, in order.
// Elimination is Gauss–Jordan in place: once column p is reduced it holds
// the inverse's column p, so the matrix needs no identity beside it.
func solve(ctx context.Context, g *field, cols []int, rows []RecoverySlice) ([][]uint16, []RecoverySlice, error) {
	k := len(cols)

	a := make([][]uint16, len(rows))
	for p, r := range rows {
		a[p] = make([]uint16, k)
		for m, c := range cols {
			a[p][m] = g.coefficient(c, r.Exponent)
		}
	}

	order := slices.Clone(rows)

	var t mulTable

	for p := range k {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}

		piv := -1
		for r := p; r < len(a); r++ {
			if a[r][p] != 0 {
				piv = r
				break
			}
		}

		if piv < 0 {
			return nil, nil, fmt.Errorf("%w: %d damaged slices, %d recovery slices tried", ErrSingular, k, len(rows))
		}

		a[p], a[piv] = a[piv], a[p]
		order[p], order[piv] = order[piv], order[p]

		inv := g.inv(a[p][p])
		a[p][p] = 1
		g.table(inv, &t)

		for i, w := range a[p] {
			a[p][i] = t.lo[w&0xff] ^ t.hi[w>>8]
		}

		for r := range a {
			f := a[r][p]
			if r == p || f == 0 {
				continue
			}

			a[r][p] = 0
			g.table(f, &t)
			mulAdd(a[r], a[p], &t)
		}
	}

	return a[:k], order[:k], nil
}

// pass rebuilds bytes [off, off+chunk) of every lost slice. With R_p the
// recovery slice of equation p, the lost slices satisfy
// sum_m A[p][m] D_m = R_p + sum_present c_i^e_p D_i, so D = inv · that.
func (j *repairJob) pass(off int64) error {
	n := min(j.chunk, j.size-off)

	acc := make([][]byte, len(j.acc))
	for p := range acc {
		acc[p] = j.acc[p][:n]
	}

	files := &handles{root: j.root, flag: os.O_RDONLY}
	defer func() { _ = files.close() }()

	if err := j.readRecovery(files, off, acc); err != nil {
		return err
	}

	if err := j.accumulate(files, off, n, acc); err != nil {
		return err
	}

	_ = files.close()

	return j.rebuild(off, n, acc)
}

// region is part of a file to read into a buffer.
type region struct {
	path string
	off  int64
	// valid is how many bytes to read; the rest of the buffer is zeros.
	valid int64
	// strict makes a file that ends early an error instead of zeros.
	strict bool
}

// readRegions fills bufs[i] from regs[i], several at a time. It returns the
// index of a region that failed with its error.
func (j *repairJob) readRegions(files *handles, regs []region, bufs [][]byte) (int, error) {
	open, err := files.openAll(regs)
	if err != nil {
		return 0, err
	}

	var (
		wg     sync.WaitGroup
		next   atomic.Int64
		mu     sync.Mutex
		failed = -1
		first  error
	)

	work := func() {
		for j.ctx.Err() == nil {
			i := int(next.Add(1)) - 1
			if i >= len(regs) {
				return
			}

			if err := readRegion(open[i], regs[i], bufs[i]); err != nil {
				mu.Lock()
				if first == nil {
					failed, first = i, err
				}
				mu.Unlock()

				return
			}
		}
	}

	for range min(j.workers, len(regs)) {
		wg.Go(work)
	}

	wg.Wait()

	if first != nil {
		return failed, first
	}

	return 0, j.ctx.Err()
}

// readRegion reads r into buf and zero-pads it. Unless strict, a file
// shorter than expected reads as zeros; a present slice is only read where
// its file verified, so that is the zero padding of a short file.
func readRegion(f *os.File, r region, buf []byte) error {
	valid := min(r.valid, int64(len(buf)))
	n := 0

	if valid > 0 {
		var err error

		n, err = f.ReadAt(buf[:valid], r.off)
		if errors.Is(err, io.EOF) && r.strict && int64(n) < valid {
			return io.ErrUnexpectedEOF
		}

		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
	}

	clear(buf[n:])

	return nil
}

// readRecovery reads this pass's part of every chosen recovery slice into
// the accumulators.
func (j *repairJob) readRecovery(files *handles, off int64, acc [][]byte) error {
	n := int64(len(acc[0]))

	// A recovery slice cut short since it was parsed is an error, not
	// zeros.
	regs := make([]region, len(j.rows))
	for p, r := range j.rows {
		regs[p] = region{path: r.Source, off: r.Offset + off, valid: n, strict: true}
	}

	for start := 0; start < len(regs); start += maxHandles / 2 {
		end := min(start+maxHandles/2, len(regs))

		if i, err := j.readRegions(files, regs[start:end], acc[start:end]); err != nil {
			if j.ctx.Err() != nil {
				return j.ctx.Err()
			}

			r := j.rows[start+i]

			return fmt.Errorf("read recovery slice %d from %s: %w", r.Exponent, r.Source, err)
		}
	}

	return nil
}

// loaded is a batch of present slices read into buffers.
type loaded struct {
	slots []slot
	bufs  [][]byte
	err   error
}

// accumulate adds every present slice's part of every equation to acc. One
// goroutine reads the slices a batch ahead of the arithmetic.
func (j *repairJob) accumulate(files *handles, off, n int64, acc [][]byte) error {
	// A slice whose part in this pass is all padding adds nothing.
	var have []slot

	for _, s := range j.have {
		if j.valid(s, off, n) > 0 {
			have = append(have, s)
		}
	}

	ctx, cancel := context.WithCancel(j.ctx)
	defer cancel()

	ready := make(chan loaded)
	free := make(chan [][]byte, len(j.spare))

	for _, bufs := range j.spare {
		free <- bufs
	}

	var wg sync.WaitGroup

	wg.Go(func() {
		defer close(ready)

		for start := 0; start < len(have); start += j.batch {
			b := loaded{slots: have[start:min(start+j.batch, len(have))]}

			select {
			case b.bufs = <-free:
			case <-ctx.Done():
				return
			}

			b.err = j.readSlots(files, off, n, b)

			select {
			case ready <- b:
			case <-ctx.Done():
				return
			}

			if b.err != nil {
				return
			}
		}
	})

	// The reader stops when the context is cancelled, and only then.
	stop := func(err error) error {
		cancel()
		wg.Wait()

		return err
	}

	var coef []uint16

	for b := range ready {
		if b.err != nil {
			return stop(b.err)
		}

		ins := make([][]byte, len(b.slots))
		for i := range ins {
			ins[i] = b.bufs[i][:n]
		}

		coef = coef[:0]
		for _, r := range j.rows {
			for _, s := range b.slots {
				coef = append(coef, j.g.coefficient(s.global, r.Exponent))
			}
		}

		if err := combine(ctx, j.kernel, acc, ins, coef, j.workers); err != nil {
			return stop(err)
		}

		free <- b.bufs
	}

	return stop(j.ctx.Err())
}

// readSlots reads this pass's part of a batch of present slices.
func (j *repairJob) readSlots(files *handles, off, n int64, b loaded) error {
	regs := make([]region, len(b.slots))
	bufs := make([][]byte, len(b.slots))

	for i, s := range b.slots {
		regs[i] = region{path: s.path, off: int64(s.index)*j.size + off, valid: j.valid(s, off, n)}
		bufs[i] = b.bufs[i][:n]
	}

	if i, err := j.readRegions(files, regs, bufs); err != nil {
		if j.ctx.Err() != nil {
			return j.ctx.Err()
		}

		return fmt.Errorf("read %s: %w", b.slots[i].path, err)
	}

	return nil
}

// rebuild turns the accumulators into this pass's part of the lost slices,
// a batch at a time, and writes them.
func (j *repairJob) rebuild(off, n int64, acc [][]byte) error {
	// A lost slice whose part in this pass is all padding is not written.
	var lost []int

	for m, s := range j.lost {
		if j.valid(s, off, n) > 0 {
			lost = append(lost, m)
		}
	}

	writes := &handles{root: j.root, flag: os.O_RDWR}
	defer func() { _ = writes.close() }()

	var coef []uint16

	for start := 0; start < len(lost); start += j.batch {
		group := lost[start:min(start+j.batch, len(lost))]
		outs := make([][]byte, len(group))
		coef = coef[:0]

		for i, m := range group {
			outs[i] = j.spare[0][i][:n]
			clear(outs[i])

			coef = append(coef, j.inv[m]...)
		}

		if err := combine(j.ctx, j.kernel, outs, acc, coef, j.workers); err != nil {
			return err
		}

		for i, m := range group {
			s := j.lost[m]

			f, err := writes.open(s.path)
			if err != nil {
				return err
			}

			if _, err := f.WriteAt(outs[i][:j.valid(s, off, n)], int64(s.index)*j.size+off); err != nil {
				return fmt.Errorf("write %s: %w", s.path, err)
			}
		}
	}

	return writes.close()
}

// valid is how many of the n bytes at off within slot s's slice lie inside
// its file; the rest is the zero padding of a last slice.
func (j *repairJob) valid(s slot, off, n int64) int64 {
	inFile := min(j.size, s.file.Size-int64(s.index)*j.size)

	return max(min(n, inFile-off), 0)
}

// finish truncates a repaired file to its declared size, syncs it and
// checks its MD5.
func finish(ctx context.Context, root *os.Root, name string, file *File) error {
	f, err := root.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", name, err)
	}

	defer func() { _ = f.Close() }()

	if err := f.Truncate(file.Size); err != nil {
		return fmt.Errorf("truncate %s: %w", name, err)
	}

	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", name, err)
	}

	_, sum, _, err := hashFile(ctx, f, file.Size, hashBlock, nil)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return fmt.Errorf("read %s: %w", name, err)
	}

	if sum != file.MD5 {
		return fmt.Errorf("%w: %s", ErrMismatch, file.Name)
	}

	return f.Close()
}

// maxHandles bounds the files one handles keeps open.
const maxHandles = 64

// handles keeps files open across the slices of one pass.
type handles struct {
	root  *os.Root
	flag  int
	files map[string]*os.File
}

func (h *handles) open(name string) (*os.File, error) {
	if f, ok := h.files[name]; ok {
		return f, nil
	}

	if len(h.files) >= maxHandles {
		if err := h.close(); err != nil {
			return nil, err
		}
	}

	f, err := h.root.OpenFile(name, h.flag, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}

	if h.files == nil {
		h.files = map[string]*os.File{}
	}

	h.files[name] = f

	return f, nil
}

// openAll opens the file of every region, at most maxHandles/2 distinct
// ones, and returns them in order. Files open before the call may be closed
// to make room; the ones returned stay open until the next call.
func (h *handles) openAll(regs []region) ([]*os.File, error) {
	if len(h.files)+len(regs) > maxHandles {
		if err := h.close(); err != nil {
			return nil, err
		}
	}

	out := make([]*os.File, len(regs))

	for i, r := range regs {
		f, err := h.open(r.path)
		if err != nil {
			return nil, err
		}

		out[i] = f
	}

	return out, nil
}

func (h *handles) close() error {
	var first error

	for name, f := range h.files {
		if h.flag != os.O_RDONLY {
			if err := f.Sync(); err != nil && first == nil {
				first = fmt.Errorf("sync %s: %w", name, err)
			}
		}

		if err := f.Close(); err != nil && first == nil {
			first = fmt.Errorf("close %s: %w", name, err)
		}

		delete(h.files, name)
	}

	return first
}
