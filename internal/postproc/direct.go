package postproc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/nwaples/rardecode/v2"

	"github.com/getnabbed/agent/internal/engine/usenet"
	"github.com/getnabbed/agent/internal/par2"
	"github.com/getnabbed/agent/internal/postproc/rarmap"
)

// A stored RAR set that the download wrote once.
//
// The usenet engine can write the volumes of a stored RAR set straight
// into the files the set holds (see usenet.DirectSet). Assembly then has
// no volume files and nothing to extract. It works on the volumes all the
// same, through rarmap.VirtualVolume, which serves each volume's bytes
// from the files and the sidecar:
//
//   - PAR2 verifies the volumes, from the hashing the download did or by
//     reading them, and repairs them in place: a repaired slice lands in
//     the file it belongs to.
//   - The RAR checksums of the files are checked as well, from what the
//     download tallied or by reading the files.
//   - The archive's own reader walks the headers, exactly as extraction
//     does, and every entry goes through the same limits and the same
//     name rules. A file entry is not copied: the file the download wrote
//     is linked into extracted/ under the entry's name.
//
// Whenever something is not as expected (a checksum, an entry the layout
// does not account for, a link that fails) nothing is guessed: the
// volumes are written out as the files they would have been, the direct
// files are deleted, and assembly starts again the ordinary way. What the
// user gets is then what the ordinary way gives, failures included.

// errNotDirect means the set written once must be handled the ordinary
// way. It never reaches the caller of Assemble.
var errNotDirect = errors.New("not handled as a set written once")

func notDirect(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{errNotDirect}, args...)...)
}

// directView is a RAR set written once, as assembly sees it.
type directView struct {
	root *os.Root
	set  *usenet.DirectSet
	// names holds each volume's current path: the one it was downloaded
	// under until PAR2 restores another.
	names []string
	// tallies are the download's checksums of what it wrote to each file,
	// or nil.
	tallies []*rarmap.Tally

	sidecar *os.File
	files   []*os.File
	vols    []*rarmap.VirtualVolume
	// done is set once the set's files are linked into place.
	done bool
}

// offsetStore is one volume's part of the sidecar file.
type offsetStore struct {
	f    *os.File
	base int64
}

func (s offsetStore) ReadAt(p []byte, off int64) (int, error)  { return s.f.ReadAt(p, s.base+off) }
func (s offsetStore) WriteAt(p []byte, off int64) (int, error) { return s.f.WriteAt(p, s.base+off) }

// openDirect returns the set the download in root wrote once, or nil if
// there is none.
func openDirect(root *os.Root, proof *usenet.Proof, log *slog.Logger) (*directView, error) {
	set, ok, err := usenet.LoadDirect(root)
	if err != nil || !ok {
		// A checkpoint that cannot be read describes nothing to rely on.
		return nil, nil //nolint:nilerr // see above
	}

	dv := &directView{root: root, set: set, names: slices.Clone(set.Volumes)}

	if proof != nil && proof.Mapping != nil && len(proof.Tallies) == len(set.Mapping.Files) && sameMapping(proof.Mapping, set.Mapping) {
		dv.tallies = proof.Tallies
	}

	// A volume file under a volume's name is what an interrupted fallback
	// left: the set written once still holds everything.
	for _, name := range set.Volumes {
		if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}

	if err := dv.open(); err != nil {
		dv.close()
		return nil, err
	}

	log.Info("assembling a rar set that was written once", "volumes", len(set.Volumes), "files", len(set.Files))

	return dv, nil
}

// sameMapping reports whether the mapping the download tallied against is
// the one on disk.
func sameMapping(a, b *rarmap.Mapping) bool {
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)

	return errA == nil && errB == nil && bytes.Equal(x, y)
}

// open opens the set's files, if they are not open.
func (dv *directView) open() error {
	if dv.sidecar != nil {
		return nil
	}

	var err error
	if dv.sidecar, err = dv.root.OpenFile(dv.set.Sidecar, os.O_RDWR, 0); err != nil {
		return err
	}

	stores := make([]rarmap.Store, len(dv.set.Files))

	for k, name := range dv.set.Files {
		f, err := dv.root.OpenFile(name, os.O_RDWR, 0)
		if err != nil {
			return err
		}

		dv.files = append(dv.files, f)
		stores[k] = f
	}

	dv.vols = dv.vols[:0]

	for n := range dv.set.Volumes {
		v, err := dv.set.Mapping.Open(n, offsetStore{f: dv.sidecar, base: dv.set.SidecarOff[n]}, stores)
		if err != nil {
			return err
		}

		dv.vols = append(dv.vols, v)
	}

	return nil
}

// close closes the set's files. It is safe to call more than once and on
// a nil view.
func (dv *directView) close() {
	if dv == nil {
		return
	}

	if dv.sidecar != nil {
		_ = dv.sidecar.Close()
		dv.sidecar = nil
	}

	for _, f := range dv.files {
		_ = f.Close()
	}

	dv.files, dv.vols = nil, nil
}

