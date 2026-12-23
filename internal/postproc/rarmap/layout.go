package rarmap

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

const (
	// MaxVolumes bounds the volumes of one set.
	MaxVolumes = 10000
	// MaxSetBlocks bounds the file blocks of one set.
	MaxSetBlocks = 16384
)

// Layout collects the volumes of one RAR set as their headers become
// known, in any order, and resolves them into a Mapping.
//
// A set is eligible when every volume is, the volumes agree with each
// other, and every file's parts add up: a file continued into the next
// volume is continued there under the same name and size, parts appear
// in order with no gap, and the stored parts of a file total exactly its
// unpacked size. A set may hold any number of files and directories.
// Files and directories must have distinct names, and nothing may lie
// inside a path that is a file. Names are told apart byte for byte, as
// the parser returns them: two that differ only in case are two names.
//
// A Layout is not safe for concurrent use.
type Layout struct {
	format Format
	vols   map[int]*Volume
	blocks int
	hi     int // highest volume number added, -1 for none
	end    int // number of the set's last volume, -1 while unknown
	err    error
}

// NewLayout returns an empty layout.
func NewLayout() *Layout {
	return &Layout{vols: map[int]*Volume{}, hi: -1, end: -1}
}

// Add records the volume v. It fails, wrapping ErrNotEligible, if v is
// not eligible or does not fit the volumes already added, and the layout
// then stays failed: the set takes the ordinary path. Adding the same
// volume again is harmless.
func (l *Layout) Add(v *Volume) error {
	if l.err != nil {
		return l.err
	}

	l.err = l.add(v)

	return l.err
}

func (l *Layout) add(v *Volume) error {
	if !v.Eligible() {
		return v.Reason()
	}

	if v.Number < 0 || v.Number >= MaxVolumes {
		return notEligible("volume number %d", v.Number)
	}

	if prev, ok := l.vols[v.Number]; ok {
		if !sameVolume(prev, v) {
			return notEligible("two different volumes claim number %d", v.Number)
		}

		return nil
	}

	if len(l.vols) > 0 && v.Format != l.format {
		return notEligible("volumes of different formats in one set")
	}

	if l.blocks+len(v.Files) > MaxSetBlocks {
		return notEligible("more than %d file blocks in the set", MaxSetBlocks)
	}

	switch {
	case l.end >= 0 && (v.Last || v.Number > l.end):
		return notEligible("volume %d follows the last volume, %d", v.Number, l.end)
	case v.Last && v.Number < l.hi:
		return notEligible("volume %d follows the last volume, %d", l.hi, v.Number)
	}

	if v.Last {
		l.end = v.Number
	}

	l.format = v.Format
	l.blocks += len(v.Files)
	l.hi = max(l.hi, v.Number)
	l.vols[v.Number] = v

	return nil
}

func sameVolume(a, b *Volume) bool {
	return a.Format == b.Format && a.Size == b.Size && a.Multi == b.Multi && a.Last == b.Last &&
		slices.Equal(a.Files, b.Files) && slices.Equal(a.Meta, b.Meta)
}

// Err returns the error that made the layout fail, or nil.
func (l *Layout) Err() error { return l.err }

// Len returns the number of volumes added.
func (l *Layout) Len() int { return len(l.vols) }

// Has reports whether volume number n has been added.
func (l *Layout) Has(n int) bool { return l.vols[n] != nil }

// Complete reports whether every volume of the set has been added: the
// last volume is known and so is every number below it.
func (l *Layout) Complete() bool {
	return l.err == nil && l.end >= 0 && len(l.vols) == l.end+1
}

// Missing lists the volume numbers below the highest one added that have
// not been added. More volumes may follow the highest unless it is the
// set's last, which Complete accounts for.
func (l *Layout) Missing() []int {
	var out []int

	for n := range l.hi {
		if l.vols[n] == nil {
			out = append(out, n)
		}
	}

	return out
}

