package usenet

import (
	"cmp"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path"
	"slices"
	"strconv"
	"sync"

	"github.com/getnabbed/agent/internal/fast"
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
// A volume whose headers cannot be read, because the article that holds
// them is missing, does not stop this. The set is then laid out from the
// volumes that can be read (rarmap.Layout.ResolvePartial), which places
// every volume whose position in the files the known headers determine.
// The others are downloaded as volume files like any ordinary file, and
// the description lists them as staged. Once PAR2 has repaired them,
// assembly reads their headers, checks that the whole set keeps what the
// partial layout promised, and copies their payload into the files
// (DirectSet.Extend, DirectSet.Commit).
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
	directVersion = 2
	sidecarName   = "sidecar"
)

// sidecarKey is the key of the sidecar in a download's file table.
const sidecarKey = -1

// storeKey is the key, in a download's file table, of the file of the set
// written once that is stored as f<store>. NZB files have keys from 0.
func storeKey(store int) int { return -(store + 2) }

// storePath is the path in the work directory of the file with that key.
func storePath(key int) string {
	if key == sidecarKey {
		return path.Join(directDir, sidecarName)
	}

	return path.Join(directDir, "f"+strconv.Itoa(-key-2))
}

// directState is the checkpoint's description of a set written once.
type directState struct {
	Version int             `json:"version"`
	Mapping *rarmap.Mapping `json:"mapping"`
	// Volumes holds, for each volume number, the index of the NZB file
	// that is that volume, and Names its path in the work directory. A
	// volume the mapping does not place has -1 and "".
	Volumes []int    `json:"volumes"`
	Names   []string `json:"names"`
	// Stores holds, for each file of the mapping, the number N of the file
	// direct/fN that stores it.
	Stores []int `json:"stores"`
	// Side holds where each placed volume's non-payload bytes start in the
	// sidecar, and SideSize the sidecar's size.
	Side     []int64 `json:"side"`
	SideSize int64   `json:"side_size"`
	// Staged lists the NZB files downloaded as files of their own that may
	// be volumes the mapping does not place yet, and StagedNames their
	// paths in the work directory. Only a partial mapping has any.
	Staged      []int    `json:"staged,omitempty"`
	StagedNames []string `json:"staged_names,omitempty"`
}

// newDirectState describes the set m laid out afresh: file k stored as fk
// and the volumes' non-payload bytes one after another in the sidecar.
func newDirectState(m *rarmap.Mapping) *directState {
	st := &directState{
		Version: directVersion, Mapping: m,
		Volumes: make([]int, len(m.Volumes)), Names: make([]string, len(m.Volumes)),
		Stores: make([]int, len(m.Files)), Side: make([]int64, len(m.Volumes)),
	}

	for k := range st.Stores {
		st.Stores[k] = k
	}

	for n := range m.Volumes {
		st.Volumes[n] = -1
		st.Side[n] = st.SideSize
		st.SideSize += m.Volumes[n].SidecarSize
	}

	return st
}

// placed reports whether the mapping places volume n in the set's files.
func (st *directState) placed(n int) bool {
	return st.Mapping.Volumes[n].State == rarmap.VolumeMapped
}

// valid reports whether the description holds together, without looking
// at the disk: its version and mapping are valid, every placed volume has
// its file and its own part of the sidecar, and every file its own store.
func (st *directState) valid() error {
	switch {
	case st.Version != directVersion:
		return fmt.Errorf("layout version %d, want %d", st.Version, directVersion)
	case st.Mapping == nil:
		return errors.New("no mapping")
	}

	m := st.Mapping
	if err := m.Validate(); err != nil {
		return err
	}

	switch {
	case len(st.Volumes) != len(m.Volumes) || len(st.Names) != len(m.Volumes) || len(st.Side) != len(m.Volumes):
		return fmt.Errorf("%d files named for %d volumes", len(st.Volumes), len(m.Volumes))
	case len(st.Stores) != len(m.Files):
		return fmt.Errorf("%d stores for %d files", len(st.Stores), len(m.Files))
	case len(st.Staged) != len(st.StagedNames) || (!m.Partial && len(st.Staged) > 0):
		return fmt.Errorf("%d staged files in a mapping that is partial: %v", len(st.Staged), m.Partial)
	case st.SideSize < 0:
		return fmt.Errorf("sidecar of %d bytes", st.SideSize)
	}

	seen := map[int]bool{}

	for _, store := range st.Stores {
		if store < 0 || seen[store] {
			return fmt.Errorf("store %d is used twice or not at all", store)
		}

		seen[store] = true
	}

	// The volumes' parts of the sidecar, in order, must not overlap.
	order := make([]int, 0, len(m.Volumes))
	files := map[int]bool{}

	for n := range m.Volumes {
		if st.placed(n) != (st.Volumes[n] >= 0) || st.placed(n) != (st.Names[n] != "") || files[st.Volumes[n]] {
			return fmt.Errorf("volume %d: placed %v, file %d", n, st.placed(n), st.Volumes[n])
		}

		files[st.Volumes[n]] = st.placed(n)

		if st.placed(n) && m.Volumes[n].SidecarSize > 0 {
			order = append(order, n)
		}
	}

	slices.SortFunc(order, func(a, b int) int { return cmp.Compare(st.Side[a], st.Side[b]) })

	var at int64

	for _, n := range order {
		if st.Side[n] < at || m.Volumes[n].SidecarSize > st.SideSize-st.Side[n] {
			return fmt.Errorf("volume %d: its part of the sidecar at %d overlaps another or the end", n, st.Side[n])
		}

		at = st.Side[n] + m.Volumes[n].SidecarSize
	}

	return nil
}

