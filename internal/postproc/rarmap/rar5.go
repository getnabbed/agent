package rarmap

import (
	"encoding/binary"
	"hash/crc32"
	"math"
)

// RAR 5 header types and flags, from the RAR 5.0 archive format page.
const (
	block5Main    = 1
	block5File    = 2
	block5Service = 3
	block5Encrypt = 4
	block5End     = 5

	head5Extra       = 0x0001
	head5Data        = 0x0002
	head5SkipUnknown = 0x0004
	head5SplitBefore = 0x0008
	head5SplitAfter  = 0x0010
	head5Child       = 0x0020
	head5Inherited   = 0x0040
	head5Known       = head5Extra | head5Data | head5SkipUnknown | head5SplitBefore | head5SplitAfter |
		head5Child | head5Inherited

	main5Volume    = 0x0001
	main5VolNumber = 0x0002
	main5Solid     = 0x0004
	main5Recovery  = 0x0008
	main5Lock      = 0x0010
	main5Known     = main5Volume | main5VolNumber | main5Solid | main5Recovery | main5Lock

	file5Dir         = 0x0001
	file5UnixTime    = 0x0002
	file5CRC32       = 0x0004
	file5UnknownSize = 0x0008
	file5Known       = file5Dir | file5UnixTime | file5CRC32 | file5UnknownSize

	comp5Version = 0x003f
	comp5Solid   = 0x0040
	comp5Method  = 0x0380

	end5NotLast = 0x0001

	host5Unix = 1

	// Extra area record types of file and service headers.
	extra5Encryption = 1
	extra5Hash       = 2
	extra5Time       = 3
	extra5Version    = 4
	extra5Redirect   = 5
	extra5Owner      = 6
	extra5Service    = 7

	// Extra area record types of the main archive header.
	extra5Locator  = 1
	extra5Metadata = 2
)

// header5 is one RAR 5 block header, CRC checked, with the common fields
// read.
type header5 struct {
	off      int64
	size     int64 // whole header, from the CRC
	typ      uint64
	flags    uint64
	dataSize int64
	fields   buf5 // the fields specific to the block type
	extra    buf5 // the extra area
}

// buf5 reads fields from a header. A read past the end, or a vint that
// overflows, sets bad and returns zero; callers check bad once.
type buf5 struct {
	b   []byte
	bad bool
}

func (b *buf5) vint() uint64 {
	var v uint64

	for i := 0; i < len(b.b) && i < binary.MaxVarintLen64; i++ {
		c := b.b[i]
		if i == binary.MaxVarintLen64-1 && c > 1 {
			break
		}

		v |= uint64(c&0x7f) << (7 * i)

		if c&0x80 == 0 {
			b.b = b.b[i+1:]
			return v
		}
	}

	b.bad = true
	b.b = nil

	return 0
}

// size reads a vint that must fit a non-negative int64.
func (b *buf5) size() int64 {
	v := b.vint()
	if v > math.MaxInt64 {
		b.bad = true
		return 0
	}

	return int64(v)
}

func (b *buf5) bytes(n int64) []byte {
	if n < 0 || n > int64(len(b.b)) {
		b.bad = true
		b.b = nil

		return nil
	}

	out := b.b[:n]
	b.b = b.b[n:]

	return out
}

func (b *buf5) uint32() uint32 {
	p := b.bytes(4)
	if p == nil {
		return 0
	}

	return binary.LittleEndian.Uint32(p)
}

func (b *buf5) empty() bool { return len(b.b) == 0 }

// read5 reads and checks the block header at off.
func read5(s *source, off int64) (*header5, error) {
	// Four bytes of CRC, a header size of at most three, and at least a
	// type and flags.
	const minHeader = 4 + 1 + 2

	if s.size-off < minHeader {
		return nil, notEligible("block at offset %d runs past the end of the volume", off)
	}

	prefix, err := s.read(off, minHeader)
	if err != nil {
		return nil, err
	}

	sz := buf5{b: prefix[4:minHeader]}
	hsize := sz.size()
	vlen := int64(3 - len(sz.b))

	if sz.bad || hsize < 2 || hsize > maxHeader5 {
		return nil, notEligible("block at offset %d has a bad header size", off)
	}

	h := &header5{off: off, size: 4 + vlen + hsize}

	data, err := s.read(off, h.size)
	if err != nil {
		return nil, err
	}

	if crc32.ChecksumIEEE(data[4:]) != binary.LittleEndian.Uint32(data) {
		return nil, notEligible("header CRC mismatch at offset %d", off)
	}

	b := buf5{b: data[4+vlen:]}
	h.typ = b.vint()
	h.flags = b.vint()

	var extraSize int64
	if h.flags&head5Extra != 0 {
		extraSize = b.size()
	}

	if h.flags&head5Data != 0 {
		h.dataSize = b.size()
	}

	if b.bad || extraSize > int64(len(b.b)) || h.flags&^head5Known != 0 {
		return nil, notEligible("malformed block header at offset %d", off)
	}

	if h.dataSize > s.size-off-h.size {
		return nil, notEligible("block at offset %d runs past the end of the volume", off)
	}

	h.fields = buf5{b: b.b[:int64(len(b.b))-extraSize]}
	h.extra = buf5{b: b.b[int64(len(b.b))-extraSize:]}

	return h, nil
}

