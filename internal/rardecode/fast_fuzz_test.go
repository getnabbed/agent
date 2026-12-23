package rardecode

import (
	"strings"
	"testing"
)

// FuzzDecode gives the same bytes to upstream and to this package, fast
// loops on and off, as an archive. All three must list the same entries,
// write the same bytes and fail with the same errors, and none may
// panic. The dictionary is capped at 4 MiB and the output at 1 MiB, so a
// hostile input costs little time or memory, and the cap itself is
// tried: an archive asking for more must be refused by all three.
func FuzzDecode(f *testing.F) {
	for name, data := range singles(f) {
		if len(data) > 16<<10 || strings.Contains(name, "encrypted") {
			continue
		}

		f.Add(data)

		// The same archive relabelled as RAR 7 packing, as solid, and with
		// a dictionary over the cap.
		for _, edit := range []func(uint64) uint64{
			func(info uint64) uint64 { return info&^0x3f | 1 },
			func(info uint64) uint64 { return info | 0x40 },
			func(info uint64) uint64 { return info | 0x40 | 0x7c00 },
		} {
			if patched, ok := patchCompression(data, edit); ok {
				f.Add(patched)
			}
		}
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<20 {
			return
		}

		// One way of reading per input, chosen by the input.
		mode := byWriteTo
		if len(data)%2 == 1 {
			mode = byRead
		}

		sameBytes(t, data, "", 4<<20, 1<<20, mode)
	})
}