// Resolve builds the mapping of a complete set. It fails, wrapping
// ErrNotEligible, if the set is not complete or its volumes do not add up.
func (l *Layout) Resolve() (*Mapping, error) {
	if l.err != nil {
		return nil, l.err
	}

	if !l.Complete() {
		return nil, notEligible("not every volume is known")
	}

	return l.resolve(false)
}

// ResolvePartial builds a mapping from the volumes known so far, for a
// set some of whose volumes cannot be read yet, such as one whose first
// article is missing until PAR2 repair.
//
// It maps what the known headers determine without guessing. A file's
// parts are placed from its start as far as the volumes are known in
// unbroken order, and from its end backwards likewise, since a stored
// file's parts must total its size. A known volume holding a part that
// neither rule reaches is marked VolumeStaged, and an unknown volume
// VolumeMissing: both are downloaded as ordinary volume files. Once they
// can be read, add them, call Resolve, check the result with
// Mapping.Extends, and copy their payload in with Mapping.CopyIn.
//
// One thing the known headers can leave open is a file's CRC32, which the
// part that ends the file carries. If the known parts hold every byte of
// a file while that part is in an unknown volume, the set is not eligible
// until the volume is known.
func (l *Layout) ResolvePartial() (*Mapping, error) {
	if l.err != nil {
		return nil, l.err
	}

	if len(l.vols) == 0 {
		return nil, notEligible("no volume is known")
	}

	return l.resolve(true)
}

// chain is the run of one file's parts through consecutive known volumes.
type chain struct {
	name     string
	size     int64
	crc      uint32
	hasCRC   bool
	parts    []part
	total    int64 // bytes in parts
	anchored bool  // the run starts at the file's first byte
	ended    bool  // the run reaches the file's last byte
}

type part struct {
	vol   int
	block int
}

func (l *Layout) resolve(partial bool) (*Mapping, error) {
	var (
		chains []*chain
		open   *chain
		dirs   []string
	)

	for n := 0; n <= l.hi; n++ {
		v := l.vols[n]
		if v == nil {
			open = nil
			continue
		}

		for i := range v.Files {
			fb := &v.Files[i]
			first, last := i == 0, i == len(v.Files)-1

			switch {
			case fb.SplitBefore && !first:
				return nil, notEligible("volume %d: %q continues from the volume before but is not its first file", n, fb.Name)
			case fb.SplitAfter && !last:
				return nil, notEligible("volume %d: %q continues in the next volume but is not its last file", n, fb.Name)
			case fb.SplitAfter && v.Last:
				return nil, notEligible("volume %d: %q continues past the last volume", n, fb.Name)
			case fb.SplitBefore && n == 0:
				return nil, notEligible("volume 0: %q continues from a volume before the first", fb.Name)
			case open != nil && (!first || !fb.SplitBefore):
				return nil, notEligible("volume %d: %q is not continued", n, open.name)
			case open == nil && fb.SplitBefore && l.vols[n-1] != nil:
				return nil, notEligible("volume %d: %q continues a file volume %d did not leave open", n, fb.Name, n-1)
			}

			if fb.Dir {
				dirs = append(dirs, fb.Name)
				continue
			}

			if open == nil {
				open = &chain{name: fb.Name, size: fb.UnpackedSize, anchored: !fb.SplitBefore}
				chains = append(chains, open)
			} else if open.name != fb.Name || open.size != fb.UnpackedSize {
				return nil, notEligible("volume %d: %q (%d bytes) continues %q (%d bytes)",
					n, fb.Name, fb.UnpackedSize, open.name, open.size)
			}

			open.parts = append(open.parts, part{vol: n, block: i})
			open.total += fb.PackedSize

			if open.total > open.size {
				return nil, notEligible("%q: parts total more than its %d bytes", open.name, open.size)
			}

			if !fb.SplitAfter {
				open.ended = true
				open.crc, open.hasCRC = fb.CRC32, fb.HasCRC32
				open = nil
			}
		}

		if len(v.Files) == 0 && open != nil {
			return nil, notEligible("volume %d: %q is not continued", n, open.name)
		}
	}

	return l.build(chains, dirs, partial)
}

