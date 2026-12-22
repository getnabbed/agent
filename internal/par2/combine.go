package par2

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
)

// maxBatch is how many buffers combine keeps in the cache beside the one
// it is streaming, and so how many input slices repair reads at a time.
// Sixteen stripes of 8 KiB and the one they are combined with stay well
// inside the 256 KiB a core has to itself on the smallest machines this
// runs on (four Cortex-A72 cores share 1 MiB).
const maxBatch = 16

// combine adds coef[o*len(ins)+i]*ins[i] to outs[o] for every o and i, on
// workers goroutines. Every buffer has the same even length.
//
// The work is cut into stripes: a few kilobytes of every buffer at the same
// offset. Within a stripe the smaller side (inputs or outputs) is taken
// maxBatch buffers at a time, which stay in the cache while each buffer of
// the other side passes once. That loads and stores a buffer once per batch
// rather than once per multiplication, which is what bounds the speed once
// the buffers are larger than the cache. Stripes are independent, so the
// workers share them out.
func combine(ctx context.Context, k *kernel, outs, ins [][]byte, coef []uint16, workers int) error {
	if len(outs) == 0 || len(ins) == 0 || len(outs[0]) == 0 {
		return nil
	}

	n := len(outs[0])
	stripe := k.stripe
	stripes := (n + stripe - 1) / stripe
	workers = max(1, min(workers, stripes))

	var next atomic.Int64

	work := func() {
		var t tables

		for ctx.Err() == nil {
			s := int(next.Add(1)) - 1
			if s >= stripes {
				return
			}

			a := s * stripe
			combineStripe(k, outs, ins, coef, a, min(a+stripe, n), &t)
		}
	}

	if workers == 1 {
		work()
		return ctx.Err()
	}

	var wg sync.WaitGroup

	for range workers {
		wg.Go(work)
	}

	wg.Wait()

	return ctx.Err()
}

// combineStripe is combine for bytes [a, b) of every buffer.
func combineStripe(k *kernel, outs, ins [][]byte, coef []uint16, a, b int, t *tables) {
	ni := len(ins)

	if ni <= len(outs) {
		for i0 := 0; i0 < ni; i0 += maxBatch {
			i1 := min(i0+maxBatch, ni)

			for o, out := range outs {
				row := coef[o*ni : o*ni+ni]

				for i := i0; i < i1; i++ {
					mulAddRegion(k, out[a:b], ins[i][a:b], row[i], t)
				}
			}
		}

		return
	}

	for o0 := 0; o0 < len(outs); o0 += maxBatch {
		o1 := min(o0+maxBatch, len(outs))

		for i, in := range ins {
			for o := o0; o < o1; o++ {
				mulAddRegion(k, outs[o][a:b], in[a:b], coef[o*ni+i], t)
			}
		}
	}
}

// defaultWorkers is how many goroutines repair and verification use when
// the caller does not say.
func defaultWorkers() int { return runtime.GOMAXPROCS(0) }
