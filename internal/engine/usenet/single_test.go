package usenet_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/getnabbed/agent/internal/engine"
	"github.com/getnabbed/agent/internal/engine/usenet"
	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/par2"
	"github.com/getnabbed/agent/internal/par2/par2test"
	"github.com/getnabbed/agent/internal/postproc"
	"github.com/getnabbed/agent/internal/testsize"
)

func random(seed uint64, n int) []byte {
	rng := rand.New(rand.NewPCG(seed, 5))

	out := make([]byte, n)
	for i := range out {
		out[i] = byte(rng.IntN(256))
	}

	return out
}

// tree reads every regular file under dir, by slash path.
func tree(t *testing.T, dir string) map[string][]byte {
	t.Helper()

	out := map[string][]byte{}

	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}

		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(dir, p)
		out[filepath.ToSlash(rel)] = data

		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	return out
}

// A release whose PAR2 files are posted under names that say nothing, as
// fully obfuscated posts are: the index is known by its content, the
// recovery volumes are left for repair, and repair finds and fetches them.
// With the single pass off the volumes are downloaded like any file, and
// assembly still knows them for what they are.
func TestObfuscatedPAR2IsKnownByContent(t *testing.T) {
	movie := random(1, 40_000)
	set := par2test.New(1024, []par2test.File{{Name: "movie.mkv", Data: movie}})

	files := map[string][]byte{
		"5f3a9c0e7b1d4a62": movie,
		"0d9e8c7b6a5f4e3d": set.Index(),
		"a1b2c3d4e5f60718": set.Volume(0, 2),
		"ffeeddccbbaa9988": set.Volume(2, 5),
	}

	for _, single := range []bool{true, false} {
		srv := usenet.NewTestServer(t)

		// Part 4 holds bytes 15000-19999: five slices of 1 KiB and part of
		// a sixth.
		job := srv.Post(t, files, 5000, map[string]bool{"5f3a9c0e7b1d4a62-4@test": true})

		e := srv.Engine(t, 4)
		e.SetSinglePass(single)

		res, err := e.Download(context.Background(), job, nil)
		if err != nil {
			t.Fatal(err)
		}

		slices.Sort(res.Deferred)

		if single {
			if want := []string{"a1b2c3d4e5f60718", "ffeeddccbbaa9988"}; !slices.Equal(res.Deferred, want) {
				t.Fatalf("got deferred %v, want the two recovery volumes %v", res.Deferred, want)
			}

			if a, b := res.DeferredBlocks["a1b2c3d4e5f60718"], res.DeferredBlocks["ffeeddccbbaa9988"]; a < 2 || b < 5 || a >= b {
				t.Fatalf("got %d and %d blocks estimated, want at least the 2 and 5 the volumes hold", a, b)
			}

			for _, name := range res.Deferred {
				if _, err := os.Lstat(filepath.Join(job.Dir, "data", name)); err == nil {
					t.Fatalf("deferred volume %s was left in the work directory", name)
				}
			}
		} else if len(res.Deferred) != 0 {
			t.Fatalf("got deferred %v with the single pass off, want none: the names say nothing", res.Deferred)
		}

		if res.MissingArticles != 1 || len(res.Files) != 4-len(res.Deferred) {
			t.Fatalf("got %d missing articles and %d files, want 1 and %d", res.MissingArticles, len(res.Files), 4-len(res.Deferred))
		}

		a := &postproc.Assembler{Fast: e.Fast(), Log: slog.New(slog.DiscardHandler), Fetcher: e}

		out, err := a.Assemble(context.Background(), job, res)
		if err != nil {
			t.Fatalf("single pass %v: %v", single, err)
		}

		if len(out.Files) != 1 || out.Files[0].Path != "data/movie.mkv" {
			t.Fatalf("single pass %v: got files %+v, want only the repaired, renamed movie", single, out.Files)
		}

		got := tree(t, filepath.Join(job.Dir, "data"))
		if len(got) != 1 || !bytes.Equal(got["movie.mkv"], movie) {
			t.Fatalf("single pass %v: got %d files in data, want the movie alone, byte for byte", single, len(got))
		}
	}
}

// readCounter counts the bytes read from the files of an fs.FS.
type readCounter struct {
	fs.FS
	read atomic.Int64
}

func (c *readCounter) Open(name string) (fs.File, error) {
	f, err := c.FS.Open(name)
	if err != nil {
		return nil, err
	}

	return &countedFile{File: f, c: c}, nil
}

type countedFile struct {
	fs.File
	c *readCounter
}

