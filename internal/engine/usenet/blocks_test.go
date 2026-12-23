package usenet

import (
	"math/rand/v2"
	"testing"
)

// tallyCase is one file cut into articles of uneven sizes.
type tallyCase struct {
	size, slice int64
	offs, lens  []int64
}

func randomTallyCase(rng *rand.Rand) tallyCase {
	c := tallyCase{slice: int64(4 * (1 + rng.IntN(600)))}

	for range 1 + rng.IntN(40) {
		n := int64(1 + rng.IntN(1500))
		c.offs, c.lens = append(c.offs, c.size), append(c.lens, n)
		c.size += n
	}

	return c
}

func (c tallyCase) tally(recovery int64) *blockTally {
	return &blockTally{
		sliceSize: c.slice, recovery: recovery,
		files: map[int]*tallyFile{0: {
			size: c.size, segs: make([]tallySeg, len(c.offs)), bad: make([]uint64, (c.size+c.slice-1)/c.slice/64+1),
		}},
	}
}

// damaged counts the slices the lost articles reach into.
func (c tallyCase) damaged(lost []bool) int64 {
	bad := map[int64]bool{}

	for s, gone := range lost {
		if !gone {
			continue
		}

		for k := c.offs[s] / c.slice; k*c.slice < c.offs[s]+c.lens[s]; k++ {
			bad[k] = true
		}
	}

	return int64(len(bad))
}

// The count is of slices that are damaged for certain: whatever order the
// articles are dealt with in, it never passes the slices the lost
// articles reach into, and it is exactly that many once every article is
// dealt with. Articles are of uneven sizes, so nothing can have been
// placed by its number.
func TestBlockTallyCountsOnlyWhatIsLost(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))

	for range 3000 {
		c := randomTallyCase(rng)
		tl := c.tally(0)

		lost := make([]bool, len(c.offs))
		for s := range lost {
			lost[s] = rng.IntN(4) == 0
		}

		want := c.damaged(lost)

		for _, s := range rng.Perm(len(lost)) {
			if lost[s] {
				tl.missing(0, s)
			} else {
				tl.wrote(0, s, c.offs[s], c.lens[s], c.size, c.lens[s]+40)
			}

			if got, _, _ := tl.beyond(); got > want {
				t.Fatalf("got %d slices counted with articles still to come, want at most the %d that are lost (%+v, lost %v)", got, want, c, lost)
			}
		}

		got, _, beyond := tl.beyond()
		if got != want || beyond != (want > 0) {
			t.Fatalf("got %d slices counted and beyond %v, want %d (%+v, lost %v)", got, beyond, want, c, lost)
		}
	}
}

// A lost article counts once its neighbours say where it was, and not
// before: until then the slices it reaches into are not known.
func TestBlockTallyWaitsForBothNeighbours(t *testing.T) {
	c := tallyCase{size: 5000, slice: 1000, offs: []int64{0, 1000, 2500, 3000, 4200}, lens: []int64{1000, 1500, 500, 1200, 800}}
	tl := c.tally(1)

	step := func(what string, want int64, f func()) {
		t.Helper()
		f()

		if got, _, _ := tl.beyond(); got != want {
			t.Fatalf("got %d slices counted after %s, want %d", got, what, want)
		}
	}

	step("the second article is lost", 0, func() { tl.missing(0, 1) })
	step("the first article is written", 0, func() { tl.wrote(0, 0, 0, 1000, 5000, 1040) })

	// [1000, 2500) reaches into slices 1 and 2.
	step("the third article is written", 2, func() {
		if !tl.wrote(0, 2, 2500, 500, 5000, 540) {
			t.Fatal("got no word that the count grew")
		}
	})

	// The last article: the file's end closes the run.
	step("the last article is lost", 2, func() { tl.missing(0, 4) })
	step("the fourth article is written", 3, func() { tl.wrote(0, 3, 3000, 1200, 5000, 1240) })

	if _, _, beyond := tl.beyond(); !beyond {
		t.Fatal("got a release that may be repaired, want 3 damaged slices to be beyond 1 recovery slice")
	}
}

// A file that is not laid out as assumed stops counting: articles out of
// the order of their numbers, an article past the size the set gives the
// file, or another size altogether.
func TestBlockTallyDropsAFileThatDoesNotFit(t *testing.T) {
	c := tallyCase{size: 4000, slice: 1000, offs: []int64{0, 1000, 2000, 3000}, lens: []int64{1000, 1000, 1000, 1000}}

	for name, spoil := range map[string]func(tl *blockTally){
		"out of order": func(tl *blockTally) {
			tl.wrote(0, 2, 2000, 1000, 4000, 1040)
			tl.wrote(0, 3, 1500, 1000, 4000, 1040)
		},
		"overlapping the one before": func(tl *blockTally) {
			tl.wrote(0, 3, 3000, 1000, 4000, 1040)
			tl.wrote(0, 2, 2500, 1000, 4000, 1040)
		},
		"past the end":    func(tl *blockTally) { tl.wrote(0, 3, 3500, 1000, 4000, 1040) },
		"another size":    func(tl *blockTally) { tl.wrote(0, 3, 3000, 1000, 4096, 1040) },
		"a run backwards": func(tl *blockTally) { tl.wrote(0, 2, 500, 400, 4000, 440) },
	} {
		tl := c.tally(0)
		tl.wrote(0, 0, 0, 1000, 4000, 1040)
		tl.missing(0, 1)

		spoil(tl)

		// Whatever comes later, the file counts for nothing.
		tl.missing(0, 2)
		tl.missing(0, 3)

		if got, _, beyond := tl.beyond(); got != 0 || beyond {
			t.Fatalf("%s: got %d slices counted and beyond %v, want the file left out", name, got, beyond)
		}
	}
}

// Sizes in the NZB smaller than what the articles held say the NZB's
// sizes are not what they are taken for: nothing is concluded from the
// PAR2 files' sizes then.
func TestBlockTallyDistrustsAnNZBThatUnderstates(t *testing.T) {
	c := tallyCase{size: 3000, slice: 1000, offs: []int64{0, 1000, 2000}, lens: []int64{1000, 1000, 1000}}
	tl := c.tally(0)

	tl.wrote(0, 0, 0, 1000, 3000, 900)
	tl.missing(0, 1)
	tl.wrote(0, 2, 2000, 1000, 3000, 900)

	if got, _, beyond := tl.beyond(); got != 1 || beyond {
		t.Fatalf("got %d slices counted and beyond %v, want 1 counted and no conclusion", got, beyond)
	}
}

// A nil tally, as a download has when it read no recovery set, takes
// everything and concludes nothing.
func TestBlockTallyNil(t *testing.T) {
	var tl *blockTally

	tl.missing(0, 0)

	if tl.wrote(0, 0, 0, 1, 1, 1) {
		t.Fatal("got a count that grew, want nothing counted")
	}

	if lost, recovery, beyond := tl.beyond(); lost != 0 || recovery != 0 || beyond {
		t.Fatalf("got %d lost, %d recovery, beyond %v, want nothing", lost, recovery, beyond)
	}
}
