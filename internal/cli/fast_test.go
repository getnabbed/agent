package cli

import (
	"bytes"
	"flag"
	"log/slog"
	"strings"
	"testing"

	"github.com/getnabbed/agent/internal/config"
	"github.com/getnabbed/agent/internal/fast"
	"github.com/getnabbed/agent/internal/par2"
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

// parsed registers the run flags over cfg, parses args, resolves the
// fast paths and sets them up, returning what the agent then goes by and
// what was logged.
func parsed(t *testing.T, cfg *config.Config, args ...string) (fast.Set, string) {
	t.Helper()
	t.Setenv(envPAR2Kernel, "")
	t.Setenv(envYEncKernel, "")
	t.Cleanup(func() { par2.Configure(par2.Options{}) })

	var (
		rf  runFlags
		buf bytes.Buffer
	)

	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	rf.register(fs, cfg)

	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}

	e := &env{log: slog.New(slog.NewTextHandler(&buf, nil))}

	if err := rf.parseFast(e); err != nil {
		t.Fatal(err)
	}

	return setUpFast(e, rf.fastPaths).on, buf.String()
}

func TestFastPathsFlagOverridesTheConfig(t *testing.T) {
	cfg := config.Default()

	on, logged := parsed(t, cfg)
	if on != fast.None || !strings.Contains(logged, "usenet fast paths are off") {
		t.Fatalf("default = %v, log %q; want none, and said so", on, logged)
	}

	if got := par2.Current(); got.Kernel != "scalar" || got.MD5Lanes != 1 || got.Workers != 1 {
		t.Fatalf("got par2 on %+v with no fast path on, want the scalar path", got)
	}

	cfg.Usenet.Fast = config.FastPaths{"yenc", "par2"}

	if on, logged = parsed(t, cfg); on != fast.YEnc|fast.PAR2 || !strings.Contains(logged, "fast=yenc,par2") {
		t.Fatalf("from the config = %v, log %q", on, logged)
	}

	if strings.Count(logged, "\n") != 1 {
		t.Fatalf("want one log line at start, got:\n%s", logged)
	}

	if got := par2.Current(); got.Kernel == "scalar" || !strings.Contains(logged, "par2_kernel="+got.Kernel) {
		t.Fatalf("got par2 on %+v with the par2 fast path on, and log %q; want a faster kernel, named in the log", got, logged)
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

// NABBED_PAR2 names the kernel whether the fast path is on or off.
func TestKernelNamedInTheEnvironmentWins(t *testing.T) {
	for _, args := range [][]string{nil, {"--usenet-fast", "par2"}} {
		var (
			rf  runFlags
			buf bytes.Buffer
		)

		fs := flag.NewFlagSet("run", flag.ContinueOnError)
		rf.register(fs, config.Default())

		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}

		t.Setenv(envPAR2Kernel, "portable")
		t.Cleanup(func() { par2.Configure(par2.Options{}) })

		e := &env{log: slog.New(slog.NewTextHandler(&buf, nil))}
		if err := rf.parseFast(e); err != nil {
			t.Fatal(err)
		}

		setUpFast(e, rf.fastPaths)

		if got := par2.Current().Kernel; got != "portable" {
			t.Fatalf("args %v: got par2 kernel %q, want the one %s names", args, got, envPAR2Kernel)
		}
	}
}
