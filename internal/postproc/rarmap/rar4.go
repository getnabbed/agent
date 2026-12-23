package rarmap

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"strings"
	"unicode/utf16"
)

// RAR 4 block types, from the RAR 4.20 technical note. The end of archive
// block (0x7b) is not in the note; RAR 3.0 and later write one at the end
// of every volume.
const (
	block4Main    = 0x73
	block4File    = 0x74
	block4Service = 0x7a
	block4End     = 0x7b
)

// RAR 4 header flags.
const (
	flag4AddSize = 0x8000

	main4Volume    = 0x0001
	main4Comment   = 0x0002
	main4Lock      = 0x0004
	main4Solid     = 0x0008
	main4NewNaming = 0x0010
	main4Auth      = 0x0020
	main4Recovery  = 0x0040
	main4Encrypted = 0x0080
	main4First     = 0x0100
	main4Known     = main4Volume | main4Lock | main4Solid | main4NewNaming | main4Recovery | main4First

	file4SplitBefore = 0x0001
	file4SplitAfter  = 0x0002
	file4Encrypted   = 0x0004
	file4Comment     = 0x0008
	file4Solid       = 0x0010
	file4DictMask    = 0x00e0
	file4Large       = 0x0100
	file4Unicode     = 0x0200
	file4Salt        = 0x0400
	file4Version     = 0x0800
	file4ExtTime     = 0x1000
	file4Known       = 0x1fff | flag4AddSize

	end4NextVolume = 0x0001
	end4DataCRC    = 0x0002
	end4RevSpace   = 0x0004
	end4VolNumber  = 0x0008
	end4Skip       = 0x4000
	end4Known      = end4NextVolume | end4DataCRC | end4RevSpace | end4VolNumber | end4Skip
)

const (
	// base4 is the size of the fields every RAR 4 block starts with.
	base4 = 7
	// main4Size is the size of the archive header without the old style
	// comment, which this reader does not accept.
	main4Size = 13
	// file4Fixed is the size of a file header up to and including ATTR.
	file4Fixed = 32
	// method4Store is the METHOD byte of a stored file.
	method4Store = 0x30
	// host4Unix is the HOST_OS byte of an archive made on Unix, where
	// ATTR holds the file's st_mode.
	host4Unix = 3
)

// header4 is one RAR 4 block header, CRC checked.
type header4 struct {
	off   int64
	typ   byte
	flags uint16
	data  []byte // the whole header, from HEAD_CRC
}

// read4 reads and checks the block header at off.
func read4(s *source, off int64) (*header4, error) {
	base, err := s.read(off, base4)
	if err != nil {
		return nil, err
	}

	h := &header4{off: off, typ: base[2], flags: binary.LittleEndian.Uint16(base[3:])}

	size := int64(binary.LittleEndian.Uint16(base[5:]))
	if size < base4 {
		return nil, notEligible("block at offset %d has header size %d", off, size)
	}

	h.data, err = s.read(off, size)
	if err != nil {
		return nil, err
	}

	if uint16(crc32.ChecksumIEEE(h.data[2:])) != binary.LittleEndian.Uint16(h.data) {
		return nil, notEligible("header CRC mismatch at offset %d", off)
	}

	return h, nil
}

func parse4(s *source, v *Volume) error {
	off := int64(len(sig4))

	h, err := read4(s, off)
	if err != nil {
		return err
	}

	if err := main4(v, h); err != nil {
		return err
	}

	off += int64(len(h.data))
	v.addMeta(0, off)

	for blocks := 1; ; blocks++ {
		if off == s.size {
			return notEligible("no end of archive block")
		}

		if blocks >= MaxBlocks {
			return notEligible("more than %d blocks in one volume", MaxBlocks)
		}

		h, err := read4(s, off)
		if err != nil {
			return err
		}

		switch h.typ {
		case block4File, block4Service:
			off, err = file4(s, v, h)
		case block4End:
			return end4(s, v, h)
		default:
			err = notEligible("block type 0x%02x at offset %d", h.typ, off)
		}

		if err != nil {
			return err
		}
	}
}

func main4(v *Volume, h *header4) error {
	switch {
	case h.typ != block4Main:
		return notEligible("no archive header after the signature")
	case h.flags&main4Encrypted != 0:
		return notEligible("encrypted headers")
	case h.flags&(main4Comment|main4Auth) != 0:
		return notEligible("old style comment or authenticity information")
	case h.flags&^main4Known != 0:
		return notEligible("archive header flags 0x%04x", h.flags)
	case len(h.data) != main4Size:
		return notEligible("archive header of %d bytes", len(h.data))
	}

	v.Multi = h.flags&main4Volume != 0
	v.first4 = h.flags&main4First != 0

	if h.flags&main4Solid != 0 {
		v.disqualify("solid archive")
	}

	return nil
}

