package nntpd

import (
	"context"
	"net"
	"time"

	"golang.org/x/time/rate"
)

const (
	// linkChunk is the most a connection sends for one grant of the
	// link: small enough that twenty connections share it evenly, large
	// enough that a gigabit link takes under two thousand grants a
	// second.
	linkChunk = 64 << 10
	// linkBurst is how much of an idle link's time may be made up later.
	// It covers a writer that woke late or found the socket full, so the
	// rate over a transfer is the configured one, and is far too short to
	// matter to a transfer's length.
	linkBurst = 20 * time.Millisecond
)

// link shares a byte rate between every connection of a server: a token
// bucket, with the waiting writers served in the order they asked.
type link struct {
	bucket *rate.Limiter
}

func newLink(bytesPerSecond int64) *link {
	burst := max(int(float64(bytesPerSecond)*linkBurst.Seconds()), linkChunk)

	return &link{bucket: rate.NewLimiter(rate.Limit(bytesPerSecond), burst)}
}

// write sends p on c a chunk at a time, each when the link has room for
// it. It reports false once the connection has failed.
func (l *link) write(c net.Conn, p []byte) bool {
	for len(p) > 0 {
		n := min(len(p), linkChunk)

		// The only errors are a cancelled context and a chunk larger than
		// the bucket, and neither can happen here.
		_ = l.bucket.WaitN(context.Background(), n)

		if _, err := c.Write(p[:n]); err != nil {
			return false
		}

		p = p[n:]
	}

	return true
}
