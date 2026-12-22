package par2

import (
	"context"
	"crypto/md5" //nolint:gosec // PAR2 is defined in terms of MD5.
	"errors"
	"io"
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
// goroutine (md5Write2) rather than on two. Tests switch it to cover both.
var md5Paired = hasMD5Block2

func planHash(sliceSize int64, sliced bool) hashPlan {
	p := hashPlan{per: int(max(1, hashBlock/sliceSize)), blocks: 3}
	if int64(p.per)*sliceSize > 4*hashBlock || (sliced && md5Paired) {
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

// hashFilePaired is hashFile with both hashes on the calling goroutine.
func hashFilePaired(ctx context.Context, r io.Reader, size, sliceSize int64, want []Slice) (bad []int, whole [16]byte, wholeOK bool, err error) {
	total := int((size + sliceSize - 1) / sliceSize)
	plan := planHash(sliceSize, true)
	buf := make([]byte, int64(min(plan.per, total))*sliceSize)

	var (
		file, slice md5Stream
		read        int64
	)

	file.reset()

	for i := 0; i < total; i += plan.per {
		if err := ctx.Err(); err != nil {
			return nil, whole, false, err
		}

		buf = buf[:int64(min(plan.per, total-i))*sliceSize]

		n, err := io.ReadFull(r, buf)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, whole, false, err
		}

		// Only the file's real length counts toward its MD5; slices are
		// hashed zero-padded to the slice size.
		inFile := min(int64(len(buf)), size-read)
		valid := min(int64(n), inFile)
		clear(buf[valid:])
		read += inFile

		for at := int64(0); at < int64(len(buf)); at += sliceSize {
			data := buf[at : at+sliceSize]

			var sum [16]byte

			if len(bad) > 0 {
				sum = md5.Sum(data) //nolint:gosec // see import
			} else {
				slice.reset()
				md5Write2(&file, buf[min(at, valid):min(at+sliceSize, valid)], &slice, data)
				sum = slice.sum()
			}

			if index := i + int(at/sliceSize); sum != want[index].MD5 {
				bad = append(bad, index)
			}
		}
	}

	if len(bad) > 0 {
		return bad, whole, false, nil
	}

	return nil, file.sum(), true, nil
}
