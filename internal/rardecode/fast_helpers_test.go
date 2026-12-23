package rardecode

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	upstream "github.com/nwaples/rardecode/v2"

	"github.com/getnabbed/agent/internal/testsize"
)

// The tests in the fast_*_test.go files compare decoders on the same
// archives: the upstream module, this package with its fast loops on,
// and this package with them off. They must agree on every entry's
// name, every byte of output and the text of every error.
//
// This package places filters differently from upstream where upstream
// is at fault (upstreamFilterPositions), and checks the BLAKE2sp hash
// of a file, which upstream passes over (upstreamSkipsHash). So it runs
// twice more, doing both as upstream does. Those two must agree with
// upstream on any input at all, which is what proves the fast loops.
// The two that run as the package is shipped must agree with each other
// on any input, and with upstream on every archive that does not meet
// upstream's faults and is not a damaged one with BLAKE2sp hashes.

// archive is what the tests need of either package's reader.
type archive struct {
	next    func() (name string, dir bool, err error)
	r       io.Reader
	writeTo func(w io.Writer) (int64, error)
	close   func()
}

// impl is one decoder under test.
type impl struct {
	name string
	// fast is the value of fastDecode while it runs; upstream ignores it.
	fast bool
	// asUpstream is the value of upstreamFilterPositions, of
	// upstreamSkipsHash and of upstreamNames while it runs.
	asUpstream bool
	open       func(name, pass string) (*archive, error)
	read       func(data []byte, pass string, maxDict int64) (*archive, error)
}

func forkOptions(pass string, maxDict int64) []Option {
	var opts []Option
	if pass != "" {
		opts = append(opts, Password(pass))
	}

	if maxDict > 0 {
		opts = append(opts, MaxDictionarySize(maxDict))
	}

	return opts
}

func upstreamOptions(pass string, maxDict int64) []upstream.Option {
	var opts []upstream.Option
	if pass != "" {
		opts = append(opts, upstream.Password(pass))
	}

	if maxDict > 0 {
		opts = append(opts, upstream.MaxDictionarySize(maxDict))
	}

	return opts
}

func forkArchive(r *Reader, closer func()) *archive {
	return &archive{
		next: func() (string, bool, error) {
			h, err := r.Next()
			if err != nil {
				return "", false, err
			}

			return h.Name, h.IsDir, nil
		},
		r:       readerOnly{r},
		writeTo: r.WriteTo,
		close:   closer,
	}
}

func upstreamArchive(r *upstream.Reader, closer func()) *archive {
	return &archive{
		next: func() (string, bool, error) {
			h, err := r.Next()
			if err != nil {
				return "", false, err
			}

			return h.Name, h.IsDir, nil
		},
		r:       readerOnly{r},
		writeTo: r.WriteTo,
		close:   closer,
	}
}

// readerOnly hides WriteTo, so that a copy goes through Read.
type readerOnly struct{ io.Reader }

func forkImpl(name string, fast, asUpstream bool) impl {
	return impl{
		name:       name,
		fast:       fast,
		asUpstream: asUpstream,
		open: func(name, pass string) (*archive, error) {
			rc, err := OpenReader(name, forkOptions(pass, 0)...)
			if err != nil {
				return nil, err
			}

			return forkArchive(&rc.Reader, func() { _ = rc.Close() }), nil
		},
		read: func(data []byte, pass string, maxDict int64) (*archive, error) {
			r, err := NewReader(bytes.NewReader(data), forkOptions(pass, maxDict)...)
			if err != nil {
				return nil, err
			}

			return forkArchive(r, func() {}), nil
		},
	}
}

var (
	implUpstream = impl{
		name: "upstream",
		fast: true,
		open: func(name, pass string) (*archive, error) {
			rc, err := upstream.OpenReader(name, upstreamOptions(pass, 0)...)
			if err != nil {
				return nil, err
			}

			return upstreamArchive(&rc.Reader, func() { _ = rc.Close() }), nil
		},
		read: func(data []byte, pass string, maxDict int64) (*archive, error) {
			r, err := upstream.NewReader(bytes.NewReader(data), upstreamOptions(pass, maxDict)...)
			if err != nil {
				return nil, err
			}

			return upstreamArchive(r, func() {}), nil
		},
	}
	implFast   = forkImpl("fast", true, false)
	implSlow   = forkImpl("slow", false, false)
	implFastUp = forkImpl("fast, as upstream", true, true)
	implSlowUp = forkImpl("slow, as upstream", false, true)

	// upstreamImpls agree on any input.
	upstreamImpls = []impl{implUpstream, implFastUp, implSlowUp}
	// ownImpls are the package as shipped; they agree on any input.
	ownImpls = []impl{implFast, implSlow}
	// allImpls agree on input that does not meet upstream's faults and
	// has no BLAKE2sp hash that does not fit.
	allImpls = []impl{implUpstream, implFastUp, implSlowUp, implFast, implSlow}
)

