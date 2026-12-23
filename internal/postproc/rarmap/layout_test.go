package rarmap

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// fixture loads a committed set.
func fixture(t testing.TB, name string) map[string][]byte {
	t.Helper()

	vols := readDir(t, filepath.Join("testdata", "sets", name))
	if len(vols) == 0 {
		t.Fatalf("fixture %s is empty", name)
	}

	return vols
}

// eligibleFixtures lists the committed sets that are eligible.
func eligibleFixtures(t testing.TB) []string {
	t.Helper()

	dirs, err := filepath.Glob(filepath.Join("testdata", "sets", "*"))
	if err != nil {
		t.Fatal(err)
	}

	var out []string

	for _, dir := range dirs {
		data, err := os.ReadFile(filepath.Join(dir, "want.json"))
		if err != nil {
			t.Fatal(err)
		}

		var fw fixtureWant
		if err := json.Unmarshal(data, &fw); err != nil {
			t.Fatal(err)
		}

		if fw.Eligible {
			out = append(out, filepath.Base(dir))
		}
	}

	return out
}

func mustParseSet(t testing.TB, vols map[string][]byte) *parsed {
	t.Helper()

	p, err := parseSet(vols)
	if err != nil {
		t.Fatal(err)
	}

	return p
}

// reseal4 recomputes the CRC of the RAR 4 block header at off.
func reseal4(vol []byte, off int64) {
	size := int64(binary.LittleEndian.Uint16(vol[off+5:]))
	binary.LittleEndian.PutUint16(vol[off:], uint16(crc32.ChecksumIEEE(vol[off+2:off+size])))
}

// reseal5 recomputes the CRC of the RAR 5 block header at off.
func reseal5(vol []byte, off int64) {
	b := buf5{b: vol[off+4:]}
	hsize := b.size()
	vlen := int64(len(vol[off+4:]) - len(b.b))
	binary.LittleEndian.PutUint32(vol[off:], crc32.ChecksumIEEE(vol[off+4:off+4+vlen+hsize]))
}

// unpacked5 returns the offset of the unpacked size field of the RAR 5
// file header at off.
func unpacked5(vol []byte, off int64) int64 {
	b := buf5{b: vol[off+4:]}
	_ = b.vint() // header size
	_ = b.vint() // type

	flags := b.vint()
	if flags&head5Extra != 0 {
		_ = b.vint()
	}

	if flags&head5Data != 0 {
		_ = b.vint()
	}

	_ = b.vint() // file flags

	return off + 4 + int64(len(vol[off+4:])-len(b.b))
}

func clone(vols map[string][]byte) map[string][]byte {
	out := map[string][]byte{}
	for k, v := range vols {
		out[k] = slices.Clone(v)
	}

	return out
}

