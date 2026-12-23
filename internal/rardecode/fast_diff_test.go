package rardecode

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	upstream "github.com/nwaples/rardecode/v2"

	"github.com/getnabbed/agent/internal/testsize"
)

// singles returns the committed sets of this package that are one file,
// by name: the archives the tests can damage and read from memory.
func singles(t testing.TB) map[string][]byte {
	t.Helper()

	dirs, err := filepath.Glob("testdata/sets/*")
	if err != nil || len(dirs) == 0 {
		t.Fatalf("no sets under testdata/sets: %v", err)
	}

	out := map[string][]byte{}

	for _, dir := range dirs {
		names, _ := filepath.Glob(filepath.Join(dir, "*.rar"))
		if len(names) != 1 {
			continue
		}

		data, err := os.ReadFile(names[0])
		if err != nil {
			t.Fatal(err)
		}

		out[filepath.Base(dir)] = data
	}

	return out
}

// sameBytes fails the test unless every decoder makes the same of the
// archive in data.
func sameBytes(t *testing.T, data []byte, pass string, maxDict, limit int64, modes ...readMode) trace {
	t.Helper()

	return same(t, allImpls, func(im impl) (*archive, error) { return im.read(data, pass, maxDict) }, limit, modes...)
}

// sameBytesApart is sameBytes for an archive that upstream may read
// differently (differsFromUpstream): upstream and this package doing as
// upstream does must agree, and this package as shipped must agree with
// itself, fast loops on and off. It returns what the package as shipped
// made.
func sameBytesApart(t *testing.T, data []byte, pass string, maxDict, limit int64, modes ...readMode) trace {
	t.Helper()

	open := func(im impl) (*archive, error) { return im.read(data, pass, maxDict) }
	same(t, upstreamImpls, open, limit, modes...)

	return same(t, ownImpls, open, limit, modes...)
}

// vint reads a RAR 5 variable-length integer and returns it with its
// length, or a length of 0 if there is none.
func vint(b []byte) (uint64, int) {
	var v uint64

	for i := 0; i < len(b) && i < 10; i++ {
		v |= uint64(b[i]&0x7f) << (7 * i)
		if b[i]&0x80 == 0 {
			return v, i + 1
		}
	}

	return 0, 0
}

func putVint(v uint64) []byte {
	var out []byte

	for v >= 0x80 {
		out = append(out, byte(v)|0x80)
		v >>= 7
	}

	return append(out, byte(v))
}

// patchCompression rewrites the compression information of the first
// file header of a RAR 5 archive with edit, and repairs the header's
// size and checksum. It reports false if data is not such an archive.
func patchCompression(data []byte, edit func(info uint64) uint64) ([]byte, bool) {
	pos := bytes.Index(data, []byte("Rar!\x1a\x07\x01\x00"))
	if pos < 0 {
		return nil, false
	}

	pos += 8

	for pos+4 < len(data) {
		size, n := vint(data[pos+4:])
		start := pos + 4 + n
		end := start + int(size)

		if n == 0 || size == 0 || end > len(data) {
			return nil, false
		}

		h := data[start:end]
		at := 0

		next := func() uint64 {
			v, n := vint(h[at:])
			at += max(n, 1)

			return v
		}

		kind, flags := next(), next()

		if flags&1 != 0 {
			next()
		}

		var dataSize uint64
		if flags&2 != 0 {
			dataSize = next()
		}

		if kind != 2 {
			pos = end + int(dataSize)
			continue
		}

		fileFlags := next()
		next() // unpacked size
		next() // attributes

		if fileFlags&2 != 0 {
			at += 4
		}

		if fileFlags&4 != 0 {
			at += 4
		}

		if at >= len(h) {
			return nil, false
		}

		info, n := vint(h[at:])
		if n == 0 {
			return nil, false
		}

		body := slices.Concat(h[:at], putVint(edit(info)), h[at+n:])
		head := append(putVint(uint64(len(body))), body...)

		out := slices.Clone(data[:pos])
		out = binary.LittleEndian.AppendUint32(out, crc32.ChecksumIEEE(head))
		out = append(out, head...)

		return append(out, data[end:]...), true
	}

	return nil, false
}

