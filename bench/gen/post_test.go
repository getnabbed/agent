package gen

import (
	"bytes"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/getnabbed/agent/bench/articles"
	"github.com/getnabbed/agent/internal/engine/usenet"
)

// testFiles writes files of awkward sizes around the article size and
// returns them with their contents.
func testFiles(t *testing.T, dir string, articleBytes int) ([]PostFile, map[string][]byte) {
	t.Helper()

	rng := rand.NewChaCha8([32]byte{7})
	contents := map[string][]byte{}

	var files []PostFile

	for name, size := range map[string]int{
		"one byte.bin":      1,
		"exact.part01.rar":  articleBytes,
		"plus one.bin":      articleBytes + 1,
		"several.part02.r":  3*articleBytes + articleBytes/2,
		"set.par2":          200,
		"set.vol00+01.par2": 2 * articleBytes,
	} {
		data := make([]byte, size)
		_, _ = rng.Read(data)

		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}

		contents[name] = data
		files = append(files, PostFile{Path: path, Name: name})
	}

	return files, contents
}

// TestPostRoundTrip posts files, reads the NZB with the agent's parser and
// decodes every stored article with the agent's decoder.
func TestPostRoundTrip(t *testing.T) {
	const articleBytes = 10_000

	src, dir := t.TempDir(), t.TempDir()
	files, contents := testFiles(t, src, articleBytes)

	// Withhold one article of the largest file.
	for i := range files {
		if files[i].Name == "several.part02.r" {
			files[i].Drop = map[int]bool{2: true}
		}
	}

	posted, err := Post(dir, files, PostOptions{
		Title: "round trip", SubjectPrefix: "round trip", ArticleBytes: articleBytes, LineLength: 128,
		Group: groupName, Poster: posterName, Seed: 5, Date: postDate,
	})
	if err != nil {
		t.Fatal(err)
	}

	if posted.Dropped != 1 {
		t.Fatalf("got %d dropped articles, want 1", posted.Dropped)
	}

	f, err := os.Open(posted.NZB)
	if err != nil {
		t.Fatal(err)
	}

	nzb, err := usenet.ParseNZB(f)
	_ = f.Close()

	if err != nil {
		t.Fatalf("the agent cannot parse the NZB: %v", err)
	}

	if nzb.Meta["title"] != "round trip" || len(nzb.Files) != len(files) {
		t.Fatalf("got title %q and %d files, want %q and %d", nzb.Meta["title"], len(nzb.Files), "round trip", len(files))
	}

	store, err := articles.Open(dir)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = store.Close() }()

	if store.Len() != posted.Articles-1 {
		t.Fatalf("store holds %d articles, want %d", store.Len(), posted.Articles-1)
	}

	seen := map[string]bool{}

	for i, nf := range nzb.Files {
		want, ok := contents[nf.Name]
		if !ok {
			t.Fatalf("NZB file %d is named %q, which was not posted", i, nf.Name)
		}

		if len(nf.Groups) != 1 || nf.Groups[0] != groupName {
			t.Fatalf("got groups %v, want [%s]", nf.Groups, groupName)
		}

		if parts := (len(want) + articleBytes - 1) / articleBytes; len(nf.Segments) != parts {
			t.Fatalf("%s: got %d segments, want %d", nf.Name, len(nf.Segments), parts)
		}

		got := make([]byte, len(want))

		for _, seg := range nf.Segments {
			if seen[seg.MessageID] {
				t.Fatalf("message-id %s is used twice", seg.MessageID)
			}

			seen[seg.MessageID] = true

			a, ok := store.Lookup(seg.MessageID)
			if nf.Name == "several.part02.r" && seg.Number == 2 {
				if ok {
					t.Fatalf("withheld article %s is in the store", seg.MessageID)
				}

				copy(got[articleBytes:], want[articleBytes:2*articleBytes])

				continue
			}

			if !ok {
				t.Fatalf("%s segment %d is not in the store", nf.Name, seg.Number)
			}

			if !bytes.HasSuffix(a.Body, []byte("\r\n.\r\n")) || !bytes.HasSuffix(a.Full, a.Body) || !bytes.HasPrefix(a.Full, a.Head) {
				t.Fatalf("%s segment %d: stored parts do not line up", nf.Name, seg.Number)
			}

			if !bytes.Contains(a.Head, []byte("Message-ID: <"+seg.MessageID+">\r\n")) || !bytes.Contains(a.Head, []byte("Subject: round trip [")) {
				t.Fatalf("%s segment %d: headers lack the message-id or subject:\n%s", nf.Name, seg.Number, a.Head)
			}

			// The NZB counts the body as posted: CRLF line ends, before
			// the transport doubled any leading dot.
			wire := bytes.TrimSuffix(a.Body, []byte(".\r\n"))
			stuffed := bytes.Count(wire, []byte("\r\n..")) // a body never starts with a dot: =ybegin comes first

			if int64(len(wire)-stuffed) != seg.Bytes {
				t.Fatalf("%s segment %d: NZB says %d bytes, the body is %d", nf.Name, seg.Number, seg.Bytes, len(wire)-stuffed)
			}

			body := unstuff(t, wire)

			p, err := usenet.DecodeYEnc(bytes.NewReader(body))
			if err != nil {
				t.Fatalf("%s segment %d: %v", nf.Name, seg.Number, err)
			}

			if p.Name != nf.Name || p.FileSize != int64(len(want)) {
				t.Fatalf("%s segment %d: yEnc header says %q, %d bytes", nf.Name, seg.Number, p.Name, p.FileSize)
			}

			copy(got[p.Begin-1:], p.Data)
		}

		if !bytes.Equal(got, want) {
			t.Fatalf("%s does not decode to what was posted", nf.Name)
		}
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"1GiB": 1 << 30, "100MiB": 100 << 20, "1.5MiB": 3 << 19, "700MB": 700e6, "4096": 4096, "10B": 10} {
		got, err := ParseSize(in)
		if err != nil || got != want {
			t.Fatalf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}

	for _, in := range []string{"", "abc", "-1", "0", "1TB"} {
		if got, err := ParseSize(in); err == nil {
			t.Fatalf("ParseSize(%q) = %d, want an error", in, got)
		}
	}
}
