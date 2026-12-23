package par2

// md5Block1 hashes whole blocks of one stream, on the two-lane routine with
// the other lane hashing the same blocks into a state nobody reads:
// crypto/md5 cannot continue from a state. On amd64 the second lane runs
// in the first one's shadow, so one routine serves both.
func md5Block1(s *[4]uint32, p []byte) {
	var idle [4]uint32

	if n := len(p) / 64; n > 0 {
		md5Block2(s, &p[0], &idle, &p[0], n)
	}
}
