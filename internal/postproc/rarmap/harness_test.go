package rarmap

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/nwaples/rardecode/v2"
)

// memStore is a fixed-size in-memory Store.
type memStore []byte

func (m memStore) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off > int64(len(m)) {
		return 0, io.EOF
	}

	n := copy(p, m[off:])
	if n < len(p) {
		return n, io.EOF
	}

	return n, nil
}

func (m memStore) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 || off+int64(len(p)) > int64(len(m)) {
		return 0, fmt.Errorf("write %d+%d past the end of a %d byte store", off, len(p), len(m))
	}

	return copy(m[off:], p), nil
}

// extracted is what the reference extractor made of a set.
type extracted struct {
	files map[string][]byte
	dirs  []string
}

// reference extracts a set with rardecode, the library the agent's
// extractor is built on. first names the first volume in vols.
func reference(vols map[string][]byte, first string) (*extracted, error) {
	fsys := fstest.MapFS{}
	for name, data := range vols {
		fsys[name] = &fstest.MapFile{Data: data}
	}

	rc, err := rardecode.OpenReader(first, rardecode.FileSystem(fsys))
	if err != nil {
		return nil, err
	}

	defer func() { _ = rc.Close() }()

	out := &extracted{files: map[string][]byte{}}

	for {
		h, err := rc.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}

		if err != nil {
			return nil, err
		}

		if h.IsDir {
			out.dirs = append(out.dirs, h.Name)
			continue
		}

		if !h.Mode().IsRegular() || h.LinkType != rardecode.LinkTypeNone {
			return nil, fmt.Errorf("%s is not a regular file", h.Name)
		}

		data, err := io.ReadAll(rc)
		if err != nil {
			return nil, err
		}

		if _, dup := out.files[h.Name]; dup {
			return nil, fmt.Errorf("%s appears twice", h.Name)
		}

		out.files[h.Name] = data
	}
}

// parsed is a set parsed volume by volume.
type parsed struct {
	names []string // volume file names by volume number
	vols  []*Volume
	data  [][]byte
}

// parseSet parses every volume of a set and orders them by number. It
// returns ErrNotEligible wrapped if any volume is not eligible.
func parseSet(vols map[string][]byte) (*parsed, error) {
	p := &parsed{
		names: make([]string, len(vols)),
		vols:  make([]*Volume, len(vols)),
		data:  make([][]byte, len(vols)),
	}

	for name, data := range vols {
		v, err := Parse(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}

		if !v.Eligible() {
			return nil, fmt.Errorf("%s: %w", name, v.Reason())
		}

		if v.Number >= len(vols) || p.vols[v.Number] != nil {
			return nil, fmt.Errorf("%s: %w: volume number %d of %d", name, ErrNotEligible, v.Number, len(vols))
		}

		p.names[v.Number], p.vols[v.Number], p.data[v.Number] = name, v, data
	}

	return p, nil
}

// resolveSet parses a set and resolves its layout, adding volumes in a
// random order.
func resolveSet(vols map[string][]byte, rng *rand.Rand) (*parsed, *Mapping, error) {
	p, err := parseSet(vols)
	if err != nil {
		return nil, nil, err
	}

	l := NewLayout()

	for _, i := range rng.Perm(len(p.vols)) {
		if l.Complete() {
			return nil, nil, errors.New("layout complete before every volume was added")
		}

		if err := l.Add(p.vols[i]); err != nil {
			return nil, nil, err
		}
	}

	if !l.Complete() {
		return nil, nil, fmt.Errorf("%w: layout not complete, missing %v", ErrNotEligible, l.Missing())
	}

	m, err := l.Resolve()

	return p, m, err
}

// stores holds the in-memory final files and sidecars of a mapping.
type stores struct {
	files    []Store
	sidecars []Store
}

func newStores(m *Mapping) *stores {
	s := &stores{}

	for _, f := range m.Files {
		s.files = append(s.files, make(memStore, f.Size))
	}

	for _, vm := range m.Volumes {
		s.sidecars = append(s.sidecars, make(memStore, vm.SidecarSize))
	}

	return s
}

func (s *stores) write(vol int) WriteFunc {
	return func(file int, at int64, p []byte) error {
		st := s.sidecars[vol]
		if file != Sidecar {
			st = s.files[file]
		}

		_, err := st.WriteAt(p, at)

		return err
	}
}

func (s *stores) equal(o *stores) bool {
	return reflect.DeepEqual(s.files, o.files) && reflect.DeepEqual(s.sidecars, o.sidecars)
}

// articles cuts [0, size) into pieces of random sizes around mean and
// returns them in a random order, as a downloader would see them.
func articles(size int64, mean int, rng *rand.Rand) []Range {
	var out []Range

	for off := int64(0); off < size; {
		n := min(int64(1+rng.IntN(2*mean)), size-off)
		out = append(out, Range{Off: off, Len: n})
		off += n
	}

	rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })

	return out
}