func TestLayoutRejectsDisagreement(t *testing.T) {
	for _, format := range []string{"rar420-rar4", "rar700-rar5"} {
		t.Run(format, func(t *testing.T) {
			base := fixture(t, "one-file-"+format)
			p := mustParseSet(t, base)

			if len(p.vols) < 3 {
				t.Fatalf("fixture has %d volumes, want at least 3", len(p.vols))
			}

			rar4 := p.vols[0].Format == FormatRAR4

			// patch edits the first file header of every listed volume
			// and reseals it.
			patch := func(which []int, edit func(vol []byte, hdr int64)) map[string][]byte {
				vols := clone(base)

				for _, n := range which {
					vol := vols[p.names[n]]
					hdr := p.vols[n].Files[0].HeaderOff
					edit(vol, hdr)

					if rar4 {
						reseal4(vol, hdr)
					} else {
						reseal5(vol, hdr)
					}
				}

				return vols
			}

			all := make([]int, len(p.vols))
			for i := range all {
				all[i] = i
			}

			bumpSize := func(vol []byte, hdr int64) {
				if rar4 {
					vol[hdr+11]++
				} else {
					vol[unpacked5(vol, hdr)]++
				}
			}

			rename := func(vol []byte, hdr int64) {
				i := bytes.Index(vol[hdr:], []byte("movie.mkv"))
				vol[hdr+int64(i)] = 'M'
			}

			cases := []struct {
				name string
				vols map[string][]byte
				want string
			}{
				{"one volume claims another size", patch([]int{1}, bumpSize), "continues"},
				{"every volume claims a size the parts do not total", patch(all, bumpSize), "parts total"},
				{"one volume names another file", patch([]int{2}, rename), "continues"},
				{"first volume names another file", patch([]int{0}, rename), "continues"},
			}

			for _, c := range cases {
				err := mustNotResolve(t, c.vols)
				if !strings.Contains(err.Error(), c.want) {
					t.Fatalf("%s: refused with %q, want it to mention %q", c.name, err, c.want)
				}
			}

			// A missing volume: not complete, and Resolve refuses.
			l := NewLayout()

			for n, v := range p.vols {
				if n == 1 {
					continue
				}

				if err := l.Add(v); err != nil {
					t.Fatal(err)
				}
			}

			if l.Complete() || !slices.Equal(l.Missing(), []int{1}) {
				t.Fatalf("Complete = %v, Missing = %v with volume 1 absent", l.Complete(), l.Missing())
			}

			if _, err := l.Resolve(); !errors.Is(err, ErrNotEligible) {
				t.Fatalf("Resolve with a missing volume: %v", err)
			}

			// The same volume again is fine; a different one under the
			// same number is not, and the layout stays failed.
			if err := l.Add(p.vols[0]); err != nil {
				t.Fatalf("adding a volume twice: %v", err)
			}

			other := *p.vols[2]
			other.Number = 0

			if err := l.Add(&other); !errors.Is(err, ErrNotEligible) {
				t.Fatalf("adding another volume 0: %v", err)
			}

			if err := l.Add(p.vols[1]); !errors.Is(err, ErrNotEligible) || l.Err() == nil {
				t.Fatalf("layout recovered after a failure: %v", err)
			}
		})
	}
}

func TestLayoutRejectsMixedSets(t *testing.T) {
	a := mustParseSet(t, fixture(t, "one-file-rar420-rar4"))
	b := mustParseSet(t, fixture(t, "several-files-rar420-rar4"))
	c := mustParseSet(t, fixture(t, "one-file-rar700-rar5"))

	// Volume 1 of another set of the same format.
	l := NewLayout()

	for n, v := range a.vols {
		if n == 1 {
			v = b.vols[1]
		}

		if err := l.Add(v); err != nil {
			t.Fatalf("add: %v", err)
		}
	}

	if _, err := l.Resolve(); !errors.Is(err, ErrNotEligible) {
		t.Fatalf("resolve with a foreign volume: %v", err)
	}

	// A volume of another format.
	l = NewLayout()
	if err := l.Add(a.vols[0]); err != nil {
		t.Fatal(err)
	}

	if err := l.Add(c.vols[1]); !errors.Is(err, ErrNotEligible) {
		t.Fatalf("adding a RAR 5 volume to a RAR 4 set: %v", err)
	}

	// A volume numbered past the last one.
	l = NewLayout()
	last := a.vols[len(a.vols)-1]

	if err := l.Add(last); err != nil {
		t.Fatal(err)
	}

	beyond := *a.vols[1]
	beyond.Number = last.Number + 1

	if err := l.Add(&beyond); !errors.Is(err, ErrNotEligible) {
		t.Fatalf("adding a volume after the last: %v", err)
	}
}

// TestHeaderDamageIsNeverMapped flips every bit position class of every
// non-payload byte of every eligible fixture volume. A damaged volume must
// be refused, or, when the damage is in bytes no header covers (padding,
// comment text, recovery data), must map exactly as before.
func TestHeaderDamageIsNeverMapped(t *testing.T) {
	for _, name := range eligibleFixtures(t) {
		p := mustParseSet(t, fixture(t, name))

		for n, v := range p.vols {
			data := slices.Clone(p.data[n])
			refused := 0

			for _, r := range v.Meta {
				for off := r.Off; off < r.End(); off++ {
					for _, bit := range []byte{0x01, 0x10, 0x80} {
						data[off] ^= bit

						got, err := Parse(bytes.NewReader(data), int64(len(data)))
						if err == nil && got.Eligible() {
							if !reflect.DeepEqual(got, v) {
								t.Fatalf("%s volume %d: flipping bit %#x of byte %d changed the mapping silently", name, n, bit, off)
							}
						} else {
							refused++
						}

						data[off] ^= bit
					}
				}
			}

			if refused == 0 {
				t.Fatalf("%s volume %d: no header damage was noticed", name, n)
			}
		}
	}
}

