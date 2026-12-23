package rarmap

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
)

// MappingVersion is the version of the Mapping format. A stored mapping
// of another version must be thrown away and the set downloaded the
// ordinary way.
const MappingVersion = 1

// Sidecar is the Segment.File value of a range that is not payload and
// lives in the volume's sidecar.
const Sidecar = -1

// ErrBadMapping reports a mapping that breaks its own rules, such as one
// loaded from a damaged checkpoint.
var ErrBadMapping = errors.New("invalid rar mapping")

// VolumeState says how a volume of a mapping is stored.
type VolumeState uint8

const (
	// VolumeMissing is a volume whose headers are not known. It is
	// downloaded as an ordinary volume file.
	VolumeMissing VolumeState = iota
	// VolumeStaged is a volume whose headers are known but whose place
	// in the final files is not determined yet. It is downloaded as an
	// ordinary volume file.
	VolumeStaged
	// VolumeMapped is a volume whose every byte has a place: payload in
	// the final files, the rest in the sidecar.
	VolumeMapped
)

// Mapping is the resolved layout of a set: where every byte of every
// mapped volume lives. It holds only exported plain fields, so it can be
// stored as JSON in a checkpoint; load it back with ParseMapping.
type Mapping struct {
	Version int    `json:"version"`
	Format  Format `json:"format"`
	// Partial marks a mapping made by Layout.ResolvePartial: some volumes
	// are staged or missing and some files incomplete.
	Partial bool `json:"partial,omitempty"`
	// Files lists the files of the set in archive order.
	Files []File `json:"files"`
	// Dirs lists the directory entries of the set.
	Dirs []string `json:"dirs,omitempty"`
	// Volumes lists the volumes by number.
	Volumes []VolumeMap `json:"volumes"`
}

// File is one file of the set.
type File struct {
	// Name is the file's path in the archive, with forward slashes. It
	// is untrusted: sanitise it before it names anything on disk.
	Name string `json:"name"`
	// Size is the file's size.
	Size int64 `json:"size"`
	// CRC32 is the IEEE CRC32 of the whole file, when HasCRC32 is set. A
	// complete file of non-zero size always has one.
	CRC32    uint32 `json:"crc32,omitempty"`
	HasCRC32 bool   `json:"has_crc32,omitempty"`
	// Complete reports that Extents cover the whole file.
	Complete bool `json:"complete,omitempty"`
	// Extents lists the file's parts in mapped volumes, by file offset.
	Extents []Extent `json:"extents,omitempty"`
}

// Extent is one contiguous part of a file inside one volume.
type Extent struct {
	Volume  int   `json:"volume"`
	VolOff  int64 `json:"vol_off"`
	FileOff int64 `json:"file_off"`
	Len     int64 `json:"len"`
	// CRC32 is the IEEE CRC32 of just this part, when HasCRC32 is set.
	// RAR records it for every part but a file's last.
	CRC32    uint32 `json:"crc32,omitempty"`
	HasCRC32 bool   `json:"has_crc32,omitempty"`
}

// VolumeMap is the layout of one volume.
type VolumeMap struct {
	Number int         `json:"number"`
	State  VolumeState `json:"state"`
	// Size is the volume's size, zero for a missing volume.
	Size int64 `json:"size"`
	// SidecarSize is the total of the volume's non-payload ranges, which
	// is the size of its sidecar.
	SidecarSize int64 `json:"sidecar_size"`
	// Segments cover a mapped volume from start to end, in order.
	Segments []Segment `json:"segments,omitempty"`
}

// Segment is a byte range of a volume and where it lives.
type Segment struct {
	Off int64 `json:"off"`
	Len int64 `json:"len"`
	// File indexes Mapping.Files, or is Sidecar.
	File int `json:"file"`
	// Target is the offset in the file or the sidecar.
	Target int64 `json:"target"`
}

// ParseMapping loads a mapping stored as JSON and validates it.
func ParseMapping(data []byte) (*Mapping, error) {
	m := &Mapping{}
	if err := json.Unmarshal(data, m); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadMapping, err)
	}

	if err := m.Validate(); err != nil {
		return nil, err
	}

	return m, nil
}

func badMapping(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrBadMapping}, args...)...)
}

