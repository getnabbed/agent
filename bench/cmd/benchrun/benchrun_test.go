package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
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
