package postproc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/getnabbed/agent/internal/engine/usenet"
	"github.com/getnabbed/agent/internal/par2"
	"github.com/getnabbed/agent/internal/postproc/rarmap"
	"github.com/getnabbed/agent/internal/rardecode"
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
// A set laid out around volumes whose headers could not be read (a
// partial mapping) has those volumes as ordinary files, which PAR2
// verifies and repairs like any other. Before anything is put in place
// the set is completed: every volume's headers are read again, from the
// bytes PAR2 has proven, the whole set is resolved and held against what
// the partial mapping promised, and the payload of the volumes that were
// files is copied to where it belongs. See complete.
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
	// under until PAR2 restores another. A volume a partial mapping does
	// not place has "": it is a file, one of staged.
	names []string
	// staged holds the current paths of the set's Staged files, by index.
	staged []string
	// reread counts the bytes of the set's files that prove read.
	reread int64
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

	dv := &directView{root: root, set: set, names: slices.Clone(set.Volumes), staged: slices.Clone(set.Staged)}

	if proof != nil && proof.Mapping != nil && len(proof.Tallies) == len(set.Mapping.Files) && sameMapping(proof.Mapping, set.Mapping) {
		dv.tallies = proof.Tallies
	}

	// A volume file under a volume's name is what an interrupted fallback
	// left: the set written once still holds everything.
	for _, name := range set.Volumes {
		if name == "" {
			continue
		}

		if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}

	if err := dv.open(); err != nil {
		dv.close()
		return nil, err
	}

	log.Info("assembling a rar set that was written once", "volumes", len(set.Volumes), "files", len(set.Files), "staged", len(set.Staged))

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

	dv.vols = make([]*rarmap.VirtualVolume, len(dv.set.Volumes))

	for n, name := range dv.set.Volumes {
		if name == "" {
			continue
		}

		v, err := dv.set.Mapping.Open(n, offsetStore{f: dv.sidecar, base: dv.set.SidecarOff[n]}, stores)
		if err != nil {
			return err
		}

		dv.vols[n] = v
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
	if dv == nil || name == "" {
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
		if name != "" {
			o.Volumes[name] = dv.vols[n]
		}
	}

	return o
}

// with adds the volumes to a sorted list of the work directory's files.
func (dv *directView) with(files []string) []string {
	if dv == nil {
		return files
	}

	out := slices.Clone(files)

	for _, name := range dv.names {
		if name != "" {
			out = append(out, name)
		}
	}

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
		if name == "" {
			continue
		}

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

// renamed records that the file at from is now at to, if it is one of the
// set's staged files.
func (dv *directView) renamed(from, to string) {
	if dv == nil {
		return
	}

	if k := slices.Index(dv.staged, from); k >= 0 {
		dv.staged[k] = to
	}
}

// parseStaged reads the headers of a staged file. It returns nil when the
// file is not there or is no RAR volume: a file whose first article was
// missing was staged without knowing what it is.
func (dv *directView) parseStaged(name string) (*rarmap.Volume, error) {
	f, err := dv.root.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}

	v, err := rarmap.Parse(f, fi.Size())
	if errors.Is(err, rarmap.ErrNotRAR) {
		return nil, nil
	}
	if err != nil {
		return nil, notDirect("%s: %v", name, err)
	}

	if !v.Eligible() {
		return nil, notDirect("%s: %v", name, v.Reason())
	}

	return v, nil
}