// checkSet proves an eligible set: the files rebuilt purely through the
// mapping equal the reference extraction and want (when given), the
// header CRCs match, and virtual volumes read and write as the real ones.
//
// rardecodeFails names a set rardecode is known not to read, so only the
// originals stand as the reference.
func checkSet(t *testing.T, vols map[string][]byte, want map[string][]byte, seed uint64, rardecodeFails bool) (*Mapping, *stores) {
	t.Helper()

	rng := rand.New(rand.NewPCG(seed, 11))

	p, m, err := resolveSet(vols, rng)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}

	ref, err := reference(vols, p.names[0])
	if (err != nil) != rardecodeFails {
		t.Fatalf("reference extraction: %v (expected to fail: %v)", err, rardecodeFails)
	}

	if rardecodeFails {
		if want == nil {
			t.Fatal("no reference at all for this set")
		}

		ref = &extracted{files: want, dirs: m.Dirs}
	}

	// Rebuild through Split, article by article, out of order, keeping a
	// tally of the CRC of every piece written to a final file.
	st := newStores(m)
	tallies := make([]*Tally, len(m.Files))

	for i := range tallies {
		tallies[i] = m.NewTally(i)

		if damaged, complete := tallies[i].Check(); complete != (m.Files[i].Size == 0) || damaged != nil {
			t.Fatalf("empty tally of %q: damaged %v, complete %v", m.Files[i].Name, damaged, complete)
		}
	}

	for _, vol := range rng.Perm(len(p.data)) {
		mean := 1 + rng.IntN(max(1, len(p.data[vol])/3))

		for _, a := range articles(int64(len(p.data[vol])), mean, rng) {
			err := m.Split(vol, a.Off, p.data[vol][a.Off:a.End()], func(file int, at int64, b []byte) error {
				if file != Sidecar {
					tallies[file].Add(at, int64(len(b)), crc32.ChecksumIEEE(b))
				}

				return st.write(vol)(file, at, b)
			})
			if err != nil {
				t.Fatalf("split volume %d at %d: %v", vol, a.Off, err)
			}
		}
	}

	for i, tally := range tallies {
		if damaged, complete := tally.Check(); !complete || damaged != nil {
			t.Fatalf("tally of %q: damaged %v, complete %v; want nil, true", m.Files[i].Name, damaged, complete)
		}

		if len(tally.pieces) != len(m.Files[i].Extents) {
			t.Fatalf("tally of %q kept %d pieces for %d extents", m.Files[i].Name, len(tally.pieces), len(m.Files[i].Extents))
		}
	}

	if len(m.Files) != len(ref.files) {
		t.Fatalf("got %d files, reference has %d", len(m.Files), len(ref.files))
	}

	for i, f := range m.Files {
		got := []byte(st.files[i].(memStore))

		refData, ok := ref.files[f.Name]
		if !ok {
			t.Fatalf("file %q is not in the reference extraction", f.Name)
		}

		if sha256.Sum256(got) != sha256.Sum256(refData) {
			t.Fatalf("file %q differs from the reference extraction", f.Name)
		}

		if want != nil {
			w, ok := want[f.Name]
			if !ok || !bytes.Equal(got, w) {
				t.Fatalf("file %q differs from the original (known: %v)", f.Name, ok)
			}
		}

		if f.Size > 0 && (!f.HasCRC32 || crc32.ChecksumIEEE(got) != f.CRC32) {
			t.Fatalf("file %q: header CRC %08x (present %v), data CRC %08x", f.Name, f.CRC32, f.HasCRC32, crc32.ChecksumIEEE(got))
		}

		damaged, err := m.CheckFile(i, st.files[i])
		if err != nil || damaged != nil {
			t.Fatalf("CheckFile(%q) = %v, %v; want nil, nil", f.Name, damaged, err)
		}
	}

	if want != nil && len(want) != len(m.Files) {
		t.Fatalf("got %d files, want %d", len(m.Files), len(want))
	}

	gotDirs, refDirs := slices.Clone(m.Dirs), slices.Clone(ref.dirs)
	sort.Strings(gotDirs)
	sort.Strings(refDirs)

	if !slices.Equal(gotDirs, refDirs) {
		t.Fatalf("dirs = %q, reference has %q", gotDirs, refDirs)
	}

	checkVirtual(t, p, m, st, rng)
	checkCheckpoint(t, m)
	checkHeads(t, p)
	checkPartial(t, p, m, rng)
	checkCorruption(t, m, st, rng)

	return m, st
}