func (f *countedFile) Seek(off int64, whence int) (int64, error) {
	return f.File.(io.Seeker).Seek(off, whence)
}

func (f *countedFile) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	f.c.read.Add(int64(n))

	return n, err
}

func verify(t *testing.T, job engine.Job, index string, names []string, h *par2.Hasher) (*par2.Report, int64) {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join(job.Dir, "data", index))
	if err != nil {
		t.Fatal(err)
	}

	p := par2.NewParser()
	if err := p.Read(bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}

	set, err := p.Set()
	if err != nil {
		t.Fatal(err)
	}

	counted := &readCounter{FS: os.DirFS(job.Dir)}

	rep, err := par2.Verify(context.Background(), counted, set, names, par2.VerifyOptions{
		Target: func(f *par2.File) string { return "data/" + f.Name },
		Hasher: h,
	})
	if err != nil {
		t.Fatal(err)
	}

	return rep, counted.read.Load()
}

// A download hashes its files slice by slice while it writes them:
// verification afterwards reads only the 16 KiB that identify each file,
// each file's last slice, which is hashed with its padding, and the
// slices a missing article reaches into. It finds exactly what a
// verification that reads everything finds.
func TestSinglePassHashesWhileWriting(t *testing.T) {
	a, b := random(2, 300_000), random(3, 123_457)
	set := par2test.New(4096, []par2test.File{{Name: "a.bin", Data: a}, {Name: "b.bin", Data: b}})

	files := map[string][]byte{
		"a.bin": a, "b.bin": b, "set.par2": set.Index(), par2test.VolumeName("set", 0, 4): set.Volume(0, 4),
	}

	names := []string{"data/a.bin", "data/b.bin"}

	for _, c := range []struct {
		name     string
		drop     map[string]bool
		needed   int
		wantRead int64
	}{
		// The last slices hold 300000 and 123457 bytes modulo 4096.
		{name: "clean", wantRead: 2*16384 + 992 + 577},
		// Part 12 of b.bin holds bytes 110000-119999: slices 26 to 29.
		{name: "missing article", drop: map[string]bool{"b.bin-12@test": true}, needed: 4, wantRead: 2*16384 + 992 + 577 + 4*4096},
	} {
		srv := usenet.NewTestServer(t)
		job := srv.Post(t, files, 10_000, c.drop)
		e := srv.EngineWith(t, 6, fast.HashWhileWriting)

		res, err := e.Download(context.Background(), job, nil)
		if err != nil {
			t.Fatal(err)
		}

		if len(res.Deferred) != 1 {
			t.Fatalf("%s: got deferred %v, want the recovery volume", c.name, res.Deferred)
		}

		proof := e.TakeProof(job.Dir)
		if proof == nil || proof.Hasher == nil {
			t.Fatalf("%s: got no hashing from the download", c.name)
		}

		if again := e.TakeProof(job.Dir); again != nil {
			t.Fatalf("%s: got the download's hashing a second time, want it handed out once", c.name)
		}

		plain, all := verify(t, job, "set.par2", names, nil)
		got, read := verify(t, job, "set.par2", names, proof.Hasher)

		if got.Needed != plain.Needed || got.Needed != c.needed || got.Complete() != plain.Complete() {
			t.Fatalf("%s: got %d slices needed with the download's hashing and %d without, want %d", c.name, got.Needed, plain.Needed, c.needed)
		}

		if read != c.wantRead {
			t.Fatalf("%s: got %d bytes read back, want %d (reading everything takes %d)", c.name, read, c.wantRead, all)
		}
	}
}

