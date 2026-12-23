package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/getnabbed/agent/bench/gen"
	"github.com/getnabbed/agent/bench/nntpd"
)

func TestScrubRemovesWhatNamesTheOwner(t *testing.T) {
	t.Setenv("HOME", "/home/alice")

	in := `{"error":"open /home/alice/.cache/nabbed-bench/runs/x: no space","note":"/home/alice/src/agent at 192.168.1.20:11190, ` +
		`server 10.0.0.7, loopback 127.0.0.1:11190, other /home/bob/file and /Users/carol/x, version 26.3"}`

	got := string(scrub([]byte(in), []string{"/home/alice/.cache/nabbed-bench=<bench>", "/home/alice/src/agent=<repo>"}))

	want := `{"error":"open <bench>/runs/x: no space","note":"<repo> at <ip>:11190, ` +
		`server <ip>, loopback 127.0.0.1:11190, other /home/<user>/file and /Users/<user>/x, version 26.3"}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}

	for _, secret := range []string{"alice", "bob", "carol", "192.168", "10.0.0.7"} {
		if strings.Contains(got, secret) {
			t.Fatalf("scrubbed text still holds %q: %s", secret, got)
		}
	}
}

func TestScrubReplacesHostName(t *testing.T) {
	host, err := os.Hostname()
	if err != nil || len(host) <= 3 || host == "localhost" {
		t.Skip("no host name worth removing")
	}

	got := string(scrub([]byte("Linux "+host+" 6.12"), nil))
	if strings.Contains(got, host) || !strings.Contains(got, "<host>") {
		t.Fatalf("got %q, want the host name replaced", got)
	}
}

func TestThrottleWarnings(t *testing.T) {
	if got := throttleWarnings(sample{Throttled: "0x0", TempC: 55}); len(got) != 0 {
		t.Fatalf("got warnings %v for a healthy sample, want none", got)
	}

	// Bits 0, 2, 16 and 18: under-voltage and throttling, now and before.
	got := throttleWarnings(sample{Throttled: "0x50005", TempC: 83})
	if len(got) != 5 {
		t.Fatalf("got %d warnings (%v), want 5", len(got), got)
	}

	all := strings.Join(got, "\n")
	for _, want := range []string{"under-voltage now", "throttled now", "under-voltage has occurred", "was throttled since boot", "83 degrees"} {
		if !strings.Contains(all, want) {
			t.Fatalf("got warnings %q, want one about %q", all, want)
		}
	}
}

func TestWarningsAreListedOnce(t *testing.T) {
	f := facts{Samples: []sample{{Throttled: "0x50000"}, {Throttled: "0x50000"}}}
	f.Start = sample{Throttled: "0x50000"}

	got := warnings(&f)
	slices.Sort(got)

	if len(slices.Compact(slices.Clone(got))) != len(got) {
		t.Fatalf("got repeated warnings: %v", got)
	}

	if len(got) < 2 {
		t.Fatalf("got warnings %v, want under-voltage and throttling since boot", got)
	}
}

func TestTable(t *testing.T) {
	results := strings.Join([]string{
		`{"header":true,"schema":"nabbed-bench-pi/1","model":"Raspberry Pi 4 Model B Rev 1.5","arch":"arm64","cpu":{"cores":4,"model":"Cortex-A72"},"ram_bytes":3981000000,"warnings":["under-voltage has occurred since boot"]}`,
		`{"program":"agent","release":"clean-1g","wall_seconds":20,"cpu_seconds":30,"peak_rss_bytes":104857600,"identical":true}`,
		`{"program":"agent","release":"clean-1g","wall_seconds":10,"cpu_seconds":30,"peak_rss_bytes":209715200,"identical":true}`,
		`{"program":"agent","release":"clean-1g","wall_seconds":12,"cpu_seconds":31,"peak_rss_bytes":104857600,"identical":true}`,
		`{"program":"nzbget","release":"clean-1g","wall_seconds":24,"cpu_seconds":40,"peak_rss_bytes":104857600,"identical":true}`,
		`{"program":"nzbget","release":"clean-1g","wall_seconds":5,"cpu_seconds":1,"peak_rss_bytes":1,"identical":false}`,
		`{"program":"sabnzbd","release":"clean-1g","wall_seconds":0,"identical":false,"error":"driver failed"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := table(&out, strings.NewReader(results)); err != nil {
		t.Fatal(err)
	}

	text := out.String()

	for _, want := range []string{
		"Raspberry Pi 4 Model B Rev 1.5, 4 cores (Cortex-A72)",
		"WARNING: under-voltage has occurred since boot",
		"agent is 2.00x as fast",
		"1 run(s) FAILED",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("table lacks %q:\n%s", want, text)
		}
	}

	var agent []string

	for line := range strings.SplitSeq(text, "\n") {
		if fields := strings.Fields(line); len(fields) > 1 && fields[0] == "clean-1g" && fields[1] == "agent" {
			agent = fields
		}
	}

	// release, program, runs, best, median, cpu, rss.
	if want := []string{"clean-1g", "agent", "3", "10.00", "12.00", "30.00", "200"}; !slices.Equal(agent, want) {
		t.Fatalf("got agent line %v, want %v", agent, want)
	}
}

// TestFetchMakesReleasesBenchrunCanUse generates a release, serves its
// description as benchnntp -meta-addr does, and fetches it.
func TestFetchMakesReleasesBenchrunCanUse(t *testing.T) {
	root := t.TempDir()

	_, err := gen.Generate(context.Background(), gen.Options{
		Out: root, Name: "small", Kind: gen.KindClean, Size: 1<<20 + 17, Seed: 3,
		VolumeBytes: 1 << 20, ArticleBytes: 64 << 10, Log: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}

	// A directory that is no release is not listed.
	if err := os.Mkdir(filepath.Join(root, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(nntpd.MetaHandler(root))
	defer srv.Close()

	out := t.TempDir()

	names, err := fetchAll(srv.URL+"/", out)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(names, []string{"small"}) {
		t.Fatalf("got releases %v, want [small]", names)
	}

	for _, file := range []string{"small.nzb", "expected.sha256"} {
		want, err := os.ReadFile(filepath.Join(root, "small", file))
		if err != nil {
			t.Fatal(err)
		}

		got, err := os.ReadFile(filepath.Join(out, "small", file))
		if err != nil {
			t.Fatal(err)
		}

		if !bytes.Equal(got, want) {
			t.Fatalf("%s differs from the server's", file)
		}
	}

	info, err := os.Stat(filepath.Join(out, "small", "expected", "small.mkv"))
	if err != nil {
		t.Fatal(err)
	}

	if info.Size() != 1<<20+17 {
		t.Fatalf("got a placeholder of %d bytes, want %d", info.Size(), 1<<20+17)
	}

	for _, path := range []string{"/small/release.json", "/small/articles.pack", "/../small/nzb", "/.hidden/nzb"} {
		resp, err := srv.Client().Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}

		_ = resp.Body.Close()

		if resp.StatusCode == 200 && path != "/../small/nzb" {
			t.Fatalf("GET %s: got %s, want it refused", path, resp.Status)
		}
	}
}
