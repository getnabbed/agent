package usenet

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"sync"
)

const (
	checkpointName = ".nabbed-usenet.json"
	// fetchCheckpointName tracks FetchFiles, so fetching deferred files never
	// disturbs the download's own checkpoint.
	fetchCheckpointName = ".nabbed-usenet-fetch.json"
)

// checkpoint records which segments are on disk, so a restarted download
// skips them. It is saved only after the data files have been fsynced.
type checkpoint struct {
	mu    sync.Mutex
	Files map[int]*fileState `json:"files"`
	// Direct describes the RAR set being written straight into the files
	// it holds, if any; see direct.go. The segments of its volumes are on
	// disk in those files, not in volume files.
	Direct *directState `json:"direct,omitempty"`
}

type fileState struct {
	// Done is a bitset over the file's segment indexes.
	Done []uint64 `json:"done"`
	// Size is the decoded file size from =ybegin, once known.
	Size int64 `json:"size,omitempty"`
}

func (c *checkpoint) file(i int) *fileState {
	fs, ok := c.Files[i]
	if !ok {
		fs = &fileState{}
		c.Files[i] = fs
	}

	return fs
}

func (c *checkpoint) isDone(file, seg int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	fs, ok := c.Files[file]

	return ok && seg/64 < len(fs.Done) && fs.Done[seg/64]&(1<<(seg%64)) != 0
}

func (c *checkpoint) markDone(file, seg int, size int64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	fs := c.file(file)
	for len(fs.Done) <= seg/64 {
		fs.Done = append(fs.Done, 0)
	}

	fs.Done[seg/64] |= 1 << (seg % 64)

	if size > 0 {
		fs.Size = size
	}
}

func (c *checkpoint) size(file int) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()

	if fs, ok := c.Files[file]; ok {
		return fs.Size
	}

	return 0
}

func loadCheckpoint(root *os.Root, name string) (*checkpoint, error) {
	c := &checkpoint{Files: map[int]*fileState{}}

	raw, err := root.ReadFile(name)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}

	if err != nil {
		return nil, err
	}

	if err := json.Unmarshal(raw, c); err != nil || c.Files == nil {
		// A corrupt checkpoint only costs a re-download.
		return &checkpoint{Files: map[int]*fileState{}}, nil
	}

	return c, nil
}

// snapshot serialises the checkpoint as it is now.
func (c *checkpoint) snapshot() ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return json.Marshal(c)
}

// writeCheckpoint stores a snapshot taken earlier. The new file is synced
// before it replaces the old one, so a power cut leaves one or the other,
// never an empty file that would cost the whole download again.
func writeCheckpoint(root *os.Root, name string, raw []byte) error {
	tmp := name + ".tmp"

	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}

	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return err
	}

	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}

	if err := f.Close(); err != nil {
		return err
	}

	return root.Rename(tmp, name)
}

// forget drops what is known of a file, so its articles are fetched again.
func (c *checkpoint) forget(file int) {
	c.mu.Lock()
	defer c.mu.Unlock()

	delete(c.Files, file)
}

// setDirect replaces the description of the set written once.
func (c *checkpoint) setDirect(s *directState) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.Direct = s
}

// direct returns the description of the set written once, or nil.
func (c *checkpoint) direct() *directState {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.Direct
}
