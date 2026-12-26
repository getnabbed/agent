package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// threadScan is how often new threads are looked for. Until it is found,
// a new thread shares the quota of the thread that started it.
const threadScan = 4 * time.Millisecond

// threadLimiter gives every thread of the command a processor quota of
// its own, by keeping each in a control group of its own under the
// command's group in the version 1 cpu hierarchy.
type threadLimiter struct {
	// dir is the command's group; a thread is in it only until it is
	// given its own.
	dir string
	// list is a file naming every thread of the command and of what it
	// started: the "tasks" file of its group in another hierarchy, where
	// nothing is ever moved.
	list string
	// groups holds each known thread's group.
	groups map[string]string
	// period and quota are what each per-thread group is given, in
	// microseconds.
	period, quota int64
	made          int
}

// newThreadLimiter makes the command's group: all its threads together
// get the quota of cores processors at the speed asked for, as the
// machine being imitated has that many.
func newThreadLimiter(g *groups, speed float64, period time.Duration, cores int) (*threadLimiter, error) {
	if _, err := os.Stat(filepath.Join(cgroupRoot, "cpu", "cpu.cfs_quota_us")); err != nil || g.state == "" || g.frozen != "FROZEN" {
		return nil, errors.New("-mode threads needs the version 1 cpu controller with CFS quotas and the version 1 freezer hierarchy; use -mode freeze")
	}

	list := filepath.Join(filepath.Dir(g.state), "tasks")

	dir, err := weightedGroup(g)
	if err != nil {
		return nil, err
	}

	l := &threadLimiter{
		dir: dir, list: list, groups: map[string]string{},
		period: period.Microseconds(), quota: max(int64(speed*float64(period.Microseconds())), 1000),
	}

	if all := int64(float64(cores) * speed * float64(l.period)); cores < runtime.NumCPU() || speed < 1 {
		if err := setQuota(dir, l.period, max(all, 1000)); err != nil {
			return nil, err
		}
	}

	return l, nil
}

// weightedGroup makes the command a group in the version 1 cpu hierarchy
// with the largest weight there is. The limit is meant to be what holds
// the command back, not other work on this machine: with the weight, the
// command is given the processor first whenever it may run. Where the
// group cannot be made the model is only as good as the machine is idle.
func weightedGroup(g *groups) (string, error) {
	dir := filepath.Join(cgroupRoot, "cpu", ownGroup("cpu"), "benchlimit-"+strconv.Itoa(os.Getpid()))
	if err := g.mkdir(dir); err != nil {
		return "", fmt.Errorf("make cpu group (are control groups writable?): %w", err)
	}

	_ = os.WriteFile(filepath.Join(dir, "cpu.shares"), []byte("262144"), 0o644)

	return dir, nil
}

func setQuota(dir string, period, quota int64) error {
	if err := os.WriteFile(filepath.Join(dir, "cpu.cfs_period_us"), []byte(strconv.FormatInt(period, 10)), 0o644); err != nil {
		return fmt.Errorf("set quota period: %w", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "cpu.cfs_quota_us"), []byte(strconv.FormatInt(quota, 10)), 0o644); err != nil {
		return fmt.Errorf("set quota: %w", err)
	}

	return nil
}

// give moves a thread into a new group with the quota of one thread. A
// thread that has ended meanwhile leaves nothing behind.
func (l *threadLimiter) give(tid string) {
	l.made++
	dir := filepath.Join(l.dir, "t"+strconv.Itoa(l.made))

	if err := os.Mkdir(dir, 0o755); err != nil {
		return
	}

	if setQuota(dir, l.period, l.quota) != nil || os.WriteFile(filepath.Join(dir, "tasks"), []byte(tid), 0o644) != nil {
		_ = os.Remove(dir)
		return
	}

	l.groups[tid] = dir
}

// scan gives every thread that has none yet a group of its own. A new
// thread begins life in the group of the thread that started it and
// shares its quota until the next scan. Groups whose thread has ended
// are removed.
func (l *threadLimiter) scan() {
	// The file is opened anew each time: a version 1 "tasks" file keeps
	// the list it had when it was opened.
	raw, err := os.ReadFile(l.list)
	if err != nil {
		return
	}

	alive := make(map[string]bool, len(l.groups)+8)

	for tid := range strings.FieldsSeq(string(raw)) {
		alive[tid] = true

		if _, ok := l.groups[tid]; !ok {
			l.give(tid)
		}
	}

	for tid, dir := range l.groups {
		if !alive[tid] && os.Remove(dir) == nil {
			delete(l.groups, tid)
		}
	}
}

// watch scans until the command ends and returns what waiting for it
// returned. Like pace, it runs on a thread of its own at a real-time
// priority, where it may.
func (l *threadLimiter) watch(sigs <-chan os.Signal, done <-chan error, p *os.Process, rep *report) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if unix.SchedSetAttr(0, &unix.SchedAttr{Size: unix.SizeofSchedAttr, Policy: unix.SCHED_FIFO, Priority: 10}, 0) != nil {
		_ = unix.Setpriority(unix.PRIO_PROCESS, 0, -10)
	}

	for {
		l.scan()

		select {
		case err := <-done:
			rep.Threads = l.made
			rep.ThrottledSeconds = l.throttled()

			return err
		case s := <-sigs:
			_ = p.Signal(s)
		default:
		}

		sleepUntil(time.Now().Add(threadScan))
	}
}

// throttled returns how long the command's threads were held back
// because all of them together had used the quota of the whole machine
// being imitated.
func (l *threadLimiter) throttled() float64 {
	raw, _ := os.ReadFile(filepath.Join(l.dir, "cpu.stat"))

	for line := range strings.SplitSeq(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "throttled_time "); ok {
			ns, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return float64(ns) / 1e9
		}
	}

	return 0
}

// close removes the per-thread groups; the command's own group goes with
// the others in groups.remove. Threads still alive are moved back first.
func (l *threadLimiter) close() {
	for tid, dir := range l.groups {
		_ = os.WriteFile(filepath.Join(l.dir, "tasks"), []byte(tid), 0o644)

		for try := 0; try < 50; try++ {
			if err := os.Remove(dir); err == nil || errors.Is(err, os.ErrNotExist) {
				break
			}

			time.Sleep(10 * time.Millisecond)
		}
	}
}
