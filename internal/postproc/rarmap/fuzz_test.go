package rarmap

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// maxFuzzVolume bounds a fuzzed volume, and so the memory one run takes.
const maxFuzzVolume = 1 << 18

// seal recomputes the header CRCs of a volume, following the blocks by
// their sizes alone, so that a mutated header field survives the CRC
// check and reaches the code behind it. It is deliberately dumber than
// the parser: it believes every size.
func seal(vol []byte) []byte {
	vol = slices.Clone(vol)

	switch {
	case hasPrefix(vol, sig5):
		for off := int64(len(sig5)); off+7 <= int64(len(vol)); {
			b := buf5{b: vol[off+4 : off+7]}
			hsize := b.size()
			vlen := int64(3 - len(b.b))
			end := off + 4 + vlen + hsize

			if b.bad || hsize < 2 || end > int64(len(vol)) {
				break
			}

			binary.LittleEndian.PutUint32(vol[off:], crc32.ChecksumIEEE(vol[off+4:end]))

			h := buf5{b: vol[off+4+vlen : end]}
			_ = h.vint()
			flags := h.vint()

			if flags&head5Extra != 0 {
				_ = h.vint()
			}

			var data int64
			if flags&head5Data != 0 {
				data = h.size()
			}

			if h.bad || data > int64(len(vol))-end {
				break
			}

			off = end + data
		}
	case hasPrefix(vol, sig4):
		for off := int64(len(sig4)); off+base4 <= int64(len(vol)); {
			flags := binary.LittleEndian.Uint16(vol[off+3:])
			size := int64(binary.LittleEndian.Uint16(vol[off+5:]))
			end := off + size

			if size < base4 || end > int64(len(vol)) {
				break
			}

			binary.LittleEndian.PutUint16(vol[off:], uint16(crc32.ChecksumIEEE(vol[off+2:end])))

			var data int64

			if flags&flag4AddSize != 0 && size >= base4+4 {
				data = int64(binary.LittleEndian.Uint32(vol[off+7:]))

				if typ := vol[off+2]; (typ == block4File || typ == block4Service) && flags&file4Large != 0 && size >= file4Fixed+4 {
					data |= int64(binary.LittleEndian.Uint32(vol[off+file4Fixed:])) << 32
				}
			}

			if data < 0 || data > int64(len(vol))-end {
				break
			}

			off = end + data
		}
	}

	return vol
}

// checkVolumeInvariants checks what must hold of any volume Parse read to
// its end, eligible or not.
func checkVolumeInvariants(t *testing.T, v *Volume, size int64) {
	t.Helper()

	if v.Size != size || len(v.Files) > MaxBlocks {
		t.Fatalf("volume size %d (want %d), %d file blocks", v.Size, size, len(v.Files))
	}

	var at, meta int64

	for _, r := range v.Meta {
		if r.Off < at || r.Len <= 0 || r.End() > size {
			t.Fatalf("meta range %+v out of order or outside the volume of %d bytes", r, size)
		}

		at = r.End()
		meta += r.Len
	}

	var payload int64

	for _, fb := range v.Files {
		if fb.PackedSize < 0 || fb.DataOff < 0 || fb.DataOff > size || fb.PackedSize > size-fb.DataOff {
			t.Fatalf("file block %q data %d+%d outside the volume of %d bytes", fb.Name, fb.DataOff, fb.PackedSize, size)
		}

		payload += fb.PackedSize
	}

	if meta+payload != size {
		t.Fatalf("%d meta bytes and %d payload bytes for a volume of %d", meta, payload, size)
	}
}

