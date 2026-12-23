package cpucache

import (
	"os"
	"strconv"
	"strings"
)

// sysCPU is where Linux describes a core. Tests point it elsewhere.
var sysCPU = "/sys/devices/system/cpu/cpu0"

// procCPUInfo is where Linux describes the processors in text.
var procCPUInfo = "/proc/cpuinfo"

// fromOS reads the caches of the first core from sysfs. On ARM the kernel
// knows the sizes only when the device tree gives them, which the
// Raspberry Pi's did not for years: ok is false unless both levels are
// there. It is false too when the kernel does not say which processors
// share the second level: to take that for one core's own would hand each
// core the whole of a cache it shares.
func fromOS() (s Sizes, ok bool) {
	for i := range 8 {
		dir := sysCPU + "/cache/index" + strconv.Itoa(i) + "/"

		level, err := os.ReadFile(dir + "level")
		if err != nil {
			break
		}

		size := parseSize(read(dir + "size"))
		if size <= 0 {
			continue
		}

		switch kind := read(dir + "type"); {
		case strings.TrimSpace(string(level)) == "1" && kind == "Data":
			s.L1D = size
		case strings.TrimSpace(string(level)) == "2" && kind != "Instruction":
			s.L2, s.L2Shared = size, countList(read(dir+"shared_cpu_list"))
		}
	}

	s.Source = "sysfs"

	return s, s.L1D > 0 && s.L2 > 0 && s.L2Shared > 0
}

// midr returns the implementer and part number of the first core: from
// the register the kernel exports, or else from /proc/cpuinfo.
func midr() (implementer, part int) {
	if v, err := strconv.ParseUint(strings.TrimPrefix(read(sysCPU+"/regs/identification/midr_el1"), "0x"), 16, 64); err == nil {
		return int(v >> 24 & 0xff), int(v >> 4 & 0xfff)
	}

	raw, err := os.ReadFile(procCPUInfo)
	if err != nil {
		return 0, 0
	}

	field := func(line string) int {
		_, v, _ := strings.Cut(line, ":")
		n, _ := strconv.ParseInt(strings.TrimSpace(v), 0, 32)

		return int(n)
	}

	for line := range strings.SplitSeq(string(raw), "\n") {
		switch {
		case strings.HasPrefix(line, "CPU implementer") && implementer == 0:
			implementer = field(line)
		case strings.HasPrefix(line, "CPU part") && part == 0:
			part = field(line)
		}
	}

	return implementer, part
}

func read(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(raw))
}

// parseSize reads a size as sysfs writes it: "32K", "1024K", "8M".
func parseSize(s string) int {
	unit := 1

	switch {
	case strings.HasSuffix(s, "K"):
		unit, s = 1<<10, strings.TrimSuffix(s, "K")
	case strings.HasSuffix(s, "M"):
		unit, s = 1<<20, strings.TrimSuffix(s, "M")
	}

	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 || n > 1<<20 {
		return 0
	}

	return n * unit
}

// countList counts the processors in a list such as "0-3" or "0,2,4-5".
func countList(s string) (n int) {
	for part := range strings.SplitSeq(s, ",") {
		lo, hi, isRange := strings.Cut(part, "-")

		a, err := strconv.Atoi(lo)
		if err != nil {
			continue
		}

		b := a
		if isRange {
			if b, err = strconv.Atoi(hi); err != nil || b < a {
				continue
			}
		}

		n += b - a + 1
	}

	return n
}
