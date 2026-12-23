package par2

import (
	"context"
	"crypto/md5" //nolint:gosec // PAR2 is defined in terms of MD5.
	"errors"
	"io"
	"slices"
	"sync"
	"sync/atomic"
)

const (
	// hashBlock is how much of a file is read at a time for hashing, when
	// slices are smaller than that: whole slices adding up to about this.
	hashBlock = 1 << 20
	// hashMemory bounds the blocks verification holds across the files it
	// hashes at once; a single block may be larger, since a slice is hashed
	// from one piece of memory.
	hashMemory = 64 << 20
)

// hashed is a block of a file being hashed by two goroutines.
type hashed struct {
	buf []byte
	// valid is how many bytes of buf are the file's own; the rest is the
	// zero padding its slices are hashed with.
	valid int
	// first is the index of the first slice in buf.
	first int
	refs  atomic.Int32
}

// hashPlan is how a file of a given slice size is read for hashing.
type hashPlan struct {
	// per is the number of slices in a block and blocks how many blocks
	// are in flight.
	per, blocks int
}

// md5Paired says whether a file's two hashes run side by side on one
// goroutine (md5Write2) rather than on two, and md5Wide whether
// md5WriteMany hashes many streams in step on md5Block16. Configure sets
// both; until it is called, and with the fast path off, they are false:
// a file is hashed by crypto/md5, one stream on a goroutine. Tests switch
// them to cover every path.
var md5Paired, md5Wide bool

func planHash(sliceSize int64, sliced bool) hashPlan {
	p := hashPlan{per: int(max(1, hashBlock/sliceSize)), blocks: 3}

	switch {
	case sliced && md5Paired:
		// hashState.finish reads one block at a time, of two slices when
		// one alone is larger than hashBlock.
		p.blocks = 1
		if p.per == 1 && 2*sliceSize <= hashMemory/4 {
			p.per = 2
		}
	case int64(p.per)*sliceSize > 4*hashBlock:
		p.blocks = 1
	}

	return p
}

func (p hashPlan) memory(sliceSize int64) int64 {
	return int64(p.per) * sliceSize * int64(p.blocks)
}

// hashFile reads r once and returns the MD5 of its first size bytes and,
// when want is not nil, the indexes of the slices whose MD5 (zero-padded to
// sliceSize) differs from want's. A file shorter than size reads as that
// many bytes for the whole MD5 and as zeros for the slices.
//
// MD5 is serial within a stream. Where md5Block2 has assembly the two
// hashes of every byte are interleaved on this goroutine; elsewhere they
// run on two goroutines while this one reads ahead. Once a slice is known
// to be bad the whole-file MD5 cannot matter (wholeOK is false) and is
// abandoned.
func hashFile(ctx context.Context, r io.Reader, size, sliceSize int64, want []Slice) (bad []int, whole [16]byte, wholeOK bool, err error) {
	if want != nil && md5Paired {
		return hashFilePaired(ctx, r, size, sliceSize, want)
	}

	total := int((size + sliceSize - 1) / sliceSize)
	plan := planHash(sliceSize, want != nil)
	blockLen := int64(plan.per) * sliceSize

	free := make(chan *hashed, plan.blocks)
	for range min(plan.blocks, (total+plan.per-1)/plan.per) {
		free <- &hashed{buf: make([]byte, blockLen)}
	}

	var (
		wg      sync.WaitGroup
		skip    atomic.Bool
		wholeCh = make(chan *hashed, plan.blocks)
		sliceCh = make(chan *hashed, plan.blocks)
		sum     = md5.New() //nolint:gosec // see import
	)

	release := func(h *hashed) {
		if h.refs.Add(-1) == 0 {
			free <- h
		}
	}

	wg.Go(func() {
		for h := range wholeCh {
			if !skip.Load() {
				sum.Write(h.buf[:h.valid])
			}

			release(h)
		}
	})

	if want != nil {
		wg.Go(func() {
			for h := range sliceCh {
				for i := 0; int64(i)*sliceSize < int64(len(h.buf)) && h.first+i < total; i++ {
					if md5.Sum(h.buf[int64(i)*sliceSize:int64(i+1)*sliceSize]) != want[h.first+i].MD5 { //nolint:gosec // see import
						bad = append(bad, h.first+i)
						skip.Store(true)
					}
				}

				release(h)
			}
		})
	}

	var read int64

	for i := 0; i < total && err == nil; i += plan.per {
		if err = ctx.Err(); err != nil {
			break
		}

		h := <-free
		h.buf = h.buf[:int64(min(plan.per, total-i))*sliceSize]

		var n int

		n, err = io.ReadFull(r, h.buf)
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			err = nil
		}

		if err != nil {
			break
		}

		// Only the file's real length counts toward its MD5; slices are
		// hashed zero-padded to the slice size.
		inFile := min(int64(len(h.buf)), size-read)
		h.valid = int(min(int64(n), inFile))
		h.first = i
		clear(h.buf[h.valid:])
		read += inFile

		h.refs.Store(1)
		if want != nil {
			h.refs.Store(2)
			sliceCh <- h
		}

		wholeCh <- h
	}

	close(wholeCh)
	close(sliceCh)
	wg.Wait()

	if err != nil {
		return nil, whole, false, err
	}

	if len(bad) > 0 {
		return bad, whole, false, nil
	}

	copy(whole[:], sum.Sum(nil))

	return nil, whole, true, nil
}

