package gen

import (
	"bufio"
	"bytes"
	"io"
	"math/rand/v2"
	"net/textproto"
	"testing"

	"github.com/getnabbed/agent/internal/engine/usenet"
)

// unstuff reads an article body off the wire the way the agent's NNTP
// client does: through textproto's dot reader.
func unstuff(t *testing.T, wire []byte) []byte {
	t.Helper()

	r := textproto.NewReader(bufio.NewReader(bytes.NewReader(append(bytes.Clone(wire), ".\r\n"...))))

	out, err := io.ReadAll(r.DotReader())
	if err != nil {
		t.Fatalf("dot reader: %v", err)
	}

	return out
}

// checkWire checks the properties of the wire form that do not depend on
// a decoder.
func checkWire(t *testing.T, e encoded, lineLen int, escapeDot bool) {
	t.Helper()

	if !bytes.HasSuffix(e.Wire, []byte("\r\n")) {
		t.Fatalf("wire form does not end in CRLF")
	}

	lines := bytes.Split(bytes.TrimSuffix(e.Wire, []byte("\r\n")), []byte("\r\n"))
	if len(lines) != e.Lines {
		t.Fatalf("got Lines = %d, want %d", e.Lines, len(lines))
	}

	stuffed := 0

	for i, line := range lines {
		if bytes.ContainsAny(line, "\r\n\x00") {
			t.Fatalf("line %d holds a bare CR, LF or NUL", i)
		}

		if bytes.HasPrefix(line, []byte("=y")) {
			continue
		}

		if len(line) == 0 {
			t.Fatalf("line %d is empty", i)
		}

		if line[0] == '.' {
			if escapeDot {
				t.Fatalf("line %d starts with a dot although leading dots are escaped", i)
			}

			if len(line) < 2 || line[1] != '.' {
				t.Fatalf("line %d starts with a dot that is not stuffed", i)
			}

			stuffed++
			line = line[1:]
		}

		// An escape pair may run one past the line length.
		if len(line) > lineLen+1 {
			t.Fatalf("line %d is %d characters, line length is %d", i, len(line), lineLen)
		}

		if first := line[0]; first == ' ' || first == '\t' {
			t.Fatalf("line %d starts with unescaped white space", i)
		}

		if last := line[len(line)-1]; (last == ' ' || last == '\t') && (len(line) < 2 || line[len(line)-2] != '=') {
			t.Fatalf("line %d ends with unescaped white space", i)
		}
	}

	if e.Bytes != len(e.Wire)-stuffed {
		t.Fatalf("got Bytes = %d, want %d (wire %d less %d stuffed dots)", e.Bytes, len(e.Wire)-stuffed, len(e.Wire), stuffed)
	}
}

// TestEncodeYEncDecodesWithAgentDecoder encodes generated parts in every
// shape the generator uses and decodes them with the agent's own decoder.
func TestEncodeYEncDecodesWithAgentDecoder(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))

	// Bytes that encode to the characters with special rules: NUL, TAB,
	// LF, CR, SPACE, '.', '='.
	special := []byte{256 - 42, 9 + 256 - 42, 10 + 256 - 42, 13 + 256 - 42, 32 + 256 - 42, '.' - 42, '=' - 42}

	for i := range 3000 {
		size := 1 + rng.IntN(5000)
		data := make([]byte, size)

		for j := range data {
			if rng.IntN(3) == 0 {
				data[j] = special[rng.IntN(len(special))]
			} else {
				data[j] = byte(rng.UintN(256))
			}
		}

		lineLen := []int{128, 1, 2, 3, 64, 255, 997}[rng.IntN(7)]
		escapeDot := rng.IntN(2) == 0
		total := 1 + rng.IntN(3)
		part := 1 + rng.IntN(total)
		begin := int64(1)
		fileSize := int64(size)

		if total > 1 {
			begin = int64(part-1)*int64(size) + 1
			fileSize = int64(total) * int64(size)
		}

		e := encodeYEnc("some file.bin", fileSize, begin, data, part, total, yencOptions{LineLength: lineLen, EscapeLeadingDot: escapeDot})
		checkWire(t, e, lineLen, escapeDot)

		p, err := usenet.DecodeYEnc(bytes.NewReader(unstuff(t, e.Wire)))
		if err != nil {
			t.Fatalf("case %d (size %d, line %d, part %d/%d): decode: %v", i, size, lineLen, part, total, err)
		}

		if !bytes.Equal(p.Data, data) {
			t.Fatalf("case %d (size %d, line %d): decoded data differs from the input", i, size, lineLen)
		}

		if p.Name != "some file.bin" || p.FileSize != fileSize || p.Begin != begin || p.End != begin+int64(size)-1 {
			t.Fatalf("case %d: got name %q size %d range %d-%d, want %q %d %d-%d",
				i, p.Name, p.FileSize, p.Begin, p.End, "some file.bin", fileSize, begin, begin+int64(size)-1)
		}
	}
}

// TestEncodeYEncMatchesAgentEncoder compares the generator's encoder with
// the agent's test encoder where their rules agree: no white space or dot
// at a line edge.
func TestEncodeYEncMatchesAgentEncoder(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))

	for range 200 {
		data := make([]byte, 1+rng.IntN(4000))
		for j := range data {
			// Avoid bytes that encode to TAB, SPACE or '.', which the two
			// encoders treat differently at line edges.
			for {
				data[j] = byte(rng.UintN(256))
				if e := data[j] + 42; e != '\t' && e != ' ' && e != '.' {
					break
				}
			}
		}

		got := encodeYEnc("f.bin", 3*int64(len(data)), int64(len(data))+1, data, 2, 3, yencOptions{LineLength: 128}).Wire
		want := usenet.EncodeYEnc("f.bin", 3*int64(len(data)), int64(len(data))+1, data, 2, 3)

		if !bytes.Equal(got, want) {
			t.Fatalf("encoders disagree on %d bytes of input", len(data))
		}
	}
}

func BenchmarkEncodeYEnc(b *testing.B) {
	data := make([]byte, 716800)
	rng := rand.NewChaCha8([32]byte{1})
	_, _ = rng.Read(data)

	b.SetBytes(int64(len(data)))

	for b.Loop() {
		encodeYEnc("f.bin", 1<<30, 1, data, 1, 1498, yencOptions{LineLength: 128})
	}
}
