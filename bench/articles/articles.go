// Package articles is the bench rig's on-disk article store: one pack file
// per release holding every article in NNTP wire form (CRLF line ends,
// dot-stuffing applied), plus a text index of message-id to offset. The
// generator writes it and the bench NNTP server maps it, so serving an
// article is one write of bytes that are already in the page cache.
//
// The rig is test tooling. Nothing the agent binary imports lives here.
package articles

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	// PackName is the pack file inside a release directory.
	PackName = "articles.pack"
	// IndexName is the index inside a release directory. It is written
	// last, by rename, so a release with an index is complete.
	IndexName = "articles.idx"

	crlf       = "\r\n"
	terminator = ".\r\n"
)

// Writer appends articles to a release's pack file.
type Writer struct {
	dir  string
	pack *os.File
	bw   *bufio.Writer
	idx  strings.Builder
	off  int64
	n    int
}

// Create starts a new pack in dir, replacing any earlier one.
func Create(dir string) (*Writer, error) {
	_ = os.Remove(filepath.Join(dir, IndexName))

	f, err := os.Create(filepath.Join(dir, PackName))
	if err != nil {
		return nil, fmt.Errorf("create pack: %w", err)
	}

	return &Writer{dir: dir, pack: f, bw: bufio.NewWriterSize(f, 4<<20)}, nil
}

// Add stores one article. head is the header block in wire form, each line
// ending in CRLF, without the blank line. body is the dot-stuffed body in
// wire form, ending in CRLF, without the terminating dot line.
func (w *Writer) Add(messageID string, head, body []byte) error {
	if strings.ContainsAny(messageID, "\t\r\n <>") || messageID == "" {
		return fmt.Errorf("message-id %q cannot be indexed", messageID)
	}

	for _, part := range [][]byte{head, []byte(crlf), body, []byte(terminator)} {
		if _, err := w.bw.Write(part); err != nil {
			return fmt.Errorf("write pack: %w", err)
		}
	}

	fmt.Fprintf(&w.idx, "%s\t%d\t%d\t%d\n", messageID, w.off, len(head), len(body))
	w.off += int64(len(head) + len(crlf) + len(body) + len(terminator))
	w.n++

	return nil
}

// Count returns the number of articles added.
func (w *Writer) Count() int { return w.n }

// Close flushes the pack and publishes the index.
func (w *Writer) Close() error {
	if err := w.bw.Flush(); err != nil {
		_ = w.pack.Close()
		return fmt.Errorf("flush pack: %w", err)
	}

	if err := w.pack.Close(); err != nil {
		return fmt.Errorf("close pack: %w", err)
	}

	tmp := filepath.Join(w.dir, IndexName+".tmp")
	if err := os.WriteFile(tmp, []byte(w.idx.String()), 0o644); err != nil {
		return fmt.Errorf("write index: %w", err)
	}

	if err := os.Rename(tmp, filepath.Join(w.dir, IndexName)); err != nil {
		return fmt.Errorf("publish index: %w", err)
	}

	return nil
}

// entry locates one article in the pack.
type entry struct {
	off        int64
	head, body int32
}

// Article is one stored article, as slices of the mapped pack. The slices
// must not be modified and are valid until the Release is closed.
type Article struct {
	// Head is the header block, without the blank line.
	Head []byte
	// Body is the dot-stuffed body followed by the terminating dot line,
	// ready to follow a 222 status line.
	Body []byte
	// Full is head, blank line, body and terminator, ready to follow a 220
	// status line.
	Full []byte
}

// Release is an opened article store.
type Release struct {
	// Dir is the release directory.
	Dir   string
	data  []byte
	unmap func() error
	index map[string]entry
}

// ErrNoIndex means the directory holds no finished article store.
var ErrNoIndex = errors.New("no article index")

// Open maps the pack in dir and loads its index.
func Open(dir string) (*Release, error) {
	raw, err := os.ReadFile(filepath.Join(dir, IndexName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoIndex
	}

	if err != nil {
		return nil, fmt.Errorf("read index: %w", err)
	}

	data, unmap, err := mapFile(filepath.Join(dir, PackName))
	if err != nil {
		return nil, fmt.Errorf("map pack: %w", err)
	}

	r := &Release{Dir: dir, data: data, unmap: unmap, index: map[string]entry{}}

	for line := range strings.Lines(string(raw)) {
		f := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		if len(f) != 4 {
			_ = r.Close()
			return nil, fmt.Errorf("index line %q: want 4 fields", line)
		}

		off, err1 := strconv.ParseInt(f[1], 10, 64)
		head, err2 := strconv.ParseInt(f[2], 10, 32)
		body, err3 := strconv.ParseInt(f[3], 10, 32)

		if err := errors.Join(err1, err2, err3); err != nil {
			_ = r.Close()
			return nil, fmt.Errorf("index line %q: %w", line, err)
		}

		end := off + head + int64(len(crlf)) + body + int64(len(terminator))
		if off < 0 || head < 0 || body < 0 || end > int64(len(data)) {
			_ = r.Close()
			return nil, fmt.Errorf("index line %q: outside the pack", line)
		}

		r.index[f[0]] = entry{off: off, head: int32(head), body: int32(body)}
	}

	return r, nil
}

// Len returns the number of articles.
func (r *Release) Len() int { return len(r.index) }

// IDs returns every message-id, in no particular order.
func (r *Release) IDs() []string {
	out := make([]string, 0, len(r.index))
	for id := range r.index {
		out = append(out, id)
	}

	return out
}

// Lookup returns the article with the given message-id, without angle
// brackets.
func (r *Release) Lookup(messageID string) (Article, bool) {
	e, ok := r.index[messageID]
	if !ok {
		return Article{}, false
	}

	bodyAt := e.off + int64(e.head) + int64(len(crlf))
	end := bodyAt + int64(e.body) + int64(len(terminator))

	return Article{
		Head: r.data[e.off : e.off+int64(e.head) : e.off+int64(e.head)],
		Body: r.data[bodyAt:end:end],
		Full: r.data[e.off:end:end],
	}, true
}

// Close unmaps the pack.
func (r *Release) Close() error {
	if r.unmap == nil {
		return nil
	}

	unmap := r.unmap
	r.unmap, r.data, r.index = nil, nil, nil

	return unmap()
}