// md5Two returns the MD5s of the first sizeA bytes of a and the first sizeB
// bytes of b, hashed side by side. A reader that ends early is hashed as
// far as it goes. With an error it returns which reader failed, 0 or 1.
func md5Two(ctx context.Context, a io.Reader, sizeA int64, b io.Reader, sizeB int64) (sums [2][16]byte, failed int, err error) {
	var (
		x, y       md5Stream
		bufA, bufB = make([]byte, hashBlock), make([]byte, hashBlock)
	)

	x.reset()
	y.reset()

	fill := func(r io.Reader, buf []byte, left *int64) ([]byte, error) {
		n, err := io.ReadFull(r, buf[:min(int64(len(buf)), *left)])
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			*left = int64(n)
			err = nil
		}

		*left -= int64(n)

		return buf[:n], err
	}

	for sizeA > 0 || sizeB > 0 {
		if err := ctx.Err(); err != nil {
			return sums, 0, err
		}

		pa, err := fill(a, bufA, &sizeA)
		if err != nil {
			return sums, 0, err
		}

		pb, err := fill(b, bufB, &sizeB)
		if err != nil {
			return sums, 1, err
		}

		md5Write2(&x, pa, &y, pb)
	}

	return [2][16]byte{x.sum(), y.sum()}, 0, nil
}

// manyBlock is how much of each file md5Many reads at a time: little enough
// that what sixteen files are hashed from stays in the cache.
const manyBlock = 64 << 10

// md5WritePairs appends ps[i] to ms[i] for every i, two streams at a time.
func md5WritePairs(ms []*md5Stream, ps [][]byte) {
	for i := 0; i < len(ms); i += 2 {
		if i+1 == len(ms) {
			ms[i].write(ps[i])
			break
		}

		md5Write2(ms[i], ps[i], ms[i+1], ps[i+1])
	}
}

// md5Many returns the MD5s of the first sizes[i] bytes of each rs[i], at
// most md5Lanes of them, hashed side by side. A reader that ends early is
// hashed as far as it goes. With an error it returns which reader failed.
func md5Many(ctx context.Context, rs []io.Reader, sizes []int64) (sums [][16]byte, failed int, err error) {
	var (
		ms   = make([]*md5Stream, len(rs))
		ps   = make([][]byte, len(rs))
		buf  = make([]byte, len(rs)*manyBlock)
		left = slices.Clone(sizes)
	)

	for i := range ms {
		ms[i] = &md5Stream{}
		ms[i].reset()
	}

	for busy := true; busy; {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}

		busy = false

		for i, r := range rs {
			ps[i] = nil
			if left[i] <= 0 {
				continue
			}

			n, err := io.ReadFull(r, buf[i*manyBlock:][:min(manyBlock, left[i])])
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				left[i] = int64(n)
				err = nil
			}

			if err != nil {
				return nil, i, err
			}

			left[i] -= int64(n)
			ps[i] = buf[i*manyBlock:][:n]
			busy = true
		}

		md5WriteMany(ms, ps)
	}

	sums = make([][16]byte, len(rs))
	for i, m := range ms {
		sums[i] = m.sum()
	}

	return sums, 0, nil
}

