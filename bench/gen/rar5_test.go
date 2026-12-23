package gen

import (
	"bytes"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/nwaples/rardecode/v2"

	"github.com/getnabbed/agent/internal/postproc/rarmap"
)

// rarCase is a payload size and a volume size that between them cover a
// single volume, a last volume of one byte, an exact fit, and more than
// 127 volumes, where the volume number takes two bytes.
type rarCase struct {
	name          string
	size, volume  int64
	wantVolumes   int
	lastDataBytes int64
}

func rarCases() []rarCase {
	// What a first and a later volume of 100,000 bytes hold of a file of
	// about twice that.
	const volume = 100_000

	first := volume - rar5Vol{}.overhead("c.mkv", 2*volume, volume)
	later := volume - rar5Vol{index: 1}.overhead("c.mkv", 2*volume, volume)

	return []rarCase{
		{name: "one volume", size: 1000, volume: volume, wantVolumes: 1, lastDataBytes: 1000},
		{name: "exact fit", size: first + later, volume: volume, wantVolumes: 2, lastDataBytes: later},
		{name: "one byte over", size: first + later + 1, volume: volume, wantVolumes: 3, lastDataBytes: 1},
		{name: "many volumes", size: 1_500_000, volume: 10_000, wantVolumes: 151},
		{name: "odd sizes", size: 3_333_333, volume: 716_801, wantVolumes: 5},
	}
}

// writeSet makes the payload and its volumes in a new directory.
func writeSet(t *testing.T, c rarCase) (payload []byte, vols []string) {
	t.Helper()

	dir := t.TempDir()
	payload = make([]byte, c.size)
	_, _ = rand.NewChaCha8([32]byte{byte(c.size)}).Read(payload)

	src := filepath.Join(dir, "c.mkv")
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	vols, err := writeRAR5(dir, "set", src, c.volume, uint32(postDate.Unix()))
	if err != nil {
		t.Fatal(err)
	}

	if len(vols) != c.wantVolumes {
		t.Fatalf("got %d volumes, want %d", len(vols), c.wantVolumes)
	}

	for i, v := range vols {
		fi, err := os.Stat(v)
		if err != nil {
			t.Fatal(err)
		}

		if fi.Size() > c.volume || i < len(vols)-1 && fi.Size() < c.volume-1 {
			t.Fatalf("volume %d is %d bytes, want %d", i, fi.Size(), c.volume)
		}
	}

	return payload, vols
}

// TestRAR5ReadByRardecode unpacks the built-in writer's volumes with the
// library the agent extracts with, which checks every part's checksum and
// the file's.
func TestRAR5ReadByRardecode(t *testing.T) {
	for _, c := range rarCases() {
		t.Run(c.name, func(t *testing.T) {
			payload, vols := writeSet(t, c)

			r, err := rardecode.OpenReader(vols[0])
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _ = r.Close() }()

			h, err := r.Next()
			if err != nil {
				t.Fatal(err)
			}

			if h.Name != "c.mkv" || h.UnPackedSize != c.size || h.IsDir {
				t.Fatalf("got entry %q of %d bytes, want c.mkv of %d", h.Name, h.UnPackedSize, c.size)
			}

			if !h.ModificationTime.Equal(postDate) {
				t.Fatalf("got modification time %v, want %v", h.ModificationTime, postDate)
			}

			got, err := io.ReadAll(r)
			if err != nil {
				t.Fatalf("read entry: %v", err)
			}

			if !bytes.Equal(got, payload) {
				t.Fatalf("got %d bytes that differ from the %d packed", len(got), len(payload))
			}

			if _, err := r.Next(); err != io.EOF { //nolint:errorlint // rardecode returns io.EOF itself
				t.Fatalf("got %v after the only entry, want io.EOF", err)
			}

			if n := len(r.Volumes()); n != c.wantVolumes {
				t.Fatalf("rardecode read %d volumes, want %d", n, c.wantVolumes)
			}
		})
	}
}

