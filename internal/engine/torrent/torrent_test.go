package torrent

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"

	"github.com/getnabbed/agent/internal/engine"
	pb "github.com/getnabbed/agent/pkg/proto/nabbed/agent/v2"
)

// makeTorrent writes content under a temp dir and the matching .torrent
// into payloadDir. It returns the content dir and the metainfo.
func makeTorrent(t *testing.T, payloadDir string, files map[string][]byte, mutate func(*metainfo.Info)) (string, *metainfo.MetaInfo) {
	t.Helper()

	src := t.TempDir()
	root := filepath.Join(src, "release")

	for name, data := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	info := metainfo.Info{PieceLength: 32 << 10}
	if err := info.BuildFromFilePath(root); err != nil {
		t.Fatal(err)
	}

	if mutate != nil {
		mutate(&info)
	}

	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}

	mi := &metainfo.MetaInfo{InfoBytes: infoBytes}

	f, err := os.Create(filepath.Join(payloadDir, "payload.torrent"))
	if err != nil {
		t.Fatal(err)
	}

	if err := mi.Write(f); err != nil {
		t.Fatal(err)
	}

	_ = f.Close()

	return src, mi
}

// testKeepAlive bounds a stall in anacrolix (v1.61.0): a connection's
// writer takes its wake-up signal only after it has looked for work, so a
// chunk that becomes ready in between waits for the keep-alive timer,
// a minute by default. That outlasts the 30 s stall timeout of a test with
// one peer; in production, with a two-hour stall timeout, it is a pause.
const testKeepAlive = time.Second

// seed starts a seeding client for files, optionally rate limited, and
// returns its address.
func seed(t *testing.T, payloadDir string, files map[string][]byte, uploadBps int) (peer string) {
	t.Helper()

	src, mi := makeTorrent(t, payloadDir, files, nil)

	cfg := torrent.NewDefaultClientConfig()
	// anacrolix's default storage keeps files mapped after use, which on
	// Windows stops the test from removing them.
	cfg.DefaultStorage = newFileStorage(src, storage.NewMapPieceCompletion())
	cfg.Seed = true
	cfg.NoDHT = true
	cfg.DisableTrackers = true
	cfg.KeepAliveTimeout = testKeepAlive
	cfg.NoDefaultPortForwarding = true
	cfg.ListenPort = 0
	cfg.ListenHost = torrent.LoopbackListenHost // no firewall prompt on Windows
	cfg.Slogger = slog.New(slog.DiscardHandler)

	if uploadBps > 0 {
		cfg.UploadRateLimiter = rate.NewLimiter(rate.Limit(uploadBps), 64<<10)
	}

	cl, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { cl.Close() })

	tor, err := cl.AddTorrent(mi)
	if err != nil {
		t.Fatal(err)
	}

	<-tor.GotInfo()

	if err := tor.VerifyDataContext(context.Background()); err != nil {
		t.Fatal(err)
	}

	return fmt.Sprintf("127.0.0.1:%d", cl.LocalPort())
}

func newTestEngine(peer string) *Engine {
	// The test seeder is on loopback, which the default policy blocks.
	e := New(Config{Log: slog.New(slog.DiscardHandler), StallTimeout: 30 * time.Second, MetadataTimeout: 30 * time.Second, AllowLAN: true})
	e.cfg.noDHT = true
	e.cfg.peerAddrs = []string{peer}
	e.cfg.loopbackOnly = true
	e.cfg.keepAlive = testKeepAlive

	return e
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)

	return b
}

func TestDownloadFromLocalSeeder(t *testing.T) {
	dir := t.TempDir()
	files := map[string][]byte{"movie.mkv": randBytes(300 << 10), "subs/en.srt": randBytes(5 << 10)}
	peer := seed(t, dir, files, 0)

	e := newTestEngine(peer)
	defer func() { _ = e.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var sawProgress bool
	res, err := e.Download(ctx, engine.Job{ID: "t1", Dir: dir, PayloadPath: filepath.Join(dir, "payload.torrent")},
		func(p engine.Progress) { sawProgress = sawProgress || p.Total > 0 })
	if err != nil {
		t.Fatal(err)
	}

	if !sawProgress || len(res.Files) != 2 {
		t.Fatalf("progress=%v result=%+v", sawProgress, res)
	}

	checkFiles(t, dir, res, files)

	// Post-processing moves the files while the engine keeps running, so it
	// must not hold them open: Windows cannot remove an open or mapped file.
	if err := os.RemoveAll(filepath.Join(dir, dataDir)); err != nil {
		t.Fatalf("remove downloaded files while the engine runs: %v", err)
	}
}

// checkFiles reads every file of a result as it is when Download returns
// and compares it with what was seeded.
func checkFiles(t *testing.T, dir string, res *engine.Result, files map[string][]byte) {
	t.Helper()

	for _, f := range res.Files {
		got, err := os.ReadFile(filepath.Join(dir, f.Path))
		if err != nil {
			t.Fatal(err)
		}

		rel, _ := filepath.Rel(filepath.Join(dataDir, "release"), f.Path)
		if !bytes.Equal(got, files[filepath.ToSlash(rel)]) {
			t.Fatalf("%s: content mismatch", f.Path)
		}
	}
}

// heldStorage holds back the last write a download needs, the one that
// brings the bytes handed to storage up to the torrent's length, until it
// is let through. While it waits, anacrolix has received every chunk and
// counts the torrent's bytes as neither missing nor incomplete, but they are
// not all on disk and the last piece is neither hashed nor marked complete.
type heldStorage struct {
	storage.ClientImpl

	held    chan struct{} // closed once the last write is waiting
	release chan struct{} // closed to let it through
	once    sync.Once

	mu      sync.Mutex
	length  int64
	written int64
	pieces  int
	marked  map[int]bool // pieces marked complete
}

func newHeldStorage() *heldStorage {
	return &heldStorage{held: make(chan struct{}), release: make(chan struct{}), marked: map[int]bool{}}
}

func (s *heldStorage) letThrough() { s.once.Do(func() { close(s.release) }) }

// unmarked is how many pieces storage has not been told are complete.
func (s *heldStorage) unmarked() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.pieces - len(s.marked)
}