// volume returns the number of the volume currently called name.
func (dv *directView) volume(name string) (int, bool) {
	if dv == nil {
		return 0, false
	}

	n := slices.Index(dv.names, name)

	return n, n >= 0
}

// fsys returns the work directory with the volumes in it as files.
func (dv *directView) fsys(root *os.Root) fs.FS {
	if dv == nil {
		return root.FS()
	}

	o := &rarmap.OverlayFS{Base: root.FS(), Volumes: map[string]*rarmap.VirtualVolume{}}
	for n, name := range dv.names {
		o.Volumes[name] = dv.vols[n]
	}

	return o
}

// with adds the volumes to a sorted list of the work directory's files.
func (dv *directView) with(files []string) []string {
	if dv == nil {
		return files
	}

	out := slices.Concat(files, dv.names)
	slices.Sort(out)

	return slices.Compact(out)
}

// size returns the size of a file of the work directory, a volume or not.
func (dv *directView) size(root *os.Root, name string) (int64, bool) {
	if n, ok := dv.volume(name); ok {
		return dv.set.Mapping.Volumes[n].Size, true
	}

	fi, err := root.Stat(name)
	if err != nil {
		return 0, false
	}

	return fi.Size(), true
}

// usable reports why the set cannot be handled as files that are not
// there: a name that the ordinary way would take for something else than
// an archive volume.
func (dv *directView) usable() error {
	for _, name := range dv.names {
		base := path.Base(name)

		switch {
		case strings.EqualFold(path.Ext(base), ".par2"):
			return notDirect("volume %s is named like a PAR2 file", base)
		case reRawSplit.MatchString(base), re7zSplit.MatchString(base):
			return notDirect("volume %s is named like a piece of a split file", base)
		}
	}

	return nil
}

// virtualHandle lets PAR2 repair read and rebuild a volume that is not a
// file: what it writes lands in the files the volume holds.
type virtualHandle struct {
	dv  *directView
	vol *rarmap.VirtualVolume
}

func (h *virtualHandle) ReadAt(p []byte, off int64) (int, error)  { return h.vol.ReadAt(p, off) }
func (h *virtualHandle) WriteAt(p []byte, off int64) (int, error) { return h.vol.WriteAt(p, off) }
func (h *virtualHandle) Close() error                             { return nil }

// Truncate accepts only the size the volume has: its layout is fixed.
func (h *virtualHandle) Truncate(size int64) error {
	if size != h.vol.Size() {
		return fmt.Errorf("cannot resize a volume of %d bytes written once to %d", h.vol.Size(), size)
	}

	return nil
}

// Sync syncs every file the volume's bytes live in.
func (h *virtualHandle) Sync() error { return h.dv.sync() }

func (dv *directView) sync() error {
	if dv.sidecar == nil {
		return nil
	}

	if err := dv.sidecar.Sync(); err != nil {
		return err
	}

	for _, f := range dv.files {
		if err := f.Sync(); err != nil {
			return err
		}
	}

	return nil
}

// repairOpen is par2.RepairOptions.Open for a work directory with the
// set's volumes in it.
func (dv *directView) repairOpen(name string, flag int, perm os.FileMode) (par2.RepairFile, error) {
	if n, ok := dv.volume(name); ok {
		if flag&os.O_EXCL != 0 {
			return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrExist}
		}

		return &virtualHandle{dv: dv, vol: dv.vols[n]}, nil
	}

	return dv.root.OpenFile(name, flag, perm)
}

// prove checks the files against the checksums in the RAR headers: from
// what the download tallied while writing, if that covers every byte and
// nothing has been repaired since, and by reading the files otherwise. It
// is the proof extraction gives the ordinary way, and the only one for a
// release without PAR2 files.
func (dv *directView) prove(ctx context.Context, repaired bool) error {
	m := dv.set.Mapping

	for k := range m.Files {
		if err := ctx.Err(); err != nil {
			return err
		}

		if !repaired && dv.tallies != nil {
			if damaged, complete := dv.tallies[k].Check(); complete {
				if len(damaged) > 0 {
					return notDirect("%q does not match its checksum in volumes %v", m.Files[k].Name, damaged)
				}

				continue
			}
		}

		damaged, err := m.CheckFile(k, dv.files[k])
		if err != nil {
			return fmt.Errorf("check %q: %w", m.Files[k].Name, err)
		}

		if len(damaged) > 0 {
			return notDirect("%q does not match its checksum in volumes %v", m.Files[k].Name, damaged)
		}
	}

	return nil
}

// materialise writes every volume out as the file it would have been,
// under the name it was downloaded as, and deletes the set's own files.
// After it the work directory is what a download the ordinary way leaves.
func (dv *directView) materialise(ctx context.Context) error {
	if err := dv.open(); err != nil {
		return err
	}

	defer dv.close()

	for n, name := range dv.set.Volumes {
		if err := ctx.Err(); err != nil {
			return err
		}

		if err := dv.writeOut(n, name); err != nil {
			_ = dv.root.Remove(name)
			return fmt.Errorf("write %s: %w", name, err)
		}
	}

	dv.close()

	// The sidecar first: without it the set is no longer taken for one,
	// however far the removal gets.
	if err := dv.root.Remove(dv.set.Sidecar); err != nil {
		return err
	}

	return dv.root.RemoveAll(dv.set.Dir)
}

