package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/getnabbed/agent/bench/gen"
)

// report is what -report writes: what was asked for and what happened.
type report struct {
	Mode  string  `json:"mode"`
	Speed float64 `json:"speed"`
	// Achieved is the share of the command's life it was not frozen for,
	// in freeze mode.
	Achieved      float64 `json:"achieved,omitempty"`
	PeriodSeconds float64 `json:"period_seconds"`
	Cycles        int     `json:"cycles,omitempty"`
	// Cores, Threads and ThrottledSeconds belong to threads mode: the
	// processors imitated, the threads given a quota, and how long the
	// threads were held back because together they had used all the
	// processors' quota.
	Cores            int     `json:"cores,omitempty"`
	Threads          int     `json:"threads,omitempty"`
	ThrottledSeconds float64 `json:"throttled_seconds,omitempty"`
	MemoryBytes      int64   `json:"memory_bytes,omitempty"`
	// PeakMemoryBytes is the group's high-water mark, page cache
	// included, when a memory bound was set.
	PeakMemoryBytes int64 `json:"peak_memory_bytes,omitempty"`
}

const (
	modeThreads = "threads"
	modeFreeze  = "freeze"
)

func main() { os.Exit(run()) }

func run() int {
	var (
		mode   = flag.String("mode", modeThreads, "threads: every thread gets a processor quota of its own; freeze: everything is frozen for part of each period")
		speed  = flag.Float64("speed", 1, "share of a processor each thread may use (threads), or of the time the command runs (freeze); above 0 and at most 1")
		cores  = flag.Int("cores", 4, "threads mode: processors of the machine imitated; all threads together get this many times -speed")
		period = flag.Duration("period", 20*time.Millisecond, "length of one quota period or run-and-freeze cycle")
		memory = flag.String("memory", "", "bound on the memory of the command and its children, page cache included, such as 4GiB")
		out    = flag.String("report", "", "write what was achieved to this file as JSON")
		enter  = flag.String("enter", "", "internal: join these control groups, then run the command")
	)

	flag.Parse()

	if flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: benchlimit -speed 0.33 [-mode threads|freeze] [-cores 4] [-period 20ms] [-memory 4GiB] [-report FILE] -- command [args...]")
		return 2
	}

	if *enter != "" {
		return enterAndExec(strings.Split(*enter, ","), flag.Args())
	}

	if *speed <= 0 || *speed > 1 || *period < time.Millisecond || *period > time.Second || *cores < 1 {
		fmt.Fprintln(os.Stderr, "benchlimit: -speed must be above 0 and at most 1, -period from 1ms to 1s, and -cores at least 1")
		return 2
	}

	if *mode != modeThreads && *mode != modeFreeze {
		fmt.Fprintln(os.Stderr, "benchlimit: -mode must be threads or freeze")
		return 2
	}

	var limit int64

	if *memory != "" {
		var err error
		if limit, err = gen.ParseSize(*memory); err != nil {
			fmt.Fprintln(os.Stderr, "benchlimit: -memory:", err)
			return 2
		}
	}

	g, err := newGroups(limit)
	if err != nil {
		fmt.Fprintln(os.Stderr, "benchlimit:", err)
		return 1
	}

	defer g.remove()

	var threads *threadLimiter

	if *mode == modeThreads {
		if threads, err = newThreadLimiter(g, *speed, *period, *cores); err != nil {
			fmt.Fprintln(os.Stderr, "benchlimit:", err)
			return 1
		}

		defer threads.close()
	} else if _, err := os.Stat(filepath.Join(cgroupRoot, "cpu", "cpu.shares")); err == nil {
		_, _ = weightedGroup(g)
	}

	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "benchlimit:", err)
		return 1
	}

	cmd := exec.Command(self, append([]string{"-enter", strings.Join(g.procs, ","), "--"}, flag.Args()...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr

	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "benchlimit:", err)
		return 1
	}

	// The command gets the signals a terminal or a caller sends; it must
	// be running to act on them, which the loop below sees to.
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	rep := report{Mode: *mode, Speed: *speed, PeriodSeconds: period.Seconds(), MemoryBytes: limit}

	var waitErr error

	if threads != nil {
		rep.Cores = *cores
		waitErr = threads.watch(sigs, done, cmd.Process, &rep)
	} else {
		waitErr = pace(g, *speed, *period, sigs, done, cmd.Process, &rep)
	}

	rep.PeakMemoryBytes = g.peakMemory()

	if *out != "" {
		raw, _ := json.Marshal(rep)
		if err := os.WriteFile(*out, append(raw, '\n'), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "benchlimit:", err)
		}
	}

	if threads != nil {
		fmt.Fprintf(os.Stderr, "benchlimit: %d threads held to %.3f of a processor each, %d processors in all\n", rep.Threads, rep.Speed, rep.Cores)
	} else {
		fmt.Fprintf(os.Stderr, "benchlimit: asked for %.3f of the time, ran for %.3f over %d cycles\n", rep.Speed, rep.Achieved, rep.Cycles)
	}

	var exit *exec.ExitError
	if errors.As(waitErr, &exit) {
		if exit.ExitCode() >= 0 {
			return exit.ExitCode()
		}

		return 1
	}

	if waitErr != nil {
		fmt.Fprintln(os.Stderr, "benchlimit:", waitErr)
		return 1
	}

	return 0
}

