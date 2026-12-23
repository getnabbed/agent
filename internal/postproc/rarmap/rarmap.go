// Package rarmap maps the bytes of a multi-volume RAR set of stored
// (uncompressed) files onto the files the set holds, so a downloader can
// write each payload byte once, straight to its place in the final file,
// instead of writing volumes and extracting them afterwards.
//
// It has three parts:
//
//   - Parse reads the block headers of one RAR 4 (1.5 to 4.x format) or
//     RAR 5 volume and reports every file block and every non-payload byte
//     range. It checks every header CRC and refuses, with ErrNotEligible,
//     anything it does not fully understand.
//   - Layout collects the volumes of one set, in any order, and resolves
//     them into a Mapping: a total, non-overlapping map from volume byte
//     ranges to final file byte ranges, plus the non-payload ranges that
//     go to a small sidecar per volume.
//   - VirtualVolume presents a volume's exact original bytes over its
//     sidecar and the mapped ranges of the final files, for PAR2
//     verification and repair, and Mapping.Split routes a decoded article
//     to the sidecar and the final files.
//
// The header reader is written from the public format descriptions (the
// RAR 4.20 technical note and the RAR 5.0 archive format page). It never
// decompresses or decrypts anything.
package rarmap

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// Format is the archive format of a volume.
type Format uint8

const (
	// FormatRAR4 is the RAR 1.5 to 4.x archive format.
	FormatRAR4 Format = 4
	// FormatRAR5 is the RAR 5.0 archive format, also written by RAR 7.
	FormatRAR5 Format = 5
)

// String implements fmt.Stringer.
func (f Format) String() string {
	switch f {
	case FormatRAR4:
		return "rar4"
	case FormatRAR5:
		return "rar5"
	}

	return fmt.Sprintf("format(%d)", uint8(f))
}

var (
	// ErrNotRAR reports bytes that do not start with a RAR signature.
	ErrNotRAR = errors.New("not a rar volume")

	// ErrNotEligible reports a volume or set that cannot be laid out
	// directly and must take the ordinary path: write the volumes, then
	// extract them. The wrapping error says why.
	ErrNotEligible = errors.New("rar set not eligible for direct layout")

	// ErrNeedMore reports that parsing needs bytes that are not available
	// yet. The error is a *NeedError naming the range.
	ErrNeedMore = errors.New("more volume bytes needed")

	// ErrUnavailable is returned by a reader given to Parse for a range it
	// does not hold yet. Parse turns it into a *NeedError.
	ErrUnavailable = errors.New("volume bytes not available")
)

// NeedError names the volume byte range Parse needs next. It matches
// ErrNeedMore.
type NeedError struct {
	Off int64
	Len int64
}

// Error implements error.
func (e *NeedError) Error() string {
	return fmt.Sprintf("%v: %d bytes at offset %d", ErrNeedMore, e.Len, e.Off)
}

// Is reports whether target is ErrNeedMore.
func (e *NeedError) Is(target error) bool { return target == ErrNeedMore }

// Limits on what one volume may hold. A volume past any of them is not
// eligible, which bounds the memory a hostile volume can claim.
const (
	// MaxVolumeSize bounds the size of one volume.
	MaxVolumeSize = 1 << 46
	// MaxFileSize bounds the unpacked size of one file.
	MaxFileSize = 1 << 50
	// MaxBlocks bounds the blocks of one volume.
	MaxBlocks = 1024
	// MaxNameLen bounds a file name, in bytes.
	MaxNameLen = 2048
	// maxHeader5 bounds a RAR 5 block header. The format allows 2 MiB;
	// with names bounded, nothing real comes near 64 KiB.
	maxHeader5 = 1 << 16
)

// Range is a byte range of a volume.
type Range struct {
	Off int64 `json:"off"`
	Len int64 `json:"len"`
}

// End returns the offset one past the range.
func (r Range) End() int64 { return r.Off + r.Len }

