package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// facts describes the machine a comparison ran on. Nothing in it names
// the machine or its owner: no host name, user name, address, serial
// number or path.
type facts struct {
	// Header marks the line as the description and not a run.
	Header bool   `json:"header"`
	Schema string `json:"schema"`
	Date   string `json:"date"`
	// Model is the board, from the device tree, or the DMI product name.
	Model string `json:"model,omitempty"`
	Arch  string `json:"arch"`
	// Machine is the kernel's architecture, which differs from Arch when
	// a 32-bit system runs on a 64-bit kernel.
	Machine  string   `json:"machine,omitempty"`
	Kernel   string   `json:"kernel,omitempty"`
	OS       string   `json:"os,omitempty"`
	CPU      cpuFacts `json:"cpu"`
	RAMBytes int64    `json:"ram_bytes"`
	// SwapBytes is the swap configured, of any kind.
	SwapBytes int64        `json:"swap_bytes"`
	Storage   storageFacts `json:"storage"`
	Go        string       `json:"go"`
	// Start is the temperature and throttling state when the description
	// was taken.
	Start sample `json:"start"`
	// Samples are taken before every run and at the end.
	Samples []sample `json:"samples,omitempty"`
	// Warnings are the things about this machine that make its numbers
	// doubtful, such as a throttled processor.
	Warnings []string `json:"warnings,omitempty"`
	// Settings are what the script was asked to do and the versions it
	// installed, as key=value pairs from -set.
	Settings map[string]string `json:"settings,omitempty"`
}

type cpuFacts struct {
	Model string `json:"model,omitempty"`
	Cores int    `json:"cores"`
	// Features is the kernel's list for the first processor.
	Features string `json:"features,omitempty"`
	// MaxKHz and Governor are the first processor's frequency limit and
	// scaling governor.
	MaxKHz   int64  `json:"max_khz,omitempty"`
	Governor string `json:"governor,omitempty"`
}

// storageFacts describes what the work directory is stored on.
type storageFacts struct {
	Filesystem string `json:"filesystem,omitempty"`
	// Device is the kernel's name for the disk, such as mmcblk0 or sda.
	Device string `json:"device,omitempty"`
	// Bus is mmc for an SD card or eMMC, usb, nvme, ata or virtio.
	Bus   string `json:"bus,omitempty"`
	Model string `json:"model,omitempty"`
	// Rotational is what the kernel believes. Some USB adapters report
	// true for an SSD, and SABnzbd then holds articles in memory instead
	// of writing them where they belong.
	Rotational *bool `json:"rotational,omitempty"`
	FreeBytes  int64 `json:"free_bytes,omitempty"`
}

// sample is the state that changes during a run.
type sample struct {
	Time string `json:"time"`
	// Before names the run the sample was taken in front of.
	Before string `json:"before,omitempty"`
	// TempC is the processor temperature in degrees Celsius.
	TempC  float64 `json:"temp_c,omitempty"`
	CurKHz int64   `json:"cur_khz,omitempty"`
	// Throttled is vcgencmd get_throttled's bit field on a Raspberry Pi:
	// bit 0 under-voltage, 1 frequency capped, 2 throttled, 3 soft
	// temperature limit, and bits 16 to 19 the same having happened since
	// boot.
	Throttled string  `json:"throttled,omitempty"`
	Load1     float64 `json:"load1,omitempty"`
}

type setFlag map[string]string

func (s setFlag) String() string { return "" }

func (s setFlag) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok {
		return fmt.Errorf("want key=value, got %q", v)
	}

	s[k] = val

	return nil
}

