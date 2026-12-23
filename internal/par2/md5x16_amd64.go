package par2

import "golang.org/x/sys/cpu"

// md5WideMin is the fewest streams with whole blocks that md5WriteMany
// hashes on md5Block16: with fewer, pairs are as fast.
const md5WideMin = 3

// md5Wide says md5WriteMany hashes many streams in about the time of one,
// which is so with AVX-512. Tests switch it off to cover the other path.
var md5Wide = cpu.X86.HasAVX512F

// md5Block16 advances sixteen MD5 states by n blocks each. s holds them a
// word at a time, s[w][lane], and p[lane] points at the lane's blocks.
//
//go:noescape
func md5Block16(s *[4][16]uint32, p *[16]*byte, n int)
