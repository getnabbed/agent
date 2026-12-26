// Command benchrun runs one program on one bench release and reports
// wall time from NZB handed over to finished file, CPU time, peak memory
// and whether the output matches expected.sha256 byte for byte. Programs:
// the agent's own pipeline (through benchagent), SABnzbd and NZBGet
// (through driver scripts), and raw, a client that only fetches and
// discards, to show what the server can deliver. See bench/README.md.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/getnabbed/agent/bench/nntpd"
)

// config is what the flags select.
type config struct {
	release string
	program string
	conns   int

	host       string
	port       int
	user, pass string
	tls        bool
	// tlsCert is a PEM file holding the certificate the raw client trusts.
	tlsCert string
	// tlsCertOut is where -serve-only writes its certificate.
	tlsCertOut string

	serve     bool
	serveOnly bool
	rtt       time.Duration
	maxConns  int

	runs  int
	work  string
	dest  string
	keep  bool
	label string
	out   string

	agentBin   string
	agentLog   string
	cpuProfile string
	procs      int
	// fast is the agent's fast paths, as benchagent -fast takes them.
	fast string

	rivalsDir string
	pipeline  int
}

// result is one run, as printed and as written to -json.
type result struct {
	Program string `json:"program"`
	Release string `json:"release"`
	Label   string `json:"label,omitempty"`
	Run     int    `json:"run"`
	Conns   int    `json:"conns"`
	// Fast is the agent's fast paths that were on, and YEncKernel,
	// PAR2Kernel and MD5Lanes what it decoded, repaired and hashed with:
	// what benchagent reported, so a result says what it measured.
	Fast       string `json:"fast,omitempty"`
	YEncKernel string `json:"yenc_kernel,omitempty"`
	PAR2Kernel string `json:"par2_kernel,omitempty"`
	MD5Lanes   int    `json:"md5_lanes,omitempty"`
	TLS        bool   `json:"tls,omitempty"`
	// RTT is set when benchrun started the server itself with -serve.
	RTT string `json:"rtt,omitempty"`
	// WallSeconds is the time from the NZB being handed over to the
	// finished file being in place, as the program's driver measures it.
	WallSeconds float64 `json:"wall_seconds"`
	// ProcessSeconds is the life of the child process, start-up and
	// shutdown included.
	ProcessSeconds float64 `json:"process_seconds"`
	UserSeconds    float64 `json:"user_seconds"`
	SysSeconds     float64 `json:"sys_seconds"`
	// CPUSeconds is user plus system time of the child and the children
	// it waited for, or the program's own CPU time when a driver script
	// reports it.
	CPUSeconds   float64 `json:"cpu_seconds"`
	PeakRSSBytes int64   `json:"peak_rss_bytes"`
	// Identical reports that every expected file was found in the output
	// with the same SHA-256.
	Identical bool        `json:"identical"`
	Files     []fileCheck `json:"files,omitempty"`
	// Stages is the agent's own breakdown of the wall time.
	Stages []stage  `json:"stages,omitempty"`
	Notes  []string `json:"notes,omitempty"`
	Error  string   `json:"error,omitempty"`
	// MBPerSecond is the payload rate over the wall time.
	MBPerSecond float64 `json:"mb_per_second,omitempty"`
}

type stage struct {
	Name    string  `json:"name"`
	Seconds float64 `json:"seconds"`
}

func main() { os.Exit(run()) }

