package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// machine is what the operating system says of the board, as text for a
// person to read. Every field is empty where the system does not say.
type machine struct {
	Model       string `json:"model,omitempty"`
	CPU         string `json:"cpu,omitempty"`
	Kernel      string `json:"kernel,omitempty"`
	Kernel64    bool   `json:"kernel_64bit,omitempty"`
	Memory      string `json:"memory,omitempty"`
	Clock       string `json:"clock,omitempty"`
	Temperature string `json:"temperature,omitempty"`
	Throttled   string `json:"throttled,omitempty"`
}

func readFile(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}

	return strings.TrimRight(strings.TrimSpace(string(raw)), "\x00")
}

// cpuinfoField returns the first value /proc/cpuinfo gives for key.
func cpuinfoField(info, key string) string {
	for line := range strings.SplitSeq(info, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if ok && strings.TrimSpace(k) == key {
			return strings.TrimSpace(v)
		}
	}

	return ""
}

// readMachine gathers the board, its clock and its temperature. A
// Raspberry Pi that is too hot or short of power runs slower than its
// clock says, so both are worth a line next to a speed.
func readMachine() machine {
	info := readFile("/proc/cpuinfo")

	m := machine{
		Model:  readFile("/proc/device-tree/model"),
		Kernel: readFile("/proc/sys/kernel/osrelease"),
	}

	// A 64-bit kernel says so itself where it is new enough, and otherwise
	// tells a 32-bit program its processor is ARMv8.
	switch arch := readFile("/proc/sys/kernel/arch"); {
	case arch != "":
		m.Kernel64 = arch == "aarch64" || arch == "x86_64"
	default:
		m.Kernel64 = cpuinfoField(info, "CPU architecture") == "8"
	}

	if m.Model == "" {
		m.Model = cpuinfoField(info, "Model")
	}

	switch {
	case cpuinfoField(info, "model name") != "":
		m.CPU = cpuinfoField(info, "model name")
	case cpuinfoField(info, "CPU part") != "":
		m.CPU = fmt.Sprintf("implementer %s part %s revision %s", cpuinfoField(info, "CPU implementer"),
			cpuinfoField(info, "CPU part"), cpuinfoField(info, "CPU revision"))
	}

	if core := cpucacheCore(); core != "" {
		m.CPU = strings.TrimSpace(core + " " + m.CPU)
	}

	for line := range strings.SplitSeq(readFile("/proc/meminfo"), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "MemTotal:" {
			if kb, err := strconv.Atoi(f[1]); err == nil {
				m.Memory = fmt.Sprintf("%d MiB", kb>>10)
			}
		}
	}

	freq := "/sys/devices/system/cpu/cpu0/cpufreq/"
	if cur, err := strconv.Atoi(readFile(freq + "scaling_cur_freq")); err == nil {
		m.Clock = fmt.Sprintf("%d MHz now", cur/1000)

		if top, err := strconv.Atoi(readFile(freq + "cpuinfo_max_freq")); err == nil {
			m.Clock += fmt.Sprintf(", %d MHz at most", top/1000)
		}

		if gov := readFile(freq + "scaling_governor"); gov != "" {
			m.Clock += ", governor " + gov
		}
	}

	if milli, err := strconv.Atoi(readFile("/sys/class/thermal/thermal_zone0/temp")); err == nil {
		m.Temperature = fmt.Sprintf("%.1f C", float64(milli)/1000)
	}

	// The Raspberry Pi firmware's record of low voltage and throttling:
	// bits 0 to 3 are now, bits 16 to 19 since it started.
	if raw := readFile("/sys/devices/platform/soc/soc:firmware/get_throttled"); raw != "" {
		if v, err := strconv.ParseUint(raw, 16, 32); err == nil {
			m.Throttled = fmt.Sprintf("%#x (now: %v, since start: %v)", v, v&0xf != 0, v&0xf0000 != 0)
		}
	}

	return m
}