// pace thaws and freezes the group until the command ends. It keeps an
// account of the time the group has run: each frozen phase lasts until
// that time is the share asked for of the time gone by, and a thaw that
// came late is made up for by a longer run after it. So the share over
// the whole run holds even when this machine is busy and the toggles are
// late. It returns what waiting for the command returned.
//
// The loop runs on a thread of its own and sleeps in the kernel, not on
// the runtime's timers, so that it can be given a real-time priority and
// wake on time beside a loaded machine.
func pace(g *groups, speed float64, period time.Duration, sigs <-chan os.Signal, done <-chan error, p *os.Process, rep *report) error {
	var (
		start   = time.Now()
		running time.Duration
		on      = time.Duration(float64(period) * speed)
		thawed  = true
		since   = start
	)

	finish := func() {
		if thawed {
			running += time.Since(since)
		}

		g.thaw()

		if total := time.Since(start); total > 0 {
			rep.Achieved = float64(running) / float64(total)
		}
	}

	if speed >= 1 {
		err := waitUnpaced(sigs, done, p)
		finish()

		return err
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// Ahead of ordinary work: a late toggle is the model's error. Without
	// the privilege these fail and nothing changes.
	if unix.SchedSetAttr(0, &unix.SchedAttr{Size: unix.SizeofSchedAttr, Policy: unix.SCHED_FIFO, Priority: 10}, 0) != nil {
		_ = unix.Setpriority(unix.PRIO_PROCESS, 0, -10)
	}

	for {
		var wake time.Time

		if thawed {
			// What the group is owed for thaws that came late, within
			// reason: a pause of this program must not become one long
			// burst at full speed.
			owed := time.Duration(speed*float64(since.Sub(start))) - running
			wake = since.Add(on + min(max(owed, -on/2), period))
		} else {
			wake = start.Add(time.Duration(float64(running) / speed))
		}

		sleepUntil(wake)

		select {
		case err := <-done:
			finish()
			return err
		case s := <-sigs:
			// A frozen command takes the signal when it is thawed, at
			// most a phase from now.
			_ = p.Signal(s)
		default:
		}

		if thawed {
			g.freeze()
			running += time.Since(since)
			thawed = false

			continue
		}

		g.thaw()
		thawed, since = true, time.Now()
		rep.Cycles++
	}
}

// sleepUntil blocks the calling thread until t.
func sleepUntil(t time.Time) {
	for {
		d := time.Until(t)
		if d <= 0 {
			return
		}

		ts := unix.NsecToTimespec(d.Nanoseconds())
		_ = unix.Nanosleep(&ts, nil)
	}
}

func waitUnpaced(sigs <-chan os.Signal, done <-chan error, p *os.Process) error {
	for {
		select {
		case err := <-done:
			return err
		case s := <-sigs:
			_ = p.Signal(s)
		}
	}
}

// enterAndExec moves this process into the control groups and becomes the
// command, so the command and all it starts are in them from the first
// instruction.
func enterAndExec(procs, argv []string) int {
	pid := []byte(strconv.Itoa(os.Getpid()))

	for _, p := range procs {
		if err := os.WriteFile(p, pid, 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "benchlimit: join control group:", err)
			return 1
		}
	}

	path, err := exec.LookPath(argv[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "benchlimit:", err)
		return 127
	}

	err = syscall.Exec(path, argv, os.Environ())
	fmt.Fprintln(os.Stderr, "benchlimit:", err)

	return 126
}

