package par2

// md5Block1Lane advances one MD5 state by n blocks read from p.
//
//go:noescape
func md5Block1Lane(s *[4]uint32, p *byte, n int)

// md5Block1 hashes whole blocks of one stream. crypto/md5 cannot continue
// from a state, and the two-lane routine with one lane idle would cost a
// small ARM core most of a second stream's time.
func md5Block1(s *[4]uint32, p []byte) {
	if n := len(p) / 64; n > 0 {
		md5Block1Lane(s, &p[0], n)
	}
}