// check reports whether the description can be relied on: it is valid and
// every file it speaks of is there in full.
func (st *directState) check(root *os.Root) error {
	if err := st.valid(); err != nil {
		return err
	}

	want := map[string]int64{storePath(sidecarKey): st.SideSize}
	for k, f := range st.Mapping.Files {
		want[storePath(storeKey(st.Stores[k]))] = f.Size
	}

	for name, size := range want {
		fi, err := root.Lstat(name)
		if err != nil {
			return err
		}

		// Extend grows the sidecar of a partial set before the checkpoint
		// says so; what the set holds of it is unchanged.
		grown := st.Mapping.Partial && name == storePath(sidecarKey) && fi.Size() > size

		if !fi.Mode().IsRegular() || (fi.Size() != size && !grown) {
			return fmt.Errorf("%s is not a file of %d bytes", name, size)
		}
	}

	return nil
}

// DirectSet describes a RAR set that a download wrote straight into the
// files it holds. Its volumes do not exist as files: rarmap.Mapping.Open
// serves each one's bytes from Sidecar and Files.
//
// When Mapping.Partial is set, only the volumes the mapping places were
// written that way. The others were downloaded as files of their own,
// among Staged; see Extend.
type DirectSet struct {
	Mapping *rarmap.Mapping
	// Volumes holds, for each volume number, the path in the work
	// directory the volume would have had as a file, or "" for a volume
	// the mapping does not place. The download's result lists the volumes
	// under these paths.
	Volumes []string
	// Files holds the path of each file of Mapping.Files.
	Files []string
	// Sidecar is the path of the file that holds every placed volume's
	// bytes that are not payload, and SidecarOff where each volume's begin.
	Sidecar    string
	SidecarOff []int64
	// Dir is the directory that holds Files and Sidecar and nothing else.
	Dir string
	// Staged holds the paths, as downloaded, of the files that may be
	// volumes a partial mapping does not place.
	Staged []string

	st *directState
}

func (st *directState) set() *DirectSet {
	set := &DirectSet{
		Mapping: st.Mapping, Volumes: st.Names, Sidecar: storePath(sidecarKey), SidecarOff: st.Side,
		Dir: directDir, Staged: st.StagedNames, st: st,
	}

	for _, store := range st.Stores {
		set.Files = append(set.Files, storePath(storeKey(store)))
	}

	return set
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

	return st.set(), true, nil
}

