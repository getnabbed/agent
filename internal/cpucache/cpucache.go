// Package cpucache reports the sizes of the data caches of the processor
// the program runs on, for code that cuts its work to fit them.
package cpucache

import "sync"

// Sizes describes the data caches one core sees.
type Sizes struct {
	// L1D is the first-level data cache of a core, in bytes.
	L1D int `json:"l1d"`
	// L2 is the second-level cache, in bytes, and L2Shared the number of
	// cores that share it.
	L2       int `json:"l2"`
	L2Shared int `json:"l2_shared"`
	// Source says where the sizes come from: "sysfs", "midr" for a table
	// of known cores, or "default".
	Source string `json:"source"`
	// Core names the core where the processor says which it is, as on
	// ARM: "cortex-a72".
	Core string `json:"core,omitempty"`
}

// L2PerCore is a core's share of the second-level cache.
func (s Sizes) L2PerCore() int { return s.L2 / max(s.L2Shared, 1) }

// fallback is assumed when nothing is known: the smallest caches among the
// 64-bit processors this agent is built for.
var fallback = Sizes{L1D: 32 << 10, L2: 256 << 10, L2Shared: 1, Source: "default"}

// core is what is known of a core from its part number alone. The first
// level is fixed by the design; the second is the builder's choice, so the
// table holds the smallest in common use: the Raspberry Pi's, where the
// part is in one.
type core struct {
	name     string
	l1d, l2  int
	l2Shared int
}

// armCores maps an ARM Ltd. part number (MIDR_EL1 bits 4 to 15) to its
// caches.
var armCores = map[int]core{
	0xd03: {"cortex-a53", 32 << 10, 512 << 10, 4}, // BCM2837: Raspberry Pi 3, Zero 2
	0xd04: {"cortex-a35", 32 << 10, 256 << 10, 4},
	0xd05: {"cortex-a55", 32 << 10, 128 << 10, 1},
	0xd07: {"cortex-a57", 32 << 10, 2 << 20, 4},
	0xd08: {"cortex-a72", 32 << 10, 1 << 20, 4}, // BCM2711: Raspberry Pi 4
	0xd09: {"cortex-a73", 32 << 10, 1 << 20, 4},
	0xd0b: {"cortex-a76", 64 << 10, 512 << 10, 1}, // BCM2712: Raspberry Pi 5
	0xd0c: {"neoverse-n1", 64 << 10, 1 << 20, 1},
}

// Get returns the sizes of the caches, detected once.
var Get = sync.OnceValue(detect)

// detect asks the operating system, then a table of known cores, and
// assumes small caches when neither answers.
func detect() Sizes {
	implementer, part := midr()

	var known core

	if implementer == 0x41 {
		known = armCores[part]
	}

	// A size that cannot be right (a virtual machine may say anything) is
	// as good as none.
	s, ok := fromOS()
	ok = ok && s.L1D >= 4<<10 && s.L2PerCore() >= 32<<10

	if !ok && known.name != "" {
		s, ok = Sizes{L1D: known.l1d, L2: known.l2, L2Shared: known.l2Shared, Source: "midr"}, true
	}

	if !ok {
		s = fallback
	}

	s.Core = known.name

	return s
}