func (s *heldStorage) OpenTorrent(ctx context.Context, info *metainfo.Info, infoHash metainfo.Hash) (storage.TorrentImpl, error) {
	ti, err := s.ClientImpl.OpenTorrent(ctx, info, infoHash)
	if err != nil {
		return ti, err
	}

	s.mu.Lock()
	s.length, s.pieces = info.TotalLength(), info.NumPieces()
	s.mu.Unlock()

	piece := ti.Piece
	ti.Piece = func(p metainfo.Piece) storage.PieceImpl {
		return &heldPiece{PieceImpl: piece(p), s: s, index: p.Index()}
	}

	return ti, nil
}

type heldPiece struct {
	storage.PieceImpl
	s     *heldStorage
	index int
}

func (p *heldPiece) WriteAt(b []byte, off int64) (int, error) {
	p.s.mu.Lock()
	p.s.written += int64(len(b))
	last := p.s.written == p.s.length
	p.s.mu.Unlock()

	if last {
		close(p.s.held)
		<-p.s.release
	}

	return p.PieceImpl.WriteAt(b, off)
}

func (p *heldPiece) MarkComplete() error {
	if err := p.PieceImpl.MarkComplete(); err != nil {
		return err
	}

	p.s.mu.Lock()
	p.s.marked[p.index] = true
	p.s.mu.Unlock()

	return nil
}

// anacrolix counts a chunk as downloaded from the moment it accepts it,
// before the chunk is written, and long before its piece is hashed and
// marked complete. Download must not take that for finished: the importer
// would be handed a file that is still being written, and dropping the
// torrent refuses the writes that have not started, so the file would stay
// short for good.
func TestDownloadWaitsForStorage(t *testing.T) {
	dir := t.TempDir()
	files := map[string][]byte{"movie.mkv": randBytes(300 << 10), "subs/en.srt": randBytes(5 << 10)}
	peer := seed(t, dir, files, 0)

	hs := newHeldStorage()
	e := newTestEngine(peer)
	e.cfg.wrapStorage = func(inner storage.ClientImpl) storage.ClientImpl {
		hs.ClientImpl = inner

		return hs
	}

	defer func() { _ = e.Close() }()
	defer hs.letThrough()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// The held write is let through on the third progress report after it
	// started waiting. An engine that takes received for written makes at
	// most two by then, a tick already under way and its closing 100%, and
	// returns with the write still held.
	var reports int
	res, err := e.Download(ctx, engine.Job{ID: "held", Dir: dir, PayloadPath: filepath.Join(dir, "payload.torrent")},
		func(engine.Progress) {
			select {
			case <-hs.held:
			default:
				return
			}

			if reports++; reports == 3 {
				hs.letThrough()
			}
		})
	if err != nil {
		t.Fatal(err)
	}

	if reports < 3 {
		t.Fatalf("got Download returning %d progress reports into a held write, want it to wait for the write", reports)
	}

	if n := hs.unmarked(); n != 0 {
		t.Fatalf("got Download returning with %d pieces not marked complete in storage, want 0", n)
	}

	checkFiles(t, dir, res, files)
}

func TestUnsafePathIsRejected(t *testing.T) {
	dir := t.TempDir()
	// No seeder needed: the .torrent carries the file list, so the engine must
	// refuse it before any peer is involved.
	makeTorrent(t, dir, map[string][]byte{"a/b.bin": randBytes(40 << 10), "c.bin": randBytes(1 << 10)}, func(info *metainfo.Info) {
		info.Files[0].Path = []string{"..", "..", "escape.bin"}
	})

	e := newTestEngine("127.0.0.1:1")
	defer func() { _ = e.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err := e.Download(ctx, engine.Job{ID: "t2", Dir: dir, PayloadPath: filepath.Join(dir, "payload.torrent")}, nil)

	var f *engine.Failure
	if !errors.As(err, &f) || f.Class != pb.FailureClass_FAILURE_CLASS_PAYLOAD || f.Retryable {
		t.Fatalf("err = %v, want non-retryable PAYLOAD failure", err)
	}

	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape.bin")); err == nil {
		t.Fatal("file written outside the work directory")
	}
}