// TestWrongSizeIsRefused gives Parse a volume size that is not the real
// one: the headers must not add up.
func TestWrongSizeIsRefused(t *testing.T) {
	for _, name := range eligibleFixtures(t) {
		p := mustParseSet(t, fixture(t, name))

		for n, data := range p.data {
			for _, cut := range []int{1, 7, 20, len(data) / 2} {
				if cut >= len(data) {
					continue
				}

				short := data[:len(data)-cut]

				v, err := Parse(bytes.NewReader(short), int64(len(short)))
				if err == nil && v.Eligible() {
					// Only bytes after the end of archive block may go
					// unnoticed, and then the payload is all there.
					if !reflect.DeepEqual(v.Files, p.vols[n].Files) {
						t.Fatalf("%s volume %d cut by %d bytes still maps, differently", name, n, cut)
					}
				}
			}

			// A claimed size larger than what is there: more is asked
			// for, never invented.
			v, err := Parse(bytes.NewReader(data), int64(len(data))+100)
			if err == nil && v.Eligible() && !reflect.DeepEqual(v.Files, p.vols[n].Files) {
				t.Fatalf("%s volume %d parsed with a larger size maps differently", name, n)
			}
		}
	}
}

func TestParseRecognisesFormats(t *testing.T) {
	if v, err := ParseHead([]byte("not a rar file at all"), 1000); !errors.Is(err, ErrNotRAR) || v != nil {
		t.Fatalf("ParseHead(text) = %v, %v; want nil, ErrNotRAR", v, err)
	}

	if _, err := ParseHead(nil, 0); !errors.Is(err, ErrNotRAR) {
		t.Fatalf("ParseHead(empty) = %v, want ErrNotRAR", err)
	}

	// The first bytes alone tell the format, the files, and what is
	// needed next.
	for name, format := range map[string]Format{"one-file-rar420-rar4": FormatRAR4, "one-file-rar700-rar5": FormatRAR5} {
		p := mustParseSet(t, fixture(t, name))
		data := p.data[1]

		v, err := ParseHead(data[:200], int64(len(data)))

		var need *NeedError
		if !errors.As(err, &need) || v == nil || v.Format != format || v.Eligible() {
			t.Fatalf("%s: ParseHead = %+v, %v; want a partial %v volume and a NeedError", name, v, err, format)
		}

		if len(v.Files) != 1 || v.Files[0].Name != "movie.mkv" || !v.Files[0].Stored || !v.Files[0].SplitBefore {
			t.Fatalf("%s: files from the head = %+v", name, v.Files)
		}

		if want := v.Files[0].DataOff + v.Files[0].PackedSize; need.Off != want {
			t.Fatalf("%s: needs offset %d next, want %d, the end of the file data", name, need.Off, want)
		}

		if !errors.Is(v.Reason(), ErrNotEligible) {
			t.Fatalf("%s: partial volume's reason = %v", name, v.Reason())
		}
	}
}

func TestSplitAndCopyInBounds(t *testing.T) {
	p, m, err := resolveSet(fixture(t, "several-files-rar700-rar5"), rand.New(rand.NewPCG(1, 1)))
	if err != nil {
		t.Fatal(err)
	}

	discard := func(int, int64, []byte) error { return nil }
	size := m.Volumes[0].Size

	for _, c := range []struct {
		vol int
		off int64
		n   int
	}{{-1, 0, 1}, {len(m.Volumes), 0, 1}, {0, -1, 1}, {0, size, 1}, {0, size - 1, 2}} {
		if err := m.Split(c.vol, c.off, make([]byte, c.n), discard); err == nil {
			t.Fatalf("Split(%d, %d, %d bytes) succeeded", c.vol, c.off, c.n)
		}

		if err := m.CopyIn(c.vol, bytes.NewReader(p.data[0]), c.off, int64(c.n), discard); err == nil {
			t.Fatalf("CopyIn(%d, %d, %d) succeeded", c.vol, c.off, c.n)
		}
	}

	if err := m.Split(0, size, nil, discard); err != nil {
		t.Fatalf("empty Split at the end: %v", err)
	}

	stop := errors.New("stop")
	if err := m.Split(0, 0, p.data[0], func(int, int64, []byte) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("Split did not pass the writer's error on: %v", err)
	}

	if _, err := m.Open(0, nil, nil); err == nil {
		t.Fatal("Open without stores succeeded")
	}
}

