package gen

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

// A built-in writer for the one kind of RAR set the rig posts: one file,
// stored without compression, split over RAR 5 volumes. It exists so
// releases can be generated where RARLAB's rar is not installed or has no
// build, as on a Raspberry Pi. It writes what "rar a -m0 -ep -v<size>b"
// writes for such a file, less the parts a reader does not need: the
// quick open block, the locator record that points to it, and the zeros
// rar pads a volume with.
//
// The format is RARLAB's "RAR 5.0 archive format". A volume is the
// signature followed by blocks. A block is
//
//	CRC32 of everything after this field in the header   4 bytes
//	header size, counted from the header type            vint
//	header type                                          vint
//	header flags                                         vint
//	data size, when the flags say data follows           vint
//	fields of the type
//
// and a vint holds seven bits per byte, low bits first, with the high bit
// of a byte saying another follows. A volume here has three blocks: the
// archive header, one file header followed by that volume's share of the
// file, and the end of archive header.
//
// A file split over volumes has a file header in each. Its checksum field
// is the CRC32 of the data in that volume, except in the last, where it is
// the CRC32 of the whole file.

// rar5Signature starts every RAR 5 volume.
var rar5Signature = []byte("Rar!\x1a\x07\x01\x00")

const (
	rar5Main = 1
	rar5File = 2
	rar5End  = 5

	// Header flags.
	rar5HasData     = 0x0002
	rar5SkipUnknown = 0x0004
	rar5SplitBefore = 0x0008
	rar5SplitAfter  = 0x0010

	// Archive header flags.
	rar5Volume    = 0x0001
	rar5VolNumber = 0x0002

	// File header flags: a Unix modification time and a CRC32 follow.
	rar5FileTime = 0x0002
	rar5FileCRC  = 0x0004

	rar5HostUnix = 1
	// rar5Attr is a regular file with mode 0644.
	rar5Attr = 0o100644
)

// rar5Block returns one block header. data is the size of the data that
// follows it when flags has rar5HasData.
func rar5Block(typ, flags uint64, data int64, fields []byte) []byte {
	body := binary.AppendUvarint(nil, typ)
	body = binary.AppendUvarint(body, flags)

	if flags&rar5HasData != 0 {
		body = binary.AppendUvarint(body, uint64(data))
	}

	body = append(body, fields...)
	sized := append(binary.AppendUvarint(nil, uint64(len(body))), body...)

	return append(binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(sized)), sized...)
}

// rar5Vol is one volume of a set: which share of the file it holds.
type rar5Vol struct {
	index int
	last  bool
	// off and size are the volume's share of the file.
	off, size int64
}

// mainHeader returns the archive header. The first volume has no volume
// number field; the others number from one.
func (v rar5Vol) mainHeader() []byte {
	if v.index == 0 {
		return rar5Block(rar5Main, rar5SkipUnknown, 0, []byte{rar5Volume})
	}

	fields := binary.AppendUvarint([]byte{rar5Volume | rar5VolNumber}, uint64(v.index))

	return rar5Block(rar5Main, rar5SkipUnknown, 0, fields)
}

// fileHeader returns the header of the volume's share of the file named
// name, total bytes long, modified at mtime, with the given checksum.
func (v rar5Vol) fileHeader(name string, total int64, mtime, crc uint32) []byte {
	flags := uint64(rar5HasData)
	if v.index > 0 {
		flags |= rar5SplitBefore
	}

	if !v.last {
		flags |= rar5SplitAfter
	}

	fields := binary.AppendUvarint(nil, rar5FileTime|rar5FileCRC)
	fields = binary.AppendUvarint(fields, uint64(total))
	fields = binary.AppendUvarint(fields, rar5Attr)
	fields = binary.LittleEndian.AppendUint32(fields, mtime)
	fields = binary.LittleEndian.AppendUint32(fields, crc)
	// Compression information: version 0, not solid, method 0 (stored).
	fields = binary.AppendUvarint(fields, 0)
	fields = binary.AppendUvarint(fields, rar5HostUnix)
	fields = binary.AppendUvarint(fields, uint64(len(name)))
	fields = append(fields, name...)

	return rar5Block(rar5File, flags, v.size, fields)
}

