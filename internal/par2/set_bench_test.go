package par2

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // PAR2 is defined in terms of MD5.
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestBenchSet times this package on a recovery set on disk, for comparison
// with par2cmdline on the same files. It runs only when PAR2_BENCH_DIR names
// a directory holding one set's .par2 files and data; PAR2_BENCH_OP is
// "verify" (the default) or "repair", which verifies and then repairs in
// place as `par2 repair` does. PAR2_BENCH_KERNEL picks a kernel by name and
// PAR2_BENCH_WORKERS the number of goroutines.
func TestBenchSet(t *testing.T) {
	dir := os.Getenv("PAR2_BENCH_DIR")
	if dir == "" {
		t.Skip("PAR2_BENCH_DIR is not set")
	}

	if name := os.Getenv("PAR2_BENCH_KERNEL"); name != "" {
		for _, k := range kernels {
			if k.name == name {
				useKernel(t, k)
			}
		}

		if active.name != name {
			t.Fatalf("got no kernel called %q on this CPU", name)
		}
	}

	workers := 0
	if w := os.Getenv("PAR2_BENCH_WORKERS"); w != "" {
		for _, c := range w {
			workers = workers*10 + int(c-'0')
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	p := NewParser()

	var names []string

	for _, e := range entries {
		if !strings.HasSuffix(strings.ToLower(e.Name()), ".par2") {
			names = append(names, e.Name())
			continue
		}

		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}

		err = p.ReadFile(e.Name(), f)
		_ = f.Close()

		if err != nil {
			t.Fatal(err)
		}
	}

	set, err := p.Set()
	if err != nil {
		t.Fatal(err)
	}

	parsed := time.Now()

	rep, err := Verify(context.Background(), os.DirFS(dir), set, names, VerifyOptions{Target: byName, Workers: workers})
	if err != nil {
		t.Fatal(err)
	}

	verified := time.Now()

	t.Logf("kernel %s: %d files, %d-byte slices, %d recovery slices; parse %.3fs, verify %.3fs, %d slices to rebuild",
		active.name, len(set.Files), set.SliceSize, len(set.Recovery),
		parsed.Sub(start).Seconds(), verified.Sub(parsed).Seconds(), rep.Needed)

	if os.Getenv("PAR2_BENCH_OP") != "repair" {
		if !rep.Complete() {
			t.Fatalf("got %d slices to rebuild, want a complete set", rep.Needed)
		}

		return
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = root.Close() }()

	if err := Repair(context.Background(), root, set, rep, RepairOptions{Target: byName, Workers: workers}); err != nil {
		t.Fatal(err)
	}

	t.Logf("repair %.3fs, total %.3fs", time.Since(verified).Seconds(), time.Since(start).Seconds())
}

// TestBenchShape times Verify and Repair on a set generated to a shape,
// without a network or par2cmdline. PAR2_BENCH_SHAPE is
// "slices:sliceSize:fileSize:lost"; "5990:716800:104857600:120" is a 4 GiB
// release in 100 MiB volumes that lost 120 articles. The set is written to
// the test's temporary directory (TMPDIR), 8% of recovery data and all, and
// removed afterwards. PAR2_BENCH_RUNS repeats the damage and the repair;
// PAR2_BENCH_KERNEL, PAR2_BENCH_WORKERS and PAR2_BENCH_MEMORY (bytes) are
// passed on.
//
// The recovery slices come from the package's own combiner, so this is a
// benchmark and a check that repair inverts it, not a proof against the
// reference; the tests in synthetic_test.go are that.
func TestBenchShape(t *testing.T) {
	shape := os.Getenv("PAR2_BENCH_SHAPE")
	if shape == "" {
		t.Skip("PAR2_BENCH_SHAPE is not set")
	}

	var count, lost int

	var sliceSize, fileSize int64

	if _, err := fmt.Sscanf(shape, "%d:%d:%d:%d", &count, &sliceSize, &fileSize, &lost); err != nil {
		t.Fatalf("PAR2_BENCH_SHAPE %q: %v", shape, err)
	}

	if name := os.Getenv("PAR2_BENCH_KERNEL"); name != "" {
		for _, k := range kernels {
			if k.name == name {
				useKernel(t, k)
			}
		}

		if active.name != name {
			t.Fatalf("got no kernel called %q on this CPU", name)
		}
	}

	env := func(name string, or int) int {
		if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
			return v
		}

		return or
	}

	workers, runs, memory := env("PAR2_BENCH_WORKERS", 0), env("PAR2_BENCH_RUNS", 1), env("PAR2_BENCH_MEMORY", 0)
	dir := t.TempDir()
	ctx := context.Background()
	rng := rand.New(rand.NewPCG(11, 12))

	// The data files, with the packets that describe them.
	var (
		names []string
		ids   []ID
		descs [][]byte
		ifscs [][]byte
		data  = make([]byte, fileSize)
		main  = binary.LittleEndian.AppendUint64(nil, uint64(sliceSize))
	)

	perFile := int((fileSize + sliceSize - 1) / sliceSize)
	main = binary.LittleEndian.AppendUint32(main, uint32((count+perFile-1)/perFile))

	for left := count; left > 0; left -= perFile {
		name := fmt.Sprintf("volume%03d.bin", len(names))
		// A last file with fewer slices also ends inside its last slice.
		data = data[:min(fileSize, int64(left)*sliceSize-sliceSize/3)]

		fill(rng, data[:min(len(data), 1<<20)])
		for done := 1 << 20; done < len(data); done *= 2 {
			copy(data[done:], data[:done])
		}

		// Every slice differs, though the bytes repeat.
		for off := 0; off < len(data); off += 4096 {
			binary.LittleEndian.PutUint64(data[off:], rng.Uint64())
		}

		write(t, dir, name, data)

		h16k := md5.Sum(data[:min(len(data), hash16k)]) //nolint:gosec // see import
		whole := md5.Sum(data)                          //nolint:gosec // see import
		size := binary.LittleEndian.AppendUint64(nil, uint64(len(data)))
		id := ID(md5.Sum(slicesConcat(h16k[:], size, []byte(name)))) //nolint:gosec // see import
		ifsc := bytes.Clone(id[:])
		block := make([]byte, sliceSize)

		for off := int64(0); off < int64(len(data)); off += sliceSize {
			clear(block)
			copy(block, data[off:])

			sum := md5.Sum(block) //nolint:gosec // see import
			ifsc = append(ifsc, sum[:]...)
			ifsc = binary.LittleEndian.AppendUint32(ifsc, crc32.ChecksumIEEE(block))
		}

		padded := []byte(name)
		for len(padded)%4 != 0 {
			padded = append(padded, 0)
		}

		names = append(names, name)
		ids = append(ids, id)
		descs = append(descs, slicesConcat(id[:], whole[:], h16k[:], size, padded))
		ifscs = append(ifscs, ifsc)
	}

	slices.SortFunc(ids, func(a, b ID) int { return bytes.Compare(a[:], b[:]) })

	for _, id := range ids {
		main = append(main, id[:]...)
	}

	setID := ID(md5.Sum(main)) //nolint:gosec // see import
	index := packet(setID, typeMain, main)

	for i := range descs {
		index = append(index, packet(setID, typeFileDesc, descs[i])...)
		index = append(index, packet(setID, typeIFSC, ifscs[i])...)
	}

	write(t, dir, "set.par2", index)

	p := NewParser()
	if err := p.Read(bytes.NewReader(index)); err != nil {
		t.Fatal(err)
	}

	set, err := p.Set()
	if err != nil {
		t.Fatal(err)
	}

	// The recovery slices: exponents 0 and up, every input slice into each.
	recovery := lost + lost/8 + 1
	comb := &combiner{k: active, workers: defaultWorkers(), table: tableSize(active, perFile, recovery)}
	acc := &grid{data: make([]byte, int64(recovery)*sliceSize), rows: recovery, width: int(sliceSize), tile: tileSize(active, recovery)}
	g := gf()
	global := 0

	for _, f := range set.Files {
		content, err := os.ReadFile(filepath.Join(dir, f.Name))
		if err != nil {
			t.Fatal(err)
		}

		n := f.SliceCount(sliceSize)
		content = append(content, make([]byte, int64(n)*sliceSize-int64(len(content)))...)
		ins := make([][]byte, n)

		for i := range ins {
			ins[i] = content[int64(i)*sliceSize:][:sliceSize]
		}

		coef := make([]uint16, 0, recovery*n)
		for e := range recovery {
			for i := range n {
				coef = append(coef, g.coefficient(global+i, uint32(e)))
			}
		}

		if err := comb.combine(ctx, acc, source{bufs: ins}, coef, false); err != nil {
			t.Fatal(err)
		}

		global += n
	}

	out := buffers(recovery, sliceSize)
	if err := comb.unload(ctx, acc, out); err != nil {
		t.Fatal(err)
	}

	volume, err := os.Create(filepath.Join(dir, "set.vol.par2"))
	if err != nil {
		t.Fatal(err)
	}

	for e, b := range out {
		body := binary.LittleEndian.AppendUint32(make([]byte, 0, 4+len(b)), uint32(e))

		if _, err := volume.Write(packet(setID, typeRecv, append(body, b...))); err != nil {
			t.Fatal(err)
		}
	}

	if err := volume.Close(); err != nil {
		t.Fatal(err)
	}

	acc, out, comb, data = nil, nil, nil, nil

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = root.Close() }()

	for run := range runs {
		// Lose whole slices, as missing articles do: zeros where they were.
		type at struct {
			file  *File
			index int
		}

		var all []at

		for _, f := range set.Files {
			for i := range f.SliceCount(sliceSize) {
				all = append(all, at{f, i})
			}
		}

		rng.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })

		for _, a := range all[:lost] {
			f, err := os.OpenFile(filepath.Join(dir, a.file.Name), os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}

			off := int64(a.index) * sliceSize
			_, err = f.WriteAt(make([]byte, min(sliceSize, a.file.Size-off)), off)
			_ = f.Close()

			if err != nil {
				t.Fatal(err)
			}
		}

		p := NewParser()

		for _, name := range []string{"set.par2", "set.vol.par2"} {
			f, err := os.Open(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}

			err = p.ReadFile(name, f)
			_ = f.Close()

			if err != nil {
				t.Fatal(err)
			}
		}

		set, err := p.Set()
		if err != nil {
			t.Fatal(err)
		}

		runtime.GC()

		start := time.Now()

		rep, err := Verify(ctx, os.DirFS(dir), set, names, VerifyOptions{Target: byName, Workers: workers})
		if err != nil {
			t.Fatal(err)
		}

		if rep.Needed != lost {
			t.Fatalf("got %d slices to rebuild, want %d", rep.Needed, lost)
		}

		verified := time.Now()

		if err := Repair(ctx, root, set, rep, RepairOptions{Target: byName, Workers: workers, Memory: int64(memory)}); err != nil {
			t.Fatal(err)
		}

		t.Logf("run %d, kernel %s: %d slices of %d bytes in %d files, %d lost: verify %.3fs, repair %.3fs",
			run+1, active.name, count, sliceSize, len(names), lost, verified.Sub(start).Seconds(), time.Since(verified).Seconds())
	}

	// Repair checked every file it touched against the MD5 taken when the
	// file was made; a last Verify covers the rest.
	rep, err := Verify(ctx, os.DirFS(dir), set, names, VerifyOptions{Target: byName, Workers: workers})
	if err != nil {
		t.Fatal(err)
	}

	if !rep.Complete() {
		t.Fatalf("got %d slices still to rebuild after repair, want none", rep.Needed)
	}
}
