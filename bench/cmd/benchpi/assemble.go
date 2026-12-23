package main

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
)

// run is the part of a benchrun result the table reads.
type run struct {
	Program      string  `json:"program"`
	Release      string  `json:"release"`
	Label        string  `json:"label"`
	WallSeconds  float64 `json:"wall_seconds"`
	CPUSeconds   float64 `json:"cpu_seconds"`
	PeakRSSBytes int64   `json:"peak_rss_bytes"`
	Identical    bool    `json:"identical"`
	Error        string  `json:"error"`
}

type scrubFlag []string

func (s *scrubFlag) String() string { return "" }

func (s *scrubFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

var (
	ipv4 = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	// homeOf matches a home directory by its usual place, for the ones
	// that are not this user's.
	homeOf = regexp.MustCompile(`/(home|Users)/[^/\s"\\:]+`)
)

// scrub removes what could identify the machine or its owner from text
// headed for the results file: the given strings (the work directory,
// the server's address), the home directory, the host name, and any IPv4
// address but loopback. Other users' home directories lose their names.
func scrub(raw []byte, extra []string) []byte {
	type swap struct{ from, to string }

	var swaps []swap

	for _, e := range extra {
		from, to, ok := strings.Cut(e, "=")
		if !ok {
			to = "<removed>"
		}

		swaps = append(swaps, swap{from, to})
	}

	if home, err := os.UserHomeDir(); err == nil && len(home) > 1 {
		swaps = append(swaps, swap{home, "~"})
	}

	// Longest first, so a directory under the home directory is replaced
	// as itself.
	slices.SortStableFunc(swaps, func(a, b swap) int { return cmp.Compare(len(b.from), len(a.from)) })

	for _, s := range swaps {
		if s.from != "" {
			raw = bytes.ReplaceAll(raw, []byte(s.from), []byte(s.to))
		}
	}

	if host, err := os.Hostname(); err == nil && len(host) > 3 && host != "localhost" {
		raw = regexp.MustCompile(`\b`+regexp.QuoteMeta(host)+`\b`).ReplaceAll(raw, []byte("<host>"))
	}

	raw = homeOf.ReplaceAll(raw, []byte("/$1/<user>"))

	return ipv4.ReplaceAllFunc(raw, func(m []byte) []byte {
		if bytes.HasPrefix(m, []byte("127.")) {
			return m
		}

		return []byte("<ip>")
	})
}

// assembleCmd writes the results file: the machine's description with
// its samples and warnings as the first line, then every run, all of it
// scrubbed. It prints the table.
func assembleCmd(args []string) error {
	fs := flag.NewFlagSet("assemble", flag.ExitOnError)
	factsPath := fs.String("facts", "", "file holding the output of benchpi facts")
	samplesPath := fs.String("samples", "", "file holding one benchpi sample per line")
	runsPath := fs.String("runs", "", "file benchrun -json appended to")
	out := fs.String("out", "", "results file to write")

	var extra scrubFlag
	fs.Var(&extra, "scrub", "TEXT or TEXT=REPLACEMENT to remove from the results; may be repeated")
	_ = fs.Parse(args)

	if *factsPath == "" || *runsPath == "" || *out == "" {
		return errors.New("assemble needs -facts, -runs and -out")
	}

	var f facts

	raw, err := os.ReadFile(*factsPath)
	if err != nil {
		return err
	}

	if err := json.Unmarshal(raw, &f); err != nil {
		return fmt.Errorf("%s: %w", *factsPath, err)
	}

	if *samplesPath != "" {
		if err := eachLine(*samplesPath, func(line []byte) error {
			var s sample
			if err := json.Unmarshal(line, &s); err != nil {
				return err
			}

			f.Samples = append(f.Samples, s)

			return nil
		}); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s: %w", *samplesPath, err)
		}
	}

	f.Warnings = warnings(&f)

	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(f); err != nil {
		return err
	}

	if err := eachLine(*runsPath, func(line []byte) error {
		if !json.Valid(line) {
			return fmt.Errorf("not JSON: %.60s", line)
		}

		buf.Write(line)
		buf.WriteByte('\n')

		return nil
	}); err != nil {
		return fmt.Errorf("%s: %w", *runsPath, err)
	}

	clean := scrub(buf.Bytes(), extra)
	if err := os.WriteFile(*out, clean, 0o644); err != nil {
		return err
	}

	return table(os.Stdout, bytes.NewReader(clean))
}

// warnings lists what makes the machine's numbers doubtful, each once.
func warnings(f *facts) []string {
	var out []string

	add := func(ws ...string) {
		for _, w := range ws {
			if !slices.Contains(out, w) {
				out = append(out, w)
			}
		}
	}

	add(throttleWarnings(f.Start)...)

	for _, s := range f.Samples {
		add(throttleWarnings(s)...)
	}

	if g := f.CPU.Governor; g != "" && g != "performance" && g != "ondemand" && g != "schedutil" {
		add("processor governor is " + g + ": the processor may not run at full speed")
	}

	if f.Storage.Rotational != nil && *f.Storage.Rotational && f.Storage.Bus == "usb" {
		add("the kernel reports the USB disk as rotational: SABnzbd then caches articles in memory instead of writing them directly")
	}

	if f.SwapBytes > 0 && f.RAMBytes < 2<<30 {
		add("less than 2 GiB of memory with swap enabled: a program that swaps is measured as slow")
	}

	return out
}

