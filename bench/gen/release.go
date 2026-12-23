package gen

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Kind is the shape of a generated release.
type Kind string

// The release kinds.
const (
	// KindClean has every article.
	KindClean Kind = "clean"
	// KindRepair lacks some articles of its RAR volumes, fewer than its
	// PAR2 set can restore.
	KindRepair Kind = "repair"
	// KindObfuscated posts every file under a random hex name; only the
	// PAR2 set knows the real names.
	KindObfuscated Kind = "obfuscated"
)

// Options configure Generate. Zero values take the defaults documented on
// each field.
type Options struct {
	// Out is the directory releases are written under; the release goes in
	// Out/Name.
	Out  string
	Name string
	Kind Kind
	// Size is the payload size in bytes.
	Size int64
	Seed uint64
	// VolumeBytes is the RAR volume size. Default 100 MiB.
	VolumeBytes int64
	// ArticleBytes is the payload per article. Default 716800, the usual
	// size: 5600 lines of 128 characters.
	ArticleBytes int
	// LineLength is the yEnc line length. Default 128.
	LineLength int
	// RecoveryPercent is the PAR2 redundancy. Default 8.
	RecoveryPercent int
	// DropPercent is the share of RAR articles a repair release lacks.
	// Default 2.
	DropPercent float64
	// ObfuscatePAR2 gives the PAR2 files of an obfuscated release hex names
	// with no extension too. By default they keep ".par2" and
	// ".volNNN+NN.par2" after a hex stem.
	ObfuscatePAR2 bool
	// EscapeLeadingDot selects "=n" over NNTP dot-stuffing.
	EscapeLeadingDot bool
	// Plain posts the payload as the one file it is, with no RAR set
	// around it: only the PAR2 set is made.
	Plain bool
	// SliceBytes is the PAR2 block size. Default: the article size, as
	// posters usually choose it, or the multiple of it that keeps the set
	// within the format's limit. Posts are also made with blocks of two
	// articles, of half an article, and of sizes that are no multiple of
	// the article size either way, where a lost article damages two.
	SliceBytes int64
	// Method is the RAR compression method, 0 to 5. 0, the default,
	// stores a payload of random bytes, as video posts are. Any other
	// packs a payload of mixed data that compresses to about half.
	Method int
	// RAR4 writes the RAR 4 format (rar -ma4), which needs a rar program
	// older than 7; see RAR.
	RAR4 bool
	// Dictionary is the dictionary size given to rar -md, such as 32m.
	// Empty leaves rar's default.
	Dictionary string
	// SparseExpected replaces each finished file in expected/ with a hole
	// of the same size once the release is made. The checksums are in
	// expected.sha256, which is all that checking a run's output reads
	// besides the sizes.
	SparseExpected bool
	// KeepWork keeps the RAR and PAR2 files in Out/Name/work.
	KeepWork bool
	// Force replaces an existing release directory.
	Force bool
	// RAR and PAR2 say what makes the two sets: "builtin" for the writers
	// in this package, which need nothing installed; "external" for the
	// rar and par2 (par2cmdline) programs on the PATH; or the path of the
	// program to run. RAR defaults to "builtin" and PAR2 to "builtin"
	// unless RAR names a program, when it defaults to "external".
	RAR, PAR2 string
	Log       *slog.Logger
}

// Builtin is the value of Options.RAR and Options.PAR2 that selects this
// package's own writers, and External the one that selects the programs
// on the PATH.
const (
	Builtin  = "builtin"
	External = "external"
)

// Manifest records how a release was made. It is written to release.json.
type Manifest struct {
	Name string `json:"name"`
	Kind Kind   `json:"kind"`
	Size int64  `json:"size"`
	Seed uint64 `json:"seed"`
	// Method, RAR4 and Dictionary are how the set was packed, when it was
	// not stored.
	Method       int    `json:"method,omitempty"`
	RAR4         bool   `json:"rar4,omitempty"`
	Dictionary   string `json:"dictionary,omitempty"`
	VolumeBytes  int64  `json:"volume_bytes"`
	ArticleBytes int    `json:"article_bytes"`
	LineLength   int    `json:"line_length"`
	// SliceBytes is the PAR2 block size.
	SliceBytes      int64 `json:"slice_bytes"`
	RecoveryPercent int   `json:"recovery_percent"`
	// RecoveryBlocks is the number of blocks in the PAR2 volumes.
	RecoveryBlocks int `json:"recovery_blocks"`
	// RARTool and PAR2Tool say what made the sets: "builtin" or
	// "external".
	RARTool  string `json:"rar_tool,omitempty"`
	PAR2Tool string `json:"par2_tool,omitempty"`
	// Names maps each posted name to the file's real name.
	Names  map[string]string `json:"names"`
	Posted *Posted           `json:"posted"`
	// Expected maps each finished file, relative to expected/, to its
	// SHA-256.
	Expected map[string]string `json:"expected"`
}