// build turns the chains into a mapping.
func (l *Layout) build(chains []*chain, dirs []string, partial bool) (*Mapping, error) {
	if err := checkNames(chains, dirs); err != nil {
		return nil, err
	}

	m := &Mapping{Version: MappingVersion, Format: l.format, Partial: partial, Dirs: dirs}
	index := map[string]int{}

	// placed[vol][block] is the file and file offset of a placed block.
	type place struct {
		file int
		off  int64
		ok   bool
	}

	placed := map[part]place{}

	// tails[i] records that file i's last part has been seen.
	var tails []bool

	for _, c := range chains {
		if c.anchored && c.ended && c.total != c.size {
			return nil, notEligible("%q: parts total %d bytes, file is %d bytes", c.name, c.total, c.size)
		}

		if c.ended && c.size > 0 && !c.hasCRC {
			return nil, notEligible("%q carries no CRC32 to check the result against", c.name)
		}

		if c.ended && c.size == 0 && c.hasCRC && c.crc != 0 {
			return nil, notEligible("%q is empty but carries CRC32 %08x", c.name, c.crc)
		}

		fi, seen := index[c.name]

		// In a partial mapping one file may show as several runs: its
		// head, its tail, and runs between unknown volumes. Anything
		// else sharing a name is two files.
		switch {
		case !seen:
			fi = len(m.Files)
			index[c.name] = fi
			m.Files = append(m.Files, File{Name: c.name, Size: c.size})
			tails = append(tails, false)
		case !partial || c.anchored || tails[fi] || m.Files[fi].Size != c.size:
			return nil, notEligible("two files named %q", c.name)
		}

		f := &m.Files[fi]

		if c.ended {
			f.CRC32, f.HasCRC32 = c.crc, c.hasCRC
			tails[fi] = true
		}

		// A run from the file's start is placed forwards, a run to its
		// end backwards. A run with neither end is left unplaced.
		var off int64

		switch {
		case c.anchored:
		case c.ended:
			off = c.size - c.total
		default:
			continue
		}

		if len(f.Extents) > 0 && lastEnd(f) > off {
			return nil, notEligible("%q: head and tail overlap", c.name)
		}

		for _, p := range c.parts {
			fb := &l.vols[p.vol].Files[p.block]
			placed[p] = place{file: fi, off: off, ok: true}

			if fb.PackedSize > 0 {
				e := Extent{Volume: p.vol, VolOff: fb.DataOff, FileOff: off, Len: fb.PackedSize}
				if fb.SplitAfter {
					e.CRC32, e.HasCRC32 = fb.CRC32, fb.HasCRC32
				}

				f.Extents = append(f.Extents, e)
			}

			off += fb.PackedSize
		}
	}

	m.Volumes = make([]VolumeMap, l.hi+1)

	for n := range m.Volumes {
		vm := &m.Volumes[n]
		vm.Number = n

		v := l.vols[n]
		if v == nil {
			continue
		}

		vm.Size = v.Size
		vm.State = VolumeMapped

		for i := range v.Files {
			if !v.Files[i].Dir && !placed[part{vol: n, block: i}].ok {
				vm.State = VolumeStaged
			}
		}

		if vm.State != VolumeMapped {
			continue
		}

		var at int64

		for i := range v.Files {
			fb := &v.Files[i]
			if fb.PackedSize == 0 {
				continue
			}

			vm.addSidecar(at, fb.DataOff-at)

			p := placed[part{vol: n, block: i}]
			vm.Segments = append(vm.Segments, Segment{Off: fb.DataOff, Len: fb.PackedSize, File: p.file, Target: p.off})
			at = fb.DataOff + fb.PackedSize
		}

		vm.addSidecar(at, v.Size-at)

		var meta int64
		for _, r := range v.Meta {
			meta += r.Len
		}

		if meta != vm.SidecarSize {
			return nil, notEligible("volume %d: %d non-payload bytes, headers account for %d", n, vm.SidecarSize, meta)
		}
	}

	// An extent in a staged volume is not written directly, so it does
	// not belong to the mapping until the volume is added for real.
	for i := range m.Files {
		f := &m.Files[i]
		f.Extents = slices.DeleteFunc(f.Extents, func(e Extent) bool {
			return m.Volumes[e.Volume].State != VolumeMapped
		})
		f.Complete = covered(f)

		// The part that ends a file carries its CRC32. Parts that hold
		// every byte of the file and still say it continues leave it
		// complete with nothing to check it against, until the volume it
		// continues in is known.
		if f.Complete && f.Size > 0 && !f.HasCRC32 {
			return nil, notEligible("%q: its parts hold all its bytes, but the last, which carries its CRC32, is in a volume not known yet", f.Name)
		}
	}

	if err := m.Validate(); err != nil {
		return nil, err
	}

	return m, nil
}