// mutate returns data with a few changes, most of them after the headers
// of a small archive, where its packed data is: a header that fails its
// checksum ends the walk before any decoder runs.
func mutate(rng *rand.Rand, data []byte) []byte {
	out := slices.Clone(data)

	at := func() int {
		if len(out) > 120 && rng.IntN(20) > 0 {
			return 100 + rng.IntN(len(out)-110)
		}

		return rng.IntN(len(out))
	}

	for range 1 + rng.IntN(3) {
		if len(out) < 16 {
			break
		}

		switch i := at(); rng.IntN(10) {
		case 0:
			out = out[:i]
		case 1:
			out = slices.Delete(out, i, min(len(out), i+1+rng.IntN(4)))
		case 2:
			out = slices.Insert(out, i, byte(rng.Uint32()), byte(rng.Uint32()))
		case 3:
			out[i] = 0
		case 4:
			out[i] = 0xff
		case 5:
			n := min(len(out)-i, 1+rng.IntN(64))
			copy(out[i:i+n], out[rng.IntN(len(out)-n+1):])
		case 6:
			out[i] ^= 1 << rng.IntN(8)
		default:
			out[i] = byte(rng.Uint32())
		}
	}

	return out
}

// TestDamaged decodes damaged copies of the small committed archives with
// every decoder. Whatever the damage does, they must write the same
// bytes and fail with the same error at the same place: all of them for
// a set that upstream reads as this package does, and for the others
// (sameBytesApart) upstream with this package doing as upstream does,
// and this package as shipped with fast loops on and off. Set
// RARDECODE_DAMAGED to the number of copies of each to try.
func TestDamaged(t *testing.T) {
	rounds := 40
	if testing.Short() || raceEnabled {
		rounds = 8
	}

	// Half of that again where coverage is counted under the race
	// detector (see sampled): the package's tests reach the same blocks
	// there with four copies as with eight.
	if testsize.Reduced() {
		rounds = 4
	}

	if n, err := strconv.Atoi(os.Getenv("RARDECODE_DAMAGED")); err == nil {
		rounds = n
	}

	for name, data := range singles(t) {
		t.Run(name, func(t *testing.T) {
			rng := rand.New(rand.NewPCG(uint64(len(data)), 7))
			pass := ""

			if strings.Contains(name, "encrypted") {
				pass = "secret"
			}

			// Large archives, and those that derive a key or set up the PPM
			// model with every read, take longer per copy.
			n := rounds
			if len(data) > 64<<10 || pass != "" || strings.Contains(name, "ppm") {
				n = max(1, rounds/8)
			}

			check := sameBytes
			if differsFromUpstream(t, name) {
				check = sameBytesApart
			}

			for i := range n {
				damaged := mutate(rng, data)

				func() {
					defer func() {
						if r := recover(); r != nil {
							t.Fatalf("round %d: panic: %v\narchive: %x", i, r, damaged)
						}
					}()

					check(t, damaged, pass, 4<<20, 8<<20)
				}()
			}
		})
	}
}

// TestVersion7 decodes RAR 5 archives relabelled as packed by the RAR 7
// algorithm, which has more offset codes. No rar program at hand writes
// it without a dictionary of more than 4 GiB, so the packed data is not
// what the label says and decodes to nonsense: the same nonsense, and the
// same error, from every decoder.
func TestVersion7(t *testing.T) {
	seen := 0

	for name, data := range singles(t) {
		patched, ok := patchCompression(data, func(info uint64) uint64 { return info&^0x3f | 1 })
		if !ok {
			continue
		}

		seen++

		t.Run(name, func(t *testing.T) {
			check := sameBytes
			if differsFromUpstream(t, name) {
				check = sameBytesApart
			}

			got := check(t, patched, "", 0, 64<<20)
			if len(got.Entries) == 0 {
				t.Fatalf("no entry decoded: %v", got)
			}

			// A quarter of the copies of an archive over 64 KiB where
			// coverage is counted under the race detector (see sampled):
			// those are the ones that take the time.
			copies := 40
			if testsize.Reduced() && len(data) > 64<<10 {
				copies = 10
			}

			rng := rand.New(rand.NewPCG(uint64(len(data)), 70))
			for range copies {
				check(t, mutate(rng, patched), "", 4<<20, 8<<20)
			}
		})
	}

	if seen < 10 {
		t.Fatalf("patched %d archives, want the RAR 5 ones", seen)
	}
}