// FileBlock is one file header of a volume, with the place of its data.
// A file split across volumes has one block in each.
type FileBlock struct {
	// Name is the file's path in the archive, with forward slashes. It
	// is untrusted: sanitise it before it names anything on disk.
	Name string
	// Dir marks a directory entry, which has no data.
	Dir bool
	// Stored reports that the data is not compressed.
	Stored bool
	// Encrypted reports that the data is encrypted.
	Encrypted bool
	// Solid reports that the block depends on earlier files' data.
	Solid bool
	// SplitBefore reports that the file continues from the volume before.
	SplitBefore bool
	// SplitAfter reports that the file continues in the next volume.
	SplitAfter bool
	// UnpackedSize is the size of the whole file once extracted.
	UnpackedSize int64
	// PackedSize is the size of the block's data in this volume.
	PackedSize int64
	// DataOff is the offset in the volume where the data starts.
	DataOff int64
	// HeaderOff is the offset in the volume of the block's header.
	HeaderOff int64
	// CRC32 is the checksum the header carries, when HasCRC32 is set. For
	// a block with SplitAfter it covers this volume's part of the data;
	// otherwise it covers the whole unpacked file.
	CRC32    uint32
	HasCRC32 bool
	// BLAKE2 is the BLAKE2sp hash a RAR 5 header may carry, with the same
	// coverage rule as CRC32.
	BLAKE2    [32]byte
	HasBLAKE2 bool
}

// Volume is what the headers of one RAR volume say.
type Volume struct {
	// Format is the archive format.
	Format Format
	// Size is the volume's total size in bytes.
	Size int64
	// Number is the volume's place in its set, from 0.
	Number int
	// Multi reports that the archive is a multi-volume set.
	Multi bool
	// Last reports that no volume follows this one.
	Last bool
	// Files lists the file blocks in volume order.
	Files []FileBlock
	// Meta lists every byte range that is not file data: signature,
	// headers, service blocks such as comments and recovery records, and
	// the end of archive block. With the file data ranges it covers the
	// volume exactly once. It is complete only when Parse returned no
	// error.
	Meta []Range

	reason error
	parsed bool
	first4 bool // RAR 4 archive header carries the first volume flag
}

// Eligible reports whether the volume was read to its end and everything
// in it can be laid out directly: only stored, unencrypted, non-solid
// regular files and directories, every header CRC good, and every byte
// accounted for.
func (v *Volume) Eligible() bool { return v != nil && v.parsed && v.reason == nil }

// Reason returns why the volume is not eligible, wrapping ErrNotEligible,
// or nil if it is eligible. A volume Parse could not finish reading
// reports that.
func (v *Volume) Reason() error {
	switch {
	case v == nil:
		return fmt.Errorf("%w: no volume", ErrNotEligible)
	case v.reason != nil:
		return v.reason
	case !v.parsed:
		return fmt.Errorf("%w: headers not read to the end of the volume", ErrNotEligible)
	}

	return nil
}

// disqualify records the first reason the volume is not eligible while
// parsing goes on, for a block whose framing is still understood.
func (v *Volume) disqualify(format string, args ...any) {
	if v.reason == nil {
		v.reason = notEligible(format, args...)
	}
}

func notEligible(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrNotEligible}, args...)...)
}

var (
	sig4 = []byte("Rar!\x1a\x07\x00")
	sig5 = []byte("Rar!\x1a\x07\x01\x00")
)

// Parse reads the block headers of the volume r of the given total size.
// It reads only headers, never file data, so r needs to hold only those
// ranges: a reader that returns an error matching ErrUnavailable, or runs
// out before size, makes Parse return a *NeedError naming the range it
// wants next. Calling Parse again once that range is there continues the
// work; parsing is cheap enough to restart from the top.
//
// The result is:
//
//   - nil and ErrNotRAR if r does not start with a RAR signature;
//   - a volume and a nil error if every block was read through to the end
//     of the volume. Volume.Eligible then says whether it can be laid out
//     directly, and Volume.Reason why not;
//   - a partial volume and a *NeedError if more bytes are needed;
//   - a partial volume and an error wrapping ErrNotEligible if the headers
//     cannot be followed: encrypted headers, a bad header CRC, an unknown
//     block, sizes that do not fit the volume;
//   - a partial volume and r's own error if reading failed.
func Parse(r io.ReaderAt, size int64) (*Volume, error) {
	if size < int64(len(sig4)) {
		return nil, ErrNotRAR
	}

	s := &source{r: r, size: size}

	head, err := s.read(0, min(size, int64(len(sig5))))
	if err != nil {
		return nil, err
	}

	v := &Volume{Size: size}

	switch {
	case hasPrefix(head, sig5):
		v.Format = FormatRAR5
		err = parse5(s, v)
	case hasPrefix(head, sig4):
		v.Format = FormatRAR4
		err = parse4(s, v)
	default:
		return nil, ErrNotRAR
	}

	if err != nil {
		if errors.Is(err, ErrNotEligible) && v.reason == nil {
			v.reason = err
		}

		return v, err
	}

	v.parsed = true

	return v, nil
}