const (
	groupName  = "alt.binaries.test"
	posterName = "benchgen <benchgen@nabbed.invalid>"
	// maxSlices is the PAR 2.0 limit on input blocks.
	maxSlices = 32768
)

// postDate is fixed so a seed always gives the same bytes.
var postDate = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func (o *Options) defaults() error {
	if o.Out == "" || o.Name == "" {
		return errors.New("output directory and name are required")
	}

	if strings.ContainsAny(o.Name, `/\"`) || strings.HasPrefix(o.Name, ".") {
		return fmt.Errorf("release name %q must be a plain file name", o.Name)
	}

	if o.Size <= 0 {
		return errors.New("size must be positive")
	}

	switch o.Kind {
	case KindClean, KindRepair, KindObfuscated:
	default:
		return fmt.Errorf("unknown kind %q: want clean, repair or obfuscated", o.Kind)
	}

	if o.Method < 0 || o.Method > 5 {
		return fmt.Errorf("method %d: want 0 to 5", o.Method)
	}

	if o.VolumeBytes == 0 {
		o.VolumeBytes = 100 << 20
	}

	if o.ArticleBytes == 0 {
		o.ArticleBytes = 716800
	}

	if o.LineLength == 0 {
		o.LineLength = 128
	}

	if o.RecoveryPercent == 0 {
		o.RecoveryPercent = 8
	}

	if o.DropPercent == 0 {
		o.DropPercent = 2
	}

	if o.RAR == "" {
		o.RAR = Builtin
	}

	if o.PAR2 == "" {
		o.PAR2 = Builtin
		if o.RAR != Builtin {
			o.PAR2 = External
		}
	}

	if o.RAR == External {
		o.RAR = "rar"
	}

	if o.PAR2 == External {
		o.PAR2 = "par2"
	}

	if o.Log == nil {
		o.Log = slog.Default()
	}

	return nil
}