// groups are the control groups made for one command.
type groups struct {
	// procs are the files a process writes its id to in order to join.
	procs []string
	// dirs are removed at the end, last made first.
	dirs []string
	// state is the file that freezes and thaws, and frozen and thawed
	// what to write to it.
	state          string
	frozen, thawed string
	// memPeak is the file holding the memory high-water mark, if any.
	memPeak string
}

const cgroupRoot = "/sys/fs/cgroup"

// ownGroup returns this process's group in the hierarchy of a version 1
// controller, or in the version 2 hierarchy for the empty name.
func ownGroup(controller string) string {
	raw, _ := os.ReadFile("/proc/self/cgroup")

	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		f := strings.SplitN(line, ":", 3)
		if len(f) != 3 {
			continue
		}

		for c := range strings.SplitSeq(f[1], ",") {
			if c == controller {
				return f[2]
			}
		}
	}

	return "/"
}

// newGroups makes a freezer group, and a memory group when limit is
// positive. In threads mode nothing is frozen, and the freezer group is
// where the command's threads are listed.
func newGroups(limit int64) (*groups, error) {
	g := &groups{}
	name := "benchlimit-" + strconv.Itoa(os.Getpid())

	if _, err := os.Stat(filepath.Join(cgroupRoot, "freezer")); err == nil {
		// Version 1: a controller per hierarchy.
		dir := filepath.Join(cgroupRoot, "freezer", ownGroup("freezer"), name)
		if err := g.mkdir(dir); err != nil {
			return nil, fmt.Errorf("make freezer group (are control groups writable?): %w", err)
		}

		g.state, g.frozen, g.thawed = filepath.Join(dir, "freezer.state"), "FROZEN", "THAWED"

		if limit > 0 {
			dir := filepath.Join(cgroupRoot, "memory", ownGroup("memory"), name)
			if err := g.mkdir(dir); err != nil {
				g.remove()
				return nil, fmt.Errorf("make memory group: %w", err)
			}

			if err := os.WriteFile(filepath.Join(dir, "memory.limit_in_bytes"), []byte(strconv.FormatInt(limit, 10)), 0o644); err != nil {
				g.remove()
				return nil, fmt.Errorf("set memory bound: %w", err)
			}

			g.memPeak = filepath.Join(dir, "memory.max_usage_in_bytes")
		}

		return g, nil
	}

	// Version 2: one group does both.
	dir := filepath.Join(cgroupRoot, ownGroup(""), name)
	if err := g.mkdir(dir); err != nil {
		return nil, fmt.Errorf("make control group (is one delegated to this user?): %w", err)
	}

	g.state, g.frozen, g.thawed = filepath.Join(dir, "cgroup.freeze"), "1", "0"

	if limit > 0 {
		if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte(strconv.FormatInt(limit, 10)), 0o644); err != nil {
			g.remove()
			return nil, fmt.Errorf("set memory bound (is the memory controller enabled for this group?): %w", err)
		}

		g.memPeak = filepath.Join(dir, "memory.peak")
	}

	return g, nil
}

func (g *groups) mkdir(dir string) error {
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}

	g.dirs = append(g.dirs, dir)
	g.procs = append(g.procs, filepath.Join(dir, "cgroup.procs"))

	return nil
}

func (g *groups) freeze() { _ = os.WriteFile(g.state, []byte(g.frozen), 0o644) }

func (g *groups) thaw() { _ = os.WriteFile(g.state, []byte(g.thawed), 0o644) }

func (g *groups) peakMemory() int64 {
	if g.memPeak == "" {
		return 0
	}

	raw, _ := os.ReadFile(g.memPeak)
	v, _ := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)

	return v
}

// remove thaws and deletes the groups. A group can be deleted only once
// the last process in it is gone, which may take a moment after the
// command exits; anything the command left running is killed first.
func (g *groups) remove() {
	if g.state != "" {
		g.thaw()
	}

	for i := len(g.dirs) - 1; i >= 0; i-- {
		for try := 0; try < 50; try++ {
			if err := os.Remove(g.dirs[i]); err == nil || errors.Is(err, os.ErrNotExist) {
				break
			}

			if try == 10 {
				killAll(filepath.Join(g.dirs[i], "cgroup.procs"))
			}

			time.Sleep(20 * time.Millisecond)
		}
	}
}

func killAll(procs string) {
	raw, _ := os.ReadFile(procs)

	for f := range strings.FieldsSeq(string(raw)) {
		if pid, err := strconv.Atoi(f); err == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}