// Extend lays out the whole of a set that was written under a partial
// mapping, once the headers of every volume can be read. full is the
// mapping of the whole set, and volumes gives, for each volume the
// partial mapping did not place, the path among Staged of the file that
// volume was downloaded as.
//
// It makes the files the whole set has and the partial one did not know
// of, grows the sidecar for the new volumes, and returns the set as it
// will be. Nothing written under the partial mapping moves: Extend fails
// unless full keeps every promise of it (rarmap.Mapping.Extends). The
// caller copies the staged volumes into the returned set, syncs its files
// and then calls Commit, which makes the checkpoint describe it; until
// then the partial set is what a crash leaves, and Extend can run again.
func (s *DirectSet) Extend(root *os.Root, full *rarmap.Mapping, volumes map[int]string) (*DirectSet, error) {
	old := s.st

	switch {
	case old == nil || !old.Mapping.Partial:
		return nil, errors.New("the set is not laid out from a partial mapping")
	case full.Partial:
		return nil, errors.New("the mapping to extend to is partial itself")
	case len(full.Files) > maxDirectFiles:
		return nil, fmt.Errorf("the set holds %d files, more than the %d kept open at once", len(full.Files), maxDirectFiles)
	}

	if err := full.Extends(old.Mapping); err != nil {
		return nil, err
	}

	st := newDirectState(full)
	st.SideSize = old.SideSize

	for n := range full.Volumes {
		if n < len(old.Volumes) && old.placed(n) {
			st.Volumes[n], st.Names[n], st.Side[n] = old.Volumes[n], old.Names[n], old.Side[n]
			continue
		}

		// A volume the partial mapping did not place: the file it was
		// downloaded as says which NZB file it is.
		k := slices.Index(old.StagedNames, volumes[n])
		if volumes[n] == "" || k < 0 {
			return nil, fmt.Errorf("no staged file is volume %d", n)
		}

		st.Volumes[n], st.Names[n] = old.Staged[k], volumes[n]
		st.Side[n] = st.SideSize
		st.SideSize += full.Volumes[n].SidecarSize
	}

	// A file keeps the store it has; a new one gets the next number free.
	next := 0
	for _, store := range old.Stores {
		next = max(next, store+1)
	}

	var made []int

	for k, f := range full.Files {
		if was := old.Mapping.FileIndex(f.Name); was >= 0 {
			st.Stores[k] = old.Stores[was]
			continue
		}

		st.Stores[k] = next
		made = append(made, k)
		next++
	}

	if err := st.valid(); err != nil {
		return nil, err
	}

	for _, k := range made {
		if err := resize(root, storePath(storeKey(st.Stores[k])), full.Files[k].Size, true); err != nil {
			return nil, err
		}
	}

	if err := resize(root, storePath(sidecarKey), st.SideSize, false); err != nil {
		return nil, err
	}

	return st.set(), nil
}

// resize gives the named file of a set its size, making it first if
// create is set. What a file already holds below that size stays.
func resize(root *os.Root, name string, size int64, create bool) error {
	flag := os.O_RDWR
	if create {
		flag |= os.O_CREATE
	}

	f, err := root.OpenFile(name, flag, 0o640)
	if err != nil {
		return err
	}

	err = f.Truncate(size)
	if cerr := f.Close(); err == nil {
		err = cerr
	}

	return err
}

// Commit records a set returned by Extend in the download's checkpoint,
// in place of the partial one it extends. Every file of the set must be
// synced first: from here on the staged volume files are not needed, and
// the caller deletes them.
func (s *DirectSet) Commit(root *os.Root) error {
	if s.st == nil || s.st.Mapping.Partial {
		return errors.New("the set is not a whole one made by Extend")
	}

	if err := s.st.check(root); err != nil {
		return err
	}

	ckpt, err := loadCheckpoint(root, checkpointName)
	if err != nil {
		return err
	}

	if ckpt.Direct == nil || !ckpt.Direct.Mapping.Partial {
		return errors.New("the checkpoint holds no partial set to replace")
	}

	ckpt.Direct = s.st

	raw, err := ckpt.snapshot()
	if err != nil {
		return err
	}

	return writeCheckpoint(root, checkpointName, raw)
}

// directRun is a set being written once by a download.
type directRun struct {
	d  *download
	m  *rarmap.Mapping
	st *directState
	// vol maps an NZB file index to its volume number, for the volumes
	// the mapping places.
	vol map[int]int
	// volumes serve the placed volumes' bytes back, for hashing what was
	// written ahead of its turn. A volume that is not placed has nil.
	volumes []*rarmap.VirtualVolume

	// tallies collect the CRC32 of what is written to each file of the
	// set, to check against the RAR headers without reading the files. A
	// resumed run has none: its files are read instead.
	tallyMu sync.Mutex
	tallies []*rarmap.Tally
}

// holds reports whether NZB file i is a volume of the set that is written
// straight into the set's files.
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
		return runStore{d: r.d, key: sidecarKey, base: r.st.Side[vol]}
	}

	return runStore{d: r.d, key: storeKey(r.st.Stores[file])}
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