// record5 is one record of an extra area.
type record5 struct {
	typ  uint64
	data buf5
}

// records5 splits an extra area into its records. ok is false if the
// sizes do not add up.
func records5(extra buf5) (recs []record5, ok bool) {
	for !extra.empty() {
		body := buf5{b: extra.bytes(extra.size())}
		typ := body.vint()

		if extra.bad || body.bad {
			return nil, false
		}

		recs = append(recs, record5{typ: typ, data: body})
	}

	return recs, true
}

func parse5(s *source, v *Volume) error {
	off := int64(len(sig5))
	v.addMeta(0, off)

	for blocks := 0; ; blocks++ {
		if off == s.size {
			return notEligible("no end of archive block")
		}

		if blocks >= MaxBlocks {
			return notEligible("more than %d blocks in one volume", MaxBlocks)
		}

		h, err := read5(s, off)
		if err != nil {
			return err
		}

		if (blocks == 0) != (h.typ == block5Main) {
			if h.typ == block5Encrypt {
				return notEligible("encrypted headers")
			}

			return notEligible("archive header missing or repeated at offset %d", off)
		}

		next := off + h.size + h.dataSize

		switch h.typ {
		case block5Main:
			err = main5(v, h)
		case block5File:
			err = file5(v, h)
		case block5Service:
			err = service5(v, h)
		case block5End:
			return end5(s, v, h)
		default:
			err = notEligible("block type %d at offset %d", h.typ, off)
		}

		if err != nil {
			return err
		}

		off = next
	}
}

func main5(v *Volume, h *header5) error {
	flags := h.fields.vint()

	var number uint64
	if flags&main5VolNumber != 0 {
		number = h.fields.vint()
	}

	recs, ok := records5(h.extra)

	switch {
	case h.fields.bad || !h.fields.empty() || !ok:
		return notEligible("malformed archive header")
	case flags&^main5Known != 0:
		return notEligible("archive header flags 0x%x", flags)
	case h.flags&(head5Data|head5SplitBefore|head5SplitAfter|head5Child) != 0:
		return notEligible("archive header flags 0x%x", h.flags)
	case number > math.MaxInt32:
		return notEligible("volume number %d", number)
	}

	for _, r := range recs {
		if r.typ != extra5Locator && r.typ != extra5Metadata {
			return notEligible("archive header extra record %d", r.typ)
		}
	}

	v.Multi = flags&main5Volume != 0
	v.Number = int(number)

	switch {
	case flags&main5Solid != 0:
		v.disqualify("solid archive")
	case !v.Multi && number != 0:
		v.disqualify("single archive with volume number %d", number)
	case flags&main5VolNumber != 0 && number == 0:
		v.disqualify("volume number field present but zero")
	}

	v.addMeta(h.off, h.size)

	return nil
}

func file5(v *Volume, h *header5) error {
	fb, ok := fileFields5(v, h)
	if !ok {
		return notEligible("malformed file header at offset %d", h.off)
	}

	recs, ok := records5(h.extra)
	if !ok {
		return notEligible("malformed extra area at offset %d", h.off)
	}

	for _, r := range recs {
		switch r.typ {
		case extra5Encryption:
			fb.Encrypted = true
		case extra5Hash:
			kind := r.data.vint()
			sum := r.data.bytes(int64(len(fb.BLAKE2)))

			if r.data.bad || kind != 0 || !r.data.empty() {
				v.disqualify("%q has a hash this reader does not know", fb.Name)
				break
			}

			fb.HasBLAKE2 = true
			copy(fb.BLAKE2[:], sum)
		case extra5Time:
			if !timeRecord5(r.data) {
				v.disqualify("%q has a malformed time record", fb.Name)
			}
		case extra5Owner:
			if !ownerRecord5(r.data) {
				v.disqualify("%q has a malformed owner record", fb.Name)
			}
		case extra5Version:
			v.disqualify("%q has a file version", fb.Name)
		case extra5Redirect:
			v.disqualify("%q is a link", fb.Name)
		default:
			v.disqualify("%q has extra record %d", fb.Name, r.typ)
		}
	}

	if h.flags&head5Child != 0 {
		v.disqualify("%q depends on the file before it", fb.Name)
	}

	v.addFile(fb)
	v.addMeta(h.off, h.size)

	return nil
}

