package cpucache

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// tree writes a sysfs-like description of a core and a cpuinfo file, and
// points the package at them for the test.
func tree(t *testing.T, caches [][4]string, midrReg, cpuinfo string) {
	t.Helper()

	dir := t.TempDir()

	write := func(path, content string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(content+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for i, c := range caches {
		idx := filepath.Join(dir, "cache", "index"+strconv.Itoa(i))
		write(filepath.Join(idx, "level"), c[0])
		write(filepath.Join(idx, "type"), c[1])

		// "absent" leaves the file out, as a kernel that does not know the
		// sharing may.
		if c[3] != "absent" {
			write(filepath.Join(idx, "shared_cpu_list"), c[3])
		}

		if c[2] != "" {
			write(filepath.Join(idx, "size"), c[2])
		}
	}

	if midrReg != "" {
		write(filepath.Join(dir, "regs", "identification", "midr_el1"), midrReg)
	}

	write(filepath.Join(dir, "cpuinfo"), cpuinfo)

	oldSys, oldProc := sysCPU, procCPUInfo
	sysCPU, procCPUInfo = dir, filepath.Join(dir, "cpuinfo")

	t.Cleanup(func() { sysCPU, procCPUInfo = oldSys, oldProc })
}

const pi4CPUInfo = "processor\t: 0\nBogoMIPS\t: 108.00\nFeatures\t: fp asimd evtstrm crc32 cpuid\n" +
	"CPU implementer\t: 0x41\nCPU architecture: 8\nCPU variant\t: 0x0\nCPU part\t: 0xd08\nCPU revision\t: 3\n"

func TestDetect(t *testing.T) {
	cases := []struct {
		name    string
		caches  [][4]string
		midr    string
		cpuinfo string
		want    Sizes
	}{
		{
			name:    "a Raspberry Pi 4 whose device tree gives the caches",
			caches:  [][4]string{{"1", "Data", "32K", "0"}, {"1", "Instruction", "48K", "0"}, {"2", "Unified", "1024K", "0-3"}},
			midr:    "0x00000000410fd083",
			cpuinfo: pi4CPUInfo,
			want:    Sizes{L1D: 32 << 10, L2: 1 << 20, L2Shared: 4, Source: "sysfs", Core: "cortex-a72"},
		},
		{
			name:    "a Raspberry Pi 4 whose kernel knows the levels and not the sizes",
			caches:  [][4]string{{"1", "Data", "", "0"}, {"1", "Instruction", "", "0"}, {"2", "Unified", "", "0-3"}},
			midr:    "0x00000000410fd083",
			cpuinfo: pi4CPUInfo,
			want:    Sizes{L1D: 32 << 10, L2: 1 << 20, L2Shared: 4, Source: "midr", Core: "cortex-a72"},
		},
		{
			name:    "a Raspberry Pi 4 whose kernel knows the sizes and gives an empty sharing list",
			caches:  [][4]string{{"1", "Data", "32K", "0"}, {"1", "Instruction", "48K", "0"}, {"2", "Unified", "1024K", ""}},
			midr:    "0x00000000410fd083",
			cpuinfo: pi4CPUInfo,
			want:    Sizes{L1D: 32 << 10, L2: 1 << 20, L2Shared: 4, Source: "midr", Core: "cortex-a72"},
		},
		{
			name:    "a Raspberry Pi 4 whose kernel knows the sizes and has no sharing list",
			caches:  [][4]string{{"1", "Data", "32K", "0"}, {"1", "Instruction", "48K", "0"}, {"2", "Unified", "1024K", "absent"}},
			midr:    "0x00000000410fd083",
			cpuinfo: pi4CPUInfo,
			want:    Sizes{L1D: 32 << 10, L2: 1 << 20, L2Shared: 4, Source: "midr", Core: "cortex-a72"},
		},
		{
			name:    "an unknown core whose kernel does not say who shares the second level",
			caches:  [][4]string{{"1", "Data", "48K", "0"}, {"2", "Unified", "2048K", "absent"}},
			cpuinfo: "processor\t: 0\n",
			want:    fallback,
		},
		{
			name:    "a Raspberry Pi 4 with nothing but /proc/cpuinfo",
			cpuinfo: pi4CPUInfo,
			want:    Sizes{L1D: 32 << 10, L2: 1 << 20, L2Shared: 4, Source: "midr", Core: "cortex-a72"},
		},
		{
			name:    "a Raspberry Pi 5",
			caches:  [][4]string{{"1", "Data", "64K", "0"}, {"1", "Instruction", "64K", "0"}, {"2", "Unified", "512K", "0"}, {"3", "Unified", "2048K", "0-3"}},
			midr:    "0x00000000414fd0b1",
			cpuinfo: "CPU implementer\t: 0x41\nCPU part\t: 0xd0b\n",
			want:    Sizes{L1D: 64 << 10, L2: 512 << 10, L2Shared: 1, Source: "sysfs", Core: "cortex-a76"},
		},
		{
			name:    "a desktop x86 processor",
			caches:  [][4]string{{"1", "Data", "48K", "0,4"}, {"1", "Instruction", "32K", "0,4"}, {"2", "Unified", "2048K", "0,4"}, {"3", "Unified", "36M", "0-7"}},
			cpuinfo: "processor\t: 0\nvendor_id\t: GenuineIntel\n",
			want:    Sizes{L1D: 48 << 10, L2: 2 << 20, L2Shared: 2, Source: "sysfs"},
		},
		{
			name:    "a virtual machine that claims a cache too small to be one",
			caches:  [][4]string{{"1", "Data", "1K", "0"}, {"2", "Unified", "1024K", "0-127"}},
			cpuinfo: "processor\t: 0\n",
			want:    fallback,
		},
		{
			name:    "a core nobody knows",
			cpuinfo: "CPU implementer\t: 0x51\nCPU part\t: 0x001\n",
			want:    fallback,
		},
		{
			name:    "an ARM core that is not in the table",
			cpuinfo: "CPU implementer\t: 0x41\nCPU part\t: 0xfff\n",
			want:    fallback,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tree(t, c.caches, c.midr, c.cpuinfo)

			if got := detect(); got != c.want {
				t.Fatalf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestL2PerCore(t *testing.T) {
	if got := (Sizes{L2: 1 << 20, L2Shared: 4}).L2PerCore(); got != 256<<10 {
		t.Fatalf("got %d, want %d", got, 256<<10)
	}

	if got := (Sizes{L2: 1 << 20}).L2PerCore(); got != 1<<20 {
		t.Fatalf("got %d for a cache nobody is known to share, want all of it", got)
	}
}

func TestParse(t *testing.T) {
	for s, want := range map[string]int{"32K": 32 << 10, "1024K": 1 << 20, "8M": 8 << 20, "512": 512, "": 0, "K": 0, "-1K": 0, "x": 0} {
		if got := parseSize(s); got != want {
			t.Fatalf("parseSize(%q) = %d, want %d", s, got, want)
		}
	}

	for s, want := range map[string]int{"0-3": 4, "0": 1, "0,2,4-5": 4, "": 0, "3-1": 0} {
		if got := countList(s); got != want {
			t.Fatalf("countList(%q) = %d, want %d", s, got, want)
		}
	}
}

// Whatever this machine is, the answer is usable.
func TestGet(t *testing.T) {
	s := Get()
	if s.L1D < 4<<10 || s.L2PerCore() < 32<<10 {
		t.Fatalf("got %+v, want caches of a plausible size", s)
	}

	t.Logf("%+v", s)
}
