package rarmap

import (
	"hash/crc32"
	"math/rand/v2"
	"testing"
)

func TestCombineCRC(t *testing.T) {
	rng := rand.New(rand.NewPCG(8, 9))
	data := make([]byte, 1<<16)

	for i := range data {
		data[i] = byte(rng.Uint32())
	}

	for range 2000 {
		end := rng.IntN(len(data) + 1)
		cut := rng.IntN(end + 1)
		a, b := data[:cut], data[cut:end]

		got := CombineCRC(crc32.ChecksumIEEE(a), crc32.ChecksumIEEE(b), int64(len(b)))
		if want := crc32.ChecksumIEEE(data[:end]); got != want {
			t.Fatalf("CombineCRC of %d and %d bytes = %08x, want %08x", len(a), len(b), got, want)
		}
	}

	// A length past 32 bits: the CRC of 5 GiB of zeros, built by doubling,
	// must equal the CRC of the same zeros combined in one step.
	zeros := make([]byte, 1<<20)
	crc, n := crc32.ChecksumIEEE(zeros), int64(len(zeros))

	for n < 4<<30 {
		crc = CombineCRC(crc, crc, n)
		n *= 2
	}

	one := crc32.ChecksumIEEE(zeros)
	if got := CombineCRC(CombineCRC(one, crc, n), one, 1<<20); got != CombineCRC(one, CombineCRC(crc, one, 1<<20), n+1<<20) {
		t.Fatal("CombineCRC is not associative across a length past 32 bits")
	}
}

func TestTallyRejectsBadPieces(t *testing.T) {
	_, m, err := resolveSet(fixture(t, "one-file-rar700-rar5"), rand.New(rand.NewPCG(1, 1)))
	if err != nil {
		t.Fatal(err)
	}

	first := m.Files[0].Extents[0]

	for name, add := range map[string]func(*Tally){
		"past the file":         func(tl *Tally) { tl.Add(m.Files[0].Size, 1, 0) },
		"negative offset":       func(tl *Tally) { tl.Add(-1, 1, 0) },
		"negative length":       func(tl *Tally) { tl.Add(0, -1, 0) },
		"across two parts":      func(tl *Tally) { tl.Add(first.Len-1, 2, 0) },
		"overlap with the next": func(tl *Tally) { tl.Add(10, 5, 0); tl.Add(8, 3, 0) },
		"overlap with the last": func(tl *Tally) { tl.Add(10, 5, 0); tl.Add(14, 3, 0) },
	} {
		tally := m.NewTally(0)
		add(tally)

		if !tally.bad {
			t.Fatalf("%s: the tally took the piece", name)
		}
	}

	if _, complete := m.NewTally(len(m.Files)).Check(); complete {
		t.Fatal("a tally of a file that does not exist is complete")
	}

	tally := m.NewTally(0)
	tally.Add(5, 0, 0)

	if tally.bad || len(tally.pieces) != 0 {
		t.Fatal("an empty piece changed the tally")
	}
}