// FuzzVolumes feeds up to three volumes to the parser and the layout. It
// must never panic, and whenever it calls a set eligible, the files built
// through the mapping must be the files rardecode extracts.
func FuzzVolumes(f *testing.F) {
	dirs, err := filepath.Glob(filepath.Join("testdata", "sets", "*"))
	if err != nil {
		f.Fatal(err)
	}

	for _, dir := range dirs {
		vols := readDir(f, dir)

		names := make([]string, 0, len(vols))
		for name := range vols {
			names = append(names, name)
		}

		sort.Strings(names)

		var seed [3][]byte
		for i := range min(len(names), 3) {
			seed[i] = vols[names[i]]
		}

		f.Add(seed[0], seed[1], seed[2], false)
		f.Add(seed[0], seed[1], seed[2], true)
	}

	// Sets whose entries collide by name, and ones that come close.
	for _, c := range nameCases {
		for _, fix := range fixturesOf(f, c.set) {
			base := fixture(f, fix)

			if c.only != 0 && c.only != mustParseSet(f, base).vols[0].Format {
				continue
			}

			vols := c.edit.apply(f, base)

			var seed [3][]byte
			for i, name := range slices.Sorted(maps.Keys(vols)) {
				if i < len(seed) {
					seed[i] = vols[name]
				}
			}

			f.Add(seed[0], seed[1], seed[2], false)
		}
	}

	// A file whose bytes are all in the first volume, which says that it
	// continues.
	for _, name := range []string{"one-file-rar420-rar4", "one-file-rar700-rar5"} {
		f.Add(endsInFirstVolume(f, name), []byte(nil), []byte(nil), false)
	}

	f.Fuzz(func(t *testing.T, a, b, c []byte, resealed bool) {
		vols := [][]byte{a, b, c}

		for i, vol := range vols {
			if len(vol) > maxFuzzVolume {
				vols[i] = nil
			} else if resealed {
				vols[i] = seal(vol)
			}
		}

		tryVolumes(t, vols)
	})
}

// outcome says how far a set of possibly damaged volumes got.
type outcome int

const (
	// refused: not resolved as an eligible set.
	refused outcome = iota
	// agreed: resolved, and rardecode extracted the same files.
	agreed
	// damaged: resolved, rardecode refused the set, and so does
	// CheckFile: the data fails the CRCs in the headers.
	damaged
	// stricter: resolved with data that passes its CRCs, yet rardecode
	// refused the set over something in its headers.
	stricter
)

// tryVolumes parses the volumes and lays them out, checking every rule
// that must hold whatever the bytes are, and compares an eligible set
// with rardecode.
func tryVolumes(t *testing.T, vols [][]byte) outcome {
	t.Helper()

	l := NewLayout()
	data := map[int][]byte{}

	for _, vol := range vols {
		if len(vol) == 0 {
			continue
		}

		v, err := Parse(bytes.NewReader(vol), int64(len(vol)))
		if err != nil {
			if v.Eligible() {
				t.Fatalf("eligible volume with error %v", err)
			}

			continue
		}

		checkVolumeInvariants(t, v, int64(len(vol)))

		if (v.Reason() == nil) != v.Eligible() {
			t.Fatalf("Eligible %v but Reason %v", v.Eligible(), v.Reason())
		}

		if !v.Eligible() {
			continue
		}

		// Parsing from the first bytes must agree with the whole.
		if hv, err := ParseHead(vol[:len(vol)/2], int64(len(vol))); err == nil && !slices.Equal(hv.Files, v.Files) {
			t.Fatalf("half the volume parsed to other files than the whole")
		}

		if l.Add(v) == nil && data[v.Number] == nil {
			data[v.Number] = vol
		}
	}

	if l.Len() == 0 || l.Err() != nil {
		return refused
	}

	// A layout that took its volumes resolves or refuses the set as not
	// eligible. It never hands out a mapping that breaks the rules, nor
	// fails with ErrBadMapping over one it built itself.
	part, err := l.ResolvePartial()
	checkNameOutcome(t, "ResolvePartial", part, err)

	m, err := l.Resolve()
	checkNameOutcome(t, "Resolve", m, err)

	if err != nil {
		return refused
	}

	return compareWithRardecode(t, m, data)
}

