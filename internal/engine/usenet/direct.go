package usenet

import (
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path"
	"strconv"
	"sync"

	"github.com/getnabbed/agent/internal/postproc/rarmap"
)

// Direct layout: writing a stored RAR set once.
//
// A stored (uncompressed) file inside a RAR set is the volumes' payload
// laid end to end. When the probe has read the headers of every volume
// and rarmap has resolved them into a mapping, each decoded article of a
// volume is split by that mapping: payload bytes go straight to their
// place in the file they belong to, and the few bytes that are not
// payload (headers, recovery records) go to the set's sidecar. No volume
// file is written and nothing is extracted afterwards.
//
// The files live in the work directory under direct/: f0, f1, … in the
// order of the mapping's files, and one sidecar holding every volume's
// non-payload bytes one after another. Names from the RAR headers are
// never used here; assembly sanitises them when it puts the files in
// place. Assembly still sees every volume, byte for byte, through
// rarmap.VirtualVolume, so PAR2 verifies and repairs the volumes as if
// they were files, and it checks the RAR checksums of the files too.
//
// The checkpoint records the mapping, which NZB file is which volume, and
// a layout version, so a resumed run goes on writing into the same files.
// Its segment bits keep their rule: a bit is set only after every file
// the article went to is synced. The description is stored only after the
// probed articles have been copied in and synced; until then the volumes'
// own files hold them, and a crash leaves an ordinary download.

const (
	// directDir holds the files of a set written once, inside the work
	// directory.
	directDir = "direct"
	// directVersion is the version of this layout. A checkpoint with
	// another one is not continued.
	directVersion = 1
	sidecarName   = "sidecar"
)

// storeKey is the key, in a download's file table, of file number file of
// the set written once, or of the sidecar. NZB files have keys from 0.
func storeKey(file int) int {
	if file == rarmap.Sidecar {
		return -1
	}

	return -(file + 2)
}

// storePath is the path in the work directory of the file with that key.
func storePath(key int) string {
	if key == -1 {
		return path.Join(directDir, sidecarName)
	}

	return path.Join(directDir, "f"+strconv.Itoa(-key-2))
}

// directState is the checkpoint's description of a set written once.
type directState struct {
	Version int             `json:"version"`
	Mapping *rarmap.Mapping `json:"mapping"`
	// Volumes holds, for each volume number, the index of the NZB file
	// that is that volume, and Names its path in the work directory.
	Volumes []int    `json:"volumes"`
	Names   []string `json:"names"`
}

// check reports whether the description can be relied on: its version
// and mapping are valid, and every file it speaks of is there in full.
func (st *directState) check(root *os.Root) error {
	switch {
	case st.Version != directVersion:
		return fmt.Errorf("layout version %d, want %d", st.Version, directVersion)
	case st.Mapping == nil:
		return errors.New("no mapping")
	}

	if err := st.Mapping.Validate(); err != nil {
		return err
	}

	if st.Mapping.Partial || len(st.Volumes) != len(st.Mapping.Volumes) || len(st.Names) != len(st.Volumes) {
		return fmt.Errorf("%d files named for %d volumes", len(st.Volumes), len(st.Mapping.Volumes))
	}

	want := map[string]int64{storePath(storeKey(rarmap.Sidecar)): sidecarOffsets(st.Mapping)[len(st.Mapping.Volumes)]}
	for k, f := range st.Mapping.Files {
		want[storePath(storeKey(k))] = f.Size
	}

	for name, size := range want {
		fi, err := root.Lstat(name)
		if err != nil {
			return err
		}

		if !fi.Mode().IsRegular() || fi.Size() != size {
			return fmt.Errorf("%s is not a file of %d bytes", name, size)
		}
	}

	return nil
}

// sidecarOffsets returns where each volume's non-payload bytes start in
// the sidecar, and after the last one the sidecar's size.
func sidecarOffsets(m *rarmap.Mapping) []int64 {
	out := make([]int64, len(m.Volumes)+1)
	for n := range m.Volumes {
		out[n+1] = out[n] + m.Volumes[n].SidecarSize
	}

	return out
}

// DirectSet describes a RAR set that a download wrote straight into the
// files it holds. Its volumes do not exist as files: rarmap.Mapping.Open
// serves each one's bytes from Sidecar and Files.
type DirectSet struct {
	Mapping *rarmap.Mapping
	// Volumes holds, for each volume number, the path in the work
	// directory the volume would have had as a file. The download's
	// result lists the volumes under these paths.
	Volumes []string
	// Files holds the path of each file of Mapping.Files.
	Files []string
	// Sidecar is the path of the file that holds every volume's bytes
	// that are not payload, and SidecarOff where each volume's begin.
	Sidecar    string
	SidecarOff []int64
	// Dir is the directory that holds Files and Sidecar and nothing else.
	Dir string
}