// newDirectRun prepares to write the set st describes into files already
// made.
func (d *download) newDirectRun(st *directState) (*directRun, error) {
	m := st.Mapping
	r := &directRun{d: d, m: m, st: st, vol: map[int]int{}, volumes: make([]*rarmap.VirtualVolume, len(m.Volumes))}

	stores := make([]rarmap.Store, len(m.Files))
	for k := range stores {
		stores[k] = r.store(0, k)
	}

	for n, i := range st.Volumes {
		if !st.placed(n) {
			continue
		}

		r.vol[i] = n

		v, err := m.Open(n, r.store(n, rarmap.Sidecar), stores)
		if err != nil {
			return nil, err
		}

		r.volumes[n] = v
	}

	return r, nil
}

// setupDirect starts writing the set m once: it makes the set's files,
// copies in the probed articles from the volumes' own files, stores the
// description in the checkpoint and deletes those files. files holds the
// NZB file that is each volume m places, and staged the NZB files that
// may be the volumes it does not. On an error nothing is left behind and
// the download goes on the ordinary way.
func (d *download) setupDirect(m *rarmap.Mapping, files map[int]int, staged []int) (err error) {
	if err := d.root.RemoveAll(directDir); err != nil {
		return err
	}

	if err := d.root.Mkdir(directDir, 0o750); err != nil {
		return err
	}

	st := newDirectState(m)

	for n := range m.Volumes {
		if st.placed(n) {
			st.Volumes[n] = files[n]
			st.Names[n] = path.Join(dataDir, d.nzb.Files[files[n]].Name)
		}
	}

	for _, i := range staged {
		st.Staged = append(st.Staged, i)
		st.StagedNames = append(st.StagedNames, path.Join(dataDir, d.nzb.Files[i].Name))
	}

	if err := st.valid(); err != nil {
		return err
	}

	r, err := d.newDirectRun(st)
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
	sizes := map[int]int64{sidecarKey: st.SideSize}
	for k, f := range m.Files {
		sizes[storeKey(st.Stores[k])] = f.Size
	}

	for key, size := range sizes {
		if err := d.createStore(key, size); err != nil {
			return err
		}
	}

	// Assembly puts the files in place by linking them, so that a crash
	// loses nothing. A file system without links is not written once.
	probe := path.Join(directDir, "link")
	if err := d.root.Link(storePath(sidecarKey), probe); err != nil {
		return fmt.Errorf("the work directory cannot link files: %w", err)
	}

	if err := d.root.Remove(probe); err != nil {
		return err
	}

	r.tallies = make([]*rarmap.Tally, len(m.Files))
	for k := range r.tallies {
		r.tallies[k] = m.NewTally(k).Fine()
	}

	for i, n := range r.vol {
		if err := d.copyIn(r, n, i); err != nil {
			return fmt.Errorf("copy in %s: %w", d.nzb.Files[i].Name, err)
		}
	}

	// The flush syncs what was copied in before it stores the checkpoint
	// that speaks of it.
	d.ckpt.setDirect(st)

	if err := d.flush(); err != nil {
		return err
	}

	d.direct = r

	for i := range r.vol {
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

	o := &outFile{f: f, behind: d.behind}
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
		d.paths.GaveUp(fast.WriteOnce.String(), fmt.Sprintf("the set written once so far could not be continued (%v); its volumes are downloaded again", err))

		_ = d.root.RemoveAll(directDir)

		// The staged files of a partial layout are ordinary downloads and
		// stay as they are.
		for _, i := range st.Volumes {
			if i < 0 || i >= len(d.nzb.Files) {
				continue
			}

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
	for i := range r.vol {
		d.dropStaged(i)
	}
}

func (d *download) reopenDirect(st *directState) (*directRun, error) {
	if !d.e.on(fast.WriteOnce) {
		return nil, errors.New("writing once is turned off")
	}

	if err := st.check(d.root); err != nil {
		return nil, err
	}

	seen := map[int]bool{}

	// named reports whether name is the path of NZB file i, met here for
	// the first time.
	named := func(i int, name string) bool {
		if i < 0 || i >= len(d.nzb.Files) || seen[i] {
			return false
		}

		seen[i] = true

		return name == path.Join(dataDir, d.nzb.Files[i].Name)
	}

	for n, i := range st.Volumes {
		if st.placed(n) && !named(i, st.Names[n]) {
			return nil, fmt.Errorf("volume %d is not file %d of the nzb", n, i)
		}
	}

	for k, i := range st.Staged {
		if !named(i, st.StagedNames[k]) {
			return nil, fmt.Errorf("staged file %d is not file %d of the nzb", k, i)
		}
	}

	return d.newDirectRun(st)
}