func run() int {
	var c config

	flag.StringVar(&c.release, "release", "", "release directory made by benchgen (DIR/NAME)")
	flag.StringVar(&c.program, "program", "agent", "agent, sabnzbd, nzbget or raw")
	flag.IntVar(&c.conns, "conns", 20, "connections to the server")
	flag.StringVar(&c.host, "host", "127.0.0.1", "server host")
	flag.IntVar(&c.port, "port", 1190, "server port")
	flag.StringVar(&c.user, "user", "bench", "server user name; empty for a server that asks for none")
	flag.StringVar(&c.pass, "pass", "bench", "server password")
	flag.BoolVar(&c.tls, "tls", false, "connect with TLS (to -port)")
	flag.StringVar(&c.tlsCert, "tls-cert", "", "raw only: PEM certificate to trust with -tls, as benchnntp -tls-cert-out writes it; -serve sets it. The other programs accept any certificate")
	flag.StringVar(&c.tlsCertOut, "tls-cert-out", "", "with -serve-only and -tls: write the server's self-signed certificate (PEM) here")
	flag.BoolVar(&c.serve, "serve", false, "start a server for the release on a free port, in a child process, instead of using -host and -port")
	flag.BoolVar(&c.serveOnly, "serve-only", false, "only serve the release: print the port and serve until standard input closes (what -serve starts)")
	flag.DurationVar(&c.rtt, "rtt", 0, "with -serve: delay each reply by this long")
	flag.IntVar(&c.maxConns, "max-conns", 50, "with -serve: connections allowed at once")
	flag.IntVar(&c.runs, "runs", 1, "how many times to run")
	flag.StringVar(&c.work, "work", "", "scratch directory for the runs; default a new directory next to the release")
	flag.StringVar(&c.dest, "dest", "", "where finished files go (the agent's library root); default inside the scratch directory. Put it on another file system to measure a cross-disk import")
	flag.BoolVar(&c.keep, "keep", false, "keep each run's scratch directory")
	flag.StringVar(&c.label, "label", "", "free text copied into the results, such as the build being measured")
	flag.StringVar(&c.out, "json", "", "append each run's result to this file as one JSON line")
	flag.StringVar(&c.agentBin, "agent-bin", "", "benchagent binary; default the one next to benchrun, else built with go build")
	flag.StringVar(&c.agentLog, "agent-log", "warn", "agent log level: debug, info, warn or error")
	flag.StringVar(&c.cpuProfile, "cpuprofile", "", "agent only: write a CPU profile of the run here (run number appended when -runs > 1)")
	flag.IntVar(&c.procs, "procs", 0, "agent only: GOMAXPROCS; 0 keeps the default")
	flag.StringVar(&c.fast, "fast", "all", "agent only: fast paths that are on, as the agent's usenet.fast takes them: all, none or names separated by commas")
	flag.StringVar(&c.rivalsDir, "rivals-dir", os.Getenv("BENCH_RIVALS_DIR"), "directory holding run_sabnzbd.sh and run_nzbget.sh (env BENCH_RIVALS_DIR)")
	flag.IntVar(&c.pipeline, "pipeline", 1, "raw only: commands sent before replies are read")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	if c.release == "" {
		log.Error("-release is required")
		return 2
	}

	rel, err := openRelease(c.release)
	if err != nil {
		log.Error("cannot use release", "err", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if c.serveOnly {
		return serveOnly(ctx, c, rel, log)
	}

	if c.serve {
		port, cert, stopServer, err := startServer(ctx, c, rel)
		if err != nil {
			log.Error("cannot serve", "err", err)
			return 1
		}

		defer stopServer()

		c.host, c.port, c.tlsCert = "127.0.0.1", port, cert
	}

	if c.work == "" {
		c.work = filepath.Join(filepath.Dir(rel.dir), "..", "runs")
	}

	if err := os.MkdirAll(c.work, 0o755); err != nil {
		log.Error("create scratch directory", "err", err)
		return 1
	}

	p, err := newProgram(ctx, c, log)
	if err != nil {
		log.Error("cannot run "+c.program, "err", err)
		return 1
	}

	failed := false

	for i := 1; i <= c.runs; i++ {
		res := runOnce(ctx, c, rel, p, i)
		printResult(res)

		if c.out != "" {
			if err := appendJSON(c.out, res); err != nil {
				log.Error("write result", "err", err)
			}
		}

		if res.Error != "" || !res.Identical && c.program != "raw" {
			failed = true
		}

		if ctx.Err() != nil {
			return 1
		}
	}

	if failed {
		return 1
	}

	return 0
}

// serveOnly serves the release's directory on a free loopback port, prints
// "port N" and runs until standard input closes or ctx ends.
func serveOnly(ctx context.Context, c config, rel *release, log *slog.Logger) int {
	srv, err := nntpd.New(nntpd.Config{
		Dir: filepath.Dir(rel.dir), User: c.user, Pass: c.pass, MaxConns: c.maxConns, RTT: c.rtt,
		Log: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		log.Error("cannot serve", "err", err)
		return 1
	}

	defer func() { _ = srv.Close() }()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Error("listen", "err", err)
		return 1
	}

	if c.tls {
		tcfg, pemBytes, err := nntpd.SelfSigned()
		if err != nil {
			log.Error("tls setup", "err", err)
			return 1
		}

		if c.tlsCertOut != "" {
			if err := os.WriteFile(c.tlsCertOut, pemBytes, 0o644); err != nil { //nolint:gosec // a public certificate
				log.Error("write certificate", "err", err)
				return 1
			}
		}

		ln = tls.NewListener(ln, tcfg)
	}

	go func() { _ = srv.Serve(ln) }()

	_, port, _ := net.SplitHostPort(ln.Addr().String())
	fmt.Printf("port %s\n", port)

	closed := make(chan struct{})

	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(closed)
	}()

	select {
	case <-ctx.Done():
	case <-closed:
	}

	return 0
}

// startServer runs this program again with -serve-only and returns the
// port it serves on, the file holding its certificate when c.tls is set,
// and a func that stops it.
//
// The server is a separate process on purpose. It maps the article packs,
// so its resident memory grows to the size of the release, and on Linux a
// child's peak resident memory, as wait reports it, starts from its
// parent's: served from this process, every program measured after the
// first run would appear to use a gigabyte.
func startServer(ctx context.Context, c config, rel *release) (int, string, func(), error) {
	self, err := os.Executable()
	if err != nil {
		return 0, "", nil, err
	}

	args := []string{
		"-serve-only", "-release", rel.dir, "-user", c.user, "-pass", c.pass,
		"-max-conns", strconv.Itoa(c.maxConns), "-rtt", c.rtt.String(),
	}
	cert := ""

	if c.tls {
		f, err := os.CreateTemp("", "benchrun-cert-*.pem")
		if err != nil {
			return 0, "", nil, err
		}

		_ = f.Close()

		cert = f.Name()
		args = append(args, "-tls", "-tls-cert-out", cert)
	}

	cmd := exec.CommandContext(ctx, self, args...)
	cmd.Stderr = os.Stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return 0, "", nil, err
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, "", nil, err
	}

	if err := cmd.Start(); err != nil {
		return 0, "", nil, err
	}

	stop := func() {
		_ = stdin.Close()
		_ = cmd.Wait()

		if cert != "" {
			_ = os.Remove(cert)
		}
	}

	var port int
	if _, err := fmt.Fscanf(stdout, "port %d\n", &port); err != nil {
		stop()
		return 0, "", nil, fmt.Errorf("server did not start: %w", err)
	}

	return port, cert, stop, nil
}

