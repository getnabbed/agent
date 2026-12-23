package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestLastNumber(t *testing.T) {
	for in, want := range map[string]float64{
		"12.5\n":                         12.5,
		"starting\nadded nzb\n 31.07 \n": 31.07,
		"wall 9.1s":                      9.1,
		"port 8080 ready\n44\n":          44,
	} {
		got, ok := lastNumber(in)
		if !ok || got != want {
			t.Fatalf("lastNumber(%q) = %v, %v; want %v", in, got, ok, want)
		}
	}

	if got, ok := lastNumber("no figures here\n"); ok {
		t.Fatalf("lastNumber found %v in text without a number", got)
	}
}

// TestCheckFindsOutputByContent makes a release directory by hand and
// checks outputs that match, differ and are missing.
func TestCheckFindsOutputByContent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "rel")
	payload := []byte("the finished file")
	sum := sha256.Sum256(payload)

	for path, data := range map[string][]byte{
		"expected/rel.mkv": payload,
		"expected.sha256":  []byte(hex.EncodeToString(sum[:]) + "  rel.mkv\n"),
		"rel.nzb":          []byte("<nzb/>"),
	} {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	rel, err := openRelease(dir)
	if err != nil {
		t.Fatal(err)
	}

	if rel.name != "rel" || rel.payloadBytes != int64(len(payload)) {
		t.Fatalf("got name %q and %d payload bytes", rel.name, rel.payloadBytes)
	}

	out := t.TempDir()

	if _, ok, err := rel.check(out); err != nil || ok {
		t.Fatalf("empty output: got identical = %v, err %v; want false", ok, err)
	}

	// Same size, other bytes.
	wrong := filepath.Join(out, "Movie (2026)", "Movie (2026).mkv")
	if err := os.MkdirAll(filepath.Dir(wrong), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(wrong, []byte("the finished fil3"), 0o644); err != nil {
		t.Fatal(err)
	}

	checks, ok, err := rel.check(out)
	if err != nil || ok || checks[0].Problem == "" {
		t.Fatalf("damaged output: got identical = %v, problem %q, err %v", ok, checks[0].Problem, err)
	}

	// The right bytes under another name, beside the wrong file.
	if err := os.WriteFile(filepath.Join(out, "renamed.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}

	checks, ok, err = rel.check(out)
	if err != nil || !ok || checks[0].Found != "renamed.bin" {
		t.Fatalf("good output: got identical = %v, found %q, err %v", ok, checks[0].Found, err)
	}
}

func TestParseScriptOutput(t *testing.T) {
	var res result

	out := "starting\n" + `{"program":"nzbget","version":"26.3","wall_seconds":14.48,"cpu_seconds":5.15,"peak_rss_mb":526.5,"status":"ok","connections":20,"notes":["UNRAR 7.23","profile tuned"]}` + "\n"
	if !parseScriptOutput(out, &res) {
		t.Fatalf("JSON report not understood")
	}

	if !slices.Contains(res.Notes, "UNRAR 7.23") || !slices.Contains(res.Notes, "profile tuned") {
		t.Fatalf("got notes %v, want the script's among them", res.Notes)
	}

	if res.WallSeconds != 14.48 || res.CPUSeconds != 5.15 || res.PeakRSSBytes != int64(526.5*(1<<20)) {
		t.Fatalf("got wall %v cpu %v rss %d, want 14.48, 5.15 and 526.5 MiB", res.WallSeconds, res.CPUSeconds, res.PeakRSSBytes)
	}

	res = result{}
	if !parseScriptOutput("added\n31.5\n", &res) || res.WallSeconds != 31.5 || res.CPUSeconds != 0 {
		t.Fatalf("plain number: got wall %v cpu %v, want 31.5 and 0", res.WallSeconds, res.CPUSeconds)
	}

	// JSON without a wall time is not a report; neither is silence.
	for _, out := range []string{`{"status":"failed"}`, ""} {
		res = result{}
		if parseScriptOutput(out, &res) {
			t.Fatalf("parseScriptOutput(%q) found a wall time of %v", out, res.WallSeconds)
		}
	}
}