// Validate checks every rule a mapping must keep, without trusting how
// it was made: the segments of each mapped volume cover it exactly once,
// sidecar ranges are packed in order, every payload segment lies inside
// its file, no two payload segments share a file byte, the extents of a
// file are exactly its payload segments, and a complete file is covered
// from its first byte to its last.
func (m *Mapping) Validate() error {
	switch {
	case m.Version != MappingVersion:
		return badMapping("version %d, want %d", m.Version, MappingVersion)
	case m.Format != FormatRAR4 && m.Format != FormatRAR5:
		return badMapping("format %d", m.Format)
	case len(m.Volumes) == 0 || len(m.Volumes) > MaxVolumes:
		return badMapping("%d volumes", len(m.Volumes))
	case len(m.Files)+len(m.Dirs) > MaxSetBlocks:
		return badMapping("%d files and directories", len(m.Files)+len(m.Dirs))
	}

	names := map[string]bool{}

	for _, name := range m.Dirs {
		if name == "" || names[name] {
			return badMapping("directory name %q empty or repeated", name)
		}

		names[name] = true
	}

	payload := 0

	for n := range m.Volumes {
		k, err := m.validateVolume(n)
		if err != nil {
			return err
		}

		payload += k
	}

	extents := 0

	for i := range m.Files {
		f := &m.Files[i]
		if f.Name == "" || names[f.Name] {
			return badMapping("file name %q empty or repeated", f.Name)
		}

		names[f.Name] = true

		if err := m.validateFile(i); err != nil {
			return err
		}

		extents += len(f.Extents)
	}

	// Every extent matched a payload segment of its own, so equal counts
	// mean the two views are the same set.
	if extents != payload {
		return badMapping("%d extents for %d payload segments", extents, payload)
	}

	return nil
}

// validateVolume checks one volume and returns its payload segments.
func (m *Mapping) validateVolume(n int) (payload int, err error) {
	vm := &m.Volumes[n]

	switch {
	case vm.Number != n:
		return 0, badMapping("volume %d is numbered %d", n, vm.Number)
	case vm.State > VolumeMapped:
		return 0, badMapping("volume %d: state %d", n, vm.State)
	case vm.State != VolumeMapped && !m.Partial:
		return 0, badMapping("volume %d is not mapped in a complete mapping", n)
	case vm.State != VolumeMapped && (len(vm.Segments) != 0 || vm.SidecarSize != 0):
		return 0, badMapping("volume %d is not mapped but has segments", n)
	case vm.Size < 0 || vm.Size > MaxVolumeSize || len(vm.Segments) > 2*MaxBlocks+1:
		return 0, badMapping("volume %d: size %d, %d segments", n, vm.Size, len(vm.Segments))
	case vm.State != VolumeMapped:
		return 0, nil
	}

	var at, side int64

	for _, s := range vm.Segments {
		if s.Off != at || s.Len <= 0 || s.Len > vm.Size-at {
			return 0, badMapping("volume %d: segment at %d does not follow the one before", n, s.Off)
		}

		at += s.Len

		switch {
		case s.File == Sidecar:
			if s.Target != side {
				return 0, badMapping("volume %d: sidecar range at %d out of order", n, s.Off)
			}

			side += s.Len
		case s.File < 0 || s.File >= len(m.Files):
			return 0, badMapping("volume %d: segment at %d names file %d", n, s.Off, s.File)
		default:
			if f := &m.Files[s.File]; s.Target < 0 || s.Target > f.Size || s.Len > f.Size-s.Target {
				return 0, badMapping("volume %d: segment at %d lies outside %q", n, s.Off, f.Name)
			}

			payload++
		}
	}

	if at != vm.Size || side != vm.SidecarSize {
		return 0, badMapping("volume %d: segments cover %d of %d bytes, sidecar %d of %d",
			n, at, vm.Size, side, vm.SidecarSize)
	}

	return payload, nil
}

func (m *Mapping) validateFile(i int) error {
	f := &m.Files[i]
	if f.Size < 0 || f.Size > MaxFileSize {
		return badMapping("%q: size %d", f.Name, f.Size)
	}

	var at int64

	for _, e := range f.Extents {
		if e.FileOff < at || e.Len <= 0 || e.FileOff > f.Size || e.Len > f.Size-e.FileOff {
			return badMapping("%q: extent at %d overlaps or lies outside the file", f.Name, e.FileOff)
		}

		at = e.FileOff + e.Len

		if e.Volume < 0 || e.Volume >= len(m.Volumes) {
			return badMapping("%q: extent in volume %d", f.Name, e.Volume)
		}

		vm := &m.Volumes[e.Volume]

		k := vm.find(e.VolOff)
		if k < 0 || vm.Segments[k] != (Segment{Off: e.VolOff, Len: e.Len, File: i, Target: e.FileOff}) {
			return badMapping("%q: extent at %d has no matching segment in volume %d", f.Name, e.FileOff, e.Volume)
		}
	}

	if f.Complete != covered(f) {
		return badMapping("%q: complete flag %v disagrees with its extents", f.Name, f.Complete)
	}

	if !m.Partial && !f.Complete {
		return badMapping("%q is incomplete in a complete mapping", f.Name)
	}

	if f.Complete && f.Size > 0 && !f.HasCRC32 {
		return badMapping("%q has no CRC32", f.Name)
	}

	return nil
}

// find returns the index of the segment holding off, or -1.
func (vm *VolumeMap) find(off int64) int {
	k := sort.Search(len(vm.Segments), func(i int) bool {
		return vm.Segments[i].Off+vm.Segments[i].Len > off
	})
	if k == len(vm.Segments) || vm.Segments[k].Off > off {
		return -1
	}

	return k
}

// volume returns the mapped volume number vol.
func (m *Mapping) volume(vol int) (*VolumeMap, error) {
	if vol < 0 || vol >= len(m.Volumes) {
		return nil, fmt.Errorf("rar mapping has no volume %d", vol)
	}

	vm := &m.Volumes[vol]
	if vm.State != VolumeMapped {
		return nil, fmt.Errorf("rar volume %d is not mapped", vol)
	}

	return vm, nil
}

