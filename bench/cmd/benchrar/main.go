// Command benchrar measures RAR extraction on its own: it unpacks one
// archive with the agent's decoder (internal/rardecode) or with upstream
// rardecode, and prints the rate in megabytes of output per second. It
// can check every entry against a directory holding the expected files,
// such as one unrar wrote.
package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"runtime/pprof"
	"slices"
	"time"

	upstream "github.com/nwaples/rardecode/v2"

	"github.com/getnabbed/agent/internal/rardecode"
)

// entry is one archive entry as either decoder describes it.
type entry struct {
	name string
	dir  bool
}

// reader is what both decoders offer.
type reader interface {
	io.Reader
	next() (entry, error)
	close() error
}

type forkReader struct{ *rardecode.ReadCloser }

func (r forkReader) next() (entry, error) {
	h, err := r.Next()
	if err != nil {
		return entry{}, err
	}

	return entry{name: h.Name, dir: h.IsDir}, nil
}

func (r forkReader) close() error { return r.Close() }

type upstreamReader struct{ *upstream.ReadCloser }

func (r upstreamReader) next() (entry, error) {
	h, err := r.Next()
	if err != nil {
		return entry{}, err
	}

	return entry{name: h.Name, dir: h.IsDir}, nil
}

func (r upstreamReader) close() error { return r.Close() }

func open(impl, name string, dict int64, buffer int) (reader, error) {
	if impl == "upstream" {
		opts := []upstream.Option{upstream.MaxDictionarySize(dict)}
		if buffer > 0 {
			opts = append(opts, upstream.BufferSize(buffer))
		}

		rc, err := upstream.OpenReader(name, opts...)
		if err != nil {
			return nil, err
		}

		return upstreamReader{rc}, nil
	}

	opts := []rardecode.Option{rardecode.MaxDictionarySize(dict)}
	if buffer > 0 {
		opts = append(opts, rardecode.BufferSize(buffer))
	}

	rc, err := rardecode.OpenReader(name, opts...)
	if err != nil {
		return nil, err
	}

	return forkReader{rc}, nil
}

type options struct {
	impl   string
	dict   int64
	buffer int
	out    string
	check  string
}

// extract unpacks the archive once and returns the bytes it wrote.
func extract(name string, o options) (int64, error) {
	r, err := open(o.impl, name, o.dict, o.buffer)
	if err != nil {
		return 0, err
	}

	defer func() { _ = r.close() }()

	var total int64

	for {
		e, err := r.next()
		if errors.Is(err, io.EOF) {
			return total, nil
		}

		if err != nil {
			return total, err
		}

		if e.dir {
			continue
		}

		n, err := one(r, e, o)
		total += n

		if err != nil {
			return total, fmt.Errorf("%s: %w", e.name, err)
		}
	}
}

// one unpacks one entry.
func one(r io.Reader, e entry, o options) (int64, error) {
	var (
		w   = io.Discard
		sum hash.Hash
	)

	if o.check != "" {
		sum = sha256.New()
		w = sum
	}

	if o.out != "" {
		p := filepath.Join(o.out, filepath.FromSlash(e.name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			return 0, err
		}

		f, err := os.Create(p)
		if err != nil {
			return 0, err
		}

		defer func() { _ = f.Close() }()

		if sum != nil {
			w = io.MultiWriter(f, sum)
		} else {
			w = f
		}
	}

	n, err := io.Copy(w, r)
	if err != nil {
		return n, err
	}

	if sum == nil {
		return n, nil
	}

	want, err := fileSum(filepath.Join(o.check, filepath.FromSlash(e.name)))
	if err != nil {
		return n, err
	}

	if !bytes.Equal(sum.Sum(nil), want) {
		return n, errors.New("differs from the expected file")
	}

	return n, nil
}

func fileSum(name string) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}

	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}

	return h.Sum(nil), nil
}

func main() {
	os.Exit(run())
}

func run() int {
	var o options

	flag.StringVar(&o.impl, "impl", "fork", "decoder: fork (internal/rardecode) or upstream")
	flag.Int64Var(&o.dict, "max-dict", 4<<30, "largest dictionary to accept, in bytes")
	flag.IntVar(&o.buffer, "buffer", 0, "volume read buffer in bytes; 0 is the decoder's default")
	flag.StringVar(&o.out, "out", "", "write the entries under this directory instead of discarding them")
	flag.StringVar(&o.check, "check", "", "directory of expected files to compare every entry with")
	runs := flag.Int("runs", 1, "times to extract each archive")
	profile := flag.String("cpuprofile", "", "write a CPU profile here")
	flag.Parse()

	if flag.NArg() == 0 || (o.impl != "fork" && o.impl != "upstream") {
		fmt.Fprintln(os.Stderr, "usage: benchrar [-impl fork|upstream] [-runs N] [-check DIR] ARCHIVE...")
		return 2
	}

	if *profile != "" {
		f, err := os.Create(*profile)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}

		if err := pprof.StartCPUProfile(f); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}

		defer pprof.StopCPUProfile()
	}

	failed := false

	for _, name := range flag.Args() {
		var rates []float64

		for range *runs {
			start := time.Now()

			n, err := extract(name, o)
			if err != nil {
				fmt.Printf("%s: %s: FAILED after %d bytes: %v\n", name, o.impl, n, err)

				failed = true

				break
			}

			rates = append(rates, float64(n)/1e6/time.Since(start).Seconds())
		}

		if len(rates) == 0 {
			continue
		}

		slices.Sort(rates)
		fmt.Printf("%s: %s: best %.1f MB/s, median %.1f MB/s of %d runs\n",
			name, o.impl, rates[len(rates)-1], rates[len(rates)/2], len(rates))
	}

	if failed {
		return 1
	}

	return 0
}