// ParseHead is Parse over the first bytes of a volume, as the first
// article of a post carries them.
func ParseHead(head []byte, size int64) (*Volume, error) {
	return Parse(&Fragments{frags: []fragment{{off: 0, data: head}}}, size)
}

func hasPrefix(b, prefix []byte) bool {
	return len(b) >= len(prefix) && string(b[:len(prefix)]) == string(prefix)
}

// source reads header bytes of a volume with bounds and turns missing
// bytes into NeedError.
type source struct {
	r    io.ReaderAt
	size int64
}

// read returns exactly n bytes at off. A range past the volume's end is
// not eligible: the headers claim more than the volume holds.
func (s *source) read(off, n int64) ([]byte, error) {
	if off < 0 || n < 0 || off > s.size || n > s.size-off {
		return nil, notEligible("header at offset %d runs past the end of the volume", off)
	}

	if s.size > MaxVolumeSize {
		return nil, notEligible("volume larger than %d bytes", int64(MaxVolumeSize))
	}

	buf := make([]byte, n)

	got, err := s.r.ReadAt(buf, off)
	if int64(got) == n {
		return buf, nil
	}

	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, ErrUnavailable) {
		return nil, &NeedError{Off: off, Len: n}
	}

	return nil, fmt.Errorf("read volume header at offset %d: %w", off, err)
}

// addMeta appends a non-payload range, merging it into the one before
// when they touch.
func (v *Volume) addMeta(off, n int64) {
	if n == 0 {
		return
	}

	if k := len(v.Meta); k > 0 && v.Meta[k-1].End() == off {
		v.Meta[k-1].Len += n
		return
	}

	v.Meta = append(v.Meta, Range{Off: off, Len: n})
}

// checkName applies the rules shared by both formats to a decoded name.
func checkName(v *Volume, name string) {
	switch {
	case name == "":
		v.disqualify("empty file name")
	case len(name) > MaxNameLen:
		v.disqualify("file name longer than %d bytes", MaxNameLen)
	case !utf8.ValidString(name):
		v.disqualify("file name is not valid UTF-8")
	case containsNUL(name):
		v.disqualify("file name holds a NUL byte")
	case strings.ContainsRune(name, '\uFFFE'):
		// rar marks so a name whose bytes it stored as private use
		// characters for want of a UTF-8 locale. The extractor puts the
		// bytes back (internal/rardecode, names.go); this reader leaves
		// the set to it instead of doing the same.
		v.disqualify("file name holds bytes rar could not convert")
	}
}

func containsNUL(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == 0 {
			return true
		}
	}

	return false
}

// Fragments is an io.ReaderAt over the pieces of a volume held so far,
// such as its first and last articles. Reading a range that is not fully
// covered fails with ErrUnavailable, which makes Parse ask for it.
type Fragments struct {
	frags []fragment
}

type fragment struct {
	off  int64
	data []byte
}

// Add records data as the volume's bytes at off. It keeps data, which the
// caller must not change afterwards.
func (f *Fragments) Add(off int64, data []byte) {
	if len(data) > 0 && off >= 0 {
		f.frags = append(f.frags, fragment{off: off, data: data})
	}
}

// ReadAt implements io.ReaderAt.
func (f *Fragments) ReadAt(p []byte, off int64) (int, error) {
	n := 0

	for n < len(p) {
		at := off + int64(n)
		found := false

		for _, fr := range f.frags {
			if at >= fr.off && at < fr.off+int64(len(fr.data)) {
				n += copy(p[n:], fr.data[at-fr.off:])
				found = true

				break
			}
		}

		if !found {
			return n, ErrUnavailable
		}
	}

	return n, nil
}
