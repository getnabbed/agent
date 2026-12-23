// Package gen builds the bench rig's releases: a seeded payload packed
// into a multi-volume RAR set with a PAR2 set, as posters make them, then
// yEnc-encoded into articles and described by an NZB. The RAR and PAR2
// sets are made by writers in this package (rar5.go, par2enc.go), or by
// the rar and par2 programs when asked; everything after that is done
// here.
package gen

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"hash/fnv"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/getnabbed/agent/bench/articles"
)

// PostFile is one file to post.
type PostFile struct {
	// Path is the file on disk.
	Path string
	// Name is the name in the yEnc header and the subject.
	Name string
	// Drop lists 1-based part numbers that are named in the NZB but not
	// stored, so the server answers 430 for them.
	Drop map[int]bool
}

// PostOptions shape the articles and the NZB.
type PostOptions struct {
	// Title names the NZB file, Title.nzb, and its title meta.
	Title string
	// SubjectPrefix, when set, starts every subject, as posts that carry
	// the release name do.
	SubjectPrefix string
	// ArticleBytes is the payload per article before encoding.
	ArticleBytes int
	// LineLength is the yEnc line length.
	LineLength int
	// EscapeLeadingDot selects "=n" over NNTP dot-stuffing for a dot that
	// starts a line.
	EscapeLeadingDot bool
	Group            string
	Poster           string
	// Seed makes message-ids reproducible.
	Seed uint64
	// Date is the posting date in headers and the NZB.
	Date time.Time
}

// PostedFile describes one posted file.
type PostedFile struct {
	Name     string `json:"name"`
	Bytes    int64  `json:"bytes"`
	Articles int    `json:"articles"`
	// Dropped lists the parts the server does not have.
	Dropped []int `json:"dropped,omitempty"`
}

// Posted summarises a posting.
type Posted struct {
	NZB      string       `json:"nzb"`
	Files    []PostedFile `json:"files"`
	Articles int          `json:"articles"`
	Dropped  int          `json:"dropped"`
	// EncodedBytes is the sum of the NZB's segment sizes.
	EncodedBytes int64 `json:"encoded_bytes"`
}

type nzbSegment struct {
	Bytes  int    `xml:"bytes,attr"`
	Number int    `xml:"number,attr"`
	ID     string `xml:",chardata"`
}

type nzbFile struct {
	Poster   string       `xml:"poster,attr"`
	Date     int64        `xml:"date,attr"`
	Subject  string       `xml:"subject,attr"`
	Groups   []string     `xml:"groups>group"`
	Segments []nzbSegment `xml:"segments>segment"`
}

type nzbMeta struct {
	Type  string `xml:"type,attr"`
	Value string `xml:",chardata"`
}

type nzbDoc struct {
	XMLName xml.Name  `xml:"nzb"`
	XMLNS   string    `xml:"xmlns,attr"`
	Meta    []nzbMeta `xml:"head>meta"`
	Files   []nzbFile `xml:"file"`
}

const nzbHeader = xml.Header +
	`<!DOCTYPE nzb PUBLIC "-//newzBin//DTD NZB 1.1//EN" "http://www.newzbin.com/DTD/nzb/nzb-1.1.dtd">` + "\n"

// article is one encoded article on its way to the pack.
type article struct {
	id   string
	head []byte
	body encoded
	drop bool
}

// Post encodes files into an article store in dir and writes dir/Title.nzb.
func Post(dir string, files []PostFile, o PostOptions) (*Posted, error) {
	if o.ArticleBytes <= 0 || o.LineLength <= 0 {
		return nil, fmt.Errorf("article size %d and line length %d must be positive", o.ArticleBytes, o.LineLength)
	}

	w, err := articles.Create(dir)
	if err != nil {
		return nil, err
	}

	posted := &Posted{NZB: filepath.Join(dir, o.Title+".nzb")}
	doc := nzbDoc{XMLNS: "http://www.newzbin.com/DTD/2003/nzb", Meta: []nzbMeta{{Type: "title", Value: o.Title}}}

	for i, pf := range files {
		nf, summary, err := postFile(w, pf, i, len(files), o)
		if err != nil {
			return nil, fmt.Errorf("post %s: %w", pf.Name, err)
		}

		doc.Files = append(doc.Files, *nf)
		posted.Files = append(posted.Files, *summary)
		posted.Articles += summary.Articles
		posted.Dropped += len(summary.Dropped)

		for _, s := range nf.Segments {
			posted.EncodedBytes += int64(s.Bytes)
		}
	}

	if err := w.Close(); err != nil {
		return nil, err
	}

	if err := writeNZB(posted.NZB, &doc); err != nil {
		return nil, err
	}

	return posted, nil
}