// checkVirtual proves virtual volumes equal the real volumes for reads,
// and that writes through them round-trip.
func checkVirtual(t *testing.T, p *parsed, m *Mapping, st *stores, rng *rand.Rand) {
	t.Helper()

	blank := newStores(m)

	for vol, data := range p.data {
		vv, err := m.Open(vol, st.sidecars[vol], st.files)
		if err != nil {
			t.Fatalf("open virtual volume %d: %v", vol, err)
		}

		if vv.Size() != int64(len(data)) {
			t.Fatalf("virtual volume %d: size %d, want %d", vol, vv.Size(), len(data))
		}

		whole, err := io.ReadAll(io.NewSectionReader(vv, 0, vv.Size()))
		if err != nil || !bytes.Equal(whole, data) {
			t.Fatalf("virtual volume %d differs from the real volume (err %v)", vol, err)
		}

		for range 50 {
			off := rng.Int64N(int64(len(data)) + 1)
			n := rng.IntN(len(data) + 8)
			buf := make([]byte, n)
			got, err := vv.ReadAt(buf, off)
			wantN := min(n, len(data)-int(off))

			if got != wantN || !bytes.Equal(buf[:got], data[off:int(off)+got]) {
				t.Fatalf("virtual volume %d: ReadAt(%d, %d) = %d bytes, want %d equal to the volume", vol, n, off, got, wantN)
			}

			if (err == nil) != (wantN == n) || (err != nil && !errors.Is(err, io.EOF)) {
				t.Fatalf("virtual volume %d: ReadAt(%d, %d) error %v", vol, n, off, err)
			}
		}

		// Writing the volume's bytes through a virtual volume over blank
		// stores must rebuild exactly what Split built.
		bv, err := m.Open(vol, blank.sidecars[vol], blank.files)
		if err != nil {
			t.Fatalf("open blank virtual volume %d: %v", vol, err)
		}

		for _, a := range articles(int64(len(data)), 1+len(data)/4, rng) {
			if n, err := bv.WriteAt(data[a.Off:a.End()], a.Off); err != nil || int64(n) != a.Len {
				t.Fatalf("virtual volume %d: WriteAt(%d, %d) = %d, %v", vol, a.Len, a.Off, n, err)
			}
		}

		if _, err := bv.WriteAt([]byte{0}, int64(len(data))); err == nil {
			t.Fatalf("virtual volume %d: write past the end succeeded", vol)
		}
	}

	if !blank.equal(st) {
		t.Fatal("stores written through virtual volumes differ from stores written through Split")
	}

	// A repaired slice written through the virtual volume must read back
	// and leave every other byte of the set alone.
	vol := rng.IntN(len(p.data))
	data := p.data[vol]
	off := rng.IntN(len(data))
	patch := make([]byte, 1+rng.IntN(len(data)-off))

	for i := range patch {
		patch[i] = byte(rng.Uint32())
	}

	bv, err := m.Open(vol, blank.sidecars[vol], blank.files)
	if err != nil {
		t.Fatalf("open virtual volume %d: %v", vol, err)
	}

	if _, err := bv.WriteAt(patch, int64(off)); err != nil {
		t.Fatalf("patch virtual volume %d: %v", vol, err)
	}

	for v, orig := range p.data {
		want := orig
		if v == vol {
			want = slices.Concat(orig[:off], patch, orig[off+len(patch):])
		}

		vv, err := m.Open(v, blank.sidecars[v], blank.files)
		if err != nil {
			t.Fatalf("open virtual volume %d: %v", v, err)
		}

		got, err := io.ReadAll(io.NewSectionReader(vv, 0, vv.Size()))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("after patching volume %d, volume %d reads wrong (err %v)", vol, v, err)
		}
	}
}

// checkCheckpoint proves a mapping survives its JSON form.
func checkCheckpoint(t *testing.T, m *Mapping) {
	t.Helper()

	data, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal mapping: %v", err)
	}

	back, err := ParseMapping(data)
	if err != nil {
		t.Fatalf("parse stored mapping: %v", err)
	}

	again, err := json.Marshal(back)
	if err != nil || !bytes.Equal(data, again) {
		t.Fatalf("mapping changed through its JSON form (err %v)", err)
	}
}

// checkHeads proves that parsing from pieces, asking for more as needed,
// gives the same volume as parsing the whole file, and counts how many
// separate ranges that took.
func checkHeads(t *testing.T, p *parsed) {
	t.Helper()

	for vol, data := range p.data {
		const article = 64

		fr := &Fragments{}
		fr.Add(0, data[:min(article, len(data))])

		for rounds := 0; ; rounds++ {
			v, err := Parse(fr, int64(len(data)))
			if err == nil {
				if !reflect.DeepEqual(v, p.vols[vol]) {
					t.Fatalf("volume %d parsed from pieces differs from the whole", vol)
				}

				break
			}

			var need *NeedError
			if !errors.As(err, &need) || !errors.Is(err, ErrNeedMore) {
				t.Fatalf("volume %d from pieces: %v", vol, err)
			}

			if need.Len <= 0 || need.Off < 0 || need.Off+need.Len > int64(len(data)) || rounds > 4*MaxBlocks {
				t.Fatalf("volume %d: bad request %+v after %d rounds", vol, need, rounds)
			}

			// Hand over the article-sized pieces holding the range, as a
			// downloader fetching those articles would.
			for start := need.Off / article * article; start < need.Off+need.Len; start += article {
				fr.Add(start, data[start:min(start+article, int64(len(data)))])
			}
		}
	}
}

