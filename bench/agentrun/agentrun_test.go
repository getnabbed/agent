package agentrun_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getnabbed/agent/bench/agentrun"
	"github.com/getnabbed/agent/bench/gen"
	"github.com/getnabbed/agent/bench/nntpd"
	"github.com/getnabbed/agent/internal/fast"
)

// TestPipelineOnGeneratedReleases generates a small release of each kind
// with the generator's own RAR and PAR2 writers, serves it, and runs the
// agent's whole pipeline on it: download, verify, repair, extract and
// import. The imported file must be the payload, byte for byte.
func TestPipelineOnGeneratedReleases(t *testing.T) {
	pipelineOnGeneratedReleases(t, gen.Builtin)
}

// TestPipelineOnReleasesOfRealTools does the same on releases made with the
// real rar and par2 programs.
func TestPipelineOnReleasesOfRealTools(t *testing.T) {
	needRealTools(t)
	pipelineOnGeneratedReleases(t, gen.External)
}

// needRealTools skips a test that needs rar and par2 when either is not
// installed.
func needRealTools(t *testing.T) {
	t.Helper()

	for _, tool := range []string{"rar", "par2"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed; it is needed to generate releases with the real tools", tool)
		}
	}
}

func pipelineOnGeneratedReleases(t *testing.T, tools string) {
	t.Helper()

	root := t.TempDir()
	quiet := slog.New(slog.DiscardHandler)

	cases := []struct {
		name string
		kind gen.Kind
		// stages are stage names the report must list.
		stages []string
		// plain posts the payload with no RAR set around it; slice, if
		// set, is the PAR2 block size, and recovery the redundancy.
		plain    bool
		slice    int64
		recovery int
	}{
		{name: "clean", kind: gen.KindClean, stages: []string{"download", "verify", "extract", "place"}},
		{name: "repair", kind: gen.KindRepair, stages: []string{"download", "verify", "repair_fetch", "repair", "extract", "place"}},
		{name: "obfuscated", kind: gen.KindObfuscated, stages: []string{"download", "verify", "extract", "place"}},
		{name: "plain", kind: gen.KindClean, stages: []string{"download", "verify", "place"}, plain: true},
		// Blocks that are no multiple of the article size: every withheld
		// article damages two.
		{
			name: "plain-repair", kind: gen.KindRepair, stages: []string{"download", "verify", "repair_fetch", "repair", "place"},
			plain: true, slice: 100_000, recovery: 40,
		},
		// Blocks of two articles and of half an article.
		{
			name: "repair-two", kind: gen.KindRepair, stages: []string{"download", "verify", "repair_fetch", "repair", "extract", "place"},
			slice: 128 << 10, recovery: 40,
		},
		{
			name: "plain-repair-half", kind: gen.KindRepair, stages: []string{"download", "verify", "repair_fetch", "repair", "place"},
			plain: true, slice: 32 << 10, recovery: 20,
		},
	}

	manifests := map[string]*gen.Manifest{}

	for i, c := range cases {
		m, err := gen.Generate(context.Background(), gen.Options{
			Out: root, Name: c.name, Kind: c.kind, Size: 3<<20 + 12345, Seed: uint64(i) + 1,
			VolumeBytes: 1 << 20, ArticleBytes: 64 << 10, Log: quiet,
			Plain: c.plain, SliceBytes: c.slice, RecoveryPercent: c.recovery,
			RAR: tools, PAR2: tools,
		})
		if err != nil {
			t.Fatalf("generate %s: %v", c.name, err)
		}

		if m.PAR2Tool != tools || (!c.plain && m.RARTool != tools) {
			t.Fatalf("got %s made with RAR tool %q and PAR2 tool %q, want %s", c.name, m.RARTool, m.PAR2Tool, tools)
		}

		if c.slice != 0 && m.SliceBytes != c.slice {
			t.Fatalf("got %s made with blocks of %d bytes, want %d", c.name, m.SliceBytes, c.slice)
		}

		if c.kind == gen.KindRepair && m.Posted.Dropped < 1 {
			t.Fatalf("got %s with no article withheld, want a release to repair", c.name)
		}

		for posted := range m.Names {
			if c.plain && filepath.Ext(posted) == ".rar" {
				t.Fatalf("got %s posted in a plain release, want no RAR set", posted)
			}
		}

		manifests[c.name] = m
	}

	if m := manifests["repair"]; m.Posted.Dropped < 1 || m.Posted.Dropped > m.RecoveryBlocks/2 {
		t.Fatalf("repair release withholds %d articles with %d recovery blocks", m.Posted.Dropped, m.RecoveryBlocks)
	}

	for posted, real := range manifests["obfuscated"].Names {
		if filepath.Ext(real) == ".rar" && (filepath.Ext(posted) != "" || len(posted) != 32) {
			t.Fatalf("obfuscated release posts %s as %q, want 32 hex digits with no extension", real, posted)
		}
	}

	srv, err := nntpd.New(nntpd.Config{Dir: root, User: "bench", Pass: "bench", Log: quiet})
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = srv.Close() }()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	go func() { _ = srv.Serve(ln) }()

	// Every release, with none of the agent's fast paths on and with all
	// of them: the imported file is the same bytes both ways.
	for _, on := range []fast.Set{fast.None, fast.All} {
		for _, c := range cases {
			t.Run(c.name+"/fast="+on.String(), func(t *testing.T) {
				m := manifests[c.name]
				work := t.TempDir()
				lib := filepath.Join(work, "library")

				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()

				rep, err := agentrun.Run(ctx, agentrun.Options{
					NZB: m.Posted.NZB, Title: c.name,
					Providers: "nntp://bench:bench@" + ln.Addr().String() + "?connections=8",
					WorkDir:   filepath.Join(work, "agent"), LibraryDir: lib,
					Fast: on,
				})
				if err != nil {
					t.Fatalf("run: %v (report %+v)", err, rep)
				}

				if rep.Fast != on.String() || rep.YEncKernel == "" || rep.PAR2Kernel == "" || rep.MD5Lanes < 1 {
					t.Fatalf("got a report of fast paths %q, yenc %q, par2 %q and %d md5 lanes; want %q and what ran", rep.Fast, rep.YEncKernel, rep.PAR2Kernel, rep.MD5Lanes, on)
				}

				if on == fast.None && (rep.PAR2Kernel != "scalar" || rep.MD5Lanes != 1 || slices.ContainsFunc(rep.Notes, func(n string) bool { return strings.Contains(strings.ToLower(n), "fast path") })) {
					t.Fatalf("got par2 on %q with %d md5 lanes and notes %q with no fast path on; want the scalar path and no word of fast paths", rep.PAR2Kernel, rep.MD5Lanes, rep.Notes)
				}

				if rep.State != "DONE" || len(rep.Files) != 1 {
					t.Fatalf("got state %s and %d imported files, want DONE and 1", rep.State, len(rep.Files))
				}

				if int(rep.MissingArticles) != m.Posted.Dropped {
					t.Fatalf("got %d missing articles, want %d", rep.MissingArticles, m.Posted.Dropped)
				}

				raw, err := os.ReadFile(filepath.Join(lib, filepath.FromSlash(rep.Files[0].Path)))
				if err != nil {
					t.Fatal(err)
				}

				sum := sha256.Sum256(raw)
				if got, want := hex.EncodeToString(sum[:]), m.Expected[c.name+".mkv"]; got != want {
					t.Fatalf("imported file has SHA-256 %s, want %s", got, want)
				}

				var names []string

				total := 0.0

				for _, s := range rep.Stages {
					names = append(names, s.Name)
					total += s.Seconds
				}

				for _, want := range c.stages {
					if !slices.Contains(names, want) {
						t.Fatalf("got stages %v, want %s among them", names, want)
					}
				}

				if diff := total - rep.Seconds; diff > 0.01 || diff < -0.01 {
					t.Fatalf("stages add up to %.3fs, the run took %.3fs", total, rep.Seconds)
				}
			})
		}
	}
}