// Slices are whatever the poster chose: the size of an article, two
// articles, half an article, or a size that is no multiple either way,
// where a lost article damages every slice it reaches into. One file
// posted as it is, with one article lost in the middle and one at the
// very end: the download's hashing finds exactly the slices a
// verification that reads everything finds, verification reads those
// slices and the file's last one and nothing else, and after repair the
// file is the one that was posted.
func TestSinglePassSliceSizes(t *testing.T) {
	t.Parallel()

	const (
		article = 10_000
		size    = 20*article + 4_321
	)

	data := random(11, size)

	// Under the race detector with coverage (testsize) three of the seven
	// slice sizes are run: the article's, one smaller that does not line
	// up with it and one of several articles. The loss of article 8 alone
	// is left to the run that loses 3, 4 and 15. A slice inside an
	// article, one that is an article and one across several are still
	// there, with nothing lost, the last article lost, and two lost side
	// by side. The sizes stay, since what is read back is counted in
	// bytes; the data is decoded as BulkEngineWith says.
	sliceSizes := []int64{article, 2 * article, article / 2, 4096, 7_000, 12_344, 64_000}
	losses := [][]int{nil, {8}, {21}, {3, 4, 15}}

	if testsize.Reduced() {
		sliceSizes, losses = []int64{article, 4096, 64_000}, [][]int{nil, {21}, {3, 4, 15}}
	}

	for _, sliceSize := range sliceSizes {
		for _, lost := range losses {
			t.Run(fmt.Sprintf("slices of %d/lost %v", sliceSize, lost), func(t *testing.T) {
				set := par2test.New(int(sliceSize), []par2test.File{{Name: "movie.mkv", Data: data}})

				total := (size + sliceSize - 1) / sliceSize
				blocks := int(total)

				files := map[string][]byte{
					"movie.mkv": data, "movie.par2": set.Index(), par2test.VolumeName("movie", 0, blocks): set.Volume(0, blocks),
				}

				// What reading everything must find, and what hashing while
				// writing leaves to read: the slices the lost articles
				// reach into and the file's last one, once each.
				drop := map[string]bool{}
				unread := map[int64]bool{total - 1: true}
				bad := map[int64]bool{}

				for _, part := range lost {
					drop[fmt.Sprintf("movie.mkv-%d@test", part)] = true

					off := int64(part-1) * article
					end := min(off+article, size)

					for i := off / sliceSize; i*sliceSize < end; i++ {
						unread[i], bad[i] = true, true
					}
				}

				wantRead := int64(16384)
				for i := range unread {
					wantRead += min(sliceSize, size-i*sliceSize)
				}

				srv := usenet.NewTestServer(t)
				job := srv.Post(t, files, article, drop)
				e := srv.BulkEngineWith(t, 6, fast.HashWhileWriting)

				if _, err := e.Download(context.Background(), job, nil); err != nil {
					t.Fatal(err)
				}

				proof := e.TakeProof(job.Dir)
				if proof == nil || proof.Hasher == nil {
					t.Fatal("got no hashing from the download")
				}

				names := []string{"data/movie.mkv"}
				plain, all := verify(t, job, "movie.par2", names, nil)
				got, read := verify(t, job, "movie.par2", names, proof.Hasher)

				if !reflect.DeepEqual(got.Files[0].Bad, plain.Files[0].Bad) || len(plain.Files[0].Bad) != len(bad) {
					t.Fatalf("got bad slices %v with the download's hashing and %v reading everything, want the %d the lost articles reach into",
						got.Files[0].Bad, plain.Files[0].Bad, len(bad))
				}

				if read != wantRead {
					t.Fatalf("got %d bytes read back, want %d (reading everything takes %d)", read, wantRead, all)
				}

				// The same release again, assembled with the download's
				// hashing: the file is repaired.
				srv = usenet.NewTestServer(t)
				job = srv.Post(t, files, article, drop)
				e = srv.BulkEngineWith(t, 6, fast.HashWhileWriting)

				res, err := e.Download(context.Background(), job, nil)
				if err != nil {
					t.Fatal(err)
				}

				job.Notes = &engine.Notes{}

				done, err := (&postproc.Assembler{Fast: e.Fast(), Log: slog.New(slog.DiscardHandler), Fetcher: e}).Assemble(context.Background(), job, res)
				if err != nil {
					t.Fatal(err)
				}

				if len(done.Files) != 1 {
					t.Fatalf("got files %+v, want the one that was posted", done.Files)
				}

				out, err := os.ReadFile(filepath.Join(job.Dir, done.Files[0].Path))
				if err != nil {
					t.Fatal(err)
				}

				if !bytes.Equal(out, data) {
					t.Fatalf("got a file that differs from the one posted after assembly with %d lost articles", len(lost))
				}
			})
		}
	}
}

// With the single pass off a download keeps no hashing, and assembly
// reads the files as it always did.
func TestSinglePassOffKeepsNoProof(t *testing.T) {
	a := random(4, 50_000)
	set := par2test.New(4096, []par2test.File{{Name: "a.bin", Data: a}})

	srv := usenet.NewTestServer(t)
	job := srv.Post(t, map[string][]byte{"a.bin": a, "set.par2": set.Index()}, 10_000, nil)

	e := srv.Engine(t, 4)
	e.SetSinglePass(false)

	if _, err := e.Download(context.Background(), job, nil); err != nil {
		t.Fatal(err)
	}

	if proof := e.TakeProof(job.Dir); proof != nil {
		t.Fatal("got hashing from a download with the single pass off")
	}
}