// One damaged archive is known to make the fast loop of the RAR 5 decoder
// give up on a symbol no code stands for and leave it to the plain loop:
// the fourteenth damaged copy TestVersion7 makes of r5-tiny-delta. That
// test decodes it with the fast loops only when the copy falls to them,
// which it does not where decoders are sampled (see sampled). Here every
// decoder reads it both ways, in every kind of run. Nothing but a coverage
// profile shows that the copy still does what it was picked for.
func TestFastLoopLeavesAnUnknownSymbolToThePlainLoop(t *testing.T) {
	data := singles(t)["r5-tiny-delta"]

	patched, ok := patchCompression(data, func(info uint64) uint64 { return info&^0x3f | 1 })
	if !ok {
		t.Fatal("cannot patch r5-tiny-delta")
	}

	rng := rand.New(rand.NewPCG(uint64(len(data)), 70))

	var damaged []byte
	for range 14 {
		damaged = mutate(rng, patched)
	}

	compare(t, allImpls, func(im impl) (*archive, error) { return im.read(damaged, "", 4<<20) }, 8<<20, byRead, byWriteTo)
}

// TestDictionaryLimit checks that an archive asking for a larger
// dictionary than MaxDictionarySize allows is refused before any of it
// is allocated (GO-2025-4020), here as upstream.
func TestDictionaryLimit(t *testing.T) {
	data := singles(t)["r5-tiny"]

	// A solid file with the largest dictionary RAR 5 can name, 4 GiB:
	// only a solid file's dictionary may exceed its size.
	hostile, ok := patchCompression(data, func(info uint64) uint64 { return info | 0x40 | 0x7c00 })
	if !ok {
		t.Fatal("cannot patch r5-tiny")
	}

	r, err := NewReader(bytes.NewReader(hostile), MaxDictionarySize(256<<20))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := r.Next(); !errors.Is(err, ErrDictionaryTooLarge) {
		t.Fatalf("got err = %v, want ErrDictionaryTooLarge", err)
	}

	u, err := upstream.NewReader(bytes.NewReader(hostile), upstream.MaxDictionarySize(256<<20))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := u.Next(); !errors.Is(err, upstream.ErrDictionaryTooLarge) {
		t.Fatalf("upstream: got err = %v, want ErrDictionaryTooLarge", err)
	}

	// Within the limit the same archive is decoded, by all alike.
	sameBytes(t, hostile, "", 0, 1<<20)
}

