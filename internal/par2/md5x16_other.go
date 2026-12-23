//go:build !amd64 && !arm64

package par2

// md5Lanes is the most streams md5WriteMany takes.
const md5Lanes = 16

// md5Wide says md5WriteMany hashes many streams in about the time of one.
// Here it does not.
var md5Wide = false

// md5WriteMany appends ps[i] to ms[i] for every i. Any ps[i] may be empty.
func md5WriteMany(ms []*md5Stream, ps [][]byte) { md5WritePairs(ms, ps) }