// readMode is how an entry's bytes are taken from the reader.
type readMode int

const (
	// byWriteTo copies with WriteTo, as io.Copy does and the agent with it.
	byWriteTo readMode = iota
	// byRead reads into a buffer of an odd size.
	byRead
)

func (m readMode) String() string {
	if m == byWriteTo {
		return "WriteTo"
	}

	return "Read"
}

// entry is what a decoder made of one archive entry.
type entry struct {
	Name string
	Dir  bool
	Size int64
	Sum  string
	Err  string
}

// trace is what a decoder made of an archive: its entries, and the error
// that ended the walk if it was not the end of the archive.
type trace struct {
	Entries []entry
	Err     string
}

func (t trace) String() string {
	var b strings.Builder

	for _, e := range t.Entries {
		fmt.Fprintf(&b, "  %q dir=%v size=%d sha256=%s err=%q\n", e.Name, e.Dir, e.Size, e.Sum, e.Err)
	}

	fmt.Fprintf(&b, "  end: %q", t.Err)

	return b.String()
}

// failed tells whether anything went wrong in the walk.
func (t trace) failed() bool {
	for _, e := range t.Entries {
		if e.Err != "" {
			return true
		}
	}

	return t.Err != ""
}

// failsWith tells whether the walk ended in the given error, on an
// entry or between entries.
func (t trace) failsWith(text string) bool {
	if n := len(t.Entries); n > 0 && t.Entries[n-1].Err == text {
		return true
	}

	return t.Err == text
}

var errOutputLimit = errors.New("test: output limit reached")

// limitWriter hashes what it is given up to a limit shared by a walk.
type limitWriter struct {
	h    io.Writer
	n    int64
	left *int64
}

func (w *limitWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > *w.left {
		k := int(*w.left)
		_, _ = w.h.Write(p[:k])
		w.n += int64(k)
		*w.left = 0

		return k, errOutputLimit
	}

	_, _ = w.h.Write(p)
	w.n += int64(len(p))
	*w.left -= int64(len(p))

	return len(p), nil
}

// walk decodes every entry of a, hashing at most limit bytes of output.
// keep, if set, receives each regular entry's bytes.
func walk(a *archive, mode readMode, limit int64, keep func(name string, data []byte)) trace {
	var t trace

	left := limit
	buf := make([]byte, 7001)

	for {
		name, dir, err := a.next()
		if errors.Is(err, io.EOF) {
			return t
		}

		if err != nil {
			t.Err = err.Error()
			return t
		}

		e := entry{Name: name, Dir: dir}
		h := sha256.New()
		w := &limitWriter{h: h, left: &left}

		var (
			out  io.Writer = w
			data bytes.Buffer
		)

		if keep != nil {
			out = io.MultiWriter(w, &data)
		}

		if mode == byWriteTo {
			_, err = a.writeTo(out)
		} else {
			_, err = io.CopyBuffer(out, a.r, buf)
		}

		e.Size = w.n
		e.Sum = hex.EncodeToString(h.Sum(nil))

		if err != nil {
			e.Err = err.Error()
		}

		t.Entries = append(t.Entries, e)

		if errors.Is(err, errOutputLimit) {
			t.Err = err.Error()
			return t
		}

		if keep != nil && !dir && err == nil {
			keep(name, data.Bytes())
		}
	}
}

// run decodes with one implementation, with fastDecode and the three
// variables that make the package do as upstream does set as it asks.
func run(im impl, open func() (*archive, error), mode readMode, limit int64, keep func(string, []byte)) trace {
	old, oldPositions, oldHash, oldNames := fastDecode, upstreamFilterPositions, upstreamSkipsHash, upstreamNames
	fastDecode, upstreamFilterPositions, upstreamSkipsHash, upstreamNames = im.fast, im.asUpstream, im.asUpstream, im.asUpstream

	defer func() {
		fastDecode, upstreamFilterPositions, upstreamSkipsHash, upstreamNames = old, oldPositions, oldHash, oldNames
	}()

	a, err := open()
	if err != nil {
		return trace{Err: "open: " + err.Error()}
	}

	defer a.close()

	return walk(a, mode, limit, keep)
}

// sameCalls counts the calls of sampled for each test and each number of
// decoders compared.
var sameCalls = map[string]int{}

