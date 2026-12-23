package cli

import (
	"bytes"
	"flag"
	"log/slog"
	"strings"
	"testing"

	"github.com/getnabbed/agent/internal/config"
	"github.com/getnabbed/agent/internal/fast"
)

func TestConfigPrintsFastPaths(t *testing.T) {
	t.Setenv(config.EnvConfig, "/nonexistent/agent.yaml")
	// The suite may itself be run with the variable set.
	t.Setenv(config.EnvFast, "")

	code, out, _ := run(t, "config")
	if code != ExitOK || !strings.Contains(out, "fast: []") {
		t.Fatalf("exit %d, want the empty list by default:\n%s", code, out)
	}

	t.Setenv(config.EnvFast, "pipelining, write-once")

	code, out, _ = run(t, "config")
	if code != ExitOK {
		t.Fatalf("exit code = %d", code)
	}

	// The hashing that writing once needs is listed with it.
	for _, want := range []string{"- pipelining", "- hash-while-writing", "- write-once"} {
		if !strings.Contains(out, want) {
			t.Fatalf("config does not list %q:\n%s", want, out)
		}
	}
}

func TestUnknownFastPathIsRefused(t *testing.T) {
	t.Setenv(config.EnvConfig, "/nonexistent/agent.yaml")
	t.Setenv(config.EnvFast, "yenc,warp")

	code, _, errOut := run(t, "config")
	if code != ExitUsage || !strings.Contains(errOut, `"warp"`) || !strings.Contains(errOut, "stop-early") {
		t.Fatalf("exit %d, stderr %q; want a usage error that lists the valid names", code, errOut)
	}

	t.Setenv(config.EnvFast, "")

	code, _, errOut = run(t, "--data-dir", t.TempDir(), "run", "--usenet-fast", "warp")
	if code != ExitUsage || !strings.Contains(errOut, `"warp"`) || !strings.Contains(errOut, "stop-early") {
		t.Fatalf("exit %d, stderr %q; want a usage error that lists the valid names", code, errOut)
	}
}

// parsed registers the run flags over cfg, parses args and resolves the
// fast paths, returning them and what was logged.
func parsed(t *testing.T, cfg *config.Config, args ...string) (fast.Set, string) {
	t.Helper()

	var (
		rf  runFlags
		buf bytes.Buffer
	)

	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	rf.register(fs, cfg)

	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}

	if err := rf.parseFast(&env{log: slog.New(slog.NewTextHandler(&buf, nil))}); err != nil {
		t.Fatal(err)
	}

	return rf.fastPaths, buf.String()
}

func TestFastPathsFlagOverridesTheConfig(t *testing.T) {
	cfg := config.Default()

	on, logged := parsed(t, cfg)
	if on != fast.None || !strings.Contains(logged, "usenet fast paths are off") {
		t.Fatalf("default = %v, log %q; want none, and said so", on, logged)
	}

	cfg.Usenet.Fast = config.FastPaths{"yenc", "par2"}

	if on, logged = parsed(t, cfg); on != fast.YEnc|fast.PAR2 || !strings.Contains(logged, "fast=yenc,par2") {
		t.Fatalf("from the config = %v, log %q", on, logged)
	}

	if strings.Count(logged, "\n") != 1 {
		t.Fatalf("want one log line at start, got:\n%s", logged)
	}

	if on, _ = parsed(t, cfg, "--usenet-fast", "none"); on != fast.None {
		t.Fatalf("--usenet-fast none = %v", on)
	}

	if on, logged = parsed(t, cfg, "--usenet-fast", "all"); on != fast.All || !strings.Contains(logged, "fast=all") {
		t.Fatalf("--usenet-fast all = %v, log %q", on, logged)
	}
}

func TestWriteOnceTurnsHashingOnAndSaysSo(t *testing.T) {
	on, logged := parsed(t, config.Default(), "--usenet-fast", "write-once")
	if on != fast.WriteOnce|fast.HashWhileWriting {
		t.Fatalf("fast paths = %v, want write-once with hash-while-writing", on)
	}

	if !strings.Contains(logged, "turned on as well") || !strings.Contains(logged, "added=hash-while-writing") {
		t.Fatalf("log does not say hashing was turned on:\n%s", logged)
	}
}
