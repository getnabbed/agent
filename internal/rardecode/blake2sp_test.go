package rardecode

import (
	"bytes"
	"encoding/hex"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/blake2s"
)

// blake2spInput is the input of the vectors below: byte i is 7i+3.
func blake2spInput(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(i*7 + 3)
	}

	return out
}

// TestBlake2spVectors checks digests worked out with another
// implementation: Python's hashlib.blake2s, which is the reference code,
// given the tree parameters of the eight leaves and the root, block j of
// the input going to leaf j mod 8. The empty input's digest is also the
// first of the reference test vectors for BLAKE2sp.
func TestBlake2spVectors(t *testing.T) {
	for n, want := range map[int]string{
		0:     "dd0e891776933f43c7d032b08a917e25741f8aa9a12c12e1cac8801500f2ca4f",
		1:     "456da349adc8eaa1ee5fd8397d9c181c21a8e9173ad90f22613fd34e1d576d44",
		63:    "fe713f6ccd82f0c81ccd7a7d0c8ef83c631e2e394217859d4af5025202923578",
		64:    "e375bba69fb1c84c7f202f06e71090695f81786b7413da0cd0126e15a0f80181",
		65:    "11a6af420901450dd27b0babec0c484c4f7710330040136a17e79df6c54106ae",
		511:   "63a8cc6d628b88d471d4f81035b367f62b8a14dbf55bd9cca0d945dae8e226cf",
		512:   "201135254f94f0cf5307da6ae28daf819258fd08df8249684ffbbded6c23e0e5",
		513:   "4524c7cfa3a7cde180691ba1a3c0d4b9fc20ced214f27e65f5c76dbb0ff44c91",
		1000:  "f970123bbbae325434ca917f79d3724ce95d1074f8ce94c9038a70ab68dd419d",
		4096:  "3f24ed36a1ecaa90c53a5e2568dfb42198cc5d852cd1fe5210f64b3d36989483",
		65537: "287dfe33f3f570519918cbf6f501afac9ec0ec966dc33d902daeee7dd74ff412",
	} {
		h := newBlake2sp()
		_, _ = h.Write(blake2spInput(n))

		if got := hex.EncodeToString(h.Sum(nil)); got != want {
			t.Errorf("%d bytes: got %s, want %s", n, got, want)
		}
	}
}

// TestBlake2sNode checks the compression function and the handling of
// the last block against golang.org/x/crypto/blake2s: a node with a
// fanout and a depth of one is plain BLAKE2s.
func TestBlake2sNode(t *testing.T) {
	rng := rand.New(rand.NewPCG(2, 7))

	for range 2000 {
		data := make([]byte, rng.IntN(700))
		for i := range data {
			data[i] = byte(rng.Uint32())
		}

		var s blake2sNode

		s.init(1, 1, 0, 0, 0, false)

		for rest := data; len(rest) > 0; {
			k := 1 + rng.IntN(len(rest))
			s.write(rest[:k])
			rest = rest[k:]
		}

		if got, want := s.sum(), blake2s.Sum256(data); got != want {
			t.Fatalf("%d bytes: got %x, want %x", len(data), got, want)
		}
	}
}

// TestBlake2spWrites checks that the digest does not depend on how the
// input is cut into writes, and that Sum leaves the hash usable.
func TestBlake2spWrites(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 7))

	for range 300 {
		data := make([]byte, rng.IntN(5000))
		for i := range data {
			data[i] = byte(rng.Uint32())
		}

		whole := newBlake2sp()
		_, _ = whole.Write(data)
		want := whole.Sum(nil)

		parts := newBlake2sp()

		for rest := data; len(rest) > 0; {
			k := 1 + rng.IntN(min(len(rest), 1+rng.IntN(600)))
			_, _ = parts.Write(rest[:k])
			rest = rest[k:]

			// A digest taken on the way changes nothing.
			_ = parts.Sum(nil)
		}

		if got := parts.Sum(nil); !bytes.Equal(got, want) {
			t.Fatalf("%d bytes in parts: got %x, want %x", len(data), got, want)
		}

		parts.Reset()
		_, _ = parts.Write(data)

		if got := parts.Sum(nil); !bytes.Equal(got, want) {
			t.Fatalf("%d bytes after Reset: got %x, want %x", len(data), got, want)
		}
	}
}

func BenchmarkBlake2sp(b *testing.B) {
	data := blake2spInput(1 << 20)
	h := newBlake2sp()

	b.SetBytes(int64(len(data)))

	for b.Loop() {
		h.Reset()
		_, _ = h.Write(data)
		_ = h.Sum(nil)
	}
}

// blake2Sets are the committed sets whose files have a BLAKE2sp hash and
// no CRC32, and whether their data is stored, so that only the hash can
// tell a changed byte.
var blake2Sets = map[string]bool{
	"r5-blake2":           false,
	"r5-blake2-stored":    true,
	"r5-blake2-volumes":   true,
	"r5-blake2-encrypted": false,
}

// TestBlake2Checked changes one byte of file data in copies of the sets
// with BLAKE2sp hashes. The set must then fail to read, as it does for
// unrar (asked when installed), and with ErrBadFileChecksum where the
// data is stored. Upstream reads such a stored file without complaint,
// and so does this package when it passes over the hash as upstream
// does: that is the difference this test is for.
func TestBlake2Checked(t *testing.T) {
	unrar, _ := exec.LookPath("unrar")

	for name, stored := range blake2Sets {
		w := readWant(t, filepath.Join("testdata", "sets", name))
		pass := password(w.Args)

		volumes, err := filepath.Glob(filepath.Join("testdata", "sets", name, "*.rar"))
		if err != nil || len(volumes) == 0 {
			t.Fatalf("%s: %d volumes: %v", name, len(volumes), err)
		}

		for _, volume := range volumes {
			base := filepath.Base(volume)

			info, err := os.Stat(volume)
			if err != nil {
				t.Fatal(err)
			}

			// Volumes of a few hundred bytes hold the end of the file and
			// headers; the middle of a larger one is file data.
			if info.Size() < 1000 {
				continue
			}

			t.Run(name+"/"+base, func(t *testing.T) {
				dir := copySet(t, name)
				first := firstVolume(t, dir)
				open := func(im impl) (*archive, error) { return im.open(first, pass) }

				if got := same(t, ownImpls, open, 1<<30); got.failed() {
					t.Fatalf("the set as it is: %v", got)
				}

				data, err := os.ReadFile(filepath.Join(dir, base))
				if err != nil {
					t.Fatal(err)
				}

				data[len(data)/2] ^= 0x10

				if err := os.WriteFile(filepath.Join(dir, base), data, 0o600); err != nil {
					t.Fatal(err)
				}

				got := same(t, ownImpls, open, 1<<30)
				if !got.failed() {
					t.Fatalf("read a set with a changed byte without an error: %v", got)
				}

				theirs := same(t, upstreamImpls, open, 1<<30)

				if stored {
					if !got.failsWith(ErrBadFileChecksum.Error()) {
						t.Fatalf("got %v, want it to end with ErrBadFileChecksum", got)
					}

					if theirs.failed() {
						t.Fatalf("upstream is to read the changed set without complaint, and does this: %v", theirs)
					}
				}

				if unrar == "" {
					return
				}

				p := "-p-"
				if pass != "" {
					p = "-p" + pass
				}

				if err := exec.Command(unrar, "t", "-inul", p, first).Run(); err == nil {
					t.Fatal("unrar tests the changed set without complaint")
				}
			})
		}
	}
}
