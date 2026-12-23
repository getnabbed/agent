// Command armcheck reports what the agent's hot loops do on the machine it
// runs on. It prints the processor features the agent sees, which
// implementation of each loop it selected, and the one-core speed of every
// implementation the processor can run, the portable ones included, as a
// table and as one line of JSON.
//
// It exists for hardware the agent was not measured on, a Raspberry Pi
// above all: build it for the board, run it there, and send the output
// back.
//
//	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o armcheck ./bench/armcheck
//	./armcheck
//
// It takes under a minute, uses one core at a time, about 80 MiB of
// memory, and reads only /proc and /sys. Close other programs first: the
// numbers are only as quiet as the machine.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"github.com/getnabbed/agent/internal/cpucache"
	"github.com/getnabbed/agent/internal/engine/usenet"
	"github.com/getnabbed/agent/internal/hotloop"
	"github.com/getnabbed/agent/internal/par2"
)

// result is one timed implementation. Bytes is what one run of it handles:
// with -runs, an emulator's count of instructions divides by it.
type result struct {
	Loop     string  `json:"loop"`
	Kernel   string  `json:"kernel"`
	Selected bool    `json:"selected,omitempty"`
	MBps     float64 `json:"mbps"`
	Bytes    int64   `json:"bytes"`
	Note     string  `json:"note,omitempty"`
}

// report is everything armcheck prints.
type report struct {
	Version  int            `json:"armcheck"`
	GOOS     string         `json:"goos"`
	GOARCH   string         `json:"goarch"`
	GOARM    string         `json:"goarm,omitempty"`
	Go       string         `json:"go"`
	CPUs     int            `json:"cpus"`
	Machine  machine        `json:"machine"`
	Caches   cpucache.Sizes `json:"caches"`
	Features []string       `json:"features"`
	Pi4      string         `json:"pi4_features,omitempty"`
	Advice   string         `json:"advice,omitempty"`
	Results  []result       `json:"results"`
}

func main() {
	var (
		only     = flag.String("only", "", "time only the implementations whose \"loop/kernel\" matches this regular expression")
		window   = flag.Duration("t", 250*time.Millisecond, "how long to time each implementation, three times over")
		runs     = flag.Int("runs", 0, "run each implementation this many times and time nothing (for counting instructions in an emulator)")
		jsonOnly = flag.Bool("json", false, "print only the line of JSON")
		list     = flag.Bool("list", false, "list the implementations and time nothing")
	)

	flag.Parse()

	if err := run(os.Stdout, *only, *window, *runs, *jsonOnly, *list); err != nil {
		fmt.Fprintln(os.Stderr, "armcheck:", err)
		os.Exit(1)
	}
}

func run(w io.Writer, only string, window time.Duration, runs int, jsonOnly, list bool) error {
	match, err := regexp.Compile(only)
	if err != nil {
		return fmt.Errorf("-only: %w", err)
	}

	text := w
	if jsonOnly {
		text = io.Discard
	}

	rep := report{
		Version: 1, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, GOARM: goarm(), Go: runtime.Version(),
		CPUs: runtime.NumCPU(), Machine: readMachine(), Caches: cpucache.Get(), Features: features(),
	}

	rep.Pi4, rep.Advice = likePi4(), advice(rep.Machine)

	rep.print(text)

	// What is marked selected is what the agent runs with the yenc and
	// par2 fast paths on.
	par2.Configure(par2.Options{Fast: true, Hasher: true, Kernel: os.Getenv("NABBED_PAR2")})

	var probes []hotloop.Probe

	probes = append(probes, usenet.Probes()...)
	probes = append(probes, own()...)
	probes = append(probes, par2.Probes()...)

	fmt.Fprintf(text, "\n%-38s %-30s %10s\n", "loop", "implementation", "MB/s")

	last := ""

	for _, p := range probes {
		if !match.MatchString(p.Loop + "/" + p.Kernel) {
			continue
		}

		res := result{Loop: p.Loop, Kernel: p.Kernel, Selected: p.Selected, Bytes: p.Bytes, Note: p.Note}

		switch {
		case list:
		case runs > 0:
			for range runs {
				p.Run()
			}
		default:
			res.MBps = measure(p, window)
		}

		name, mark := p.Loop, ""
		if name == last {
			name = ""
		}

		if p.Selected {
			mark = "  <- selected"
		}

		last = p.Loop

		fmt.Fprintf(text, "%-38s %-30s %10.0f%s\n", name, p.Kernel, res.MBps, mark)

		rep.Results = append(rep.Results, res)
	}

	fmt.Fprintln(text, "\nOne core, best of three. MB is 10^6 bytes of payload; for repair, of bytes multiplied;")
	fmt.Fprintln(text, "for several MD5 streams, of all of them together. Send the next line back whole:")
	fmt.Fprintln(text)

	line, err := json.Marshal(rep)
	if err != nil {
		return err
	}

	_, err = fmt.Fprintf(w, "ARMCHECK %s\n", line)

	return err
}

// goarm returns the ARM version a 32-bit build was made for: "7" for the
// agent's ARMv7 release.
func goarm() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}

	for _, s := range info.Settings {
		if s.Key == "GOARM" {
			return s.Value
		}
	}

	return ""
}

// measure returns the best speed of three windows, in 10^6 bytes a second.
func measure(p hotloop.Probe, window time.Duration) float64 {
	p.Run() // warm: tables, pools, the caches

	best := 0.0

	for range 3 {
		var (
			n     int64
			start = time.Now()
			took  time.Duration
		)

		for took < window {
			p.Run()

			n++
			took = time.Since(start)
		}

		best = max(best, float64(n*p.Bytes)/took.Seconds()/1e6)
	}

	return best
}

func (r *report) print(w io.Writer) {
	arch := r.GOARCH
	if r.GOARM != "" {
		arch += " GOARM=" + r.GOARM
	}

	fmt.Fprintf(w, "armcheck: %s/%s, %s, %d processors\n", r.GOOS, arch, r.Go, r.CPUs)

	m := r.Machine

	for _, kv := range [][2]string{
		{"board", m.Model}, {"processor", m.CPU}, {"kernel", m.Kernel}, {"memory", m.Memory},
		{"clock", m.Clock}, {"temperature", m.Temperature}, {"throttled", m.Throttled},
	} {
		if kv[1] != "" {
			fmt.Fprintf(w, "%-12s %s\n", kv[0]+":", kv[1])
		}
	}

	c := r.Caches
	fmt.Fprintf(w, "%-12s L1d %d KiB, L2 %d KiB shared by %d (from %s)\n", "caches:", c.L1D>>10, c.L2>>10, c.L2Shared, c.Source)
	fmt.Fprintf(w, "%-12s %s\n", "features:", strings.Join(r.Features, " "))

	if r.Pi4 != "" {
		fmt.Fprintf(w, "%-12s %s\n", "as a pi 4:", r.Pi4)
	}

	if r.Advice != "" {
		fmt.Fprintf(w, "%-12s %s\n", "advice:", r.Advice)
	}
}

// advice says what would make the agent faster on this machine without
// changing the agent: the 32-bit build has no vector kernels at all, and
// a 64-bit kernel runs the arm64 build whatever the rest of the system is,
// because the agent is one static binary.
func advice(m machine) string {
	if runtime.GOARCH != "arm" {
		return ""
	}

	if m.Kernel64 {
		return "this is the 32-bit build on a 64-bit kernel: the arm64 build runs here and has the NEON kernels"
	}

	return "the 32-bit build has no NEON kernels: on a 64-bit kernel (arm_64bit=1 in config.txt on a Raspberry Pi 3 or later) run the arm64 build"
}