// compareWithRardecode rebuilds the set's files through the mapping and
// holds them against rardecode's extraction of the same volumes.
func compareWithRardecode(t *testing.T, m *Mapping, data map[int][]byte) outcome {
	t.Helper()

	st := newStores(m)
	vols := map[string][]byte{}

	for n := range m.Volumes {
		if err := m.Split(n, 0, data[n], st.write(n)); err != nil {
			t.Fatalf("split volume %d: %v", n, err)
		}

		vv, err := m.Open(n, st.sidecars[n], st.files)
		if err != nil {
			t.Fatalf("open volume %d: %v", n, err)
		}

		back, err := io.ReadAll(io.NewSectionReader(vv, 0, vv.Size()))
		if err != nil || !bytes.Equal(back, data[n]) {
			t.Fatalf("virtual volume %d differs from the volume (err %v)", n, err)
		}

		// rardecode derives each next name from the first, by the new
		// scheme (part2.rar) or the old (.r00), as the archive says.
		vols[fmt.Sprintf("set.part%d.rar", n+1)] = data[n]

		if n > 0 {
			vols[fmt.Sprintf("set.part1.r%02d", n-1)] = data[n]
		}
	}

	blob, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := ParseMapping(blob); err != nil {
		t.Fatalf("mapping does not survive its JSON form: %v", err)
	}

	intact := true

	for i := range m.Files {
		bad, err := m.CheckFile(i, st.files[i])
		if err != nil {
			t.Fatalf("CheckFile: %v", err)
		}

		intact = intact && bad == nil
	}

	ref, err := reference(vols, "set.part1.rar")
	if err != nil {
		// rardecode refuses any set whose data fails its CRC, which
		// CheckFile catches too, and a few sets over their headers,
		// such as the recovery record header RAR 5.00 writes. There
		// is nothing to compare then.
		if intact {
			return stricter
		}

		return damaged
	}

	// rardecode checked each whole file against its CRC, so the mapping
	// must hold the same CRC. It does not check the CRC of each part of a
	// split file, which CheckFile does, so that may differ.
	for i, f := range m.Files {
		if got := crc32.ChecksumIEEE(st.files[i].(memStore)); f.Size > 0 && got != f.CRC32 {
			t.Fatalf("rardecode extracted %q, whose data fails the mapping's CRC", f.Name)
		}
	}

	if len(ref.files) != len(m.Files) {
		t.Fatalf("mapping has %d files, rardecode extracted %d", len(m.Files), len(ref.files))
	}

	for i, f := range m.Files {
		want, ok := ref.files[f.Name]
		if !ok || !bytes.Equal(want, st.files[i].(memStore)) {
			t.Fatalf("file %q differs from rardecode's (rardecode has it: %v)", f.Name, ok)
		}
	}

	gotDirs, refDirs := slices.Clone(m.Dirs), slices.Clone(ref.dirs)
	sort.Strings(gotDirs)
	sort.Strings(refDirs)

	if !slices.Equal(gotDirs, refDirs) {
		t.Fatalf("dirs %q, rardecode has %q", gotDirs, refDirs)
	}

	return agreed
}