// file4 parses a file header or a service block, which share one layout,
// and returns the offset of the block after its data.
func file4(s *source, v *Volume, h *header4) (int64, error) {
	if h.flags&flag4AddSize == 0 || len(h.data) < file4Fixed {
		return 0, notEligible("malformed file header at offset %d", h.off)
	}

	if h.flags&file4Comment != 0 {
		return 0, notEligible("old style file comment at offset %d", h.off)
	}

	le := binary.LittleEndian
	packed := uint64(le.Uint32(h.data[7:]))
	unpacked := uint64(le.Uint32(h.data[11:]))
	host := h.data[15]
	method := h.data[25]
	nameLen := int(le.Uint16(h.data[26:]))
	attr := le.Uint32(h.data[28:])
	rest := h.data[file4Fixed:]

	if h.flags&file4Large != 0 {
		if len(rest) < 8 {
			return 0, notEligible("malformed file header at offset %d", h.off)
		}

		packed |= uint64(le.Uint32(rest)) << 32
		unpacked |= uint64(le.Uint32(rest[4:])) << 32
		rest = rest[8:]
	} else if unpacked == 0xffffffff {
		unpacked = 1<<64 - 1
	}

	if len(rest) < nameLen {
		return 0, notEligible("malformed file header at offset %d", h.off)
	}

	rawName := rest[:nameLen]
	rest = rest[nameLen:]

	if h.flags&file4Salt != 0 {
		if len(rest) < 8 {
			return 0, notEligible("malformed file header at offset %d", h.off)
		}

		rest = rest[8:]
	}

	if h.flags&file4ExtTime != 0 {
		n, ok := extTime4Len(rest)
		if !ok {
			return 0, notEligible("malformed time field at offset %d", h.off)
		}

		rest = rest[n:]
	}

	dataOff := h.off + int64(len(h.data))
	if packed > uint64(s.size-dataOff) {
		return 0, notEligible("block at offset %d runs past the end of the volume", h.off)
	}

	next := dataOff + int64(packed)

	if h.typ == block4Service {
		// A service block's data is never payload, so its fields past
		// the name need no reading: they differ by block kind.
		switch string(rawName) {
		case "CMT", "RR":
		default:
			v.disqualify("service block %q", truncate(rawName))
		}

		v.addMeta(h.off, next-h.off)

		return next, nil
	}

	if len(rest) != 0 {
		v.disqualify("file header at offset %d has %d bytes this reader does not know", h.off, len(rest))
	}

	fb := FileBlock{
		Dir:         h.flags&file4DictMask == file4DictMask,
		Stored:      method == method4Store,
		Encrypted:   h.flags&(file4Encrypted|file4Salt) != 0,
		Solid:       h.flags&file4Solid != 0,
		SplitBefore: h.flags&file4SplitBefore != 0,
		SplitAfter:  h.flags&file4SplitAfter != 0,
		PackedSize:  int64(packed),
		DataOff:     dataOff,
		HeaderOff:   h.off,
		CRC32:       le.Uint32(h.data[16:]),
		HasCRC32:    true,
	}

	name, ok := name4(rawName, h.flags&file4Unicode != 0)
	if !ok {
		v.disqualify("file name encoding at offset %d", h.off)
	}

	fb.Name = name
	checkName(v, name)

	if unpacked > MaxFileSize {
		v.disqualify("file size unknown or larger than %d bytes", int64(MaxFileSize))
	} else {
		fb.UnpackedSize = int64(unpacked)
	}

	if h.flags&file4Version != 0 {
		v.disqualify("file version at offset %d", h.off)
	}

	if h.flags&^file4Known != 0 {
		v.disqualify("file header flags 0x%04x at offset %d", h.flags, h.off)
	}

	if host == host4Unix && !fb.Dir && attr&0xf000 != 0x8000 {
		v.disqualify("%q is not a regular file", name)
	}

	v.addFile(fb)
	v.addMeta(h.off, int64(len(h.data)))

	return next, nil
}

// extTime4Len returns the length of the extended time field at the start
// of b. The field is two flag bytes, four bits for each of modification,
// creation, access and archive time, highest first. Bit 3 of a group says
// the time is present, and its low two bits count the bytes of sub-second
// precision that follow. Every present time but the first also has a four
// byte DOS time before them.
func extTime4Len(b []byte) (int, bool) {
	if len(b) < 2 {
		return 0, false
	}

	flags := binary.LittleEndian.Uint16(b)
	n := 2

	for i := range 4 {
		group := flags >> ((3 - i) * 4)
		if group&0x8 == 0 {
			continue
		}

		if i != 0 {
			n += 4
		}

		n += int(group & 0x3)
	}

	return n, n <= len(b)
}

