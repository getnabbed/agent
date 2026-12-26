package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/getnabbed/agent/bench/rawclient"
)

// runArgs is one run's inputs.
type runArgs struct {
	rel *release
	// dir is the run's scratch directory; dest is where finished files
	// must end up.
	dir, dest string
	n         int
}

// program runs one of the programs under test and fills in the result's
// times.
type program interface {
	run(ctx context.Context, a runArgs, res *result) error
}

func newProgram(ctx context.Context, c config, log *slog.Logger) (program, error) {
	switch c.program {
	case "agent":
		bin, err := findAgent(ctx, c, log)
		if err != nil {
			return nil, err
		}

		return &agentProgram{c: c, bin: bin}, nil
	case "sabnzbd", "nzbget":
		if c.rivalsDir == "" {
			return nil, errors.New("set -rivals-dir (or BENCH_RIVALS_DIR) to the directory holding run_sabnzbd.sh and run_nzbget.sh")
		}

		// The script runs in the scratch directory, so its path must not
		// depend on this process's.
		script, err := filepath.Abs(filepath.Join(c.rivalsDir, "run_"+c.program+".sh"))
		if err != nil {
			return nil, err
		}

		if _, err := os.Stat(script); err != nil {
			return nil, fmt.Errorf("driver script: %w", err)
		}

		return &scriptProgram{c: c, script: script}, nil
	case "raw":
		return &rawProgram{c: c}, nil
	}

	return nil, fmt.Errorf("unknown program %q: want agent, sabnzbd, nzbget or raw", c.program)
}

// findAgent returns the benchagent binary: the one named, the one beside
// this executable, or one built now from the module in the current
// directory.
func findAgent(ctx context.Context, c config, log *slog.Logger) (string, error) {
	if c.agentBin != "" {
		return filepath.Abs(c.agentBin)
	}

	if self, err := os.Executable(); err == nil {
		beside := filepath.Join(filepath.Dir(self), "benchagent")
		if _, err := os.Stat(beside); err == nil {
			return beside, nil
		}
	}

	bin := filepath.Join(c.work, "benchagent")
	log.Info("building benchagent from the current module", "out", bin)

	cmd := exec.CommandContext(ctx, "go", "build", "-o", bin, "./bench/cmd/benchagent")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")

	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("go build ./bench/cmd/benchagent (run from the module root, or pass -agent-bin): %w: %s", err, out)
	}

	return bin, nil
}

// agentProgram runs the agent's pipeline in a benchagent child.
type agentProgram struct {
	c   config
	bin string
}

func (p *agentProgram) run(ctx context.Context, a runArgs, res *result) error {
	scheme := "nntp"
	if p.c.tls {
		scheme = "nntps"
	}

	provider := url.URL{
		Scheme:   scheme,
		Host:     net.JoinHostPort(p.c.host, strconv.Itoa(p.c.port)),
		RawQuery: "connections=" + strconv.Itoa(p.c.conns),
	}

	// A server that asks for no credentials is given none: the agent
	// sends them in the clear only to a loopback host.
	if p.c.user != "" {
		provider.User = url.UserPassword(p.c.user, p.c.pass)
	}

	args := []string{
		"-nzb", a.rel.nzb, "-title", a.rel.name, "-work", filepath.Join(a.dir, "agent"), "-library", a.dest,
		"-log-level", p.c.agentLog, "-fast", p.c.fast,
	}

	if p.c.tls {
		args = append(args, "-tls-insecure")
	}

	if p.c.procs > 0 {
		args = append(args, "-procs", strconv.Itoa(p.c.procs))
	}

	if p.c.cpuProfile != "" {
		path := p.c.cpuProfile
		if p.c.runs > 1 {
			path = fmt.Sprintf("%s.%d", path, a.n)
		}

		args = append(args, "-cpuprofile", path)
	}

	var stdout bytes.Buffer

	cmd := exec.CommandContext(ctx, p.bin, args...)
	// The provider goes in the environment, as NABBED_NNTP does in
	// production, so the password is not in the process list.
	cmd.Env = append(os.Environ(), "NABBED_NNTP="+provider.String())
	cmd.Stdout = &stdout
	cmd.Stderr = os.Stderr

	start := time.Now()
	runErr := cmd.Run()
	res.ProcessSeconds = time.Since(start).Seconds()
	usage(cmd.ProcessState, res)

	var rep struct {
		State        string   `json:"state"`
		Failure      string   `json:"failure"`
		Seconds      float64  `json:"seconds"`
		Stages       []stage  `json:"stages"`
		Notes        []string `json:"notes"`
		PeakRSSBytes int64    `json:"peak_rss_bytes"`
		Fast         string   `json:"fast"`
		YEncKernel   string   `json:"yenc_kernel"`
		PAR2Kernel   string   `json:"par2_kernel"`
		MD5Lanes     int      `json:"md5_lanes"`
	}

	if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
		if runErr != nil {
			return fmt.Errorf("benchagent: %w", runErr)
		}

		return fmt.Errorf("benchagent report: %w", err)
	}

	res.WallSeconds, res.Stages, res.Notes = rep.Seconds, rep.Stages, rep.Notes
	res.Fast, res.YEncKernel, res.PAR2Kernel, res.MD5Lanes = rep.Fast, rep.YEncKernel, rep.PAR2Kernel, rep.MD5Lanes

	// The agent's own high-water mark is exact; what wait reports also
	// counts this process's memory at the time the child was started.
	if rep.PeakRSSBytes > 0 {
		res.PeakRSSBytes = rep.PeakRSSBytes
	}

	if rep.State != "DONE" {
		return fmt.Errorf("agent ended %s: %s", rep.State, rep.Failure)
	}

	return runErr
}

