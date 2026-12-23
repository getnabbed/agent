package usenet

import (
	"math/rand/v2"
	"testing"

	"golang.org/x/sys/unix"
)

// guarded returns n bytes of memory with an unreadable page right before
// and right after them, so a read or write outside them faults. The bytes
// end at the second page when atEnd is set and start after the first
// otherwise.
func guarded(t *testing.T, n int, atEnd bool) (b []byte, free func()) {
	t.Helper()

	page := unix.Getpagesize()
	pages := (n+page-1)/page + 2

	m, err := unix.Mmap(-1, 0, pages*page, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_ANON|unix.MAP_PRIVATE)
	if err != nil {
		t.Fatal(err)
	}

	free = func() { _ = unix.Munmap(m) }

	if err := unix.Mprotect(m[:page], unix.PROT_NONE); err != nil {
		t.Fatal(err)
	}

	if err := unix.Mprotect(m[len(m)-page:], unix.PROT_NONE); err != nil {
		t.Fatal(err)
	}

	if atEnd {
		return m[len(m)-page-n : len(m)-page], free
	}

	return m[page : page+n], free
}

// TestKernelStaysInBounds runs every kernel with its input and output
// against unreadable pages: the input from two bytes before the start, the
// output with exactly the room the contract promises.
func TestKernelStaysInBounds(t *testing.T) {
	for _, k := range kernels {
		for i := range min(diffCases(t, 400), 200_000) {
			rng := rand.New(rand.NewPCG(diffSeed()+5, uint64(i)))
			data := genSoup(rng, nil, 2+rng.IntN(700), []int{0, 0, 1, 2, 10}[rng.IntN(5)])

			for _, atEnd := range []bool{true, false} {
				src, freeSrc := guarded(t, len(data), atEnd)
				copy(src, data)

				dst, freeDst := guarded(t, len(src)-2+kernelRoom, atEnd)

				nSrc, nDst, _ := k.decode(dst, src, 2)
				if nSrc > len(src)-2 || nDst > nSrc {
					t.Fatalf("kernel %s consumed %d of %d bytes and wrote %d", k.name, nSrc, len(src)-2, nDst)
				}

				freeSrc()
				freeDst()
			}
		}
	}
}