// complete lays out the whole of a set that was written under a partial
// mapping. It runs once PAR2 has verified or repaired every volume, the
// staged files included, so the headers it reads are proven ones.
//
// Every volume's headers are read again and resolved into the mapping of
// the whole set, which must keep what the partial one promised: then
// every byte written so far is where the whole mapping wants it. The
// staged volumes' bytes are copied to their places, everything is synced,
// the checkpoint is made to describe the whole set, and only then are the
// staged files deleted. A crash before the checkpoint leaves the partial
// set and the staged files, and this runs again.
//
// An error wrapping errNotDirect leaves the partial set as it was, for
// the volumes to be written out as files.
func (dv *directView) complete(ctx context.Context, log *slog.Logger) error {
	if !dv.set.Mapping.Partial {
		return nil
	}

	layout := rarmap.NewLayout()

	for n, v := range dv.vols {
		if v == nil {
			continue
		}

		vol, err := rarmap.Parse(v, v.Size())
		if err != nil {
			return notDirect("the headers of volume %d no longer read: %v", n, err)
		}

		if vol.Number != n {
			return notDirect("volume %d now says it is volume %d", n, vol.Number)
		}

		if err := layout.Add(vol); err != nil {
			return notDirect("%v", err)
		}
	}

	// For each volume that was a file: its path as downloaded, which the
	// set knows it by, and its path now.
	was, now := map[int]string{}, map[int]string{}

	for k, name := range dv.staged {
		vol, err := dv.parseStaged(name)
		if err != nil {
			return err
		}

		if vol == nil {
			continue
		}

		if _, twice := now[vol.Number]; twice || layout.Has(vol.Number) {
			return notDirect("%s is volume %d, which another file is too", name, vol.Number)
		}

		if err := layout.Add(vol); err != nil {
			return notDirect("%v", err)
		}

		was[vol.Number], now[vol.Number] = dv.set.Staged[k], name
	}

	full, err := layout.Resolve()
	if err != nil {
		return notDirect("%v", err)
	}

	if err := full.Extends(dv.set.Mapping); err != nil {
		return notDirect("%v", err)
	}

	next, err := dv.set.Extend(dv.root, full, was)
	if err != nil {
		return notDirect("%v", err)
	}

	nv := &directView{root: dv.root, set: next, names: make([]string, len(next.Volumes))}

	for n := range nv.names {
		if name, ok := now[n]; ok {
			nv.names[n] = name
		} else if n < len(dv.names) {
			nv.names[n] = dv.names[n]
		}
	}

	if err := nv.usable(); err != nil {
		return err
	}

	// What the download tallied of the volumes it placed holds for the
	// same bytes of the whole set; the staged volumes are tallied as they
	// are copied in.
	if dv.tallies != nil {
		nv.tallies = make([]*rarmap.Tally, len(full.Files))

		for k, f := range full.Files {
			if old := dv.set.Mapping.FileIndex(f.Name); old >= 0 {
				nv.tallies[k] = dv.tallies[old].MoveTo(full, k)
			} else {
				nv.tallies[k] = full.NewTally(k).Fine()
			}
		}
	}

	log.Debug("laying out the staged rar volumes", "volumes", len(now))

	if err := nv.fill(ctx, was, now); err != nil {
		nv.close()
		return err
	}

	if err := next.Commit(dv.root); err != nil {
		nv.close()
		return err
	}

	log.Debug("recorded the whole rar set", "volumes", len(next.Volumes))

	// The set holds the volumes now; their files are only in the way. One
	// that cannot be deleted is deleted when the set is next opened.
	for _, name := range was {
		_ = dv.root.Remove(name)
	}

	dv.close()

	dv.set, dv.names, dv.staged, dv.tallies = nv.set, nv.names, nil, nv.tallies
	dv.sidecar, dv.files, dv.vols = nv.sidecar, nv.files, nv.vols

	return nil
}

// fill copies the staged volume files into the set and syncs it. was
// holds each one's path as downloaded and now its path at present: a file
// PAR2 gave its name back is first moved to the path the set knows it by,
// under which a later run finds and deletes it.
func (dv *directView) fill(ctx context.Context, was, now map[int]string) error {
	if err := dv.open(); err != nil {
		return err
	}

	for n, name := range was {
		if now[n] != name {
			if err := dv.root.Rename(now[n], name); err != nil {
				return err
			}
		}

		if err := dv.copyIn(ctx, n, name); err != nil {
			return fmt.Errorf("copy in %s: %w", name, err)
		}
	}

	return dv.sync()
}