// runOnce runs the program once in a fresh scratch directory and checks
// its output.
func runOnce(ctx context.Context, c config, rel *release, p program, n int) *result {
	res := &result{Program: c.program, Release: rel.name, Label: c.label, Run: n, Conns: c.conns, TLS: c.tls}
	if c.serve {
		res.RTT = c.rtt.String()
	}

	dir, err := os.MkdirTemp(c.work, rel.name+"-"+c.program+"-")
	if err != nil {
		res.Error = err.Error()
		return res
	}

	if !c.keep {
		defer func() { _ = os.RemoveAll(dir) }()
	}

	dest := filepath.Join(dir, "out")
	if c.dest != "" {
		if dest, err = os.MkdirTemp(c.dest, rel.name+"-"+c.program+"-"); err != nil {
			res.Error = err.Error()
			return res
		}

		if !c.keep {
			defer func() { _ = os.RemoveAll(dest) }()
		}
	}

	if err := p.run(ctx, runArgs{rel: rel, dir: dir, dest: dest, n: n}, res); err != nil {
		res.Error = err.Error()
	}

	if res.CPUSeconds == 0 {
		res.CPUSeconds = res.UserSeconds + res.SysSeconds
	}

	if res.WallSeconds > 0 {
		res.MBPerSecond = float64(rel.payloadBytes) / 1e6 / res.WallSeconds
	}

	if c.program == "raw" {
		return res
	}

	res.Files, res.Identical, err = rel.check(dest)
	if err != nil && res.Error == "" {
		res.Error = "check output: " + err.Error()
	}

	return res
}

func printResult(r *result) {
	verdict := "IDENTICAL"

	switch {
	case r.Program == "raw":
		verdict = "not checked"
	case !r.Identical:
		verdict = "MISMATCH"
	}

	fmt.Printf("%s %s run %d: wall %.2fs  cpu %.2fs  peak rss %.0f MiB  %.0f MB/s  output %s\n",
		r.Program, r.Release, r.Run, r.WallSeconds, r.CPUSeconds, float64(r.PeakRSSBytes)/(1<<20), r.MBPerSecond, verdict)

	if len(r.Stages) > 0 {
		fmt.Print("  stages:")

		for _, s := range r.Stages {
			fmt.Printf(" %s %.2fs", s.Name, s.Seconds)
		}

		fmt.Println()
	}

	if r.Program == "agent" {
		fmt.Printf("  fast paths: %s  yenc %s  par2 %s  md5 lanes %d\n", r.Fast, r.YEncKernel, r.PAR2Kernel, r.MD5Lanes)
	}

	if r.Program != "agent" {
		for _, n := range r.Notes {
			fmt.Printf("  %s\n", n)
		}
	}

	for _, f := range r.Files {
		if !f.OK {
			fmt.Printf("  expected %s (%s) not found in the output: %s\n", f.Name, f.SHA256[:12], f.Problem)
		}
	}

	if r.Error != "" {
		fmt.Printf("  error: %s\n", r.Error)
	}
}

func appendJSON(path string, r *result) error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}

	if _, err := f.Write(append(raw, '\n')); err != nil {
		_ = f.Close()
		return err
	}

	return f.Close()
}