func (dv *directView) writeOut(n int, name string) error {
	f, err := dv.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}

	_, err = io.Copy(f, io.NewSectionReader(dv.vols[n], 0, dv.vols[n].Size()))
	if err == nil {
		err = f.Sync()
	}

	if cerr := f.Close(); err == nil {
		err = cerr
	}

	return err
}

// leftovers lists what clean-up deletes of the set once its files are
// linked into place: the files' first names, the sidecar and their
// directory, last.
func (dv *directView) leftovers() []string {
	return append(slices.Concat(dv.set.Files, []string{dv.set.Sidecar}), dv.set.Dir)
}

// planned is one archive entry and what to do with it.
type planned struct {
	name string
	// what is 'd' for a directory, 'f' for a file, and otherwise the
	// reason the entry is skipped.
	what string
	file int
}

// rarDirect does for a set written once what rar does for volume files.
// The archive's reader walks every header, so entries, limits and names
// are handled as extraction handles them; a file's data is not read: the
// file the download wrote is linked into place. Nothing is created unless
// every entry is accounted for.
func (x *extractor) rarDirect(dv *directView, name string) ([]string, error) {
	vols, err := newRARVolumes(x.fsys, x.files, name)
	if err != nil {
		return nil, err
	}

	plan, err := x.planDirect(dv, vols, name)
	if err != nil {
		return nil, err
	}

	// Nothing reads the volumes from here on, and a file that is open
	// cannot be deleted everywhere.
	dv.close()

	for _, e := range plan {
		if err := x.count(); err != nil {
			return nil, err
		}

		switch e.what {
		case "d":
			err = x.mkdir(e.name)
		case "f":
			err = x.place(e.name, dv.set.Files[e.file], dv.set.Mapping.Files[e.file].Size)
		default:
			x.skip(e.name, e.what)
		}

		if err != nil {
			return nil, err
		}
	}

	dv.done = true

	return vols.opened, nil
}

// planDirect walks the archive's headers and matches its file entries, in
// order, with the files the download wrote.
func (x *extractor) planDirect(dv *directView, vols *rarVolumes, name string) ([]planned, error) {
	rc, err := rardecode.OpenReader(name, rardecode.FileSystem(vols), rardecode.MaxDictionarySize(maxDictBytes))
	if err != nil {
		return nil, notDirect("open archive: %v", err)
	}

	defer func() { _ = rc.Close() }()

	var (
		plan    []planned
		m       = dv.set.Mapping
		next    = 0
		entries = x.entries
		budget  = x.budget
	)

	for {
		h, err := rc.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return nil, notDirect("read archive headers: %v", err)
		}

		if entries--; entries < 0 {
			return nil, notDirect("too many entries")
		}

		switch {
		case h.Encrypted:
			return nil, notDirect("encrypted entry")
		case h.LinkType != rardecode.LinkTypeNone:
			plan = append(plan, planned{name: h.Name, what: "link"})
		case h.IsDir:
			plan = append(plan, planned{name: h.Name, what: "d"})
		case !h.Mode().IsRegular():
			plan = append(plan, planned{name: h.Name, what: "not a regular file"})
		default:
			if next >= len(m.Files) || m.Files[next].Name != h.Name || m.Files[next].Size != h.UnPackedSize {
				return nil, notDirect("entry %q of %d bytes is not file %d of the layout", h.Name, h.UnPackedSize, next)
			}

			if budget -= h.UnPackedSize; budget < 0 {
				return nil, notDirect("output exceeds the limit")
			}

			plan = append(plan, planned{name: h.Name, what: "f", file: next})
			next++
		}
	}

	if next != len(m.Files) {
		return nil, notDirect("the archive lists %d files, the layout %d", next, len(m.Files))
	}

	// Every volume, and nothing else, must have been part of the walk.
	opened := slices.Sorted(slices.Values(vols.opened))
	if want := slices.Sorted(slices.Values(dv.names)); !slices.Equal(opened, want) {
		return nil, notDirect("the archive reads volumes %v, the layout has %v", opened, want)
	}

	return plan, nil
}

// place puts a file the download wrote under its entry's name, as create
// does with an entry's data, by linking it: until clean-up deletes its
// first name a crash loses nothing.
func (x *extractor) place(name, from string, size int64) error {
	p, ok := entryPath(name)
	if !ok {
		x.skip(name, "unsafe path")
		return nil
	}

	if size > x.budget {
		return errBudget
	}

	p = uniqueTarget(p, x.used)

	if err := x.root.MkdirAll(path.Dir(p), 0o750); err != nil {
		return diskError{err}
	}

	if err := x.root.Link(from, p); err != nil {
		return notDirect("link %s: %v", p, err)
	}

	x.budget -= size
	x.written = append(x.written, p)

	return nil
}