func TestParseMappingRejectsBrokenMappings(t *testing.T) {
	_, m, err := resolveSet(fixture(t, "several-files-rar420-rar4"), rand.New(rand.NewPCG(1, 1)))
	if err != nil {
		t.Fatal(err)
	}

	good, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}

	edits := map[string]func(m *Mapping){
		"version":                   func(m *Mapping) { m.Version++ },
		"format":                    func(m *Mapping) { m.Format = 9 },
		"no volumes":                func(m *Mapping) { m.Volumes = nil },
		"volume number":             func(m *Mapping) { m.Volumes[1].Number = 5 },
		"volume size":               func(m *Mapping) { m.Volumes[1].Size++ },
		"sidecar size":              func(m *Mapping) { m.Volumes[0].SidecarSize++ },
		"segment gap":               func(m *Mapping) { m.Volumes[0].Segments[1].Off++ },
		"segment overlap":           func(m *Mapping) { m.Volumes[0].Segments[0].Len++ },
		"payload target moved":      func(m *Mapping) { m.Volumes[0].Segments[1].Target++ },
		"payload file swapped":      func(m *Mapping) { m.Volumes[0].Segments[1].File = len(m.Files) - 1 },
		"payload file out of range": func(m *Mapping) { m.Volumes[0].Segments[1].File = len(m.Files) },
		"payload to sidecar":        func(m *Mapping) { m.Volumes[0].Segments[1].File = Sidecar },
		"sidecar target moved":      func(m *Mapping) { m.Volumes[1].Segments[0].Target++ },
		"extent dropped":            func(m *Mapping) { m.Files[0].Extents = m.Files[0].Extents[1:] },
		"extent moved":              func(m *Mapping) { m.Files[0].Extents[0].VolOff++ },
		"file size":                 func(m *Mapping) { m.Files[0].Size-- },
		"file grown":                func(m *Mapping) { m.Files[0].Size++ },
		"file name repeated":        func(m *Mapping) { m.Files[1].Name = m.Files[0].Name },
		"file name empty":           func(m *Mapping) { m.Files[1].Name = "" },
		"crc dropped":               func(m *Mapping) { m.Files[0].HasCRC32 = false },
		"staged in a full mapping":  func(m *Mapping) { m.Volumes[0].State = VolumeStaged },
		"incomplete file":           func(m *Mapping) { m.Files[0].Complete = false },
		"dir named like a file":     func(m *Mapping) { m.Dirs = append(m.Dirs, m.Files[0].Name) },
	}

	for name, edit := range edits {
		broken, err := ParseMapping(good)
		if err != nil {
			t.Fatal(err)
		}

		edit(broken)

		data, err := json.Marshal(broken)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := ParseMapping(data); !errors.Is(err, ErrBadMapping) {
			t.Fatalf("%s: ParseMapping = %v, want ErrBadMapping", name, err)
		}
	}

	if _, err := ParseMapping([]byte("{")); !errors.Is(err, ErrBadMapping) {
		t.Fatalf("ParseMapping(broken JSON) = %v", err)
	}
}