// Generate writes one release to o.Out/o.Name: Name.nzb, the article
// store, expected/ with the finished files, expected.sha256 and
// release.json.
func Generate(ctx context.Context, o Options) (*Manifest, error) {
	if err := o.defaults(); err != nil {
		return nil, err
	}

	dir := filepath.Join(o.Out, o.Name)
	if _, err := os.Stat(dir); err == nil {
		if !o.Force {
			return nil, fmt.Errorf("%s exists; pass force to replace it", dir)
		}

		if err := os.RemoveAll(dir); err != nil {
			return nil, fmt.Errorf("remove old release: %w", err)
		}
	}

	work := filepath.Join(dir, "work")
	expected := filepath.Join(dir, "expected")

	for _, d := range []string{work, expected} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("create %s: %w", d, err)
		}
	}

	m := &Manifest{
		Name: o.Name, Kind: o.Kind, Size: o.Size, Seed: o.Seed, VolumeBytes: o.VolumeBytes,
		Method: o.Method, RAR4: o.RAR4, Dictionary: o.Dictionary,
		ArticleBytes: o.ArticleBytes, LineLength: o.LineLength, RecoveryPercent: o.RecoveryPercent,
		Names: map[string]string{}, Expected: map[string]string{},
	}

	start := time.Now()
	payload := filepath.Join(expected, o.Name+".mkv")

	write := writePayload
	if o.Method > 0 {
		write = writeMixedPayload
	}

	sum, err := write(payload, o.Size, o.Seed)
	if err != nil {
		return nil, fmt.Errorf("write payload: %w", err)
	}

	m.Expected[filepath.Base(payload)] = sum
	o.Log.Info("payload written", "bytes", o.Size, "took", time.Since(start).Round(time.Millisecond))

	if err := writeSums(filepath.Join(dir, "expected.sha256"), m.Expected); err != nil {
		return nil, err
	}

	start = time.Now()

	var rars []string

	if o.Plain {
		// The file is posted as it is: PAR2 and the poster read it from
		// the work directory under its own name.
		rars = []string{filepath.Join(work, filepath.Base(payload))}
		if err := linkOrCopy(payload, rars[0]); err != nil {
			return nil, fmt.Errorf("stage payload: %w", err)
		}
	} else {
		if rars, err = makeRAR(ctx, o, m, work, payload); err != nil {
			return nil, err
		}

		o.Log.Info("rar set made", "volumes", len(rars), "took", time.Since(start).Round(time.Millisecond))
	}

	start = time.Now()

	pars, err := makePAR2(ctx, o, m, work, rars)
	if err != nil {
		return nil, err
	}

	o.Log.Info("par2 set made", "files", len(pars), "recovery_blocks", m.RecoveryBlocks,
		"slice_bytes", m.SliceBytes, "took", time.Since(start).Round(time.Millisecond))

	files, err := plan(o, m, rars, pars)
	if err != nil {
		return nil, err
	}

	start = time.Now()

	po := PostOptions{
		Title: o.Name, ArticleBytes: o.ArticleBytes, LineLength: o.LineLength, EscapeLeadingDot: o.EscapeLeadingDot,
		Group: groupName, Poster: posterName, Seed: o.Seed, Date: postDate,
	}
	if o.Kind != KindObfuscated {
		po.SubjectPrefix = o.Name
	}

	m.Posted, err = Post(dir, files, po)
	if err != nil {
		return nil, err
	}

	o.Log.Info("articles posted", "articles", m.Posted.Articles, "dropped", m.Posted.Dropped,
		"encoded_bytes", m.Posted.EncodedBytes, "took", time.Since(start).Round(time.Millisecond))

	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}

	if err := os.WriteFile(filepath.Join(dir, "release.json"), append(raw, '\n'), 0o644); err != nil {
		return nil, fmt.Errorf("write manifest: %w", err)
	}

	if !o.KeepWork {
		if err := os.RemoveAll(work); err != nil {
			return nil, fmt.Errorf("remove work files: %w", err)
		}
	}

	if o.SparseExpected {
		// A new file, not a truncated one: the payload may still be
		// linked from a kept work directory.
		if err := os.Remove(payload); err != nil {
			return nil, fmt.Errorf("remove payload: %w", err)
		}

		if err := sparseFile(payload, o.Size); err != nil {
			return nil, fmt.Errorf("leave a hole for the payload: %w", err)
		}
	}

	return m, nil
}

// writePayload fills path with size bytes of a ChaCha8 stream keyed by
// seed: incompressible, like video, and the same on every machine. It
// returns the SHA-256 in hex.
func writePayload(path string, size int64, seed uint64) (string, error) {
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}

	var key [32]byte
	copy(key[:], "benchgen payload")
	binary.LittleEndian.PutUint64(key[24:], seed)

	src := rand.NewChaCha8(key)
	h := sha256.New()
	bw := bufio.NewWriterSize(io.MultiWriter(f, h), 4<<20)
	buf := make([]byte, 1<<20)

	for left := size; left > 0; {
		n := min(int64(len(buf)), left)
		_, _ = src.Read(buf[:n])

		if _, err := bw.Write(buf[:n]); err != nil {
			_ = f.Close()
			return "", err
		}

		left -= n
	}

	if err := bw.Flush(); err != nil {
		_ = f.Close()
		return "", err
	}

	if err := f.Close(); err != nil {
		return "", err
	}

	// The RAR header stores the time, so fix it for reproducible volumes.
	if err := os.Chtimes(path, postDate, postDate); err != nil {
		return "", err
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// linkOrCopy makes to the same file as from, or a copy of it where the
// file system cannot link.
func linkOrCopy(from, to string) error {
	if err := os.Link(from, to); err == nil {
		return nil
	}

	in, err := os.Open(from)
	if err != nil {
		return err
	}

	defer func() { _ = in.Close() }()

	out, err := os.Create(to)
	if err != nil {
		return err
	}

	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}

	return out.Close()
}

// sparseFile makes path a file of size bytes that occupies no blocks.
func sparseFile(path string, size int64) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}

	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		return err
	}

	return f.Close()
}

// writeSums writes sums in sha256sum's format, names relative to
// expected/.
func writeSums(path string, sums map[string]string) error {
	names := make([]string, 0, len(sums))
	for n := range sums {
		names = append(names, n)
	}

	sort.Strings(names)

	var b strings.Builder
	for _, n := range names {
		fmt.Fprintf(&b, "%s  %s\n", sums[n], n)
	}

	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return fmt.Errorf("write checksums: %w", err)
	}

	return nil
}

