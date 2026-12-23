package par2

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"sync"
	"sync/atomic"
)

const (
	// defaultMemory bounds repair buffers when RepairOptions.Memory is 0.
	defaultMemory = 256 << 20
	// minBatch is the batch repair makes room for before it takes more of
	// each slice in a pass, and maxBatch the most it reads at a time.
	minBatch = 16
	maxBatch = 256
	// minChunk is the smallest part of a slice processed per pass.
	minChunk = 4 << 10
	// spareRows are recovery slices offered beyond the minimum, so a
	// combination that happens to be singular can be swapped out.
	spareRows = 32
)

// repairKernelHook, when set, is told which kernel a repair runs on. Tests
// use it to see what the exported entry point really does.
var repairKernelHook func(*kernel)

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
	// Workers is how many goroutines compute and read; 0 means every core
	// with the fast path on (see Configure) and one without.
	Workers int
	// Open, if set, opens every file Repair reads or writes, in place of
	// the root's own OpenFile: the set's files and the recovery volumes,
	// by the paths the report and the set give them. It lets a caller
	// serve files that do not exist as such, for example RAR volumes whose
	// bytes were written straight into the files they hold. It takes the
	// flags of os.OpenFile.
	Open func(name string, flag int, perm os.FileMode) (RepairFile, error)
}

// RepairFile is a file as Repair uses one. *os.File is one.
type RepairFile interface {
	io.ReaderAt
	io.WriterAt
	// Truncate sets the file's size. A file that cannot change size
	// accepts its own size and refuses any other.
	Truncate(size int64) error
	// Sync makes what was written durable.
	Sync() error
	Close() error
}