// LoadDirect returns the set the finished download in root wrote once.
// ok is false when there is none, or when its files are no longer all
// there, as after assembly has put them in place.
func LoadDirect(root *os.Root) (set *DirectSet, ok bool, err error) {
	ckpt, err := loadCheckpoint(root, checkpointName)
	if err != nil {
		return nil, false, err
	}

	st := ckpt.Direct
	if st == nil || st.check(root) != nil {
		return nil, false, nil
	}

	set = &DirectSet{
		Mapping: st.Mapping, Volumes: st.Names,
		Sidecar: storePath(storeKey(rarmap.Sidecar)), SidecarOff: sidecarOffsets(st.Mapping), Dir: directDir,
	}

	for k := range st.Mapping.Files {
		set.Files = append(set.Files, storePath(storeKey(k)))
	}

	return set, true, nil
}

// directRun is a set being written once by a download.
type directRun struct {
	d *download
	m *rarmap.Mapping
	// vol maps an NZB file index to its volume number.
	vol     map[int]int
	sideOff []int64
	// volumes serve the volumes' bytes back, for hashing what was written
	// ahead of its turn.
	volumes []*rarmap.VirtualVolume

	// tallies collect the CRC32 of what is written to each file of the
	// set, to check against the RAR headers without reading the files. A
	// resumed run has none: its files are read instead.
	tallyMu sync.Mutex
	tallies []*rarmap.Tally
}

// holds reports whether NZB file i is a volume of the set.
func (r *directRun) holds(i int) bool {
	if r == nil {
		return false
	}

	_, ok := r.vol[i]

	return ok
}

// runStore is a file of the set, or one volume's part of the sidecar,
// reached through the download's file table so that flush syncs it.
type runStore struct {
	d    *download
	key  int
	base int64
}

// ReadAt implements io.ReaderAt.
func (s runStore) ReadAt(p []byte, off int64) (int, error) {
	o, err := s.d.file(s.key)
	if err != nil {
		return 0, err
	}

	defer o.users.Add(-1)

	return o.f.ReadAt(p, s.base+off)
}

// WriteAt implements io.WriterAt.
func (s runStore) WriteAt(p []byte, off int64) (int, error) {
	o, err := s.d.file(s.key)
	if err != nil {
		return 0, err
	}

	return o.WriteAt(p, s.base+off)
}

// store returns where the bytes of volume vol that belong to file live.
func (r *directRun) store(vol, file int) runStore {
	if file == rarmap.Sidecar {
		return runStore{d: r.d, key: storeKey(file), base: r.sideOff[vol]}
	}

	return runStore{d: r.d, key: storeKey(file)}
}

// write returns the function that puts the pieces of volume vol where
// the mapping says and tallies their checksums.
func (r *directRun) write(vol int) rarmap.WriteFunc {
	return func(file int, at int64, p []byte) error {
		if _, err := r.store(vol, file).WriteAt(p, at); err != nil {
			return &diskError{err}
		}

		if file != rarmap.Sidecar && r.tallies != nil {
			crc := crc32.ChecksumIEEE(p)

			r.tallyMu.Lock()
			r.tallies[file].Add(at, int64(len(p)), crc)
			r.tallyMu.Unlock()
		}

		return nil
	}
}

// writeDirect writes one decoded article of NZB file i, a volume of the
// set, at its offset in the volume.
func (d *download) writeDirect(i int, off int64, data []byte) error {
	r := d.direct
	n := r.vol[i]

	if size := r.m.Volumes[n].Size; off < 0 || int64(len(data)) > size-off {
		return fmt.Errorf("%w: %w: part at %d runs past the volume's %d bytes", errDamaged, errBadPart, off, size)
	}

	return r.m.Split(n, off, data, r.write(n))
}

// newDirectRun prepares to write the set m, whose volume n is NZB file
// files[n], into files already made.
func (d *download) newDirectRun(m *rarmap.Mapping, files []int) (*directRun, error) {
	r := &directRun{d: d, m: m, vol: map[int]int{}, sideOff: sidecarOffsets(m)}

	stores := make([]rarmap.Store, len(m.Files))
	for k := range stores {
		stores[k] = r.store(0, k)
	}

	for n, i := range files {
		r.vol[i] = n

		v, err := m.Open(n, r.store(n, rarmap.Sidecar), stores)
		if err != nil {
			return nil, err
		}

		r.volumes = append(r.volumes, v)
	}

	return r, nil
}