// sampled returns the decoders and the ways of reading that one comparison
// uses: all of them, unless the race detector and coverage are both on
// (testsize).
//
// Every test here decodes on one goroutine, so the race detector has
// nothing to find in it; what it does is make coverage, which counts
// every block of this package's decoding loops, cost a synchronised atomic
// for each count. Decoding every archive with every decoder, read both
// ways, took five minutes for the suite there. So there a comparison is
// the first decoder of the list, which is the reference, against one of
// the others, read one way. Two decoders are both kept.
//
// Which pairing a comparison gets follows from the name of the test that
// makes it, subtest included, and from how many it has made: a test that
// compares one archive several times goes through the pairings in turn,
// starting where its name puts it, and tests that compare once are spread
// over them. Nothing else has a say, so a run compares the same things as
// the run before it, in whatever order its tests go.
//
// This is a sample, not the proof. The proof is a plain run, or one under
// the race detector alone, which compare everything every time.
func sampled(t testing.TB, impls []impl, modes []readMode) ([]impl, []readMode) {
	if !testsize.Reduced() {
		return impls, modes
	}

	key := t.Name() + "#" + strconv.Itoa(len(impls))
	k := int(crc32.ChecksumIEEE([]byte(key))%64) + sameCalls[key]
	sameCalls[key]++

	mode := modes[k%len(modes)]

	if others := impls[1:]; len(others) > 1 {
		impls = []impl{impls[0], others[k/len(modes)%len(others)]}
	}

	return impls, []readMode{mode}
}

// same fails the test unless every implementation gives the same trace
// when read the same way, for the implementations and the ways of
// reading that sampled keeps. It returns the trace of the first, read
// the last way.
func same(t *testing.T, impls []impl, open func(im impl) (*archive, error), limit int64, modes ...readMode) trace {
	t.Helper()

	if len(modes) == 0 {
		modes = []readMode{byRead, byWriteTo}
	}

	impls, modes = sampled(t, impls, modes)

	return compare(t, impls, open, limit, modes...)
}

// compare fails the test unless every implementation gives the same
// trace when read in each of the given ways. It returns the trace of the
// first, read the last way.
func compare(t *testing.T, impls []impl, open func(im impl) (*archive, error), limit int64, modes ...readMode) trace {
	t.Helper()

	var out trace

	for _, mode := range modes {
		var (
			first trace
			from  string
		)

		for _, im := range impls {
			got := run(im, func() (*archive, error) { return open(im) }, mode, limit, nil)
			label := im.name + " by " + mode.String()

			if from == "" {
				first, from = got, label
				continue
			}

			if !slices.Equal(got.Entries, first.Entries) || got.Err != first.Err {
				t.Fatalf("%s and %s disagree:\n%s:\n%v\n%s:\n%v", from, label, from, first, label, got)
			}
		}

		out = first
	}

	return out
}

var (
	rePart    = regexp.MustCompile(`(?i)\.part(\d+)\.rar$`)
	rePass    = regexp.MustCompile(`(?:^| )-h?p(\S+)`)
	reVersion = regexp.MustCompile(`RAR (\d+)\.(\d+)`)
)

// firstVolume returns the first volume of the set in dir.
func firstVolume(t *testing.T, dir string) string {
	t.Helper()

	names, err := filepath.Glob(filepath.Join(dir, "*.rar"))
	if err != nil || len(names) == 0 {
		t.Fatalf("no .rar file in %s", dir)
	}

	best, bestN := "", math.MaxInt

	for _, name := range names {
		m := rePart.FindStringSubmatch(name)
		if m == nil {
			return name
		}

		if n, _ := strconv.Atoi(m[1]); n < bestN {
			best, bestN = name, n
		}
	}

	return best
}

// password returns the password among rar's switches.
func password(args string) string {
	if m := rePass.FindStringSubmatch(args); m != nil {
		return m[1]
	}

	return ""
}

// payload returns size bytes of the given kind, the same for the same
// arguments. The kinds are made to pack: each gives the compressor, and
// so the decoder, something different to do.
func payload(kind string, size int, seed uint64) []byte {
	// "runs+wav@4000" is runs for 4000 bytes and a WAV file after them.
	if first, rest, ok := strings.Cut(kind, "+"); ok {
		second, at, _ := strings.Cut(rest, "@")

		n, err := strconv.Atoi(at)
		if err != nil || n > size {
			panic("bad payload kind " + kind)
		}

		return append(payload(first, n, seed), payload(second, size-n, seed+1)...)
	}

	rng := rand.New(rand.NewPCG(seed, uint64(len(kind))))

	switch kind {
	case "random":
		return randomBytes(rng, size)
	case "text":
		return textBytes(rng, size)
	case "wav":
		return wavBytes(rng, size)
	case "table":
		return tableBytes(rng, size)
	case "rgb":
		return rgbBytes(rng, size)
	case "x86":
		return x86Bytes(rng, size)
	case "arm":
		return armBytes(rng, size)
	case "runs":
		return runBytes(rng, size)
	case "mixed":
		return mixedBytes(rng, size)
	case "tiles":
		return tileBytes(rng, size)
	}

	panic("unknown payload kind " + kind)
}