// opener opens the files of one repair.
type opener func(name string, flag int, perm os.FileMode) (RepairFile, error)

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
	open  opener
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
	comb    *combiner
	// tile is the tile size of every grid of the job.
	tile int
	// acc is the accumulators: a grid of one row per equation, chunk bytes
	// each.
	acc []byte
	// spare is two sets of batch buffers of chunk bytes, each set one run
	// of memory, which rows cuts into buffers.
	spare [2][]byte
	bufs  [2][][]byte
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

	j := &repairJob{ctx: ctx, open: o.Open, g: gf(), size: set.SliceSize, workers: o.Workers, kernel: active}
	if j.workers <= 0 {
		j.workers = defaultWorkers()
	}

	if j.open == nil {
		j.open = func(name string, flag int, perm os.FileMode) (RepairFile, error) {
			return root.OpenFile(name, flag, perm)
		}
	}

	if repairKernelHook != nil {
		repairKernelHook(j.kernel)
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
		f, err := j.open(r.Found, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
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

	return finishAll(ctx, j.open, fix, j.workers)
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

	inv, chosen, err := solve(j.ctx, j.g, j.kernel, j.workers, cols, rows)
	if err != nil {
		return err
	}

	j.inv, j.rows = inv, chosen

	// The accumulators are one run of memory, which on a 32-bit platform
	// cannot be as large as a caller may allow.
	j.sizeBuffers(k, min(memory-matrix, math.MaxInt/2))

	return nil
}

// sizeBuffers sizes the buffers for k lost slices within avail bytes: k
// accumulators and two batches of buffers, one being read while the other
// is used, and later the rebuilt slices, with the kernel's table for a
// batch.
//
// The accumulators are fetched from memory and written back once per batch,
// so a batch is as large as fits, up to half of k. Adding 500 slices of
// 716,800 bytes to 120 accumulators on four cores took 195 ms in batches of
// 16, 142 ms in batches of 30, 125 ms in batches of 60 and 113 ms in batches
// of 125: beyond half of k a tenth of the time is left to gain, for half as
// much memory again. Whole slices in one pass if they fit,
// with smaller batches if need be; otherwise the fewest passes that leave
// room for a batch of minBatch, down to the minimum chunk.
func (j *repairJob) sizeBuffers(k int, avail int64) {
	// What the kernel's table costs for each input slice of a batch. It
	// grows a group of inputs at a time, so one group is set aside for a
	// batch whose last group is short.
	group := int64(1)
	if p := j.kernel.packed; p != nil {
		group = int64(p.group)
	}

	step := int64(tableSize(j.kernel, 1, k))
	avail -= step
	table := step / group
	want := int64(min(max(k/2, minBatch), maxBatch))

	if fit := (avail - int64(k)*j.size) / (2*j.size + table); fit >= 1 {
		j.batch, j.chunk = int(min(fit, want)), j.size

		return
	}

	chunk := ((avail - minBatch*table) / int64(k+2*minBatch)) &^ 3
	if chunk < minChunk {
		j.batch, j.chunk = 1, min(minChunk, j.size)

		return
	}

	// The same number of passes with chunks of whole blocks, if that is
	// no more memory, and then the batch that the chunk leaves room for.
	passes := (j.size + chunk - 1) / chunk
	if even := ((j.size+passes-1)/passes + blockSize - 1) &^ (blockSize - 1); even <= chunk {
		chunk = even
	}

	j.batch = int(min(max((avail-int64(k)*chunk)/(2*chunk+table), minBatch), want))
	j.chunk = min(chunk, j.size)
}

// allocate makes the buffers plan sized.
func (j *repairJob) allocate() {
	k := len(j.rows)
	j.tile = tileSize(j.kernel, k)
	j.comb = &combiner{k: j.kernel, workers: j.workers, table: tableSize(j.kernel, j.batch, k)}
	j.acc = make([]byte, int64(k)*j.chunk)

	for i := range j.spare {
		j.spare[i] = make([]byte, int64(j.batch)*j.chunk)
		j.bufs[i] = make([][]byte, j.batch)

		for b := range j.bufs[i] {
			j.bufs[i][b] = j.spare[i][int64(b)*j.chunk:][:j.chunk]
		}
	}
}

// cut returns the first n bytes of each of bufs.
func cut(bufs [][]byte, n int64) [][]byte {
	out := make([][]byte, len(bufs))
	for i, b := range bufs {
		out[i] = b[:n]
	}

	return out
}

// solve inverts the matrix of the lost slices' constants raised to the
// recovery exponents, A[p][m] = c_cols[m] ^ e_p. It picks k independent rows
// among rows and returns the inverse with the rows it used, in order.
// Elimination is Gauss–Jordan in place: once column p is reduced it holds
// the inverse's column p, so the matrix needs no identity beside it.
//
// Rows are kept as little-endian bytes so that the row operations, which
// are the same multiply-and-add as repair itself, run on the same kernel
// and, for a matrix large enough to be worth it, on every worker.
func solve(ctx context.Context, g *field, k *kernel, workers int, cols []int, rows []RecoverySlice) ([][]uint16, []RecoverySlice, error) {
	n := len(cols)

	a := make([][]byte, len(rows))
	for p, r := range rows {
		a[p] = make([]byte, 2*n)
		for m, c := range cols {
			binary.LittleEndian.PutUint16(a[p][2*m:], g.coefficient(c, r.Exponent))
		}
	}

	order := slices.Clone(rows)
	at := func(r, c int) uint16 { return binary.LittleEndian.Uint16(a[r][2*c:]) }
	scaled := make([]byte, 2*n)

	// Below this many bytes of row operations per pivot, goroutines cost
	// more than they save.
	if len(a)*n < 1<<16 {
		workers = 1
	}

	for p := range n {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}

		piv := -1
		for r := p; r < len(a); r++ {
			if at(r, p) != 0 {
				piv = r
				break
			}
		}

		if piv < 0 {
			return nil, nil, fmt.Errorf("%w: %d damaged slices, %d recovery slices tried", ErrSingular, n, len(rows))
		}

		a[p], a[piv] = a[piv], a[p]
		order[p], order[piv] = order[piv], order[p]

		// Scale the pivot row by 1/pivot, with a 1 in the pivot's place so
		// that it ends up holding 1/pivot.
		inv := g.inv(at(p, p))
		binary.LittleEndian.PutUint16(a[p][2*p:], 1)
		clear(scaled)

		var t tables

		mulAddRegion(k, scaled, a[p], inv, &t)
		a[p], scaled = scaled, a[p]

		reduce := func(r int, t *tables) {
			f := at(r, p)
			if r == p || f == 0 {
				return
			}

			binary.LittleEndian.PutUint16(a[r][2*p:], 0)
			mulAddRegion(k, a[r], a[p], f, t)
		}

		if workers == 1 {
			for r := range a {
				reduce(r, &t)
			}

			continue
		}

		var (
			wg   sync.WaitGroup
			next atomic.Int64
		)

		for range workers {
			wg.Go(func() {
				var t tables

				// A few rows at a time, so the counter is not contended.
				for {
					end := int(next.Add(8))
					for r := end - 8; r < min(end, len(a)); r++ {
						reduce(r, &t)
					}

					if end >= len(a) {
						return
					}
				}
			})
		}

		wg.Wait()
	}

	// Back to words, letting go of each row as it is copied so that the
	// two forms are never both held in full.
	out := make([][]uint16, n)
	for m := range out {
		out[m] = make([]uint16, n)
		for p := range out[m] {
			out[m][p] = at(m, p)
		}

		a[m] = nil
	}

	return out, order[:n], nil
}