func eachLine(path string, fn func([]byte) error) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}

	defer func() { _ = file.Close() }()

	sc := bufio.NewScanner(file)
	sc.Buffer(make([]byte, 1<<20), 64<<20)

	for sc.Scan() {
		if len(bytes.TrimSpace(sc.Bytes())) == 0 {
			continue
		}

		if err := fn(sc.Bytes()); err != nil {
			return err
		}
	}

	return sc.Err()
}

func tableCmd(args []string) error {
	if len(args) != 1 {
		return errors.New("table needs one results file")
	}

	file, err := os.Open(args[0])
	if err != nil {
		return err
	}

	defer func() { _ = file.Close() }()

	return table(os.Stdout, file)
}

// group is the runs of one program on one release.
type group struct {
	release, program string
	walls, cpus      []float64
	rss              int64
	failed           int
}

func median(v []float64) float64 {
	s := slices.Sorted(slices.Values(v))
	if len(s) == 0 {
		return 0
	}

	if len(s)%2 == 1 {
		return s[len(s)/2]
	}

	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

// table prints the description and a line per program and release: best
// and median wall time over the runs whose output was right, and how the
// others compare with the agent.
func table(w io.Writer, results io.Reader) error {
	var (
		f      facts
		groups []*group
		index  = map[string]*group{}
	)

	sc := bufio.NewScanner(results)
	sc.Buffer(make([]byte, 1<<20), 64<<20)

	for sc.Scan() {
		var probe struct {
			Header bool `json:"header"`
		}

		if err := json.Unmarshal(sc.Bytes(), &probe); err != nil {
			return err
		}

		if probe.Header {
			if err := json.Unmarshal(sc.Bytes(), &f); err != nil {
				return err
			}

			continue
		}

		var r run
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			return err
		}

		g := index[r.Release+"\x00"+r.Program]
		if g == nil {
			g = &group{release: r.Release, program: r.Program}
			index[r.Release+"\x00"+r.Program] = g
			groups = append(groups, g)
		}

		if r.Error != "" || !r.Identical {
			g.failed++
			continue
		}

		g.walls = append(g.walls, r.WallSeconds)
		g.cpus = append(g.cpus, r.CPUSeconds)
		g.rss = max(g.rss, r.PeakRSSBytes)
	}

	if err := sc.Err(); err != nil {
		return err
	}

	if f.Header {
		rot := ""
		if f.Storage.Rotational != nil && *f.Storage.Rotational {
			rot = ", reported as rotational"
		}

		_, _ = fmt.Fprintf(w, "\nMachine: %s, %d cores (%s), %.1f GiB RAM, %s, kernel %s (%s)\n",
			firstOf(f.Model, "unknown model"), f.CPU.Cores, firstOf(f.CPU.Model, f.Arch), float64(f.RAMBytes)/(1<<30),
			firstOf(f.OS, "unknown OS"), f.Kernel, firstOf(f.Machine, f.Arch))
		temp := "unknown"
		if f.Start.TempC > 0 {
			temp = fmt.Sprintf("%.0f C", f.Start.TempC)
		}

		_, _ = fmt.Fprintf(w, "Storage: %s on %s %s %s%s. Governor: %s. Temperature at start: %s.\n",
			firstOf(f.Storage.Filesystem, "?"), firstOf(f.Storage.Bus, "?"), f.Storage.Device, f.Storage.Model, rot,
			firstOf(f.CPU.Governor, "none"), temp)

		keys := slices.Sorted(func(yield func(string) bool) {
			for k := range f.Settings {
				if !yield(k) {
					return
				}
			}
		})
		for _, k := range keys {
			_, _ = fmt.Fprintf(w, "  %s: %s\n", k, f.Settings[k])
		}
	}

	_, _ = fmt.Fprintf(w, "\n%-22s %-9s %5s %9s %9s %9s %9s  %s\n", "release", "program", "runs", "best s", "median s", "cpu s", "rss MiB", "against the agent (median)")

	for _, g := range groups {
		note := ""
		if a := index[g.release+"\x00agent"]; a != nil && a != g && len(a.walls) > 0 && len(g.walls) > 0 {
			note = fmt.Sprintf("agent is %.2fx as fast", median(g.walls)/median(a.walls))
		}

		if g.failed > 0 {
			note = strings.TrimSpace(fmt.Sprintf("%s  %d run(s) FAILED or gave wrong output", note, g.failed))
		}

		best := 0.0
		if len(g.walls) > 0 {
			best = slices.Min(g.walls)
		}

		_, _ = fmt.Fprintf(w, "%-22s %-9s %5d %9.2f %9.2f %9.2f %9.0f  %s\n", g.release, g.program, len(g.walls),
			best, median(g.walls), median(g.cpus), float64(g.rss)/(1<<20), note)
	}

	for _, warn := range f.Warnings {
		_, _ = fmt.Fprintf(w, "WARNING: %s\n", warn)
	}

	return nil
}