// TestPartialFlow walks the path of a set with unreadable volumes: map
// what is known, download the rest as ordinary volume files, then, when
// every header can be read, resolve fully and copy the staged volumes in.
func TestPartialFlow(t *testing.T) {
	for _, name := range eligibleFixtures(t) {
		vols := fixture(t, name)
		p := mustParseSet(t, vols)

		_, full, err := resolveSet(vols, rand.New(rand.NewPCG(3, 3)))
		if err != nil {
			t.Fatal(err)
		}

		want := newStores(full)
		for vol, data := range p.data {
			if err := full.Split(vol, 0, data, want.write(vol)); err != nil {
				t.Fatal(err)
			}
		}

		// Every way of leaving volumes out, for small sets; a sample
		// for larger ones.
		rng := rand.New(rand.NewPCG(5, uint64(len(name))))
		count := len(p.vols)

		for trial := range min(1<<count, 64) {
			mask := uint64(trial)
			if count > 6 {
				mask = rng.Uint64()
			}

			l := NewLayout()

			for n, v := range p.vols {
				if mask>>n&1 == 1 {
					if err := l.Add(v); err != nil {
						t.Fatal(err)
					}
				}
			}

			if l.Len() == 0 {
				continue
			}

			part, err := l.ResolvePartial()
			if err != nil {
				t.Fatalf("%s mask %b: %v", name, mask, err)
			}

			if err := full.Extends(part); err != nil {
				t.Fatalf("%s mask %b: %v", name, mask, err)
			}

			// Download under the partial mapping. Files are keyed by
			// name, as indexes differ between the two mappings.
			got := newStores(full)
			staged := map[int]bool{}

			for vol, data := range p.data {
				if vol >= len(part.Volumes) || part.Volumes[vol].State != VolumeMapped {
					staged[vol] = true
					continue
				}

				err := part.Split(vol, 0, data, func(file int, at int64, b []byte) error {
					if file != Sidecar {
						file = full.FileIndex(part.Files[file].Name)
					}

					return got.write(vol)(file, at, b)
				})
				if err != nil {
					t.Fatal(err)
				}
			}

			// After repair the staged volumes are whole files: copy in.
			for vol := range staged {
				if err := full.CopyIn(vol, bytes.NewReader(p.data[vol]), 0, int64(len(p.data[vol])), got.write(vol)); err != nil {
					t.Fatal(err)
				}
			}

			if !got.equal(want) {
				t.Fatalf("%s mask %b: files built through the partial mapping differ", name, mask)
			}
		}
	}
}

// TestPartialMapsAroundOneGap pins the rule the partial mapping exists
// for: with a single unreadable volume in a one-file set, every other
// volume is still written directly.
func TestPartialMapsAroundOneGap(t *testing.T) {
	for _, name := range []string{"one-file-rar420-rar4", "one-file-rar700-rar5", "recovery-record-rar624-rar5"} {
		p := mustParseSet(t, fixture(t, name))

		for gap := range p.vols {
			if len(p.vols) == 1 {
				continue
			}

			l := NewLayout()

			for n, v := range p.vols {
				if n != gap {
					if err := l.Add(v); err != nil {
						t.Fatal(err)
					}
				}
			}

			m, err := l.ResolvePartial()
			if err != nil {
				t.Fatal(err)
			}

			for n, vm := range m.Volumes {
				want := VolumeMapped
				if n == gap {
					want = VolumeMissing
				}

				if vm.State != want {
					t.Fatalf("%s gap %d: volume %d state %d, want %d", name, gap, n, vm.State, want)
				}
			}

			if m.Files[0].Complete || !m.Partial {
				t.Fatalf("%s gap %d: file complete %v, partial %v", name, gap, m.Files[0].Complete, m.Partial)
			}
		}

		// Two gaps strand the volumes between them, unless the gaps
		// touch.
		if len(p.vols) >= 5 {
			l := NewLayout()

			for n, v := range p.vols {
				if n != 1 && n != 3 {
					if err := l.Add(v); err != nil {
						t.Fatal(err)
					}
				}
			}

			m, err := l.ResolvePartial()
			if err != nil {
				t.Fatal(err)
			}

			states := []VolumeState{}
			for _, vm := range m.Volumes {
				states = append(states, vm.State)
			}

			want := []VolumeState{VolumeMapped, VolumeMissing, VolumeStaged, VolumeMissing}
			if !slices.Equal(states[:4], want) || slices.Contains(states[4:], VolumeStaged) {
				t.Fatalf("%s gaps 1 and 3: states %v", name, states)
			}
		}
	}
}

