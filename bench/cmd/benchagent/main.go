// Command benchagent runs the agent's download pipeline once, headless,
// on one NZB, and prints a JSON report. Every fast path is on unless
// -fast says otherwise (the agent's own default is none). benchrun starts it as a child so
// that its CPU time and memory are the agent's alone. See bench/README.md.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"syscall"

	"github.com/getnabbed/agent/bench/agentrun"
	"github.com/getnabbed/agent/internal/fast"
)

func main() { os.Exit(run()) }

func run() int {
	var (
		o          agentrun.Options
		cpuProfile string
		memProfile string
		logLevel   string
		fastPaths  string
		procs      int
	)

	flag.StringVar(&o.NZB, "nzb", "", "NZB file to download")
	flag.StringVar(&o.Title, "title", "", "release title")
	flag.StringVar(&o.Providers, "providers", os.Getenv("NABBED_NNTP"), "usenet providers as the agent's NABBED_NNTP takes them")
	flag.BoolVar(&o.TLSInsecure, "tls-insecure", false, "accept the bench server's self-signed certificate")
	flag.StringVar(&o.WorkDir, "work", "", "empty directory for the agent's state and downloads")
	flag.StringVar(&o.LibraryDir, "library", "", "library root to import into")
	flag.StringVar(&cpuProfile, "cpuprofile", "", "write a CPU profile here")
	flag.StringVar(&memProfile, "memprofile", "", "write a heap profile here when the run ends")
	flag.StringVar(&logLevel, "log-level", "warn", "debug, info, warn or error; logs go to stderr")
	flag.IntVar(&procs, "procs", 0, "GOMAXPROCS; 0 keeps the default")
	flag.StringVar(&fastPaths, "fast", "all", "fast paths that are on, as the agent's usenet.fast takes them: all, none or names separated by commas ("+strings.Join(fast.All.Names(), ", ")+")")
	flag.Parse()

	on, err := fast.Parse(fast.Split(fastPaths))
	if err != nil {
		fmt.Fprintln(os.Stderr, "bad -fast:", err)
		return 2
	}

	// The kernels are named as they are for the agent.
	o.Fast, o.YEncKernel, o.PAR2Kernel = on, os.Getenv("NABBED_YENC"), os.Getenv("NABBED_PAR2")

	var level slog.Level
	if err := level.UnmarshalText([]byte(logLevel)); err != nil {
		fmt.Fprintln(os.Stderr, "bad -log-level:", err)
		return 2
	}

	o.Handler = slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})

	if o.NZB == "" || o.WorkDir == "" || o.LibraryDir == "" || o.Providers == "" {
		fmt.Fprintln(os.Stderr, "-nzb, -work, -library and -providers are required")
		return 2
	}

	if procs > 0 {
		runtime.GOMAXPROCS(procs)
	}

	if cpuProfile != "" {
		f, err := os.Create(cpuProfile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "cpu profile:", err)
			return 1
		}

		defer func() { _ = f.Close() }()

		if err := pprof.StartCPUProfile(f); err != nil {
			fmt.Fprintln(os.Stderr, "cpu profile:", err)
			return 1
		}

		defer pprof.StopCPUProfile()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	rep, err := agentrun.Run(ctx, o)

	if memProfile != "" {
		if f, ferr := os.Create(memProfile); ferr == nil {
			_ = pprof.WriteHeapProfile(f)
			_ = f.Close()
		}
	}

	if rep != nil {
		rep.PeakRSSBytes = peakRSS()

		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, "benchagent:", err)
		return 1
	}

	return 0
}

// peakRSS returns this process's peak resident memory from the kernel's
// own high-water mark (VmHWM in /proc/self/status), or 0 where there is no
// such file. Unlike the figure a parent gets from wait, it does not start
// from the parent's memory.
func peakRSS() int64 {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}

	for line := range strings.Lines(string(raw)) {
		rest, ok := strings.CutPrefix(line, "VmHWM:")
		if !ok {
			continue
		}

		kb, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "kB")), 10, 64)
		if err != nil {
			return 0
		}

		return kb << 10
	}

	return 0
}