func randomBytes(rng *rand.Rand, size int) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = byte(rng.Uint32())
	}

	return out
}

var payloadWords = strings.Fields(`the of and archive volume recovery packet slice download usenet article segment
	checksum window dictionary literal match offset length filter delta encode decode stream buffer reader writer
	release group server connection pipeline verify repair extract import library movie episode season subtitle`)

func textBytes(rng *rand.Rand, size int) []byte {
	out := make([]byte, 0, size+32)

	for len(out) < size {
		out = append(out, payloadWords[int(math.Abs(rng.NormFloat64())*10)%len(payloadWords)]...)

		switch rng.IntN(12) {
		case 0:
			out = append(out, ". "...)
		case 1:
			out = append(out, '\n')
		default:
			out = append(out, ' ')
		}
	}

	return out[:size]
}

// wavBytes is sound as a WAV file holds it: two channels of 16-bit
// samples of slow waves and a little noise.
func wavBytes(rng *rand.Rand, size int) []byte {
	out := make([]byte, size)
	copy(out, "RIFF\x00\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x02\x00\x44\xac\x00\x00\x10\xb1\x02\x00\x04\x00\x10\x00data\x00\x00\x00\x00")

	f1, f2 := 0.01+rng.Float64()*0.02, 0.003+rng.Float64()*0.01

	for i := 44; i+4 <= size; i += 4 {
		t := float64(i / 4)
		l := int16(12000*math.Sin(t*f1) + 6000*math.Sin(t*f2) + float64(rng.IntN(64)))
		r := int16(11000*math.Sin(t*f1+0.5) + 5000*math.Sin(t*f2*1.5) + float64(rng.IntN(64)))
		binary.LittleEndian.PutUint16(out[i:], uint16(l))
		binary.LittleEndian.PutUint16(out[i+2:], uint16(r))
	}

	return out
}

// tableBytes is records of slowly growing 32-bit fields, as an index is.
func tableBytes(rng *rand.Rand, size int) []byte {
	out := make([]byte, size)

	var a, b, c uint32 = 1000, 77, 1 << 20

	for i := 0; i+12 <= size; i += 12 {
		a += uint32(rng.IntN(40))
		b += 3
		c += uint32(rng.IntN(4096))
		binary.LittleEndian.PutUint32(out[i:], a)
		binary.LittleEndian.PutUint32(out[i+4:], b)
		binary.LittleEndian.PutUint32(out[i+8:], c)
	}

	return out
}

// tileBytes is one tile over and over: 64 KiB of tables and sound in
// pieces of 2 KiB. rar sets a filter for every piece or so, and the
// repeats cost it next to nothing, so a small archive has a great many
// filters.
func tileBytes(rng *rand.Rand, size int) []byte {
	const piece = 2 << 10

	tile := make([]byte, 0, 64<<10)

	for i := 0; len(tile) < cap(tile); i++ {
		if i%2 == 0 {
			tile = append(tile, tableBytes(rng, piece)...)
		} else {
			tile = append(tile, wavBytes(rng, piece+44)[44:]...)
		}
	}

	return bytes.Repeat(tile, size/len(tile)+1)[:size]
}

// rgbBytes is a 24-bit picture as a BMP file holds it: a smooth gradient
// with a little noise.
func rgbBytes(rng *rand.Rand, size int) []byte {
	const width = 400

	out := make([]byte, size)
	copy(out, "BM")
	binary.LittleEndian.PutUint32(out[2:], uint32(size))
	binary.LittleEndian.PutUint32(out[10:], 54)
	binary.LittleEndian.PutUint32(out[14:], 40)
	binary.LittleEndian.PutUint32(out[18:], width)
	binary.LittleEndian.PutUint32(out[22:], uint32((size-54)/(3*width)))
	binary.LittleEndian.PutUint16(out[26:], 1)
	binary.LittleEndian.PutUint16(out[28:], 24)

	for i := 54; i+3 <= size; i += 3 {
		p := (i - 54) / 3
		x, y := p%width, p/width
		out[i] = byte(x/2 + y/3 + rng.IntN(3))
		out[i+1] = byte(x/3 + y/2 + rng.IntN(3))
		out[i+2] = byte(x/4 + y + rng.IntN(3))
	}

	return out
}