// hashState is the hashing of a file in progress, in file order: the
// file's own MD5 and its slices', the two side by side where that is
// faster. It is a plain value up to clone, so a file hashed while it was
// written can be finished later, from disk, more than once.
type hashState struct {
	file md5Stream
	// slice is the MD5 of the slice off lies in, when off is inside one.
	slice md5Stream
	// off is how many bytes have been hashed.
	off int64
	// sums are the MD5s of the slices completed.
	sums [][16]byte
}

func newHashState() *hashState {
	st := &hashState{}
	st.file.reset()

	return st
}

func (st *hashState) clone() *hashState {
	return &hashState{file: st.file.clone(), slice: st.slice.clone(), off: st.off, sums: slices.Clone(st.sums)}
}

// absorb hashes data, the bytes at st.off. Only its first valid bytes are
// the file's own; the rest is the zero padding slices are hashed with.
// With skipFile the file's own MD5 is no longer wanted.
func (st *hashState) absorb(data []byte, valid int, sliceSize int64, skipFile bool) {
	for at := 0; at < len(data); {
		within := st.off % sliceSize
		take := int(min(int64(len(data)-at), sliceSize-within))
		piece := data[at : at+take]
		st.off += int64(take)

		switch {
		case skipFile && int64(take) == sliceSize && int64(len(data)-at) >= 2*sliceSize && hasMD5Block2:
			// Two whole slices side by side.
			var a, b md5Stream

			a.reset()
			b.reset()
			md5Write2(&a, piece, &b, data[at+take:at+2*take])

			st.sums = append(st.sums, a.sum(), b.sum())
			st.off += int64(take)
			at += 2 * take

			continue
		case skipFile && int64(take) == sliceSize && hasMD5Block2:
			// A whole slice alone is crypto/md5's to hash.
			st.sums = append(st.sums, md5.Sum(piece)) //nolint:gosec // see import
			at += take

			continue
		case within == 0:
			st.slice.reset()
		}

		if skipFile {
			st.slice.write(piece)
		} else {
			md5Write2(&st.file, data[min(at, valid):min(at+take, valid)], &st.slice, piece)
		}

		if st.off%sliceSize == 0 {
			st.sums = append(st.sums, st.slice.sum())
		}

		at += take
	}
}

// hashFilePaired is hashFile with both hashes on the calling goroutine.
func hashFilePaired(ctx context.Context, r io.Reader, size, sliceSize int64, want []Slice) (bad []int, whole [16]byte, wholeOK bool, err error) {
	return newHashState().finish(ctx, r, size, sliceSize, want)
}

// finish hashes the rest of a file from r, which starts at st.off, and
// compares as hashFile does. It reads nothing when st already covers the
// file. want may be nil.
func (st *hashState) finish(ctx context.Context, r io.Reader, size, sliceSize int64, want []Slice) (bad []int, whole [16]byte, wholeOK bool, err error) {
	total := int((size + sliceSize - 1) / sliceSize)
	end := int64(total) * sliceSize
	checked := 0

	// compare notes which of the slices summed since the last call differ.
	compare := func() {
		for ; want != nil && checked < len(st.sums) && checked < total; checked++ {
			if st.sums[checked] != want[checked].MD5 {
				bad = append(bad, checked)
			}
		}
	}

	compare()

	var buf []byte

	for st.off < end {
		if err := ctx.Err(); err != nil {
			return nil, whole, false, err
		}

		// To the end of the slice st.off is in, then whole slices: about
		// hashBlock of them, and two rather than one so that they can be
		// hashed side by side, unless they are very large.
		block := max(sliceSize, hashBlock/sliceSize*sliceSize)
		if block == sliceSize && 2*sliceSize <= hashMemory/4 {
			block = 2 * sliceSize
		}

		n := min(end-st.off, block-st.off%sliceSize)
		if int64(cap(buf)) < n {
			buf = make([]byte, n)
		}

		buf = buf[:n]
		valid := 0

		if st.off < size {
			valid, err = io.ReadFull(r, buf[:min(n, size-st.off)])
			if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, whole, false, err
			}
		}

		// Only the file's real length counts toward its MD5; slices are
		// hashed zero-padded to the slice size.
		clear(buf[valid:])
		st.absorb(buf, valid, sliceSize, len(bad) > 0)
		compare()
	}

	if len(bad) > 0 {
		return bad, whole, false, nil
	}

	return nil, st.file.sum(), true, nil
}