func TestCancelAndResume(t *testing.T) {
	dir := t.TempDir()
	files := map[string][]byte{"big.bin": randBytes(2 << 20)}
	peer := seed(t, dir, files, 512<<10) // ~4s, so progress is seen mid-download

	e := newTestEngine(peer)
	defer func() { _ = e.Close() }()

	job := engine.Job{ID: "t3", Dir: dir, PayloadPath: filepath.Join(dir, "payload.torrent")}

	ctx, cancel := context.WithCancel(context.Background())
	_, err := e.Download(ctx, job, func(p engine.Progress) {
		if p.Bytes > 0 {
			cancel()
		}
	})

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("first run err = %v, want context.Canceled", err)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel2()

	res, err := e.Download(ctx2, job, nil)
	if err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(filepath.Join(dir, res.Files[0].Path))
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(got, files["big.bin"]) {
		t.Fatal("resumed content mismatch")
	}
}

func TestLANPeersBlockedByDefault(t *testing.T) {
	dir := t.TempDir()
	peer := seed(t, dir, map[string][]byte{"a.bin": randBytes(64 << 10)}, 0)

	e := New(Config{Log: slog.New(slog.DiscardHandler), StallTimeout: 2 * time.Second, MetadataTimeout: 5 * time.Second})
	e.cfg.noDHT = true
	e.cfg.peerAddrs = []string{peer}
	e.cfg.loopbackOnly = true
	e.cfg.keepAlive = testKeepAlive

	defer func() { _ = e.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err := e.Download(ctx, engine.Job{ID: "lan", Dir: dir, PayloadPath: filepath.Join(dir, "payload.torrent")}, nil)

	var f *engine.Failure
	if !errors.As(err, &f) || f.Class != pb.FailureClass_FAILURE_CLASS_INCOMPLETE {
		t.Fatalf("err = %v, want INCOMPLETE (loopback seeder must be unreachable)", err)
	}
}

// H1: a zero info hash used to panic inside anacrolix and kill the agent.
func TestZeroOrV2OnlyMagnetIsRejected(t *testing.T) {
	e := New(Config{Log: slog.New(slog.DiscardHandler), MetadataTimeout: time.Second})
	e.cfg.loopbackOnly = true

	defer func() { _ = e.Close() }()

	for _, m := range []string{
		"magnet:?xt=urn:btih:0000000000000000000000000000000000000000",
		"magnet:?xt=urn:btmh:1220caf1e1c30e81cb361b9ee167c4aa64228a7fa4fa9f6105232b28ad099f3a302e",
	} {
		_, err := e.Download(context.Background(), engine.Job{ID: "z", Dir: t.TempDir(), Magnet: m}, nil)

		var f *engine.Failure
		if !errors.As(err, &f) || f.Class != pb.FailureClass_FAILURE_CLASS_PAYLOAD || f.Retryable {
			t.Fatalf("%s: err = %v, want non-retryable PAYLOAD failure", m, err)
		}
	}

	// The engine is still usable afterwards (no lock left held).
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSameTorrentTwiceIsRefused(t *testing.T) {
	dir := t.TempDir()
	peer := seed(t, dir, map[string][]byte{"big.bin": randBytes(2 << 20)}, 256<<10)

	e := newTestEngine(peer)
	defer func() { _ = e.Close() }()

	ctx, cancel := context.WithCancel(context.Background())

	// Stop the first download and wait for it before the test's directories
	// are removed: Windows cannot remove files it still has open.
	started, firstDone := make(chan struct{}), make(chan struct{})
	defer func() {
		cancel()
		<-firstDone
	}()

	go func() {
		defer close(firstDone)

		_, _ = e.Download(ctx, engine.Job{ID: "first", Dir: dir, PayloadPath: filepath.Join(dir, "payload.torrent")},
			func(engine.Progress) {
				select {
				case <-started:
				default:
					close(started)
				}
			})
	}()

	<-started

	other := t.TempDir()
	raw, _ := os.ReadFile(filepath.Join(dir, "payload.torrent"))
	_ = os.WriteFile(filepath.Join(other, "payload.torrent"), raw, 0o600)

	_, err := e.Download(ctx, engine.Job{ID: "second", Dir: other, PayloadPath: filepath.Join(other, "payload.torrent")}, nil)

	var f *engine.Failure
	if !errors.As(err, &f) || f.Class != pb.FailureClass_FAILURE_CLASS_CLIENT {
		t.Fatalf("err = %v, want CLIENT failure for duplicate torrent", err)
	}
}
