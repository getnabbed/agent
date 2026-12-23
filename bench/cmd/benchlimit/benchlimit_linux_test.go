package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// asBenchlimit makes the test binary behave as benchlimit, so that the
// test can run the command as a user would, child process and all.
const asBenchlimit = "BENCHLIMIT_TEST_AS_COMMAND"

func TestMain(m *testing.M) {
	if os.Getenv(asBenchlimit) != "" {
		os.Exit(run())
	}

	os.Exit(m.Run())
}

func TestCommandRunsForTheShareAsked(t *testing.T) {
	for _, mode := range []string{modeThreads, modeFreeze} {
		t.Run(mode, func(t *testing.T) { commandRunsForTheShareAsked(t, mode) })
	}
}

func commandRunsForTheShareAsked(t *testing.T, mode string) {
	t.Helper()

	g, err := newGroups(0)
	if err != nil {
		t.Skipf("control groups cannot be made here: %v", err)
	}

	if mode == modeThreads {
		l, err := newThreadLimiter(g, 0.5, 20*time.Millisecond, 4)
		if err != nil {
			g.remove()
			t.Skipf("no per-thread quotas here: %v", err)
		}

		l.close()
	}

	g.remove()

	if _, err := exec.LookPath("timeout"); err != nil {
		t.Skip("timeout is not installed")
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	const (
		speed = 0.3
		spin  = 2 * time.Second
	)

	rep := filepath.Join(t.TempDir(), "report.json")

	// Two loops that only burn processor time, stopped by the clock after
	// two seconds: at 0.3 of the speed each uses 0.6 seconds.
	cmd := exec.Command(self, "-mode", mode, "-speed", "0.3", "-report", rep, "--",
		"timeout", "2", "sh", "-c", "while :; do :; done & while :; do :; done")
	cmd.Env = append(os.Environ(), asBenchlimit+"=1")
	cmd.Stderr = os.Stderr

	start := time.Now()
	err = cmd.Run()
	took := time.Since(start)

	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 124 {
		t.Fatalf("got %v, want the command's own exit status 124 passed on", err)
	}

	if took < spin || took > spin+3*time.Second {
		t.Fatalf("the command took %v, want the %v its own clock gave it", took, spin)
	}

	raw, err := os.ReadFile(rep)
	if err != nil {
		t.Fatal(err)
	}

	var got report
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}

	if got.Speed != speed || got.Mode != mode {
		t.Fatalf("got report %+v, want mode %s and speed %v", got, mode, speed)
	}

	if mode == modeFreeze && (got.Achieved < speed-0.05 || got.Achieved > speed+0.05 || got.Cycles < 20) {
		t.Fatalf("got report %+v, want a share near %v over many cycles", got, speed)
	}

	if mode == modeThreads && got.Threads < 3 {
		t.Fatalf("got report %+v, want at least the three processes' threads given quotas", got)
	}

	// The loops' processor time is the share of their two seconds, less
	// whatever else the machine was doing.
	used := cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	if want := time.Duration(2 * speed * float64(spin)); used > want+want/2 || used < want/4 {
		t.Fatalf("the command used %v of processor time in %v, want about %v", used, took, want)
	}

	for _, controller := range []string{"freezer", "cpu", "memory"} {
		left, err := filepath.Glob(filepath.Join(cgroupRoot, controller, ownGroup(controller), "benchlimit-"+strconv.Itoa(cmd.Process.Pid)))
		if err != nil {
			t.Fatal(err)
		}

		if len(left) != 0 {
			t.Fatalf("groups left behind: %v", left)
		}
	}
}