// checkNames refuses a set whose entries cannot all exist side by side:
// a directory entry that appears twice, a file and a directory under one
// name, and an entry inside a path that is a file. Mapping.Validate
// refuses the first two as well, but a set that holds them is not a
// broken mapping, it is a set for the ordinary path.
//
// Two files under one name are left to build, which has to tell them
// from the runs of one file in a partial mapping.
func checkNames(chains []*chain, dirs []string) error {
	isDir := make(map[string]bool, len(chains)+len(dirs))

	for _, c := range chains {
		isDir[c.name] = false
	}

	for _, name := range dirs {
		dir, seen := isDir[name]

		switch {
		case seen && dir:
			return notEligible("two directories named %q", name)
		case seen:
			return notEligible("a file and a directory are both named %q", name)
		}

		isDir[name] = true
	}

	// In path order whatever lies inside a path follows it directly, so
	// looking at each name's successor finds every entry inside a file.
	names := slices.SortedFunc(maps.Keys(isDir), pathOrder)

	for i := 1; i < len(names); i++ {
		if outer, inner := names[i-1], names[i]; !isDir[outer] && inside(inner, outer) {
			return notEligible("%q lies inside %q, which is a file", inner, outer)
		}
	}

	return nil
}

// inside reports whether name is a path below outer.
func inside(name, outer string) bool {
	return len(name) > len(outer) && name[len(outer)] == '/' && strings.HasPrefix(name, outer)
}

// pathOrder orders names byte by byte, but with the separator before
// every other byte, which puts the names inside a path right after it:
// "a", "a/b", "a/b/c", "a.b", where plain byte order has "a.b" second.
func pathOrder(a, b string) int {
	for i := range min(len(a), len(b)) {
		switch {
		case a[i] == b[i]:
		case a[i] == '/':
			return -1
		case b[i] == '/':
			return 1
		default:
			return cmp.Compare(a[i], b[i])
		}
	}

	return cmp.Compare(len(a), len(b))
}

func lastEnd(f *File) int64 {
	e := f.Extents[len(f.Extents)-1]

	return e.FileOff + e.Len
}

// covered reports whether the extents tile the whole file.
func covered(f *File) bool {
	var at int64

	for _, e := range f.Extents {
		if e.FileOff != at {
			return false
		}

		at += e.Len
	}

	return at == f.Size
}

func (vm *VolumeMap) addSidecar(off, n int64) {
	if n <= 0 {
		return
	}

	vm.Segments = append(vm.Segments, Segment{Off: off, Len: n, File: Sidecar, Target: vm.SidecarSize})
	vm.SidecarSize += n
}

// String describes the layout for logs.
func (l *Layout) String() string {
	return fmt.Sprintf("rar layout: %d volumes known, highest %d, last %d", len(l.vols), l.hi, l.end)
}
