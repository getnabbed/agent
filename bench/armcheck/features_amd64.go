package main

import "golang.org/x/sys/cpu"

func cpucacheCore() string { return "" }

// features lists what golang.org/x/sys/cpu sees of this processor.
func features() []string {
	x := cpu.X86

	var fs []string

	for _, f := range []struct {
		name string
		has  bool
	}{
		{"sse2", x.HasSSE2}, {"ssse3", x.HasSSSE3}, {"sse41", x.HasSSE41}, {"sse42", x.HasSSE42}, {"popcnt", x.HasPOPCNT},
		{"aes", x.HasAES}, {"pclmulqdq", x.HasPCLMULQDQ}, {"avx", x.HasAVX}, {"avx2", x.HasAVX2}, {"bmi2", x.HasBMI2},
		{"avx512f", x.HasAVX512F}, {"avx512bw", x.HasAVX512BW}, {"avx512vbmi", x.HasAVX512VBMI}, {"gfni", x.HasAVX512GFNI},
	} {
		if f.has {
			fs = append(fs, f.name)
		}
	}

	return fs
}

// likePi4 is empty: the comparison is for the arm64 build.
func likePi4() string { return "" }