// endHeader returns the end of archive header, which says whether another
// volume follows.
func (v rar5Vol) endHeader() []byte {
	more := byte(1)
	if v.last {
		more = 0
	}

	return rar5Block(rar5End, rar5SkipUnknown, 0, []byte{more})
}

// overhead is everything in the volume but the file's data. It does not
// depend on the checksum or on how much data the volume holds beyond the
// width of that number, so it is measured with the largest.
func (v rar5Vol) overhead(name string, total, volume int64) int64 {
	probe := v
	probe.size = volume

	return int64(len(rar5Signature) + len(v.mainHeader()) + len(probe.fileHeader(name, total, 0, 0)) + len(v.endHeader()))
}

// rar5Plan cuts a file of total bytes into volumes of at most volume
// bytes each, headers included. Every volume but the last is exactly
// that long, give or take the byte a shorter data size field saves.
func rar5Plan(name string, total, volume int64) ([]rar5Vol, error) {
	var vols []rar5Vol

	for off := int64(0); off < total || len(vols) == 0; {
		v := rar5Vol{index: len(vols), off: off}

		room := volume - v.overhead(name, total, volume)
		if room <= 0 {
			return nil, fmt.Errorf("volumes of %d bytes have no room for data after their headers", volume)
		}

		v.size = min(room, total-off)
		v.last = off+v.size == total
		off += v.size
		vols = append(vols, v)
	}

	return vols, nil
}

// rar5VolumeName is the name rar gives volume index of count: partN with
// as many digits as the count has.
func rar5VolumeName(stem string, index, count int) string {
	return fmt.Sprintf("%s.part%0*d.rar", stem, len(strconv.Itoa(count)), index+1)
}

// writeRAR5 packs the file at payload into store-mode RAR 5 volumes of
// volume bytes in dir, named stem.partNN.rar, and returns their paths in
// order. The entry is named after the payload's base name and carries
// mtime.
func writeRAR5(dir, stem, payload string, volume int64, mtime uint32) ([]string, error) {
	in, err := os.Open(payload)
	if err != nil {
		return nil, err
	}

	defer func() { _ = in.Close() }()

	fi, err := in.Stat()
	if err != nil {
		return nil, err
	}

	name := filepath.Base(payload)

	vols, err := rar5Plan(name, fi.Size(), volume)
	if err != nil {
		return nil, err
	}

	whole := crc32.NewIEEE()
	src := bufio.NewReaderSize(in, 1<<20)
	paths := make([]string, 0, len(vols))

	for _, v := range vols {
		path := filepath.Join(dir, rar5VolumeName(stem, v.index, len(vols)))

		if err := writeRAR5Volume(path, v, name, fi.Size(), mtime, src, whole); err != nil {
			return nil, fmt.Errorf("write %s: %w", filepath.Base(path), err)
		}

		paths = append(paths, path)
	}

	return paths, nil
}

// writeRAR5Volume writes one volume, taking its share of the file from
// src and adding it to whole, the checksum of the file so far.
func writeRAR5Volume(path string, v rar5Vol, name string, total int64, mtime uint32, src io.Reader, whole hash.Hash32) (err error) {
	f, err := os.Create(path)
	if err != nil {
		return err
	}

	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}()

	// The file header holds a checksum of the data that follows it, so a
	// placeholder goes first and the real header over it afterwards; the
	// two are the same length.
	head := append([]byte{}, rar5Signature...)
	head = append(head, v.mainHeader()...)
	at := int64(len(head))
	head = append(head, v.fileHeader(name, total, mtime, 0)...)

	bw := bufio.NewWriterSize(f, 1<<20)
	if _, err := bw.Write(head); err != nil {
		return err
	}

	part := crc32.NewIEEE()

	n, err := io.CopyN(io.MultiWriter(bw, part, whole), src, v.size)
	if err != nil {
		return fmt.Errorf("copy %d of %d bytes: %w", n, v.size, err)
	}

	if _, err := bw.Write(v.endHeader()); err != nil {
		return err
	}

	if err := bw.Flush(); err != nil {
		return err
	}

	sum := part.Sum32()
	if v.last {
		sum = whole.Sum32()
	}

	_, err = f.WriteAt(v.fileHeader(name, total, mtime, sum), at)

	return err
}
