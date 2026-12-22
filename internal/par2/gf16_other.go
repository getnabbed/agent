//go:build !amd64 && !arm64

package par2

// archKernels is empty where no assembly kernel exists (32-bit ARM
// included: Go's assembler has no NEON mnemonics there).
func archKernels() []*kernel { return nil }
