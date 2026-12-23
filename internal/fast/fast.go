// Package fast names the experimental fast paths of the download pipeline:
// the pieces of the usenet speed work that can be switched on one by one
// (usenet.fast in the config, NABBED_USENET_FAST, --usenet-fast). With
// none on, the agent downloads, verifies, extracts and imports the way
// v0.2.2 did.
//
// A Set is passed down from internal/cli to the packages that own the
// paths; each reads the bits that are its own. The zero Set is none.
package fast

import (
	"fmt"
	"strings"
	"unicode"
)

// Set is a set of fast paths.
type Set uint16

// The fast paths. Each is a Set of one, so they combine with |.
const (
	// YEnc decodes articles with the fastest kernel the processor has: a
	// vector one (AVX2, SSE4, NEON) or, where there is none, a word at a
	// time. Off, articles are decoded a byte at a time, with no kernel.
	YEnc Set = 1 << iota
	// PAR2 verifies and repairs with the vector GF(2^16) kernels, MD5 on
	// several lanes and every core. Off, repair and verification use the
	// scalar loop, one MD5 stream and one core.
	PAR2
	// Pipelining keeps several article requests in flight on a
	// connection. Off, each request waits for the reply before it.
	Pipelining
	// HashWhileWriting hashes files against their PAR2 set while they are
	// written, so verification need not read them again. Off, verification
	// reads every file.
	HashWhileWriting
	// WriteOnce writes a stored RAR set straight into the files it holds.
	// Off, the volumes are written as files and then extracted. It needs
	// HashWhileWriting.
	WriteOnce
	// EarlyExtract starts extracting a compressed RAR set while its
	// download runs. Off, extraction starts after verification.
	EarlyExtract
	// RARFast decodes compressed RAR files with the faster loops of
	// internal/rardecode. Off, the upstream decoder is used.
	RARFast
	// Import copies into the library by the cheapest method the file
	// systems allow (clone, copy_file_range, sendfile). Off, a copy is a
	// plain read and write loop.
	Import
	// StopEarly stops a release once its missing articles have damaged
	// more PAR2 blocks than its recovery files can hold. Off, only the
	// count of missing bytes stops it, as before.
	StopEarly

	end
)

const (
	// None is the empty set: every fast path off.
	None Set = 0
	// All is every fast path.
	All = end - 1
)

// names holds each path's name, in the order they are listed.
var names = []struct {
	set  Set
	name string
}{
	{YEnc, "yenc"},
	{PAR2, "par2"},
	{Pipelining, "pipelining"},
	{HashWhileWriting, "hash-while-writing"},
	{WriteOnce, "write-once"},
	{EarlyExtract, "early-extract"},
	{RARFast, "rar-fast"},
	{Import, "import"},
	{StopEarly, "stop-early"},
}

// Names returns the name of every fast path.
func Names() []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = n.name
	}

	return out
}

// Has reports whether every path in p is in s.
func (s Set) Has(p Set) bool { return s&p == p }

// Names returns the names of the paths in s, in the order Names lists
// them.
func (s Set) Names() []string {
	out := []string{}

	for _, n := range names {
		if s.Has(n.set) {
			out = append(out, n.name)
		}
	}

	return out
}

// String returns "none", "all" or the names in s separated by commas.
func (s Set) String() string {
	switch s & All {
	case None:
		return "none"
	case All:
		return "all"
	}

	return strings.Join(s.Names(), ",")
}

// Parse returns the set the words name: names from Names, "all" and
// "none". An unknown word is an error that lists the valid ones.
func Parse(words []string) (Set, error) {
	var s Set

next:
	for _, w := range words {
		w = strings.ToLower(strings.TrimSpace(w))

		switch w {
		case "", "none":
			continue
		case "all":
			s |= All
			continue
		}

		for _, n := range names {
			if n.name == w {
				s |= n.set
				continue next
			}
		}

		return None, fmt.Errorf("unknown fast path %q; valid: all, none, %s", w, strings.Join(Names(), ", "))
	}

	return s, nil
}

// Split cuts a list written as one string, such as an environment
// variable's value, at commas and spaces.
func Split(list string) []string {
	return strings.FieldsFunc(list, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
}

// Resolve returns s with the paths its members need added, and those that
// were added. Writing a set once needs the hashing done while writing.
func (s Set) Resolve() (resolved, implied Set) {
	resolved = s & All

	if resolved.Has(WriteOnce) && !resolved.Has(HashWhileWriting) {
		implied |= HashWhileWriting
	}

	return resolved | implied, implied
}
