package cli

import (
	"strings"
	"testing"

	"github.com/getnabbed/agent/internal/config"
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