// checkPartial proves partial resolution: with some volumes unknown, what
// is mapped agrees with the full mapping.
func checkPartial(t *testing.T, p *parsed, full *Mapping, rng *rand.Rand) {
	t.Helper()

	for range 8 {
		l := NewLayout()
		known := 0

		for _, v := range p.vols {
			if rng.IntN(4) != 0 {
				known++

				if err := l.Add(v); err != nil {
					t.Fatalf("add volume %d: %v", v.Number, err)
				}
			}
		}

		if known == 0 {
			continue
		}

		part, err := l.ResolvePartial()
		if err != nil {
			t.Fatalf("partial resolve with %d of %d volumes (missing %v): %v", known, len(p.vols), l.Missing(), err)
		}

		if err := full.Extends(part); err != nil {
			t.Fatalf("full mapping does not extend the partial one (missing %v): %v", l.Missing(), err)
		}

		checkCheckpoint(t, part)

		for n, vm := range part.Volumes {
			if (vm.State == VolumeMissing) == l.Has(n) {
				t.Fatalf("partial volume %d: state %d, known %v", n, vm.State, l.Has(n))
			}
		}

		// With every volume before the first gap known, those volumes
		// must all be mapped: nothing before the gap depends on it.
		for n := 0; n < len(part.Volumes) && l.Has(n); n++ {
			if part.Volumes[n].State != VolumeMapped {
				t.Fatalf("partial volume %d comes before any gap but is not mapped", n)
			}
		}
	}
}

// checkCorruption proves CheckFile names the damaged volume.
func checkCorruption(t *testing.T, m *Mapping, st *stores, rng *rand.Rand) {
	t.Helper()

	for i, f := range m.Files {
		if f.Size == 0 {
			continue
		}

		data := slices.Clone([]byte(st.files[i].(memStore)))
		at := rng.Int64N(f.Size)
		data[at] ^= 0x40

		var want int

		for _, e := range f.Extents {
			if at >= e.FileOff && at < e.FileOff+e.Len {
				want = e.Volume
			}
		}

		damaged, err := m.CheckFile(i, memStore(data))
		if err != nil || !slices.Contains(damaged, want) {
			t.Fatalf("CheckFile(%q) with byte %d flipped = %v, %v; want volume %d", f.Name, at, damaged, err, want)
		}

		if f.Extents[len(f.Extents)-1].Volume != want && len(damaged) != 1 {
			t.Fatalf("CheckFile(%q) = %v, want only volume %d", f.Name, damaged, want)
		}

		// The tally, fed the same damaged bytes, must say the same.
		tally := m.NewTally(i)
		for _, e := range f.Extents {
			for _, a := range articles(e.Len, 1+int(e.Len/2), rng) {
				tally.Add(e.FileOff+a.Off, a.Len, crc32.ChecksumIEEE(data[e.FileOff+a.Off:e.FileOff+a.End()]))
			}
		}

		if got, complete := tally.Check(); !complete || !slices.Equal(got, damaged) {
			t.Fatalf("tally of damaged %q = %v, complete %v; CheckFile says %v", f.Name, got, complete, damaged)
		}

		// Writing a piece twice spoils it.
		tally.Add(at, 1, 0)

		if _, complete := tally.Check(); complete {
			t.Fatalf("tally of %q still complete after an overlapping piece", f.Name)
		}
	}
}

// mustNotResolve proves a set is refused as a whole.
func mustNotResolve(t *testing.T, vols map[string][]byte) error {
	t.Helper()

	_, _, err := resolveSet(vols, rand.New(rand.NewPCG(1, 2)))
	if err == nil {
		t.Fatal("set resolved, want not eligible")
	}

	if !errors.Is(err, ErrNotEligible) && !errors.Is(err, ErrNotRAR) {
		t.Fatalf("set refused with %v, want ErrNotEligible", err)
	}

	return err
}

func describe(m *Mapping) string {
	var b strings.Builder

	fmt.Fprintf(&b, "%v, %d volumes, %d files, %d dirs", m.Format, len(m.Volumes), len(m.Files), len(m.Dirs))

	var side int64
	for _, vm := range m.Volumes {
		side += vm.SidecarSize
	}

	fmt.Fprintf(&b, ", %d sidecar bytes", side)

	return b.String()
}