// endsInFirstVolume returns the first volume of a one-file fixture with
// the file's size set to the size of the part that volume holds, while
// the part still says that the file continues in the next volume: the
// last part of the file is then an empty one there. No RAR program used
// for the fixtures writes that, but headers can say it.
func endsInFirstVolume(t testing.TB, name string) []byte {
	t.Helper()

	p := mustParseSet(t, fixture(t, name))
	fb := p.vols[0].Files[0]
	vol := slices.Clone(p.data[0])

	if !fb.SplitAfter || fb.SplitBefore || fb.PackedSize < 1<<7 || fb.PackedSize >= 1<<14 || fb.UnpackedSize < 1<<7 || fb.UnpackedSize >= 1<<14 {
		t.Fatalf("%s: first part of %d bytes of a file of %d is not one this helper can edit", name, fb.PackedSize, fb.UnpackedSize)
	}

	if p.vols[0].Format == FormatRAR4 {
		binary.LittleEndian.PutUint32(vol[fb.HeaderOff+11:], uint32(fb.PackedSize))
	} else {
		// Both sizes take two bytes as RAR 5 writes numbers.
		at := unpacked5(vol, fb.HeaderOff)
		vol[at], vol[at+1] = byte(fb.PackedSize)|0x80, byte(fb.PackedSize>>7)
	}

	return seal(vol)
}

// TestPartialLayoutWithoutTheLastPartOfACoveredFile lays out a set in
// which the known parts of a file hold all its bytes, but the part that
// ends it, and carries the CRC32 of the whole file, is in a volume not
// known. There is no valid mapping to make of that, complete without a
// CRC32, so the set is not eligible until that volume is known.
func TestPartialLayoutWithoutTheLastPartOfACoveredFile(t *testing.T) {
	for _, name := range []string{"one-file-rar420-rar4", "one-file-rar700-rar5"} {
		p := mustParseSet(t, fixture(t, name))
		vol := endsInFirstVolume(t, name)

		first, err := Parse(bytes.NewReader(vol), int64(len(vol)))
		if err != nil || !first.Eligible() {
			t.Fatalf("%s: edited first volume: %v", name, err)
		}

		size := first.Files[0].UnpackedSize
		if size != first.Files[0].PackedSize || !first.Files[0].SplitAfter {
			t.Fatalf("%s: edited first volume holds %+v", name, first.Files[0])
		}

		refused := func(l *Layout, what string) {
			t.Helper()

			_, err := l.ResolvePartial()
			if !errors.Is(err, ErrNotEligible) || errors.Is(err, ErrBadMapping) || !strings.Contains(err.Error(), "CRC32") {
				t.Fatalf("%s, %s: ResolvePartial = %v, want ErrNotEligible over the missing CRC32", name, what, err)
			}
		}

		l := NewLayout()
		if err := l.Add(first); err != nil {
			t.Fatal(err)
		}

		refused(l, "first volume alone")

		// A later part that reaches neither end of the file changes
		// nothing.
		middle := *p.vols[2]
		middle.Files = slices.Clone(middle.Files)
		middle.Files[0].UnpackedSize = size

		if err := l.Add(&middle); err != nil {
			t.Fatal(err)
		}

		refused(l, "first and third volume")

		// With the empty last part known, the file has its CRC32 and
		// the set resolves.
		last := *p.vols[len(p.vols)-1]
		last.Number = 1
		last.Files = slices.Clone(last.Files)
		last.Files[0].UnpackedSize, last.Files[0].PackedSize = size, 0
		last.Meta = []Range{{Len: last.Size}}

		for _, partial := range []bool{true, false} {
			l = NewLayout()

			for _, v := range []*Volume{first, &last} {
				if err := l.Add(v); err != nil {
					t.Fatal(err)
				}
			}

			resolve := l.Resolve
			if partial {
				resolve = l.ResolvePartial
			}

			m, err := resolve()
			if err != nil {
				t.Fatalf("%s, with the empty last part (partial %v): %v", name, partial, err)
			}

			if f := m.Files[0]; !f.Complete || !f.HasCRC32 || f.CRC32 != last.Files[0].CRC32 || f.Size != size {
				t.Fatalf("%s, with the empty last part (partial %v): file %+v", name, partial, f)
			}
		}
	}
}