// x86Bytes looks like x86 code to rar: bytes of few values with calls and
// jumps (E8, E9 and a 32-bit distance) to a handful of addresses.
func x86Bytes(rng *rand.Rand, size int) []byte {
	out := make([]byte, 0, size+16)
	targets := make([]int, 40)

	for i := range targets {
		targets[i] = rng.IntN(size)
	}

	ops := []byte{0x48, 0x89, 0x8b, 0x55, 0x5d, 0xc3, 0x90, 0x83, 0xec, 0x0f, 0x85, 0x74, 0x31, 0xc0, 0xff, 0x24}

	for len(out) < size {
		for range 3 + rng.IntN(12) {
			out = append(out, ops[rng.IntN(len(ops))])
		}

		op := byte(0xe8)
		if rng.IntN(5) == 0 {
			op = 0xe9
		}

		out = append(out, op)
		out = binary.LittleEndian.AppendUint32(out, uint32(int32(targets[rng.IntN(len(targets))]-len(out)-4)))
	}

	return out[:size]
}

// armBytes looks like 32-bit ARM code to rar: words of few values with
// branch-and-link instructions to a handful of addresses.
func armBytes(rng *rand.Rand, size int) []byte {
	out := make([]byte, 0, size+4)
	targets := make([]int, 40)

	for i := range targets {
		targets[i] = rng.IntN(size/4) * 4
	}

	words := []uint32{0xe1a00000, 0xe59f1004, 0xe5810000, 0xe12fff1e, 0xe92d4800, 0xe8bd8800, 0xe3a00001, 0xe0811002}

	for len(out) < size {
		for range 1 + rng.IntN(5) {
			out = binary.LittleEndian.AppendUint32(out, words[rng.IntN(len(words))])
		}

		rel := (targets[rng.IntN(len(targets))] - len(out) - 8) / 4
		out = binary.LittleEndian.AppendUint32(out, 0xeb000000|uint32(rel)&0xffffff)
	}

	return out[:size]
}

// runBytes is runs of one byte and of short patterns, between random
// bytes: matches at distances of one to a few bytes.
func runBytes(rng *rand.Rand, size int) []byte {
	out := make([]byte, 0, size+512)

	for len(out) < size {
		switch rng.IntN(4) {
		case 0:
			out = append(out, randomBytes(rng, 1+rng.IntN(40))...)
		case 1:
			out = append(out, bytes.Repeat([]byte{byte(rng.Uint32())}, 1+rng.IntN(500))...)
		default:
			out = append(out, bytes.Repeat(randomBytes(rng, 2+rng.IntN(14)), 1+rng.IntN(60))...)
		}
	}

	return out[:size]
}

// mixedBytes is stretches of every kind, and stretches repeated from
// anywhere earlier, some of them with changes.
func mixedBytes(rng *rand.Rand, size int) []byte {
	out := make([]byte, 0, size+64<<10)
	scale := max(256, min(size/40, 1<<20))

	for len(out) < size {
		n := scale/16 + rng.IntN(scale)

		switch k := rng.IntN(100); {
		case k < 30:
			out = append(out, randomBytes(rng, n)...)
		case k < 45:
			alpha := 2 << rng.IntN(6)
			for range n {
				v := rng.IntN(alpha)
				if rng.IntN(3) > 0 {
					v = rng.IntN(1 + alpha/8)
				}

				out = append(out, byte(v*7))
			}
		case k < 55:
			out = append(out, textBytes(rng, n)...)
		case k < 60:
			out = append(out, tableBytes(rng, n)...)
		case k < 66:
			out = append(out, runBytes(rng, n)...)
		default:
			if len(out) < 64 {
				continue
			}

			d := 1 + rng.IntN(len(out))
			if rng.IntN(6) == 0 {
				d = 1 + rng.IntN(64)
			}

			start := len(out) - d
			change := 0

			if rng.IntN(2) == 0 {
				change = 20 + rng.IntN(3000)
			}

			for i := range n {
				c := out[start+i]
				if change > 0 && rng.IntN(change) == 0 {
					c = byte(rng.Uint32())
				}

				out = append(out, c)
			}
		}
	}

	return out[:size]
}

// readSet returns the files of a set directory by name.
func readSet(t *testing.T, dir string) map[string][]byte {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}

	out := map[string][]byte{}

	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}

		out[e.Name()] = data
	}

	return out
}
