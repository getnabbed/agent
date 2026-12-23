package usenet

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// flushDownload returns a download of two files of four 1 kB parts each,
// with nothing fetched, and the articles of each part.
func flushDownload(t *testing.T) (*download, [][]workItem, [][][]byte) {
	t.Helper()

	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = root.Close() })

	if err := root.Mkdir(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}

	data, err := root.OpenRoot(dataDir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = data.Close() })

	e := New(slog.New(slog.DiscardHandler), SuiteOptions()...)
	t.Cleanup(func() { _ = e.Close() })

	d := &download{
		e: e, root: root, data: data, nzb: &NZB{},
		ckpt: &checkpoint{Files: map[int]*fileState{}}, ckptName: checkpointName,
		files: map[int]*outFile{}, sizes: map[int]int64{},
	}

	t.Cleanup(func() { _ = d.closeFiles() })

	var (
		items    [][]workItem
		articles [][][]byte
	)

	for i, name := range []string{"a.bin", "b.bin"} {
		content := randBytes(4_000)
		file := NZBFile{Name: name}

		items = append(items, nil)
		articles = append(articles, nil)

		for p := range 4 {
			art := EncodeYEnc(name, 4_000, int64(p*1_000+1), content[p*1_000:(p+1)*1_000], p+1, 4)
			seg := Segment{Number: p + 1, Bytes: int64(len(art)), MessageID: name}

			file.Segments = append(file.Segments, seg)
			items[i] = append(items[i], workItem{file: i, seg: p, segment: seg})
			articles[i] = append(articles[i], art)
		}

		d.nzb.Files = append(d.nzb.Files, file)
	}

	return d, items, articles
}

// decoded is an article as the read path hands it to write.
func decoded(t *testing.T, article []byte) *Part {
	t.Helper()

	part, err := DecodeYEnc(bytes.NewReader(article))
	if err != nil {
		t.Fatal(err)
	}

	return part
}

// storedCheckpoint reads the checkpoint a flush stored.
func storedCheckpoint(t *testing.T, d *download) *checkpoint {
	t.Helper()

	c, err := loadCheckpoint(d.root, d.ckptName)
	if err != nil {
		t.Fatal(err)
	}

	return c
}

// A flush syncs the files written since the one before, and closes a file
// once its articles are all fetched and it has been synced.
func TestFlushSyncsDirtyFilesAndClosesFinishedOnes(t *testing.T) {
	d, items, articles := flushDownload(t)

	if err := d.write(decoded(t, articles[0][0]), items[0][0]); err != nil {
		t.Fatal(err)
	}

	a := d.files[0]
	if a == nil || !a.dirty.Load() || a.users.Load() != 0 {
		t.Fatalf("got file %+v after a write, want it open, dirty and given back", a)
	}

	if err := d.flush(); err != nil {
		t.Fatal(err)
	}

	if a.dirty.Load() || d.files[0] != a {
		t.Fatal("got the file dirty or closed after a flush, want it synced and still open: articles remain")
	}

	if c := storedCheckpoint(t, d); !c.isDone(0, 0) || c.isDone(0, 1) {
		t.Fatal("got a checkpoint that does not match the one part written")
	}

	// Only the file written since is dirty for the next flush.
	if err := d.write(decoded(t, articles[1][2]), items[1][2]); err != nil {
		t.Fatal(err)
	}

	if a.dirty.Load() || !d.files[1].dirty.Load() {
		t.Fatal("got the wrong file marked dirty")
	}

	// A file whose articles are all fetched is closed by the flush that
	// syncs it; one still in a writer's hands is not.
	for p := 1; p < 4; p++ {
		if err := d.write(decoded(t, articles[0][p]), items[0][p]); err != nil {
			t.Fatal(err)
		}
	}

	d.fileDone(0)

	held, err := d.file(1)
	if err != nil {
		t.Fatal(err)
	}

	d.fileDone(1)

	if err := d.flush(); err != nil {
		t.Fatal(err)
	}

	if d.files[0] != nil || d.files[1] != held {
		t.Fatalf("got files %v after the flush, want a.bin closed and b.bin, which a writer holds, open", d.files)
	}

	if _, err := held.WriteAt([]byte("x"), 3_999); err != nil {
		t.Fatalf("got %v writing the held file", err)
	}

	if err := d.flush(); err != nil {
		t.Fatal(err)
	}

	if len(d.files) != 0 {
		t.Fatalf("got %d files open, want none", len(d.files))
	}

	if c := storedCheckpoint(t, d); !c.isDone(0, 3) || !c.isDone(1, 2) || c.isDone(1, 0) {
		t.Fatal("got a checkpoint that does not match the parts written")
	}

	// A closed file opens again for a late write, and for its final size.
	if err := d.write(decoded(t, articles[1][0]), items[1][0]); err != nil {
		t.Fatal(err)
	}

	if err := d.truncate(0, 4_000); err != nil {
		t.Fatal(err)
	}

	if d.files[0] != nil || d.files[1] == nil {
		t.Fatalf("got files %v, want a.bin closed after its truncate and b.bin open", d.files)
	}
}