func TestFragments(t *testing.T) {
	fr := &Fragments{}
	fr.Add(0, []byte("abcd"))
	fr.Add(4, []byte("efgh"))
	fr.Add(20, []byte("xyz"))
	fr.Add(-1, []byte("ignored"))

	buf := make([]byte, 6)
	if n, err := fr.ReadAt(buf, 1); err != nil || string(buf[:n]) != "bcdefg" {
		t.Fatalf("ReadAt across fragments = %q, %v", buf[:n], err)
	}

	if _, err := fr.ReadAt(buf, 5); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ReadAt into a hole = %v, want ErrUnavailable", err)
	}

	if n, err := fr.ReadAt(buf[:3], 20); err != nil || string(buf[:n]) != "xyz" {
		t.Fatalf("ReadAt of the last fragment = %q, %v", buf[:n], err)
	}
}

func TestLimits(t *testing.T) {
	p := mustParseSet(t, fixture(t, "one-file-rar700-rar5"))

	if _, err := Parse(bytes.NewReader(p.data[0]), MaxVolumeSize+1); !errors.Is(err, ErrNotEligible) {
		t.Fatalf("Parse of an oversized volume = %v", err)
	}

	v := *p.vols[1]
	v.Number = MaxVolumes

	if err := NewLayout().Add(&v); !errors.Is(err, ErrNotEligible) {
		t.Fatalf("adding volume number %d = %v", v.Number, err)
	}

	if err := NewLayout().Add(nil); !errors.Is(err, ErrNotEligible) {
		t.Fatalf("adding a nil volume = %v", err)
	}

	names := slices.Sorted(maps.Keys(fixture(t, "one-file-rar700-rar5")))
	if len(names) != len(p.vols) {
		t.Fatalf("fixture has %d files for %d volumes", len(names), len(p.vols))
	}
}

// TestConcurrentSplit writes every volume from its own goroutines, as the
// engine's workers do. A mapping is read-only once resolved, so this must
// be free of data races and give the same files.
func TestConcurrentSplit(t *testing.T) {
	p, m, err := resolveSet(fixture(t, "several-files-rar700-rar5"), rand.New(rand.NewPCG(1, 1)))
	if err != nil {
		t.Fatal(err)
	}

	want := newStores(m)
	for vol, data := range p.data {
		if err := m.Split(vol, 0, data, want.write(vol)); err != nil {
			t.Fatal(err)
		}
	}

	got := newStores(m)
	errs := make(chan error)
	workers := 0

	for vol, data := range p.data {
		for _, a := range articles(int64(len(data)), 100, rand.New(rand.NewPCG(uint64(vol), 2))) {
			workers++

			go func() {
				errs <- m.Split(vol, a.Off, data[a.Off:a.End()], got.write(vol))
			}()
		}
	}

	for range workers {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}

	if !got.equal(want) {
		t.Fatal("files written concurrently differ")
	}
}

// TestMarkedNamesAreLeft parses two stored archives rar wrote under the
// POSIX locale, so that the bytes of their names over 0x7f are stored as
// private use characters. The extractor puts such bytes back, and a set
// with such a name is left to it: the RAR 4 one for a Unicode name
// longer than its plain name, the RAR 5 one for the marker rar puts in.
func TestMarkedNamesAreLeft(t *testing.T) {
	for _, name := range []string{"posix-r4.rar", "posix-r5.rar"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "rardecode", "testdata", "names", name))
		if err != nil {
			t.Fatal(err)
		}

		v, err := ParseHead(data, int64(len(data)))
		if err != nil {
			t.Fatalf("%s: ParseHead: %v", name, err)
		}

		if v.Eligible() {
			t.Fatalf("%s: eligible, with files %+v", name, v.Files)
		}

		if reason := v.Reason().Error(); !strings.Contains(reason, "file name") {
			t.Fatalf("%s: refused for %q, want it refused for a file name", name, reason)
		}
	}
}