// TestGenerateIsReproducible checks that a seed gives the same NZB and
// expected output every time, with the generator's own writers and, where
// they are installed, with the real tools.
func TestGenerateIsReproducible(t *testing.T) {
	t.Run("builtin", func(t *testing.T) { generateIsReproducible(t, gen.Builtin) })

	t.Run("external", func(t *testing.T) {
		needRealTools(t)
		generateIsReproducible(t, gen.External)
	})
}

func generateIsReproducible(t *testing.T, tools string) {
	t.Helper()

	var sums [2][3]string

	for i := range sums {
		root := t.TempDir()

		m, err := gen.Generate(context.Background(), gen.Options{
			Out: root, Name: "same", Kind: gen.KindRepair, Size: 2 << 20, Seed: 42,
			VolumeBytes: 1 << 20, ArticleBytes: 64 << 10, Log: slog.New(slog.DiscardHandler),
			RAR: tools, PAR2: tools,
		})
		if err != nil {
			t.Fatal(err)
		}

		for j, name := range []string{m.Posted.NZB, filepath.Join(root, "same", "articles.pack"), filepath.Join(root, "same", "expected.sha256")} {
			raw, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}

			sum := sha256.Sum256(raw)
			sums[i][j] = hex.EncodeToString(sum[:])
		}
	}

	if sums[0] != sums[1] {
		t.Fatalf("two runs with one seed differ:\n%v\n%v", sums[0], sums[1])
	}
}

// TestSparseExpected checks that a release generated without its expected
// payload still records the payload's size and checksum, and that the
// placeholder takes no room.
func TestSparseExpected(t *testing.T) {
	root := t.TempDir()

	m, err := gen.Generate(context.Background(), gen.Options{
		Out: root, Name: "hole", Kind: gen.KindClean, Size: 2 << 20, Seed: 7,
		VolumeBytes: 1 << 20, ArticleBytes: 64 << 10, Log: slog.New(slog.DiscardHandler),
		SparseExpected: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(filepath.Join(root, "hole", "expected", "hole.mkv"))
	if err != nil {
		t.Fatal(err)
	}

	if info.Size() != 2<<20 {
		t.Fatalf("got a placeholder of %d bytes, want the payload's %d", info.Size(), 2<<20)
	}

	raw, err := os.ReadFile(filepath.Join(root, "hole", "expected", "hole.mkv"))
	if err != nil {
		t.Fatal(err)
	}

	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) == m.Expected["hole.mkv"] {
		t.Fatal("the placeholder still holds the payload")
	}

	if len(m.Expected["hole.mkv"]) != 64 {
		t.Fatalf("got checksum %q for the payload, want a SHA-256", m.Expected["hole.mkv"])
	}
}