// scriptProgram runs SABnzbd or NZBGet through its driver script:
//
//	run_<program>.sh NZB HOST PORT USER PASS CONNECTIONS OUTDIR
//
// The script hands the NZB to the program, waits until the finished files
// are in OUTDIR and reports on its standard output, either as a last line
// of JSON with "wall_seconds" (and optionally "cpu_seconds", "peak_rss_mb",
// "version", "status" and "notes"), or with the wall seconds as the last
// number printed.
type scriptProgram struct {
	c      config
	script string
}

// scriptReport is the JSON a driver script may print as its last line.
type scriptReport struct {
	WallSeconds *float64 `json:"wall_seconds"`
	CPUSeconds  *float64 `json:"cpu_seconds"`
	PeakRSSMB   *float64 `json:"peak_rss_mb"`
	Version     string   `json:"version"`
	Status      string   `json:"status"`
	// Notes are copied into the result: the decoder a program chose,
	// tool versions, the settings profile.
	Notes []string `json:"notes"`
}

func (p *scriptProgram) run(ctx context.Context, a runArgs, res *result) error {
	if err := os.MkdirAll(a.dest, 0o755); err != nil {
		return err
	}

	var stdout bytes.Buffer

	cmd := exec.CommandContext(ctx, p.script, a.rel.nzb, p.c.host, strconv.Itoa(p.c.port), p.c.user, p.c.pass, strconv.Itoa(p.c.conns), a.dest)
	cmd.Dir = a.dir
	cmd.Stdout = &stdout
	cmd.Stderr = os.Stderr

	if p.c.tls {
		// The contract has no TLS argument; the drivers read this instead.
		cmd.Env = append(os.Environ(), "NNTP_TLS=1")
	}

	start := time.Now()
	runErr := cmd.Run()
	res.ProcessSeconds = time.Since(start).Seconds()
	// Only children the script waited for are counted here, start-up and
	// shutdown included. A script that reports its program's own CPU time
	// and memory overrides these below.
	usage(cmd.ProcessState, res)

	if !parseScriptOutput(stdout.String(), res) {
		if runErr != nil {
			return fmt.Errorf("%s: %w", filepath.Base(p.script), runErr)
		}

		return fmt.Errorf("%s printed no wall seconds", filepath.Base(p.script))
	}

	return runErr
}

// parseScriptOutput fills res from a driver script's output and reports
// whether it found the wall time.
func parseScriptOutput(out string, res *result) bool {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])

	var rep scriptReport
	if strings.HasPrefix(last, "{") && json.Unmarshal([]byte(last), &rep) == nil && rep.WallSeconds != nil {
		res.WallSeconds = *rep.WallSeconds

		if rep.CPUSeconds != nil {
			res.CPUSeconds = *rep.CPUSeconds
			res.Notes = append(res.Notes, "cpu and memory as the driver script measured them for the program itself")
		}

		if rep.PeakRSSMB != nil {
			res.PeakRSSBytes = int64(*rep.PeakRSSMB * (1 << 20))
		}

		if rep.Version != "" {
			res.Notes = append(res.Notes, "version "+rep.Version)
		}

		if rep.Status != "" && rep.Status != "ok" {
			res.Notes = append(res.Notes, "status "+rep.Status)
		}

		res.Notes = append(res.Notes, rep.Notes...)

		return true
	}

	wall, ok := lastNumber(out)
	res.WallSeconds = wall

	return ok
}

// lastNumber returns the last whitespace-separated field of s that parses
// as a number.
func lastNumber(s string) (float64, bool) {
	var (
		v     float64
		found bool
	)

	sc := bufio.NewScanner(strings.NewReader(s))
	sc.Split(bufio.ScanWords)

	for sc.Scan() {
		if f, err := strconv.ParseFloat(strings.TrimSuffix(sc.Text(), "s"), 64); err == nil {
			v, found = f, true
		}
	}

	return v, found
}

// rawProgram fetches every article and discards it, in this process.
type rawProgram struct{ c config }

func (p *rawProgram) run(ctx context.Context, a runArgs, res *result) error {
	var roots *x509.CertPool

	if p.c.tls && p.c.tlsCert != "" {
		pemBytes, err := os.ReadFile(p.c.tlsCert)
		if err != nil {
			return fmt.Errorf("read -tls-cert: %w", err)
		}

		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pemBytes) {
			return fmt.Errorf("no certificate in %s", p.c.tlsCert)
		}
	}

	r, err := rawclient.Run(ctx, rawclient.Options{
		NZB: a.rel.nzb, Addr: net.JoinHostPort(p.c.host, strconv.Itoa(p.c.port)), TLS: p.c.tls, RootCAs: roots,
		User: p.c.user, Pass: p.c.pass, Conns: p.c.conns, Pipeline: p.c.pipeline,
	})
	if r != nil {
		res.WallSeconds = r.Wall.Seconds()
		res.ProcessSeconds = res.WallSeconds
		res.Notes = append(res.Notes, fmt.Sprintf("%d articles, %d missing, %d bytes on the wire, %.0f MB/s on the wire",
			r.Articles, r.Missing, r.Bytes, float64(r.Bytes)/1e6/max(r.Wall.Seconds(), 1e-9)))
	}

	return err
}