func writeNZB(path string, doc *nzbDoc) error {
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create nzb: %w", err)
	}

	raw, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("encode nzb: %w", err)
	}

	// NZBs in the wild write quotes as &quot;.
	raw = bytes.ReplaceAll(raw, []byte("&#34;"), []byte("&quot;"))

	bw := bufio.NewWriter(f)
	_, _ = bw.WriteString(nzbHeader)
	_, _ = bw.Write(raw)
	_, _ = bw.WriteString("\n")

	if err := bw.Flush(); err != nil {
		_ = f.Close()
		return fmt.Errorf("write nzb: %w", err)
	}

	return f.Close()
}

// postFile encodes one file. Parts are encoded on every CPU and stored in
// order.
func postFile(w *articles.Writer, pf PostFile, index, count int, o PostOptions) (*nzbFile, *PostedFile, error) {
	f, err := os.Open(pf.Path)
	if err != nil {
		return nil, nil, err
	}

	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}

	size := fi.Size()
	if size == 0 {
		return nil, nil, fmt.Errorf("empty file")
	}

	total := int((size + int64(o.ArticleBytes) - 1) / int64(o.ArticleBytes))
	// The title is mixed in so two releases made with one seed never share
	// a message-id on a server that holds both.
	rng := rand.New(rand.NewPCG(o.Seed^nameHash(o.Title), uint64(index)+1))
	yo := yencOptions{LineLength: o.LineLength, EscapeLeadingDot: o.EscapeLeadingDot}

	subject := func(part int) string {
		s := fmt.Sprintf("[%0*d/%d] - \"%s\" yEnc (%d/%d)", digits(count), index+1, count, pf.Name, part, total)
		if o.SubjectPrefix != "" {
			s = o.SubjectPrefix + " " + s
		}

		return s
	}

	nf := &nzbFile{Poster: o.Poster, Date: o.Date.Unix(), Subject: subject(1), Groups: []string{o.Group}}
	summary := &PostedFile{Name: pf.Name, Bytes: size, Articles: total}

	// Message-ids come from one seeded stream, in part order, whatever
	// order the encoders finish in.
	ids := make([]string, total)
	for p := range ids {
		var raw [16]byte
		for i := 0; i < len(raw); i += 8 {
			v := rng.Uint64()
			for j := range 8 {
				raw[i+j] = byte(v >> (8 * j))
			}
		}

		ids[p] = hex.EncodeToString(raw[:]) + "@benchgen.invalid"
	}

	// A window of parts is encoded at once; results are stored in order.
	window := max(runtime.GOMAXPROCS(0), 1)
	out := make([]article, window)

	for first := 1; first <= total; first += window {
		n := min(window, total-first+1)

		var wg sync.WaitGroup

		errs := make([]error, n)

		for k := range n {
			wg.Go(func() {
				part := first + k
				begin := int64(part-1) * int64(o.ArticleBytes)
				buf := make([]byte, min(int64(o.ArticleBytes), size-begin))

				if _, err := f.ReadAt(buf, begin); err != nil && err != io.EOF {
					errs[k] = err
					return
				}

				body := encodeYEnc(pf.Name, size, begin+1, buf, part, total, yo)
				head := fmt.Appendf(nil,
					"Path: benchgen!not-for-mail\r\nFrom: %s\r\nNewsgroups: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s>\r\nX-Newsposter: benchgen\r\nBytes: %d\r\nLines: %d\r\n",
					o.Poster, o.Group, subject(part), o.Date.UTC().Format(time.RFC1123Z), ids[part-1], body.Bytes, body.Lines)

				out[k] = article{id: ids[part-1], head: head, body: body, drop: pf.Drop[part]}
			})
		}

		wg.Wait()

		for k := range n {
			if errs[k] != nil {
				return nil, nil, errs[k]
			}

			a := out[k]
			nf.Segments = append(nf.Segments, nzbSegment{Bytes: a.body.Bytes, Number: first + k, ID: a.id})

			if a.drop {
				summary.Dropped = append(summary.Dropped, first+k)
				continue
			}

			if err := w.Add(a.id, a.head, a.body.Wire); err != nil {
				return nil, nil, err
			}
		}
	}

	return nf, summary, nil
}

func digits(n int) int { return len(fmt.Sprint(n)) }

// nameHash is FNV-1a over name.
func nameHash(name string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))

	return h.Sum64()
}