// pass rebuilds bytes [off, off+chunk) of every lost slice. With R_p the
// recovery slice of equation p, the lost slices satisfy
// sum_m A[p][m] D_m = R_p + sum_present c_i^e_p D_i, so D = inv · that.
func (j *repairJob) pass(off int64) error {
	n := min(j.chunk, j.size-off)
	acc := &grid{data: j.acc[:int64(len(j.rows))*n], rows: len(j.rows), width: int(n), tile: j.tile}

	files := &handles{open: j.open, flag: os.O_RDONLY}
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
func readRegion(f RepairFile, r region, buf []byte) error {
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
// the accumulators, a batch at a time.
func (j *repairJob) readRecovery(files *handles, off int64, acc *grid) error {
	n := int64(acc.width)

	// A recovery slice cut short since it was parsed is an error, not
	// zeros.
	regs := make([]region, len(j.rows))
	for p, r := range j.rows {
		regs[p] = region{path: r.Source, off: r.Offset + off, valid: n, strict: true}
	}

	step := min(j.batch, maxHandles/2)

	for start := 0; start < len(regs); start += step {
		end := min(start+step, len(regs))
		bufs := cut(j.bufs[0][:end-start], n)

		if i, err := j.readRegions(files, regs[start:end], bufs); err != nil {
			if j.ctx.Err() != nil {
				return j.ctx.Err()
			}

			r := j.rows[start+i]

			return fmt.Errorf("read recovery slice %d from %s: %w", r.Exponent, r.Source, err)
		}

		if err := j.comb.load(j.ctx, acc, start, bufs); err != nil {
			return err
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
func (j *repairJob) accumulate(files *handles, off, n int64, acc *grid) error {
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
	free := make(chan [][]byte, len(j.bufs))

	for _, bufs := range j.bufs {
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

		coef = coef[:0]
		for _, r := range j.rows {
			for _, s := range b.slots {
				coef = append(coef, j.g.coefficient(s.global, r.Exponent))
			}
		}

		ins := source{bufs: cut(b.bufs[:len(b.slots)], n)}

		if err := j.comb.combine(ctx, acc, ins, coef, false); err != nil {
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

	// No more regions at a time than handles keeps files open for.
	for start := 0; start < len(regs); start += maxHandles / 2 {
		end := min(start+maxHandles/2, len(regs))

		if i, err := j.readRegions(files, regs[start:end], bufs[start:end]); err != nil {
			if j.ctx.Err() != nil {
				return j.ctx.Err()
			}

			return fmt.Errorf("read %s: %w", b.slots[start+i].path, err)
		}
	}

	return nil
}

// rebuild turns the accumulators into this pass's part of the lost slices,
// a batch at a time, and writes them.
func (j *repairJob) rebuild(off, n int64, acc *grid) error {
	// A lost slice whose part in this pass is all padding is not written.
	var lost []int

	for m, s := range j.lost {
		if j.valid(s, off, n) > 0 {
			lost = append(lost, m)
		}
	}

	writes := &handles{open: j.open, flag: os.O_RDWR}
	defer func() { _ = writes.close() }()

	var coef []uint16

	for start := 0; start < len(lost); start += j.batch {
		group := lost[start:min(start+j.batch, len(lost))]
		coef = coef[:0]

		for _, m := range group {
			coef = append(coef, j.inv[m]...)
		}

		// One set of buffers is the grid the slices are computed in, the
		// other is where they are put back in order to be written.
		grid := &grid{data: j.spare[0][:int64(len(group))*n], rows: len(group), width: int(n), tile: j.tile}
		outs := cut(j.bufs[1][:len(group)], n)

		if err := j.comb.combine(j.ctx, grid, source{grid: acc}, coef, true); err != nil {
			return err
		}

		if err := j.comb.unload(j.ctx, grid, outs); err != nil {
			return err
		}

		for i, m := range group {
			s := j.lost[m]

			f, err := writes.get(s.path)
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

// finishAll truncates each repaired file to its declared size, syncs it and
// checks its MD5. A file's MD5 is one stream, so files are hashed several
// at a time: two to a goroutine where md5Write2 pairs them, and as many as
// keeps every goroutine busy, up to md5Lanes, where md5WriteMany hashes
// them in step.
func finishAll(ctx context.Context, open opener, fix []FileResult, workers int) error {
	per := 1

	switch {
	case md5Wide:
		per = min(max((len(fix)+workers-1)/max(workers, 1), 2), md5Lanes)
	case md5Paired:
		per = 2
	}

	if per > 1 {
		// Group files of like size: the longer of a group are hashed
		// without the shorter once those end.
		fix = slices.Clone(fix)
		slices.SortStableFunc(fix, func(a, b FileResult) int { return cmp.Compare(b.File.Size, a.File.Size) })
	}

	return forEach(ctx, (len(fix)+per-1)/per, workers, func(ctx context.Context, i int) error {
		return finish(ctx, open, fix[per*i:min(per*i+per, len(fix))])
	})
}

// finish is finishAll for one goroutine's files.
func finish(ctx context.Context, open opener, fix []FileResult) error {
	files := make([]RepairFile, len(fix))
	readers := make([]io.Reader, len(fix))

	// A file is closed once: here when the work stops early, below when
	// its MD5 matched, where a failed Close is the caller's to know.
	defer func() {
		for _, f := range files {
			if f != nil {
				_ = f.Close()
			}
		}
	}()

	for i, r := range fix {
		f, err := open(r.Found, os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("open %s: %w", r.Found, err)
		}

		files[i] = f

		if err := f.Truncate(r.File.Size); err != nil {
			return fmt.Errorf("truncate %s: %w", r.Found, err)
		}

		if err := f.Sync(); err != nil {
			return fmt.Errorf("sync %s: %w", r.Found, err)
		}

		readers[i] = io.NewSectionReader(f, 0, r.File.Size)
	}

	var (
		sums   = make([][16]byte, len(fix))
		failed int
		err    error
	)

	switch len(fix) {
	case 1:
		_, sums[0], _, err = hashFile(ctx, readers[0], fix[0].File.Size, hashBlock, nil)
	case 2:
		var two [2][16]byte

		two, failed, err = md5Two(ctx, readers[0], fix[0].File.Size, readers[1], fix[1].File.Size)
		sums = two[:]
	default:
		sizes := make([]int64, len(fix))
		for i, r := range fix {
			sizes[i] = r.File.Size
		}

		sums, failed, err = md5Many(ctx, readers, sizes)
	}

	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		return fmt.Errorf("read %s: %w", fix[failed].Found, err)
	}

	for i, r := range fix {
		if sums[i] != r.File.MD5 {
			return fmt.Errorf("%w: %s", ErrMismatch, r.File.Name)
		}

		f := files[i]
		files[i] = nil

		if err := f.Close(); err != nil {
			return fmt.Errorf("close %s: %w", r.Found, err)
		}
	}

	return nil
}

// maxHandles bounds the files one handles keeps open.
const maxHandles = 64

// handles keeps files open across the slices of one pass.
type handles struct {
	open  opener
	flag  int
	files map[string]RepairFile
}

func (h *handles) get(name string) (RepairFile, error) {
	if f, ok := h.files[name]; ok {
		return f, nil
	}

	if len(h.files) >= maxHandles {
		if err := h.close(); err != nil {
			return nil, err
		}
	}

	f, err := h.open(name, h.flag, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}

	if h.files == nil {
		h.files = map[string]RepairFile{}
	}

	h.files[name] = f

	return f, nil
}

// openAll opens the file of every region, at most maxHandles/2 distinct
// ones, and returns them in order. Files open before the call may be closed
// to make room; the ones returned stay open until the next call.
func (h *handles) openAll(regs []region) ([]RepairFile, error) {
	if len(h.files)+len(regs) > maxHandles {
		if err := h.close(); err != nil {
			return nil, err
		}
	}

	out := make([]RepairFile, len(regs))

	for i, r := range regs {
		f, err := h.get(r.path)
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