// setupDirect starts writing the set m once: it makes the set's files,
// copies in the probed articles from the volumes' own files, stores the
// description in the checkpoint and deletes those files. On an error
// nothing is left behind and the download goes on the ordinary way.
func (d *download) setupDirect(m *rarmap.Mapping, files []int) (err error) {
	if err := d.root.RemoveAll(directDir); err != nil {
		return err
	}

	if err := d.root.Mkdir(directDir, 0o750); err != nil {
		return err
	}

	r, err := d.newDirectRun(m, files)
	if err != nil {
		return err
	}

	defer func() {
		if err != nil {
			d.ckpt.setDirect(nil)
			d.closeStores()
			_ = d.root.RemoveAll(directDir)
		}
	}()

	// Every file gets its full size at once, sparse, so a read of a part
	// not yet written returns zeros, as a volume file would.
	sizes := map[int]int64{storeKey(rarmap.Sidecar): r.sideOff[len(m.Volumes)]}
	for k, f := range m.Files {
		sizes[storeKey(k)] = f.Size
	}

	for key, size := range sizes {
		if err := d.createStore(key, size); err != nil {
			return err
		}
	}

	// Assembly puts the files in place by linking them, so that a crash
	// loses nothing. A file system without links is not written once.
	probe := path.Join(directDir, "link")
	if err := d.root.Link(storePath(storeKey(rarmap.Sidecar)), probe); err != nil {
		return fmt.Errorf("the work directory cannot link files: %w", err)
	}

	if err := d.root.Remove(probe); err != nil {
		return err
	}

	r.tallies = make([]*rarmap.Tally, len(m.Files))
	for k := range r.tallies {
		r.tallies[k] = m.NewTally(k)
	}

	st := &directState{Version: directVersion, Mapping: m, Volumes: files}

	for n, i := range files {
		name := d.nzb.Files[i].Name
		st.Names = append(st.Names, path.Join(dataDir, name))

		if err := d.copyIn(r, n, i); err != nil {
			return fmt.Errorf("copy in %s: %w", name, err)
		}
	}

	// The flush syncs what was copied in before it stores the checkpoint
	// that speaks of it.
	d.ckpt.setDirect(st)

	if err := d.flush(); err != nil {
		return err
	}

	d.direct = r

	for _, i := range files {
		d.dropStaged(i)
	}

	return nil
}

// copyIn moves the probed articles of NZB file i, volume n, from the
// volume's own file to where the mapping puts them.
func (d *download) copyIn(r *directRun, n, i int) error {
	spans := d.spansOf(i)
	if len(spans) == 0 {
		return nil
	}

	src, err := d.data.Open(d.nzb.Files[i].Name)
	if err != nil {
		return err
	}

	defer func() { _ = src.Close() }()

	for _, s := range spans {
		if err := r.m.CopyIn(n, src, s.off, s.n, r.write(n)); err != nil {
			return err
		}
	}

	return nil
}

// createStore makes the file with the given key, size bytes long, and
// puts it in the file table.
func (d *download) createStore(key int, size int64) error {
	// The mode extraction gives the files it writes.
	f, err := d.root.OpenFile(storePath(key), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return err
	}

	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		return err
	}

	o := &outFile{f: f}
	o.dirty.Store(true)

	d.filesMu.Lock()
	d.files[key] = o
	d.filesMu.Unlock()

	return nil
}

// closeStores closes the set's files and takes them out of the file table.
func (d *download) closeStores() {
	d.filesMu.Lock()
	defer d.filesMu.Unlock()

	for key, o := range d.files {
		if key < 0 {
			_ = o.f.Close()
			delete(d.files, key)
		}
	}
}

// dropStaged deletes the own file of NZB file i, a volume now written
// once. A failure only leaves a stray file that assembly removes.
func (d *download) dropStaged(i int) {
	d.filesMu.Lock()
	if o, ok := d.files[i]; ok {
		_ = o.f.Close()
		delete(d.files, i)
	}
	d.filesMu.Unlock()

	if err := d.data.Remove(d.nzb.Files[i].Name); err != nil && !errors.Is(err, os.ErrNotExist) {
		d.e.log.Debug("remove staged volume", "file", d.nzb.Files[i].Name, "err", err)
	}
}

// resumeDirect continues the set the checkpoint says was being written
// once. If that cannot be relied on, or writing once has been turned off
// since, the set's files are deleted and its volumes forgotten, so they
// are downloaded again the ordinary way.
func (d *download) resumeDirect() {
	st := d.ckpt.direct()
	if st == nil {
		// What a run that never got to store its layout left behind.
		if err := d.root.RemoveAll(directDir); err != nil {
			d.e.log.Debug("remove unused direct layout", "err", err)
		}

		return
	}

	r, err := d.reopenDirect(st)
	if err != nil {
		d.e.log.Warn("cannot go on writing the rar set once; downloading its volumes again", "err", err)

		_ = d.root.RemoveAll(directDir)

		for _, i := range st.Volumes {
			d.ckpt.forget(i)

			d.sizesMu.Lock()
			delete(d.sizes, i)
			d.sizesMu.Unlock()
		}

		d.ckpt.setDirect(nil)

		return
	}

	d.direct = r

	// A crash between storing the layout and deleting the volumes' own
	// files leaves those behind.
	for _, i := range st.Volumes {
		d.dropStaged(i)
	}
}

func (d *download) reopenDirect(st *directState) (*directRun, error) {
	if !d.e.singlePass {
		return nil, errors.New("writing once is turned off")
	}

	if err := st.check(d.root); err != nil {
		return nil, err
	}

	seen := map[int]bool{}

	for n, i := range st.Volumes {
		if i < 0 || i >= len(d.nzb.Files) || seen[i] || st.Names[n] != path.Join(dataDir, d.nzb.Files[i].Name) {
			return nil, fmt.Errorf("volume %d is not file %d of the nzb", n, i)
		}

		seen[i] = true
	}

	return d.newDirectRun(st.Mapping, st.Volumes)
}