// TestMutatedHeaders damages the headers of every eligible fixture set at
// random, reseals the CRCs so the damage reaches the parser, and holds
// every set that still resolves against rardecode. It is the fuzz target
// run on purpose, with the outcome counted.
func TestMutatedHeaders(t *testing.T) {
	rounds := 400
	if testing.Short() {
		rounds = 40
	}

	rng := rand.New(rand.NewPCG(20, 26))
	count := map[outcome]int{}

	for _, name := range eligibleFixtures(t) {
		p := mustParseSet(t, fixture(t, name))

		for range rounds {
			vols := make([][]byte, len(p.data))
			for i, d := range p.data {
				vols[i] = slices.Clone(d)
			}

			// One to three damaged header bytes, anywhere in the set.
			for range 1 + rng.IntN(3) {
				n := rng.IntN(len(vols))
				r := p.vols[n].Meta[rng.IntN(len(p.vols[n].Meta))]
				at := r.Off + rng.Int64N(min(r.Len, 96))

				if rng.IntN(2) == 0 {
					vols[n][at] ^= 1 << rng.IntN(8)
				} else {
					vols[n][at] = byte(rng.Uint32())
				}
			}

			for i := range vols {
				vols[i] = seal(vols[i])
			}

			got := tryVolumes(t, vols)
			count[got]++

			// Whatever resolves with good data, rardecode extracts too.
			// The known exception is the extra area of a RAR 5 recovery
			// record header: nothing in it can move payload, RAR 5.00
			// wrote it with a size rardecode refuses, and so this
			// package does not read it.
			if got == stricter && !strings.HasPrefix(name, "recovery-record-") {
				t.Fatalf("%s: a damaged set resolved with intact data, but rardecode refused it", name)
			}
		}
	}

	t.Logf("%d damaged sets: %d refused, %d resolved and equal to rardecode's extraction, "+
		"%d resolved with data failing its CRC, %d resolved where only rardecode gave up",
		count[refused]+count[agreed]+count[damaged]+count[stricter], count[refused], count[agreed], count[damaged], count[stricter])

	if count[agreed] == 0 || count[refused] == 0 || count[damaged] == 0 {
		t.Fatal("the mutations did not reach every outcome")
	}
}

// FuzzMapping feeds stored mappings to ParseMapping. Whatever it accepts
// must be total and non-overlapping: writing every mapped volume through
// Split touches every sidecar byte exactly once and no file byte twice,
// and every byte of a complete file.
func FuzzMapping(f *testing.F) {
	for _, name := range eligibleFixtures(f) {
		p := mustParseSet(f, fixture(f, name))

		l := NewLayout()
		for i, v := range p.vols {
			if i != 1 {
				_ = l.Add(v)
			}
		}

		if m, err := l.ResolvePartial(); err == nil {
			blob, _ := json.Marshal(m)
			f.Add(blob)
		}

		if len(p.vols) > 1 {
			_ = l.Add(p.vols[1])
		}

		if m, err := l.Resolve(); err == nil {
			blob, _ := json.Marshal(m)
			f.Add(blob)
		}
	}

	f.Fuzz(func(t *testing.T, blob []byte) {
		m, err := ParseMapping(blob)
		if err != nil {
			if !errors.Is(err, ErrBadMapping) {
				t.Fatalf("ParseMapping failed with %v, want ErrBadMapping", err)
			}

			return
		}

		var total int64

		for _, vm := range m.Volumes {
			total += vm.Size
		}

		for _, file := range m.Files {
			total += file.Size
		}

		if total > 1<<22 {
			return
		}

		files := make([][]byte, len(m.Files))
		for i, file := range m.Files {
			files[i] = make([]byte, file.Size)
		}

		rng := rand.New(rand.NewPCG(uint64(len(blob)), 1))

		for n, vm := range m.Volumes {
			if vm.State != VolumeMapped {
				if m.Split(n, 0, nil, nil) == nil {
					t.Fatalf("Split into unmapped volume %d succeeded", n)
				}

				continue
			}

			sidecar := make([]byte, vm.SidecarSize)

			for _, a := range articles(vm.Size, 1+int(vm.Size/3), rng) {
				err := m.Split(n, a.Off, make([]byte, a.Len), func(file int, at int64, p []byte) error {
					dst := sidecar
					if file != Sidecar {
						dst = files[file]
					}

					for i := range p {
						dst[at+int64(i)]++
					}

					return nil
				})
				if err != nil {
					t.Fatalf("split volume %d: %v", n, err)
				}
			}

			if slices.ContainsFunc(sidecar, func(b byte) bool { return b != 1 }) {
				t.Fatalf("volume %d: a sidecar byte was not written exactly once", n)
			}
		}

		for i, file := range m.Files {
			for at, count := range files[i] {
				if count > 1 || (count == 0 && file.Complete) {
					t.Fatalf("file %q byte %d written %d times (complete %v)", file.Name, at, count, file.Complete)
				}
			}
		}
	})
}