// copyIn copies the volume file at name, volume n of the set, to where
// the mapping puts its bytes.
func (dv *directView) copyIn(ctx context.Context, n int, name string) error {
	f, err := dv.root.Open(name)
	if err != nil {
		return err
	}

	defer func() { _ = f.Close() }()

	m := dv.set.Mapping
	side := offsetStore{f: dv.sidecar, base: dv.set.SidecarOff[n]}

	return m.CopyIn(n, f, 0, m.Volumes[n].Size, func(file int, at int64, p []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}

		var dst rarmap.Store = side
		if file != rarmap.Sidecar {
			dst = dv.files[file]
		}

		if _, err := dst.WriteAt(p, at); err != nil {
			return err
		}

		if file != rarmap.Sidecar && dv.tallies != nil {
			dv.tallies[file].Add(at, int64(len(p)), crc32.ChecksumIEEE(p))
		}

		return nil
	})
}

// forget takes out of the download's tally what a repair wrote over, so
// that prove reads those parts of the files again. Bytes the repair did
// not touch are still vouched for by the tally. A range it cannot place
// costs the whole tally.
func (dv *directView) forget(repaired []damage) {
	if dv.tallies == nil {
		return
	}

	m := dv.set.Mapping

	for _, r := range repaired {
		// Only volumes the set holds were tallied.
		n, ok := dv.volume(r.name)
		if !ok || r.off >= m.Volumes[n].Size {
			continue
		}

		err := m.Locate(n, r.off, min(r.n, m.Volumes[n].Size-r.off), func(file int, at, n int64) {
			dv.tallies[file].Drop(at, n)
		})
		if err != nil {
			dv.tallies = nil
			return
		}
	}
}

// prove checks the files against the checksums in the RAR headers. Where
// the download tallied what it wrote, only the parts the tally does not
// cover are read: what never arrived and what a repair has written since
// (see forget). Without a tally, as after a resume, the files are read
// whole. It is the proof extraction gives the ordinary way, and the only
// one for a release without PAR2 files.
func (dv *directView) prove(ctx context.Context) error {
	m := dv.set.Mapping

	for k := range m.Files {
		if err := ctx.Err(); err != nil {
			return err
		}

		if dv.tallies != nil {
			n, err := dv.tallies[k].Fill(dv.files[k])
			if err != nil {
				return fmt.Errorf("check %q: %w", m.Files[k].Name, err)
			}

			dv.reread += n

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

		dv.reread += m.Files[k].Size

		if len(damaged) > 0 {
			return notDirect("%q does not match its checksum in volumes %v", m.Files[k].Name, damaged)
		}
	}

	return nil
}

// materialise writes every volume out as the file it would have been and
// deletes the set's own files. After it the work directory is what the
// ordinary way has at the same point: the volumes are files, under the
// names they have by now.
func (dv *directView) materialise(ctx context.Context) error {
	if err := dv.open(); err != nil {
		return err
	}

	defer dv.close()

	for n, name := range dv.set.Volumes {
		if err := ctx.Err(); err != nil {
			return err
		}

		// A volume a partial mapping does not place is a file already.
		if name == "" {
			continue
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

	if err := dv.root.RemoveAll(dv.set.Dir); err != nil {
		return err
	}

	// A volume PAR2 gave its name back gets it now, as its file would
	// have. From here on the work directory is an ordinary one, and a
	// rename that is cut off is one PAR2 makes again.
	for n, name := range dv.set.Volumes {
		if name != "" && dv.names[n] != name {
			if err := dv.root.Rename(name, dv.names[n]); err != nil {
				return err
			}
		}
	}

	return nil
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

// damage is a range of a file that PAR2 repair rebuilt.
type damage struct {
	name   string
	off, n int64
}

// repairedSlices lists what a repair of rep's damaged files rebuilt. It
// is never nil: an empty list says a repair ran and rebuilt nothing.
func repairedSlices(rep *par2.Report, sliceSize int64) []damage {
	out := []damage{}

	for _, r := range rep.Files {
		for _, i := range r.Bad {
			out = append(out, damage{name: r.Found, off: int64(i) * sliceSize, n: sliceSize})
		}
	}

	return out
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