// timeRecord5 checks the layout of a file time record: flags, then each
// present time as four bytes of Unix time or eight of Windows FILETIME,
// then four bytes of nanoseconds for each when the times are Unix times
// with nanosecond precision. Nothing in it matters to the mapping; a
// record that does not add up means the header is not what it seems.
func timeRecord5(b buf5) bool {
	const (
		unix  = 0x01
		mtime = 0x02
		ctime = 0x04
		atime = 0x08
		nanos = 0x10
	)

	flags := b.vint()

	var present int64

	for _, f := range []uint64{mtime, ctime, atime} {
		if flags&f != 0 {
			present++
		}
	}

	width := int64(8)
	if flags&unix != 0 {
		width = 4
	}

	_ = b.bytes(present * width)

	if flags&unix != 0 && flags&nanos != 0 {
		for range present {
			// The top two bits are reserved.
			if b.uint32()&0x3fffffff >= 1e9 {
				return false
			}
		}
	}

	return !b.bad && b.empty() && flags&^(unix|mtime|ctime|atime|nanos) == 0
}

// ownerRecord5 checks the layout of a Unix owner record: flags, then the
// user name, the group name, the user ID and the group ID, each present
// if its flag is set.
func ownerRecord5(b buf5) bool {
	flags := b.vint()

	for _, f := range []uint64{0x01, 0x02} {
		if flags&f != 0 {
			_ = b.bytes(b.size())
		}
	}

	for _, f := range []uint64{0x04, 0x08} {
		if flags&f != 0 {
			_ = b.vint()
		}
	}

	return !b.bad && b.empty() && flags&^0x0f == 0
}

// fileFields5 reads the fields file and service headers share.
func fileFields5(v *Volume, h *header5) (FileBlock, bool) {
	f := &h.fields
	flags := f.vint()
	unpacked := f.vint()
	attr := f.vint()

	if flags&file5UnixTime != 0 {
		_ = f.uint32()
	}

	fb := FileBlock{
		Dir:         flags&file5Dir != 0,
		SplitBefore: h.flags&head5SplitBefore != 0,
		SplitAfter:  h.flags&head5SplitAfter != 0,
		PackedSize:  h.dataSize,
		DataOff:     h.off + h.size,
		HeaderOff:   h.off,
	}

	if flags&file5CRC32 != 0 {
		fb.CRC32 = f.uint32()
		fb.HasCRC32 = true
	}

	comp := f.vint()
	host := f.vint()
	name := f.bytes(f.size())

	if f.bad || !f.empty() {
		return fb, false
	}

	fb.Name = string(name)
	fb.Stored = comp&comp5Method == 0 && comp&comp5Version <= 1
	fb.Solid = comp&comp5Solid != 0

	if h.typ != block5File {
		return fb, true
	}

	checkName(v, fb.Name)

	switch {
	case flags&^file5Known != 0:
		v.disqualify("%q has file flags 0x%x", fb.Name, flags)
	case flags&file5UnknownSize != 0 || unpacked > MaxFileSize:
		v.disqualify("file size unknown or larger than %d bytes", int64(MaxFileSize))
	default:
		fb.UnpackedSize = int64(unpacked)
	}

	if host == host5Unix && !fb.Dir && attr&0xf000 != 0x8000 {
		v.disqualify("%q is not a regular file", fb.Name)
	}

	return fb, true
}

// service5 accepts the service blocks whose data is plainly not payload:
// the archive comment, the quick open data and the recovery record. Their
// data goes to the sidecar as it is.
func service5(v *Volume, h *header5) error {
	fb, ok := fileFields5(v, h)
	if !ok {
		return notEligible("malformed service header at offset %d", h.off)
	}

	// The extra area is not read: nothing in it can turn service data
	// into payload, and RAR 5.21 and older wrote its record sizes one
	// byte short.
	switch fb.Name {
	case "CMT", "QO", "RR":
	default:
		v.disqualify("service block %q", truncate([]byte(fb.Name)))
	}

	if fb.SplitBefore || fb.SplitAfter {
		v.disqualify("service block %q is split across volumes", truncate([]byte(fb.Name)))
	}

	v.addMeta(h.off, h.size+h.dataSize)

	return nil
}

func end5(s *source, v *Volume, h *header5) error {
	flags := h.fields.vint()

	switch {
	case h.fields.bad || !h.fields.empty() || !h.extra.empty():
		return notEligible("malformed end of archive block")
	case flags&^end5NotLast != 0:
		return notEligible("end of archive flags 0x%x", flags)
	case h.flags&(head5Data|head5SplitBefore|head5SplitAfter|head5Child) != 0:
		return notEligible("end of archive flags 0x%x", h.flags)
	}

	// RAR reads nothing after this block, and pads a volume with zeros
	// here when its headers came out shorter than the space it reserved.
	// Whatever follows is not archive content and goes to the sidecar.
	v.addMeta(h.off, s.size-h.off)
	v.Last = flags&end5NotLast == 0

	if !v.Multi && !v.Last {
		v.disqualify("single archive that claims a next volume")
	}

	return nil
}