// each calls fn for every piece of the volume range [off, off+n), in
// order: the file (or Sidecar), the offset there, and the piece's bounds
// relative to off.
func (vm *VolumeMap) each(off, n int64, fn func(file int, at, lo, hi int64) error) error {
	if off < 0 || n < 0 || off > vm.Size || n > vm.Size-off {
		return fmt.Errorf("range %d+%d lies outside rar volume %d of %d bytes", off, n, vm.Number, vm.Size)
	}

	if n == 0 {
		return nil
	}

	var done int64

	for k := vm.find(off); done < n; k++ {
		s := vm.Segments[k]
		skip := off + done - s.Off
		take := min(s.Len-skip, n-done)

		if err := fn(s.File, s.Target+skip, done, done+take); err != nil {
			return err
		}

		done += take
	}

	return nil
}

// WriteFunc writes p at offset at of a final file, named by its index in
// Mapping.Files, or of the volume's sidecar when file is Sidecar.
type WriteFunc func(file int, at int64, p []byte) error

// Split routes data, the bytes of volume vol starting at off, such as one
// decoded article, to where they live: it calls write once for each piece,
// in order. The volume must be mapped.
func (m *Mapping) Split(vol int, off int64, data []byte, write WriteFunc) error {
	vm, err := m.volume(vol)
	if err != nil {
		return err
	}

	return vm.each(off, int64(len(data)), func(file int, at, lo, hi int64) error {
		return write(file, at, data[lo:hi])
	})
}

// copyBuffer is the read size of CopyIn.
const copyBuffer = 1 << 20

// CopyIn moves the range [off, off+n) of the mapped volume vol from src,
// an ordinary volume file, to where it lives, through write. It serves a
// volume that was staged as a file and is mapped now: after repair, or
// for the articles that arrived before the layout was complete. To stop
// a long copy, return an error from write.
//
// src must hold the whole range. If it gives out part of the way, the
// bytes it did return are still put in their place, and the error says
// where it stopped: io.ErrUnexpectedEOF when src simply ends early.
func (m *Mapping) CopyIn(vol int, src io.ReaderAt, off, n int64, write WriteFunc) error {
	vm, err := m.volume(vol)
	if err != nil {
		return err
	}

	if off < 0 || n < 0 || off > vm.Size || n > vm.Size-off {
		return fmt.Errorf("range %d+%d lies outside rar volume %d of %d bytes", off, n, vol, vm.Size)
	}

	buf := make([]byte, min(n, copyBuffer))

	for n > 0 {
		p := buf[:min(n, int64(len(buf)))]

		// An io.ReaderAt may return bytes together with an error, and
		// io.EOF together with the last bytes of its source. So the count
		// decides: the bytes read are routed first, and only a short read
		// is a failure.
		got, readErr := src.ReadAt(p, off)

		if err := m.Split(vol, off, p[:got], write); err != nil {
			return err
		}

		off += int64(got)
		n -= int64(got)

		if got == len(p) {
			continue
		}

		if readErr == nil || errors.Is(readErr, io.EOF) {
			readErr = io.ErrUnexpectedEOF
		}

		return fmt.Errorf("read staged rar volume %d at %d: %w", vol, off, readErr)
	}

	return nil
}

// FileIndex returns the index in Files of the file called name, or -1.
func (m *Mapping) FileIndex(name string) int {
	for i := range m.Files {
		if m.Files[i].Name == name {
			return i
		}
	}

	return -1
}

// Extends checks that m, the mapping of the whole set, keeps everything
// the partial mapping prev promised: every volume prev mapped is mapped
// the same way, byte for byte, into files of the same name and size.
// Bytes already written under prev are then where m wants them. File
// indexes may differ between the two; match files by name.
//
// A failure means the set does not hold together and what was written
// under prev cannot be trusted: fail the job and download the set again
// the ordinary way.
func (m *Mapping) Extends(prev *Mapping) error {
	if m.Format != prev.Format || len(m.Volumes) < len(prev.Volumes) {
		return notEligible("the full set disagrees with what was known before")
	}

	for n := range prev.Volumes {
		was, now := &prev.Volumes[n], &m.Volumes[n]
		if was.State != VolumeMapped {
			continue
		}

		if now.State != VolumeMapped || now.Size != was.Size || len(now.Segments) != len(was.Segments) {
			return notEligible("volume %d changed once the whole set was known", n)
		}

		for k, a := range was.Segments {
			b := now.Segments[k]
			same := a.Off == b.Off && a.Len == b.Len && a.Target == b.Target && (a.File == Sidecar) == (b.File == Sidecar)

			if same && a.File != Sidecar {
				fa, fb := &prev.Files[a.File], &m.Files[b.File]
				same = fa.Name == fb.Name && fa.Size == fb.Size
			}

			if !same {
				return notEligible("volume %d changed once the whole set was known", n)
			}
		}
	}

	return nil
}