// makeRAR packs payload into a multi-volume set in work, stored unless
// o.Method says otherwise, and returns the volume paths in order.
func makeRAR(ctx context.Context, o Options, m *Manifest, work, payload string) ([]string, error) {
	if o.RAR == Builtin {
		if o.Method != 0 || o.RAR4 || o.Dictionary != "" {
			return nil, errors.New("the builtin rar writer only stores: a method, the RAR 4 format or a dictionary size needs a rar program")
		}

		m.RARTool = Builtin

		rars, err := writeRAR5(work, o.Name, payload, o.VolumeBytes, uint32(postDate.Unix()))
		if err != nil {
			return nil, fmt.Errorf("write rar set: %w", err)
		}

		return rars, nil
	}

	m.RARTool = External

	// -m0 stores without compression, as video posts do; -ep drops the
	// path; -v sets the volume size in bytes.
	args := []string{"a", "-m" + strconv.Itoa(o.Method), "-ep", "-idq", "-y", "-v" + strconv.FormatInt(o.VolumeBytes, 10) + "b"}

	if o.RAR4 {
		args = append(args, "-ma4")
	}

	if o.Dictionary != "" {
		args = append(args, "-md"+o.Dictionary)
	}

	args = append(args, "--", filepath.Join(work, o.Name+".rar"), payload)

	if out, err := exec.CommandContext(ctx, o.RAR, args...).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", o.RAR, strings.Join(args, " "), err, lastLines(out))
	}

	rars, err := filepath.Glob(filepath.Join(work, "*.rar"))
	if err != nil || len(rars) == 0 {
		return nil, fmt.Errorf("rar made no volumes in %s", work)
	}

	sort.Strings(rars)

	return rars, nil
}

var volBlocks = regexp.MustCompile(`(?i)\.vol\d+\+(\d+)\.par2$`)

// makePAR2 creates the recovery set for rars in work and returns the
// index file followed by the recovery volumes.
func makePAR2(ctx context.Context, o Options, m *Manifest, work string, rars []string) ([]string, error) {
	var total int64

	names := make([]string, 0, len(rars))
	sizes := make([]int64, 0, len(rars))

	for _, r := range rars {
		fi, err := os.Stat(r)
		if err != nil {
			return nil, err
		}

		total += fi.Size()
		names = append(names, filepath.Base(r))
		sizes = append(sizes, fi.Size())
	}

	// One block per article, as posters choose it, so a missing article
	// costs one block. Larger sets need larger blocks to stay within the
	// format's limit; PAR2 blocks are multiples of four bytes.
	slice := int64(o.ArticleBytes+3) / 4 * 4
	for mult := int64(2); total/slice+int64(len(rars)) > maxSlices; mult++ {
		slice = int64(o.ArticleBytes+3) / 4 * 4 * mult
	}

	if o.SliceBytes > 0 {
		slice = (o.SliceBytes + 3) / 4 * 4
		if total/slice+int64(len(rars)) > maxSlices {
			return nil, fmt.Errorf("blocks of %d bytes make more than the %d a PAR2 set may have", slice, maxSlices)
		}
	}

	m.SliceBytes = slice

	if o.PAR2 == Builtin {
		m.PAR2Tool = Builtin

		// par2cmdline rounds the percentage of the input slices to the
		// nearest whole slice.
		inputs := 0
		for _, size := range sizes {
			inputs += int((size + slice - 1) / slice)
		}

		m.RecoveryBlocks = max((inputs*o.RecoveryPercent+50)/100, 1)

		pars, err := writePAR2(ctx, work, o.Name, rars, slice, m.RecoveryBlocks)
		if err != nil {
			return nil, fmt.Errorf("write par2 set: %w", err)
		}

		return pars, nil
	}

	m.PAR2Tool = External

	args := []string{"create", "-q", "-q", "-s" + strconv.FormatInt(slice, 10), "-r" + strconv.Itoa(o.RecoveryPercent), "--", o.Name + ".par2"}
	cmd := exec.CommandContext(ctx, o.PAR2, append(args, names...)...)
	cmd.Dir = work

	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("%s %s: %w: %s", o.PAR2, strings.Join(args, " "), err, lastLines(out))
	}

	pars, err := filepath.Glob(filepath.Join(work, "*.par2"))
	if err != nil || len(pars) < 2 {
		return nil, fmt.Errorf("par2 made no recovery set in %s", work)
	}

	// The index has the shortest name; volumes follow in order.
	sort.Slice(pars, func(a, b int) bool {
		if len(pars[a]) != len(pars[b]) {
			return len(pars[a]) < len(pars[b])
		}

		return pars[a] < pars[b]
	})

	for _, p := range pars {
		if g := volBlocks.FindStringSubmatch(p); g != nil {
			n, _ := strconv.Atoi(g[1])
			m.RecoveryBlocks += n
		}
	}

	return pars, nil
}

