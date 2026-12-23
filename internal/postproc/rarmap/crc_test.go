package rarmap

import (
	"bytes"
	"hash/crc32"
	"math/rand/v2"
	"reflect"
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

// A fine tally lives through a repair. Some articles never arrive and
// some arrive wrong; slices of another size that cover them are rebuilt in
// the files, and Drop is told of each. Fill then reads those parts again
// and little more, and the tally agrees with CheckFile, which reads
// everything: about a good repair, and about one that left a wrong byte.
func TestFineTallyAfterRepair(t *testing.T) {
	const (
		slice = 48
		grain = 64
	)

	for _, name := range eligibleFixtures(t) {
		for _, botched := range []bool{false, true} {
			rng := rand.New(rand.NewPCG(21, uint64(len(name))))

			p, m, err := resolveSet(fixture(t, name), rng)
			if err != nil {
				t.Fatal(err)
			}

			st := newStores(m)

			tallies := make([]*Tally, len(m.Files))
			for i := range tallies {
				tallies[i] = m.NewTally(i).Fine()
				tallies[i].grain = grain
			}

			tallied := func(vol int) WriteFunc {
				return func(file int, at int64, b []byte) error {
					if file != Sidecar {
						tallies[file].Add(at, int64(len(b)), crc32.ChecksumIEEE(b))
					}

					return st.write(vol)(file, at, b)
				}
			}

			// The slices, by volume, that the repair rebuilds.
			lost := map[[2]int64]bool{}
			harm := func(vol int, a Range) {
				for s := a.Off / slice; s*slice < a.End(); s++ {
					lost[[2]int64{int64(vol), s}] = true
				}
			}

			for vol, data := range p.data {
				for _, a := range articles(int64(len(data)), 40, rng) {
					piece := data[a.Off:a.End()]

					switch rng.IntN(12) {
					case 0:
						// Never arrives.
						harm(vol, a)
						continue
					case 1:
						// Arrives wrong, checksum and all.
						harm(vol, a)

						piece = bytes.Clone(piece)
						piece[0] ^= 0x55
					}

					if err := m.Split(vol, a.Off, piece, tallied(vol)); err != nil {
						t.Fatal(err)
					}
				}
			}

			var (
				dropped int64
				runs    int
				spoil   func()
			)

			for at := range lost {
				vol, off := int(at[0]), at[1]*slice
				n := min(slice, int64(len(p.data[vol]))-off)

				if err := m.Split(vol, off, p.data[vol][off:off+n], st.write(vol)); err != nil {
					t.Fatal(err)
				}

				err := m.Locate(vol, off, n, func(file int, at, n int64) {
					tallies[file].Drop(at, n)
					dropped += n
					runs++

					if spoil == nil {
						spoil = func() { st.files[file].(memStore)[at] ^= 1 }
					}
				})
				if err != nil {
					t.Fatal(err)
				}
			}

			if botched && spoil != nil {
				spoil()
			}

			var read int64

			for i, f := range m.Files {
				n, err := tallies[i].Fill(st.files[i].(memStore))
				if err != nil {
					t.Fatal(err)
				}

				read += n

				want, err := m.CheckFile(i, st.files[i].(memStore))
				if err != nil {
					t.Fatal(err)
				}

				got, complete := tallies[i].Check()
				if !complete || !reflect.DeepEqual(got, want) {
					t.Fatalf("%s, botched %v: got %v (complete %v) from the tally of %q, want %v as from reading it", name, botched, got, complete, f.Name, want)
				}

				if !botched && got != nil {
					t.Fatalf("%s: got %q damaged in %v after a good repair", name, f.Name, got)
				}
			}

			if botched && spoil != nil {
				damaged := false
				for i := range m.Files {
					got, _ := tallies[i].Check()
					damaged = damaged || got != nil
				}

				if !damaged {
					t.Fatalf("%s: got no file damaged after a repair that left a wrong byte", name)
				}
			}

			// A run that is dropped takes with it the pieces at its two
			// ends, each a grain at most.
			if most := dropped + int64(runs)*2*grain; read > most {
				t.Fatalf("%s: got %d bytes read again, want at most %d for %d runs of %d bytes rebuilt", name, read, most, runs, dropped)
			}
		}
	}
}

// A tally of a set laid out around a volume that could not be read moves
// to the mapping of the whole set: what it held stays, the volume is
// copied in and tallied, and the result is what reading the files gives.
func TestTallyMovesToTheWholeMapping(t *testing.T) {
	for _, name := range eligibleFixtures(t) {
		rng := rand.New(rand.NewPCG(23, uint64(len(name))))

		p, full, err := resolveSet(fixture(t, name), rng)
		if err != nil {
			t.Fatal(err)
		}

		if len(p.vols) < 2 {
			continue
		}

		unread := rng.IntN(len(p.vols))
		l := NewLayout()

		for n, v := range p.vols {
			if n != unread {
				if err := l.Add(v); err != nil {
					t.Fatal(err)
				}
			}
		}

		part, err := l.ResolvePartial()
		if err != nil {
			t.Fatal(err)
		}

		st := newStores(full)
		old := make([]*Tally, len(part.Files))

		for i := range old {
			old[i] = part.NewTally(i).Fine()
		}

		for n := range part.Volumes {
			if part.Volumes[n].State != VolumeMapped {
				continue
			}

			for _, a := range articles(int64(len(p.data[n])), 40, rng) {
				err := part.Split(n, a.Off, p.data[n][a.Off:a.End()], func(file int, at int64, b []byte) error {
					if file == Sidecar {
						return nil
					}

					old[file].Add(at, int64(len(b)), crc32.ChecksumIEEE(b))

					_, err := st.files[full.FileIndex(part.Files[file].Name)].WriteAt(b, at)

					return err
				})
				if err != nil {
					t.Fatal(err)
				}
			}
		}

		moved := make([]*Tally, len(full.Files))
		for i, f := range full.Files {
			if k := part.FileIndex(f.Name); k >= 0 {
				moved[i] = old[k].MoveTo(full, i)
			} else {
				moved[i] = full.NewTally(i).Fine()
			}
		}

		// The volumes the partial mapping did not place are copied in.
		for n := range full.Volumes {
			if n < len(part.Volumes) && part.Volumes[n].State == VolumeMapped {
				continue
			}

			err := full.CopyIn(n, bytes.NewReader(p.data[n]), 0, int64(len(p.data[n])), func(file int, at int64, b []byte) error {
				if file != Sidecar {
					moved[file].Add(at, int64(len(b)), crc32.ChecksumIEEE(b))
				}

				return st.write(n)(file, at, b)
			})
			if err != nil {
				t.Fatal(err)
			}
		}

		for i, f := range full.Files {
			want, err := full.CheckFile(i, st.files[i].(memStore))
			if err != nil {
				t.Fatal(err)
			}

			got, complete := moved[i].Check()
			if !complete || got != nil || want != nil {
				t.Fatalf("%s: got %v (complete %v) from the moved tally of %q and %v from reading it, want both good", name, got, complete, f.Name, want)
			}
		}

		// A tally that does not fit the file it is moved to is spoiled.
		if len(full.Files) > 1 && full.Files[0].Size != full.Files[1].Size {
			a, b := 0, 1
			if full.Files[a].Size < full.Files[b].Size {
				a, b = b, a
			}

			if _, complete := moved[a].MoveTo(full, b).Check(); complete {
				t.Fatalf("%s: got a tally of %q complete as one of %q", name, full.Files[a].Name, full.Files[b].Name)
			}
		}
	}
}