// copySet copies a committed set to a new directory and returns it.
func copySet(t *testing.T, name string) string {
	t.Helper()

	dir := t.TempDir()

	for file, data := range readSet(t, filepath.Join("testdata", "sets", name)) {
		if err := os.WriteFile(filepath.Join(dir, file), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

// TestBrokenVolumes takes volumes away from multi-volume sets and cuts
// them short: every decoder must give the same bytes up to the break
// and the same error there. The fast decoders read ahead of what they
// decode, so this is where they could differ.
func TestBrokenVolumes(t *testing.T) {
	for _, name := range []string{"r5-volumes", "r4-volumes", "r5-encrypted-headers", "r4-encrypted-headers"} {
		pass := ""
		if strings.Contains(name, "encrypted") {
			pass = "secret"
		}

		volumes, err := filepath.Glob(filepath.Join("testdata", "sets", name, "*.rar"))
		if err != nil || len(volumes) < 2 {
			t.Fatalf("%s: %d volumes: %v", name, len(volumes), err)
		}

		for i := range volumes {
			base := filepath.Base(volumes[i])

			t.Run(name+"/without-"+base, func(t *testing.T) {
				dir := copySet(t, name)
				first := firstVolume(t, dir)

				if err := os.Remove(filepath.Join(dir, base)); err != nil {
					t.Fatal(err)
				}

				got := same(t, allImpls, func(im impl) (*archive, error) { return im.open(first, pass) }, 1<<30)
				if got.Err == "" && (len(got.Entries) == 0 || got.Entries[0].Err == "") {
					t.Fatalf("decoded a set with a volume missing: %v", got)
				}
			})

			// Where coverage is counted under the race detector (see
			// sampled), each volume is cut at three of the six lengths,
			// the next volume at the other three.
			cuts := []int{0, 1, 7, 64, 3000, 12345}
			if testsize.Reduced() {
				cuts = [][]int{{0, 7, 3000}, {1, 64, 12345}}[i%2]
			}

			for _, keep := range cuts {
				t.Run(name+"/cut-"+base, func(t *testing.T) {
					dir := copySet(t, name)
					first := firstVolume(t, dir)

					if err := os.Truncate(filepath.Join(dir, base), int64(keep)); err != nil {
						t.Fatal(err)
					}

					same(t, allImpls, func(im impl) (*archive, error) { return im.open(first, pass) }, 1<<30)
				})
			}
		}
	}
}

// TestSkippedEntries reads only part of some entries, or nothing, before
// moving on. In a solid archive the decoder must still decode what the
// caller skipped; in any archive the read-ahead of one entry must not
// reach the next.
func TestSkippedEntries(t *testing.T) {
	for n, name := range []string{"r5-solid", "r4-solid", "r4-auto"} {
		first := firstVolume(t, filepath.Join("testdata", "sets", name))

		for pattern := range 27 {
			// Where coverage is counted under the race detector (see
			// sampled), a third of the patterns for each archive, those
			// whose three digits add up to its number modulo 3: each of
			// the first three entries is still read in full, in part and
			// not at all in each archive, and the three archives have
			// all 27 patterns between them.
			if testsize.Reduced() && (pattern%3+pattern/3%3+pattern/9)%3 != n {
				continue
			}

			var first3 trace

			impls, _ := sampled(t, allImpls, []readMode{byRead})

			for i, im := range impls {
				got := run(im, func() (*archive, error) {
					a, err := im.open(first, "")
					if err != nil {
						return nil, err
					}

					// Entry k is read in full, for 1000 bytes, or not at all.
					k := 0
					next := a.next
					a.next = func() (string, bool, error) {
						name, dir, err := next()
						if err != nil {
							return name, dir, err
						}

						for {
							how := pattern
							for range k {
								how /= 3
							}

							k++

							switch how % 3 {
							case 0:
								return name, dir, nil
							case 1:
								_, _ = io.CopyN(io.Discard, a.r, 1000)
							}

							name, dir, err = next()
							if err != nil {
								return name, dir, err
							}
						}
					}

					return a, nil
				}, byRead, 1<<30, nil)

				if i == 0 {
					first3 = got
					continue
				}

				if !slices.Equal(got.Entries, first3.Entries) || got.Err != first3.Err {
					t.Fatalf("%s, pattern %d: upstream and %s disagree:\n%v\n%v", name, pattern, im.name, first3, got)
				}
			}
		}
	}
}

// TestListOpen reads files through List and File.Open, the other way
// into the decoders.
func TestListOpen(t *testing.T) {
	for _, name := range []string{"r4-auto", "r5-volumes", "r4-volumes", "r5-m3", "r4-m5"} {
		first := firstVolume(t, filepath.Join("testdata", "sets", name))

		theirs, err := upstream.List(first)
		if err != nil {
			t.Fatalf("%s: upstream list: %v", name, err)
		}

		for _, fast := range []bool{true, false} {
			fastDecode = fast

			ours, err := List(first)
			if err != nil || len(ours) != len(theirs) {
				t.Fatalf("%s: listed %d files, err %v; upstream lists %d", name, len(ours), err, len(theirs))
			}

			for i, f := range ours {
				want := readAll(t, func() (io.ReadCloser, error) { return theirs[i].Open() })
				got := readAll(t, func() (io.ReadCloser, error) { return f.Open() })

				if f.Name != theirs[i].Name || !bytes.Equal(got, want) {
					t.Fatalf("%s: %s (fast %v): %d bytes, upstream gives %d of %s", name, f.Name, fast, len(got), len(want), theirs[i].Name)
				}
			}
		}

		fastDecode = true
	}
}

func readAll(t *testing.T, open func() (io.ReadCloser, error)) []byte {
	t.Helper()

	rc, err := open()
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = rc.Close() }()

	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}

	return data
}

// TestCopyMatch compares copyMatch with a byte-by-byte copy for every
// short distance and length, at both ends of a window.
func TestCopyMatch(t *testing.T) {
	const size = 4096

	rng := rand.New(rand.NewPCG(1, 2))
	base := randomBytes(rng, size)

	check := func(dst, src, n int) {
		want := slices.Clone(base)
		for i := range n {
			want[dst+i] = want[src+i]
		}

		got := slices.Clone(base)
		copyMatch(got, dst, src, n)

		if !bytes.Equal(got, want) {
			t.Fatalf("copyMatch(dst %d, src %d, n %d) differs from a byte-by-byte copy", dst, src, n)
		}
	}

	for gap := -40; gap <= 40; gap++ {
		for n := 0; n <= 300; n++ {
			check(1000, 1000-gap, n)
		}
	}

	// A source near the end of the window, as a match from the lap before
	// has, and one that ends exactly at the end.
	for n := 0; n <= 300; n++ {
		check(100, size-n, n)
		check(100, size-n-3, n)
		check(100, size-n-8, n)
		check(100, size-n-9, n)
	}

	for range 20000 {
		n := rng.IntN(600)
		dst := rng.IntN(size - n - 8)
		src := rng.IntN(size - n)
		check(dst, src, n)
	}
}
