package par2

import "golang.org/x/sys/cpu"

// md5WideCPU says the processor can hash many streams in about the time
// of a few, which is so with Advanced SIMD: every ARMv8-A processor.
// Configure decides whether md5WriteMany does (md5Wide).
var md5WideCPU = cpu.ARM64.HasASIMD

// md5WideMin is the fewest streams with whole blocks that md5WriteMany
// hashes on md5Block16. The sixteen lanes take the same time however many
// of them carry a stream. On a Cortex-A72 that is estimated at 1,150
// cycles a block, against 320 for one stream on the integer unit and
// about 370 for a pair, so six streams is where the lanes pull ahead.
// bench/armcheck prints the three speeds that settle it on a real board.
const md5WideMin = 6

// md5Sines holds the 64 constants of MD5, each in the four lanes of a
// vector: the integer parts of 2^32 * abs(sin(i)) for i from 1.
var md5Sines = func() (t [64][4]uint32) { //nolint:unused // read by md5x16_arm64.s
	for i, v := range [64]uint32{
		0xd76aa478, 0xe8c7b756, 0x242070db, 0xc1bdceee, 0xf57c0faf, 0x4787c62a, 0xa8304613, 0xfd469501,
		0x698098d8, 0x8b44f7af, 0xffff5bb1, 0x895cd7be, 0x6b901122, 0xfd987193, 0xa679438e, 0x49b40821,
		0xf61e2562, 0xc040b340, 0x265e5a51, 0xe9b6c7aa, 0xd62f105d, 0x02441453, 0xd8a1e681, 0xe7d3fbc8,
		0x21e1cde6, 0xc33707d6, 0xf4d50d87, 0x455a14ed, 0xa9e3e905, 0xfcefa3f8, 0x676f02d9, 0x8d2a4c8a,
		0xfffa3942, 0x8771f681, 0x6d9d6122, 0xfde5380c, 0xa4beea44, 0x4bdecfa9, 0xf6bb4b60, 0xbebfbc70,
		0x289b7ec6, 0xeaa127fa, 0xd4ef3085, 0x04881d05, 0xd9d4d039, 0xe6db99e5, 0x1fa27cf8, 0xc4ac5665,
		0xf4292244, 0x432aff97, 0xab9423a7, 0xfc93a039, 0x655b59c3, 0x8f0ccc92, 0xffeff47d, 0x85845dd1,
		0x6fa87e4f, 0xfe2ce6e0, 0xa3014314, 0x4e0811a1, 0xf7537e82, 0xbd3af235, 0x2ad7d2bb, 0xeb86d391,
	} {
		t[i] = [4]uint32{v, v, v, v}
	}

	return t
}()

// md5Block16NEON advances sixteen MD5 states by n blocks each, as
// md5Block16 does, with x as its working memory.
//
//go:noescape
func md5Block16NEON(s *[4][16]uint32, p *[16]*byte, n int, x *[1024]byte)

// md5Block16 advances sixteen MD5 states by n blocks each. s holds them a
// word at a time, s[w][lane], and p[lane] points at the lane's blocks.
func md5Block16(s *[4][16]uint32, p *[16]*byte, n int) {
	var x [1024]byte

	md5Block16NEON(s, p, n, &x)
}