func factsCmd(args []string) error {
	fs := flag.NewFlagSet("facts", flag.ExitOnError)
	dir := fs.String("dir", ".", "the work directory, whose storage is described")
	set := setFlag{}
	fs.Var(set, "set", "key=value to record under settings; may be repeated")
	_ = fs.Parse(args)

	f := facts{
		Header: true, Schema: "nabbed-bench-pi/1", Date: time.Now().UTC().Format("2006-01-02"),
		Model: firstOf(readTrim("/proc/device-tree/model"), readTrim("/sys/class/dmi/id/product_name")),
		Arch:  runtime.GOARCH, Machine: machine(), Kernel: readTrim("/proc/sys/kernel/osrelease"), OS: osName(),
		CPU: cpu(), Storage: storage(*dir), Go: runtime.Version(), Start: takeSample(""), Settings: set,
	}
	f.RAMBytes, f.SwapBytes = memory()

	return json.NewEncoder(os.Stdout).Encode(f)
}

func sampleCmd(args []string) error {
	fs := flag.NewFlagSet("sample", flag.ExitOnError)
	before := fs.String("before", "", "the run this sample is taken in front of")
	_ = fs.Parse(args)

	return json.NewEncoder(os.Stdout).Encode(takeSample(*before))
}

func readTrim(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(bytes.TrimRight(raw, "\x00")))
}

func firstOf(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}

	return ""
}

func readInt(path string) int64 {
	v, _ := strconv.ParseInt(readTrim(path), 10, 64)
	return v
}

// osName is the distribution's name for itself.
func osName() string {
	for line := range strings.SplitSeq(readTrim("/etc/os-release"), "\n") {
		if v, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
			return strings.Trim(v, `"`)
		}
	}

	return runtime.GOOS
}

// cpuinfo returns the first value of each key in /proc/cpuinfo.
func cpuinfo() map[string]string {
	out := map[string]string{}

	for line := range strings.SplitSeq(readTrim("/proc/cpuinfo"), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}

		if k = strings.TrimSpace(k); out[k] == "" {
			out[k] = strings.TrimSpace(v)
		}
	}

	return out
}

func cpu() cpuFacts {
	info := cpuinfo()
	c := cpuFacts{
		Cores:    runtime.NumCPU(),
		Model:    firstOf(info["model name"], info["Model"], info["Hardware"]),
		Features: firstOf(info["Features"], info["flags"]),
		MaxKHz:   readInt("/sys/devices/system/cpu/cpu0/cpufreq/cpuinfo_max_freq"),
		Governor: readTrim("/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor"),
	}

	// Arm kernels give the core as numbers: 0x41 / 0xd08 is a Cortex-A72.
	if part := info["CPU part"]; part != "" {
		c.Model = strings.TrimSpace(c.Model + " implementer " + info["CPU implementer"] + " part " + part + armPart(part))
	}

	return c
}

func armPart(part string) string {
	names := map[string]string{
		"0xd03": "Cortex-A53", "0xd04": "Cortex-A35", "0xd05": "Cortex-A55", "0xd07": "Cortex-A57",
		"0xd08": "Cortex-A72", "0xd09": "Cortex-A73", "0xd0a": "Cortex-A75", "0xd0b": "Cortex-A76",
	}
	if n := names[part]; n != "" {
		return " (" + n + ")"
	}

	return ""
}

func memory() (ram, swap int64) {
	for line := range strings.SplitSeq(readTrim("/proc/meminfo"), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}

		kb, _ := strconv.ParseInt(f[1], 10, 64)

		switch f[0] {
		case "MemTotal:":
			ram = kb << 10
		case "SwapTotal:":
			swap = kb << 10
		}
	}

	return ram, swap
}

func takeSample(before string) sample {
	s := sample{
		Time: time.Now().UTC().Format(time.RFC3339), Before: before,
		CurKHz: readInt("/sys/devices/system/cpu/cpu0/cpufreq/scaling_cur_freq"),
	}

	if milli := readInt("/sys/class/thermal/thermal_zone0/temp"); milli > 0 {
		s.TempC = float64(milli) / 1000
	}

	if f := strings.Fields(readTrim("/proc/loadavg")); len(f) > 0 {
		s.Load1, _ = strconv.ParseFloat(f[0], 64)
	}

	// vcgencmd is the Raspberry Pi firmware's tool; it prints
	// "throttled=0x50005".
	if out, err := exec.Command("vcgencmd", "get_throttled").Output(); err == nil {
		_, s.Throttled, _ = strings.Cut(strings.TrimSpace(string(out)), "=")
	}

	return s
}