// TestRAR5MappedByRarmap gives the volumes to the agent's own parser, in
// a shuffled order as articles arrive, and checks the layout it resolves:
// every byte of the file placed once, in order, with the checksums the
// volumes carry.
func TestRAR5MappedByRarmap(t *testing.T) {
	for _, c := range rarCases() {
		t.Run(c.name, func(t *testing.T) {
			payload, vols := writeSet(t, c)
			layout := rarmap.NewLayout()
			raw := make([][]byte, len(vols))

			for _, i := range rand.New(rand.NewPCG(1, uint64(c.size))).Perm(len(vols)) {
				var err error
				if raw[i], err = os.ReadFile(vols[i]); err != nil {
					t.Fatal(err)
				}

				v, err := rarmap.Parse(bytes.NewReader(raw[i]), int64(len(raw[i])))
				if err != nil {
					t.Fatalf("volume %d: %v", i, err)
				}

				if !v.Eligible() || v.Number != i || !v.Multi || v.Last != (i == len(vols)-1) {
					t.Fatalf("volume %d: eligible %v (%v), number %d, multi %v, last %v", i, v.Eligible(), v.Reason(), v.Number, v.Multi, v.Last)
				}

				if err := layout.Add(v); err != nil {
					t.Fatalf("add volume %d: %v", i, err)
				}
			}

			m, err := layout.Resolve()
			if err != nil {
				t.Fatal(err)
			}

			if len(m.Files) != 1 {
				t.Fatalf("got %d files, want 1", len(m.Files))
			}

			f := m.Files[0]
			if f.Name != "c.mkv" || f.Size != c.size || !f.Complete || !f.HasCRC32 || f.CRC32 != crc32.ChecksumIEEE(payload) {
				t.Fatalf("got file %q size %d complete %v crc %08x, want c.mkv size %d crc %08x",
					f.Name, f.Size, f.Complete, f.CRC32, c.size, crc32.ChecksumIEEE(payload))
			}

			var at int64

			for i, e := range f.Extents {
				part := raw[e.Volume][e.VolOff : e.VolOff+e.Len]

				if e.Volume != i || e.FileOff != at || !bytes.Equal(part, payload[at:at+e.Len]) {
					t.Fatalf("extent %d: volume %d, file offset %d, want volume %d, offset %d, and the file's bytes", i, e.Volume, e.FileOff, i, at)
				}

				if last := i == len(f.Extents)-1; !last && (!e.HasCRC32 || e.CRC32 != crc32.ChecksumIEEE(part)) {
					t.Fatalf("extent %d: checksum %08x (present %v), want %08x", i, e.CRC32, e.HasCRC32, crc32.ChecksumIEEE(part))
				}

				at += e.Len
			}

			if at != c.size {
				t.Fatalf("extents cover %d bytes, want %d", at, c.size)
			}

			if c.lastDataBytes > 0 && f.Extents[len(f.Extents)-1].Len != c.lastDataBytes {
				t.Fatalf("last volume holds %d bytes, want %d", f.Extents[len(f.Extents)-1].Len, c.lastDataBytes)
			}
		})
	}
}

// TestRAR5AcceptedByUnrar has RARLAB's unrar test the volumes and unpack
// them. It runs where unrar is installed.
func TestRAR5AcceptedByUnrar(t *testing.T) {
	unrar, err := exec.LookPath("unrar")
	if err != nil {
		t.Skip("unrar is not installed")
	}

	for _, c := range rarCases() {
		t.Run(c.name, func(t *testing.T) {
			payload, vols := writeSet(t, c)

			if out, err := exec.Command(unrar, "t", "-idq", vols[0]).CombinedOutput(); err != nil {
				t.Fatalf("unrar t: %v: %s", err, out)
			}

			dest := t.TempDir()
			if out, err := exec.Command(unrar, "x", "-idq", "-y", vols[0], dest+string(os.PathSeparator)).CombinedOutput(); err != nil {
				t.Fatalf("unrar x: %v: %s", err, out)
			}

			got, err := os.ReadFile(filepath.Join(dest, "c.mkv"))
			if err != nil {
				t.Fatal(err)
			}

			if !bytes.Equal(got, payload) {
				t.Fatalf("unrar unpacked %d bytes that differ from the %d packed", len(got), len(payload))
			}

			fi, err := os.Stat(filepath.Join(dest, "c.mkv"))
			if err != nil {
				t.Fatal(err)
			}

			if !fi.ModTime().Equal(postDate) {
				t.Fatalf("unrar restored modification time %v, want %v", fi.ModTime(), postDate)
			}
		})
	}
}

// TestRAR5DamageIsNoticed flips one byte of the data in a middle volume:
// the part's checksum must then fail for every reader.
func TestRAR5DamageIsNoticed(t *testing.T) {
	c := rarCases()[4]
	_, vols := writeSet(t, c)

	raw, err := os.ReadFile(vols[2])
	if err != nil {
		t.Fatal(err)
	}

	raw[len(raw)/2] ^= 1
	if err := os.WriteFile(vols[2], raw, 0o644); err != nil {
		t.Fatal(err)
	}

	r, err := rardecode.OpenReader(vols[0])
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = r.Close() }()

	if _, err := r.Next(); err != nil {
		t.Fatal(err)
	}

	if _, err := io.Copy(io.Discard, r); err == nil {
		t.Fatal("rardecode read a damaged volume without an error")
	}

	if unrar, err := exec.LookPath("unrar"); err == nil {
		if out, err := exec.Command(unrar, "t", "-idq", vols[0]).CombinedOutput(); err == nil {
			t.Fatalf("unrar t passed a damaged volume: %s", out)
		}
	}
}