// The checkpoint never claims data that is not synced: when a sync fails,
// no checkpoint is stored and the file stays dirty for the next flush.
func TestFlushStoresNoCheckpointWhenSyncFails(t *testing.T) {
	d, items, articles := flushDownload(t)

	if err := d.write(decoded(t, articles[0][0]), items[0][0]); err != nil {
		t.Fatal(err)
	}

	if err := d.write(decoded(t, articles[1][0]), items[1][0]); err != nil {
		t.Fatal(err)
	}

	// A closed handle makes the sync fail.
	_ = d.files[0].f.Close()
	_ = d.files[1].f.Close()

	if err := d.flush(); err == nil {
		t.Fatal("got no error from a flush whose sync failed")
	}

	if !d.files[0].dirty.Load() || !d.files[1].dirty.Load() {
		t.Fatal("got a file marked clean after its sync failed or was skipped")
	}

	if _, err := d.root.Stat(d.ckptName); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("got %v for the checkpoint, want none stored", err)
	}

	delete(d.files, 0)
	delete(d.files, 1)
}

// Writers and flushes run together: a write never waits for the lock on
// the file table through a sync, and every part ends up in the checkpoint
// and on disk.
func TestFlushWhileWriting(t *testing.T) {
	d, items, articles := flushDownload(t)

	stop := make(chan struct{})

	var flusher sync.WaitGroup

	flusher.Add(1)
	go func() {
		defer flusher.Done()

		for {
			select {
			case <-stop:
				return
			default:
				if err := d.flush(); err != nil {
					t.Errorf("flush: %v", err)
					return
				}
			}
		}
	}()

	var writers sync.WaitGroup

	for i := range items {
		for p := range items[i] {
			writers.Add(1)
			part := decoded(t, articles[i][p])

			go func() {
				defer writers.Done()

				if err := d.write(part, items[i][p]); err != nil {
					t.Errorf("write: %v", err)
				}

				if p == len(items[i])-1 {
					d.fileDone(i)
				}
			}()
		}
	}

	writers.Wait()
	close(stop)
	flusher.Wait()

	if err := d.flush(); err != nil {
		t.Fatal(err)
	}

	raw, err := d.root.ReadFile(d.ckptName)
	if err != nil {
		t.Fatal(err)
	}

	var c checkpoint
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}

	for i := range items {
		for p := range items[i] {
			if !c.isDone(i, p) {
				t.Fatalf("got part %d of file %d missing from the checkpoint", p, i)
			}
		}

		got, err := os.ReadFile(filepath.Join(d.data.Name(), d.nzb.Files[i].Name))
		if err != nil {
			t.Fatal(err)
		}

		var want []byte
		for _, art := range articles[i] {
			part, err := DecodeYEnc(bytes.NewReader(art))
			if err != nil {
				t.Fatal(err)
			}

			want = append(want, part.Data...)
		}

		if !bytes.Equal(got, want) {
			t.Fatalf("got different content in file %d", i)
		}
	}
}

// Writing behind asks for a file to be written out once enough has been
// written to it, holds the file like a writer while it does, and changes
// nothing a flush relies on: the file is still dirty until a flush syncs
// it, and a file that is not held is closed by that flush as before.
func TestWriteBehindLeavesFlushItsWork(t *testing.T) {
	d, items, articles := flushDownload(t)
	d.behind = make(chan struct{}, 1)

	for p := range 4 {
		if err := d.write(decoded(t, articles[0][p]), items[0][p]); err != nil {
			t.Fatal(err)
		}
	}

	o := d.files[0]

	// Less than the threshold: nobody was woken.
	if got := o.unsent.Load(); got != 4_000 || len(d.behind) != 0 {
		t.Fatalf("got %d bytes unsent and %d wake-ups after 4000 bytes, want 4000 and none", got, len(d.behind))
	}

	// Past it, the next write leaves a wake-up. The goroutine is started
	// only now, so that the wake-up is seen to be the write's.
	o.unsent.Store(writeBehindBytes)
	o.users.Add(1)

	if _, err := o.WriteAt([]byte{1}, 0); err != nil {
		t.Fatal(err)
	}

	if len(d.behind) != 1 {
		t.Fatalf("got %d wake-ups after the write past the threshold, want 1", len(d.behind))
	}

	stop := make(chan struct{})

	var wg sync.WaitGroup

	wg.Go(func() { d.writeBehind(stop) })

	// The goroutine takes a wake-up only between two rounds, and the
	// channel holds one. So the first send here returns once the write's
	// wake-up is taken, and the second once the round it started is over:
	// no clock says when the goroutine has done its work.
	for range 2 {
		d.behind <- struct{}{}
	}

	close(stop)
	wg.Wait()

	if o.unsent.Load() != 0 {
		t.Fatalf("got %d bytes unsent after the wake-up, want the count started over", o.unsent.Load())
	}

	if o.users.Load() != 0 || !o.dirty.Load() {
		t.Fatalf("got %d users and dirty %v, want the file given back and still dirty", o.users.Load(), o.dirty.Load())
	}

	d.fileDone(0)

	if err := d.flush(); err != nil {
		t.Fatal(err)
	}

	if _, open := d.files[0]; open {
		t.Fatal("got the finished file still open after the flush")
	}
}