// throttleWarnings turns one sample into the reasons, if any, that its
// machine was not running at full speed.
func throttleWarnings(s sample) []string {
	var out []string

	if v, err := strconv.ParseUint(strings.TrimPrefix(s.Throttled, "0x"), 16, 64); err == nil {
		for bit, what := range map[uint]string{
			0: "under-voltage now: the power supply is too weak", 1: "processor frequency capped now",
			2: "processor throttled now", 3: "soft temperature limit active now",
			16: "under-voltage has occurred since boot", 17: "processor frequency was capped since boot",
			18: "processor was throttled since boot", 19: "soft temperature limit was reached since boot",
		} {
			if v&(1<<bit) != 0 {
				out = append(out, what)
			}
		}
	}

	if s.TempC >= 80 {
		out = append(out, fmt.Sprintf("processor at %.0f degrees C: it slows down at 80 to 85", s.TempC))
	}

	return out
}

// storage describes the disk under dir by following its device number
// through /sys, and its file system from the mount table.
func storage(dir string) storageFacts {
	var s storageFacts

	abs, err := filepath.Abs(dir)
	if err != nil {
		return s
	}

	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}

	var source string

	s.Filesystem, source = mountOf(abs)
	s.FreeBytes = freeBytes(abs)

	sys := ""
	if major, minor, ok := deviceOf(abs); ok && major != 0 {
		sys, _ = filepath.EvalSymlinks(fmt.Sprintf("/sys/dev/block/%d:%d", major, minor))
	}

	if sys == "" && strings.HasPrefix(source, "/dev/") {
		sys, _ = filepath.EvalSymlinks("/sys/class/block/" + filepath.Base(source))
	}

	if sys == "" {
		return s
	}

	// A partition's directory sits inside its disk's.
	if _, err := os.Stat(filepath.Join(sys, "partition")); err == nil {
		sys = filepath.Dir(sys)
	}

	s.Device = filepath.Base(sys)
	s.Model = firstOf(readTrim(filepath.Join(sys, "device/model")), readTrim(filepath.Join(sys, "device/name")))

	if v := readTrim(filepath.Join(sys, "queue/rotational")); v != "" {
		rot := v == "1"
		s.Rotational = &rot
	}

	switch {
	case strings.Contains(sys, "/usb"):
		s.Bus = "usb"
	case strings.Contains(sys, "/mmc"):
		s.Bus = "mmc"
	case strings.Contains(sys, "/nvme"):
		s.Bus = "nvme"
	case strings.Contains(sys, "/virtio"):
		s.Bus = "virtio"
	case strings.Contains(sys, "/ata"):
		s.Bus = "ata"
	}

	return s
}

// mountOf returns the file system type and source of the mount that
// holds path: the longest mount point that is a prefix of it.
func mountOf(path string) (fstype, source string) {
	best := -1

	for line := range strings.SplitSeq(readTrim("/proc/self/mountinfo"), "\n") {
		// "36 35 98:0 /mnt1 /mnt2 rw,noatime master:1 - ext3 /dev/root rw"
		left, right, ok := strings.Cut(line, " - ")
		lf, rf := strings.Fields(left), strings.Fields(right)

		if !ok || len(lf) < 5 || len(rf) < 2 {
			continue
		}

		mp := lf[4]
		if (path == mp || strings.HasPrefix(path, strings.TrimSuffix(mp, "/")+"/")) && len(mp) > best {
			best, fstype, source = len(mp), rf[0], rf[1]
		}
	}

	return fstype, source
}
