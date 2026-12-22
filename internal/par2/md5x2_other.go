//go:build !amd64 && !arm64

package par2

import "unsafe"

const hasMD5Block2 = false

// md5Block2 advances two MD5 states by n blocks each, read from pa and pb.
// Without assembly it is one after the other.
func md5Block2(sa *[4]uint32, pa *byte, sb *[4]uint32, pb *byte, n int) {
	md5BlockGeneric(sa, unsafe.Slice(pa, 64*n))
	md5BlockGeneric(sb, unsafe.Slice(pb, 64*n))
}