// plan decides each file's posted name and, for a repair release, which
// articles to withhold.
func plan(o Options, m *Manifest, rars, pars []string) ([]PostFile, error) {
	rng := rand.New(rand.NewPCG(o.Seed^nameHash(o.Name), 0x6e616d6573))

	hexName := func() string {
		var raw [16]byte
		binary.LittleEndian.PutUint64(raw[:], rng.Uint64())
		binary.LittleEndian.PutUint64(raw[8:], rng.Uint64())

		return hex.EncodeToString(raw[:])
	}

	files := make([]PostFile, 0, len(rars)+len(pars))
	parStem := hexName()
	realStem := o.Name

	for _, p := range slices.Concat(rars, pars) {
		onDisk := filepath.Base(p)
		name := onDisk

		if o.Kind == KindObfuscated {
			isPar := strings.HasSuffix(onDisk, ".par2")

			switch {
			case isPar && !o.ObfuscatePAR2:
				name = parStem + strings.TrimPrefix(onDisk, realStem)
			default:
				name = hexName()
			}
		}

		m.Names[name] = onDisk
		files = append(files, PostFile{Path: p, Name: name})
	}

	if o.Kind != KindRepair {
		return files, nil
	}

	// Withhold articles of the RAR volumes, taking volumes in turn so the
	// damage is spread over the set.
	parts := make([]int, len(rars))
	total := 0

	for i, r := range rars {
		fi, err := os.Stat(r)
		if err != nil {
			return nil, err
		}

		parts[i] = int((fi.Size() + int64(o.ArticleBytes) - 1) / int64(o.ArticleBytes))
		total += parts[i]
	}

	// Each withheld article damages at most one block when blocks are
	// whole multiples of the article size from the start of each file,
	// and otherwise every block it reaches into. Stay within half the
	// recovery blocks so repair always has enough.
	per := 1
	if a := int64(o.ArticleBytes); m.SliceBytes%a != 0 {
		per = int((a+m.SliceBytes-1)/m.SliceBytes) + 1
	}

	drops := max(int(float64(total)*o.DropPercent/100+0.5), 1)
	if drops > m.RecoveryBlocks/2/per {
		drops = m.RecoveryBlocks / 2 / per
	}

	if drops < 1 {
		return nil, fmt.Errorf("the PAR2 set has %d recovery blocks, too few to withhold any article; use a larger size", m.RecoveryBlocks)
	}

	for k, tries := 0, 0; k < drops && tries < 100*drops; tries++ {
		i := tries % len(rars)
		part := rng.IntN(parts[i]) + 1

		if files[i].Drop[part] {
			continue
		}

		if files[i].Drop == nil {
			files[i].Drop = map[int]bool{}
		}

		files[i].Drop[part] = true
		k++
	}

	return files, nil
}

// lastLines keeps the end of a program's output for an error message.
func lastLines(out []byte) string {
	s := strings.TrimSpace(string(out))
	if len(s) > 600 {
		s = s[len(s)-600:]
	}

	return s
}

// ParseSize parses sizes such as "1GiB", "500MiB", "700MB" or "1048576".
func ParseSize(s string) (int64, error) {
	units := []struct {
		suffix string
		mult   int64
	}{
		{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10},
		{"GB", 1e9}, {"MB", 1e6}, {"kB", 1e3}, {"KB", 1e3}, {"B", 1},
	}

	for _, u := range units {
		if num, ok := strings.CutSuffix(s, u.suffix); ok {
			v, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
			if err != nil || v <= 0 {
				return 0, fmt.Errorf("invalid size %q", s)
			}

			return int64(v * float64(u.mult)), nil
		}
	}

	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("invalid size %q: want bytes or a number with KiB, MiB, GiB, kB, MB or GB", s)
	}

	return v, nil
}