func end4(s *source, v *Volume, h *header4) error {
	if h.flags&^end4Known != 0 {
		return notEligible("end of archive flags 0x%04x", h.flags)
	}

	want := base4

	if h.flags&end4DataCRC != 0 {
		want += 4
	}

	number := -1

	if h.flags&end4VolNumber != 0 {
		if len(h.data) < want+2 {
			return notEligible("malformed end of archive block")
		}

		number = int(binary.LittleEndian.Uint16(h.data[want:]))
		want += 2
	}

	// With the reserved space flag the rest of the block is filler, seven
	// bytes as a rule and more when RAR pads the volume to its size.
	if len(h.data) < want || (len(h.data) > want && h.flags&end4RevSpace == 0) {
		return notEligible("end of archive block of %d bytes, want %d", len(h.data), want)
	}

	// RAR reads nothing after this block; see end5.
	v.addMeta(h.off, s.size-h.off)
	v.Last = h.flags&end4NextVolume == 0

	switch {
	case !v.Multi:
		// A single archive is a set of one volume.
		number = 0

		if !v.Last {
			v.disqualify("single archive that claims a next volume")
		}
	case number < 0 && v.first4:
		number = 0
	case number < 0:
		v.disqualify("volume number not recorded")
	case v.first4 != (number == 0):
		v.disqualify("first volume flag disagrees with volume number %d", number)
	}

	v.Number = max(number, 0)

	return nil
}

// addFile appends a file block and applies the rules shared by both
// formats.
func (v *Volume) addFile(fb FileBlock) {
	switch {
	case fb.Encrypted:
		v.disqualify("%q is encrypted", fb.Name)
	case fb.Solid:
		v.disqualify("%q is part of a solid stream", fb.Name)
	case fb.Dir && (fb.PackedSize != 0 || fb.SplitBefore || fb.SplitAfter):
		v.disqualify("directory %q carries data", fb.Name)
	case !fb.Dir && !fb.Stored:
		v.disqualify("%q is compressed", fb.Name)
	}

	v.Files = append(v.Files, fb)
}

// name4 decodes a RAR 4 file name. Without the Unicode flag the name is
// in the archiver's own character set and is taken as it is; checkName
// then refuses anything that is not UTF-8. With the flag the name is
// UTF-8, or, when it holds a zero byte, a plain name followed by a
// compressed UTF-16 form of it.
func name4(raw []byte, unicode bool) (string, bool) {
	name := string(raw)

	if unicode {
		if plain, enc, found := bytes.Cut(raw, []byte{0}); found {
			var ok bool
			if name, ok = wideName4(plain, enc); !ok {
				return "", false
			}
		}
	}

	return strings.ReplaceAll(name, `\`, "/"), true
}

// wideName4 decodes the compressed UTF-16 form of a name. enc starts with
// the high byte most characters share. Flag bytes follow, each holding
// four two-bit codes, highest first, one per item:
//
//	0: one byte, a character below 0x100
//	1: one byte, the low byte of a character with the shared high byte
//	2: two bytes, a character, low byte first
//	3: a run copied from the plain name: a length byte, whose low seven
//	   bits plus two count the characters; with its top bit set a
//	   correction byte follows, which is added to each plain byte and
//	   joined with the shared high byte
//
// Anything cut short or running past the plain name is refused.
func wideName4(plain, enc []byte) (string, bool) {
	if len(enc) < 1 {
		return "", false
	}

	high := uint16(enc[0]) << 8
	enc = enc[1:]

	var (
		wide  []uint16
		flags byte
		bits  int
	)

	for len(enc) > 0 {
		if bits == 0 {
			flags = enc[0]
			enc = enc[1:]
			bits = 8

			if len(enc) == 0 {
				break
			}
		}

		code := flags >> 6
		flags <<= 2
		bits -= 2

		if len(wide) >= len(plain) {
			return "", false
		}

		switch code {
		case 0:
			wide = append(wide, uint16(enc[0]))
			enc = enc[1:]
		case 1:
			wide = append(wide, uint16(enc[0])|high)
			enc = enc[1:]
		case 2:
			if len(enc) < 2 {
				return "", false
			}

			wide = append(wide, binary.LittleEndian.Uint16(enc))
			enc = enc[2:]
		case 3:
			n := int(enc[0]&0x7f) + 2
			corrected := enc[0]&0x80 != 0
			enc = enc[1:]

			if n > len(plain)-len(wide) || (corrected && len(enc) == 0) {
				return "", false
			}

			var add byte
			if corrected {
				add = enc[0]
				enc = enc[1:]
			}

			for _, c := range plain[len(wide) : len(wide)+n] {
				if corrected {
					wide = append(wide, uint16(c+add)|high)
				} else {
					wide = append(wide, uint16(c))
				}
			}
		}
	}

	for i := 0; i < len(wide); i++ {
		switch {
		case utf16.IsSurrogate(rune(wide[i])) && i+1 < len(wide) &&
			utf16.DecodeRune(rune(wide[i]), rune(wide[i+1])) != '\uFFFD':
			i++
		case utf16.IsSurrogate(rune(wide[i])):
			return "", false
		}
	}

	return string(utf16.Decode(wide)), true
}

func truncate(b []byte) string {
	if len(b) > 16 {
		b = b[:16]
	}

	return string(b)
}
