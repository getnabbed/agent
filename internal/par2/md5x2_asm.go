//go:build amd64 || arm64

package par2

const hasMD5Block2 = true

// md5Block2 advances two MD5 states by n blocks each, read from pa and pb.
//
//go:noescape
func md5Block2(sa *[4]uint32, pa *byte, sb *[4]uint32, pb *byte, n int)
