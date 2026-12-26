// Package rawclient is a trivial NNTP client for the bench rig: it fetches
// every article of an NZB and throws the bytes away. What it measures is
// the most the bench server can deliver on this machine, the ceiling for
// any real client.
package rawclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/getnabbed/agent/internal/engine/usenet"
)

// Options configure Run.
type Options struct {
	NZB  string
	Addr string
	// TLS connects with TLS and verifies the server's certificate.
	TLS bool
	// RootCAs are the authorities the certificate may chain to: for the
	// bench server, its self-signed certificate. Nil uses the system's.
	RootCAs    *x509.CertPool
	User, Pass string
	Conns      int
	// Pipeline is how many BODY commands are sent before their replies are
	// read. 1 sends one at a time.
	Pipeline int
	// Command is BODY (default), ARTICLE, HEAD or STAT.
	Command string
}

// Result is what one run fetched.
type Result struct {
	Articles int64
	Missing  int64
	// Bytes counts reply bytes on the wire, status lines included.
	Bytes int64
	Wall  time.Duration
}

// Run fetches every article the NZB names.
func Run(ctx context.Context, o Options) (*Result, error) {
	f, err := os.Open(o.NZB)
	if err != nil {
		return nil, err
	}

	nzb, err := usenet.ParseNZB(f)
	_ = f.Close()

	if err != nil {
		return nil, err
	}

	var ids []string

	for _, nf := range nzb.Files {
		for _, s := range nf.Segments {
			ids = append(ids, s.MessageID)
		}
	}

	o.Conns = max(o.Conns, 1)
	o.Pipeline = max(o.Pipeline, 1)

	if o.Command == "" {
		o.Command = "BODY"
	}

	o.Command = strings.ToUpper(o.Command)

	var (
		res  Result
		next atomic.Int64
		wg   sync.WaitGroup
		errs = make([]error, o.Conns)
	)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	start := time.Now()

	for i := range o.Conns {
		wg.Go(func() {
			if err := worker(ctx, o, ids, &next, &res); err != nil {
				errs[i] = err

				cancel()
			}
		})
	}

	wg.Wait()

	res.Wall = time.Since(start)

	for _, err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return &res, err
		}
	}

	return &res, ctx.Err()
}

func worker(ctx context.Context, o Options, ids []string, next *atomic.Int64, res *Result) error {
	var d net.Dialer

	nc, err := d.DialContext(ctx, "tcp", o.Addr)
	if err != nil {
		return err
	}

	defer func() { _ = nc.Close() }()

	if o.TLS {
		host, _, err := net.SplitHostPort(o.Addr)
		if err != nil {
			return err
		}

		nc = tls.Client(nc, &tls.Config{RootCAs: o.RootCAs, ServerName: host, MinVersion: tls.VersionTLS12})
	}

	stop := context.AfterFunc(ctx, func() { _ = nc.Close() })
	defer stop()

	r := &reader{c: nc, buf: make([]byte, 256<<10)}

	if _, err := r.status(); err != nil {
		return fmt.Errorf("greeting: %w", err)
	}

	if o.User != "" {
		for _, cmd := range []string{"AUTHINFO USER " + o.User, "AUTHINFO PASS " + o.Pass} {
			if _, err := io.WriteString(nc, cmd+"\r\n"); err != nil {
				return err
			}

			if _, err := r.status(); err != nil {
				return err
			}
		}
	}

	multiline := o.Command != "STAT"

	var batch bytes.Buffer

	for {
		batch.Reset()

		n := 0

		for ; n < o.Pipeline; n++ {
			i := next.Add(1) - 1
			if i >= int64(len(ids)) {
				break
			}

			fmt.Fprintf(&batch, "%s <%s>\r\n", o.Command, ids[i])
		}

		if n == 0 {
			return nil
		}

		if _, err := nc.Write(batch.Bytes()); err != nil {
			return err
		}

		for range n {
			line, err := r.status()
			if err != nil {
				return err
			}

			switch {
			case bytes.HasPrefix(line, []byte("22")):
				if multiline {
					if err := r.skipBody(); err != nil {
						return err
					}
				}

				atomic.AddInt64(&res.Articles, 1)
			case bytes.HasPrefix(line, []byte("430")):
				atomic.AddInt64(&res.Missing, 1)
			default:
				return fmt.Errorf("unexpected reply %q", line)
			}
		}

		atomic.AddInt64(&res.Bytes, r.take())
	}
}

// reader reads replies in large blocks.
type reader struct {
	c          net.Conn
	buf        []byte
	start, end int
	total      int64
}

func (r *reader) take() int64 {
	n := r.total
	r.total = 0

	return n
}

// fill reads more, keeping buf[keep:end], which moves to the front.
func (r *reader) fill(keep int) error {
	if keep > 0 {
		copy(r.buf, r.buf[keep:r.end])
		r.end -= keep
		r.start -= keep
	}

	if r.end == len(r.buf) {
		return errors.New("reply line too long")
	}

	n, err := r.c.Read(r.buf[r.end:])
	r.end += n
	r.total += int64(n)

	if n > 0 {
		return nil
	}

	return err
}

// status returns the next line without its line end. The reader is left
// on that line end, so an empty body's terminator is found by skipBody.
func (r *reader) status() ([]byte, error) {
	for {
		if i := bytes.IndexByte(r.buf[r.start:r.end], '\n'); i >= 0 {
			line := r.buf[r.start : r.start+i+1]
			r.start += i + 1

			return bytes.TrimRight(line, "\r\n"), nil
		}

		if err := r.fill(r.start); err != nil {
			return nil, err
		}
	}
}

var bodyEnd = []byte("\r\n.\r\n")

// skipBody discards up to and including the terminating dot line.
func (r *reader) skipBody() error {
	// Step back over the status line's CRLF so a body that is only the
	// terminator matches too.
	r.start -= 2

	for {
		if i := bytes.Index(r.buf[r.start:r.end], bodyEnd); i >= 0 {
			r.start += i + len(bodyEnd)
			return nil
		}

		// Keep the last bytes: the terminator may straddle two reads.
		keep := max(r.end-(len(bodyEnd)-1), r.start)
		r.start = keep

		if err := r.fill(keep); err != nil {
			return err
		}
	}
}
