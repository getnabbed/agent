package rarmap

import (
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"path"
	"time"
)

// Store is where bytes of a mapped volume live: a final file or a
// volume's sidecar. *os.File is one. It must already have its full size
// (File.Size or VolumeMap.SidecarSize), as a sparse file if nothing has
// been written yet; a read that comes back short is an error.
type Store interface {
	io.ReaderAt
	io.WriterAt
}

// VirtualVolume presents the exact original bytes of one mapped volume,
// backed by its sidecar and the mapped ranges of the final files. PAR2
// verification and repair, which work on volume bytes, can read and write
// it as if it were the volume file: a write lands in the final file or
// the sidecar at the mapped place.
//
// It holds no state of its own and is safe for concurrent use as far as
// its stores are.
type VirtualVolume struct {
	vm      *VolumeMap
	sidecar Store
	files   []Store
}

// Open returns the virtual volume number vol over its sidecar and the
// final files, which are indexed like Mapping.Files. Entries for files
// the volume holds no part of may be nil.
func (m *Mapping) Open(vol int, sidecar Store, files []Store) (*VirtualVolume, error) {
	vm, err := m.volume(vol)
	if err != nil {
		return nil, err
	}

	for _, s := range vm.Segments {
		switch {
		case s.File == Sidecar && sidecar == nil:
			return nil, fmt.Errorf("rar volume %d: no sidecar given", vol)
		case s.File != Sidecar && (s.File >= len(files) || files[s.File] == nil):
			return nil, fmt.Errorf("rar volume %d: no store given for %q", vol, m.Files[s.File].Name)
		}
	}

	return &VirtualVolume{vm: vm, sidecar: sidecar, files: files}, nil
}

// Size returns the size of the volume.
func (v *VirtualVolume) Size() int64 { return v.vm.Size }

func (v *VirtualVolume) store(file int) Store {
	if file == Sidecar {
		return v.sidecar
	}

	return v.files[file]
}

// ReadAt implements io.ReaderAt over the volume's bytes.
func (v *VirtualVolume) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("rar volume %d: negative offset", v.vm.Number)
	}

	if off >= v.vm.Size {
		return 0, io.EOF
	}

	n := min(int64(len(p)), v.vm.Size-off)

	var done int

	err := v.vm.each(off, n, func(file int, at, lo, hi int64) error {
		got, err := v.store(file).ReadAt(p[lo:hi], at)
		done += got

		if int64(got) == hi-lo {
			return nil
		}

		if err == nil || errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}

		return fmt.Errorf("rar volume %d at %d: %w", v.vm.Number, off+lo, err)
	})
	if err != nil {
		return done, err
	}

	if n < int64(len(p)) {
		return done, io.EOF
	}

	return done, nil
}

// WriteAt implements io.WriterAt over the volume's bytes. A write may not
// reach past the end of the volume.
func (v *VirtualVolume) WriteAt(p []byte, off int64) (int, error) {
	var done int

	err := v.vm.each(off, int64(len(p)), func(file int, at, lo, hi int64) error {
		got, err := v.store(file).WriteAt(p[lo:hi], at)
		done += got

		if err == nil && int64(got) != hi-lo {
			err = io.ErrShortWrite
		}

		if err != nil {
			return fmt.Errorf("rar volume %d at %d: %w", v.vm.Number, off+lo, err)
		}

		return nil
	})

	return done, err
}

// OverlayFS is a file system that serves virtual volumes under their
// volume file names and everything else from Base. Code that reads
// downloaded files through an fs.FS, as PAR2 verification does, then
// sees a mapped volume as the file it would have been.
type OverlayFS struct {
	// Base serves every name not in Volumes. It may be nil.
	Base fs.FS
	// Volumes maps a slash-separated path to its virtual volume.
	Volumes map[string]*VirtualVolume
}

// Open implements fs.FS.
func (o *OverlayFS) Open(name string) (fs.File, error) {
	if v, ok := o.Volumes[name]; ok {
		return &virtualFile{SectionReader: io.NewSectionReader(v, 0, v.Size()), name: path.Base(name)}, nil
	}

	if o.Base == nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}

	return o.Base.Open(name)
}

// virtualFile is an open virtual volume. It also implements io.ReaderAt
// and io.Seeker through the section reader.
type virtualFile struct {
	*io.SectionReader
	name string
}

func (f *virtualFile) Stat() (fs.FileInfo, error) {
	return virtualInfo{name: f.name, size: f.Size()}, nil
}
func (f *virtualFile) Close() error { return nil }

type virtualInfo struct {
	name string
	size int64
}

func (i virtualInfo) Name() string       { return i.name }
func (i virtualInfo) Size() int64        { return i.size }
func (i virtualInfo) Mode() fs.FileMode  { return 0o444 }
func (i virtualInfo) ModTime() time.Time { return time.Time{} }
func (i virtualInfo) IsDir() bool        { return false }
func (i virtualInfo) Sys() any           { return nil }

// CheckFile reads the complete final file number file from r and checks
// it against the checksums the RAR headers carry: the CRC32 of the whole
// file and, for every part but the last, the CRC32 of that part. It
// returns the numbers of the volumes whose parts are damaged, nil when
// the file is good. When only the whole-file CRC fails, the damage is in
// a part without a CRC of its own, and those parts' volumes are returned.
//
// It is a second check besides PAR2 that the layout put every byte in
// its place; a set without PAR2 files has no other.
func (m *Mapping) CheckFile(file int, r io.ReaderAt) (damaged []int, err error) {
	if file < 0 || file >= len(m.Files) {
		return nil, fmt.Errorf("rar mapping has no file %d", file)
	}

	f := &m.Files[file]
	if !f.Complete {
		return nil, fmt.Errorf("rar mapping does not hold all of %q yet", f.Name)
	}

	whole := crc32.NewIEEE()
	buf := make([]byte, copyBuffer)

	var unchecked, all []int

	for _, e := range f.Extents {
		part := crc32.NewIEEE()
		sr := io.NewSectionReader(r, e.FileOff, e.Len)

		n, err := io.CopyBuffer(io.MultiWriter(whole, part), sr, buf)
		if err == nil && n != e.Len {
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			return nil, fmt.Errorf("read %q at %d: %w", f.Name, e.FileOff+n, err)
		}

		all = append(all, e.Volume)

		switch {
		case !e.HasCRC32:
			unchecked = append(unchecked, e.Volume)
		case part.Sum32() != e.CRC32:
			damaged = append(damaged, e.Volume)
		}
	}

	if len(damaged) > 0 || f.Size == 0 || whole.Sum32() == f.CRC32 {
		return damaged, nil
	}

	if len(unchecked) == 0 {
		return all, nil
	}

	return unchecked, nil
}
