package par2

import (
	"context"
	"crypto/md5" //nolint:gosec // PAR2 is defined in terms of MD5.
	"errors"
	"io"
	"io/fs"
	"sync"
	"sync/atomic"
)

// Status is a recovery-set file's state on disk.
type Status int

// Status values.
const (
	// OK means the file is present and matches.
	OK Status = iota
	// Damaged means a file was found but some slices do not match, or it
	// has the wrong length.
	Damaged
	// Missing means no candidate matches the file at all.
	Missing
)

func (s Status) String() string {
	switch s {
	case OK:
		return "ok"
	case Damaged:
		return "damaged"
	default:
		return "missing"
	}
}

// FileResult is the verification of one recovery-set file.
type FileResult struct {
	File *File
	// Found is the candidate path that holds the file, or "" when missing.
	Found  string
	Status Status
	// BadSlices is how many slices repair must rebuild.
	BadSlices int
	// Bad lists the indexes of those slices within the file. A damaged
	// file with no bad slices only has the wrong length.
	Bad []int
}

// Report is the verification of a recovery set.
type Report struct {
	Files []FileResult
	// Needed is the number of recovery blocks repair needs.
	Needed int
}

// Complete reports whether every protected file verified.
func (r *Report) Complete() bool {
	for _, f := range r.Files {
		if f.Status != OK {
			return false
		}
	}

	return true
}

// VerifyOptions configure Verify.
type VerifyOptions struct {
	// Target returns the path a recovery-set file should have among the
	// candidates, so a damaged file can be found under its real name.
	Target func(*File) string
	// Workers is how many goroutines hash; 0 means every core with the
	// fast path on (see Configure) and one without.
	Workers int
	// Hasher, if set, holds the hashing done while the candidates were
	// written. Verify continues from it instead of reading back what was
	// hashed then; see Hasher for what that does and does not prove. It is
	// ignored unless it was made for the set's slice size.
	Hasher *Hasher
}

type candidate struct {
	path string
	size int64
	h16k [16]byte
}

// Verify checks the protected files of set against candidates, paths in
// fsys of downloaded files. Each candidate matches at most one file.
func Verify(ctx context.Context, fsys fs.FS, set *Set, candidates []string, o VerifyOptions) (*Report, error) {
	var cands []candidate

	for _, p := range candidates {
		c, err := describe(fsys, p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return nil, err
		}

		cands = append(cands, c)
	}

	used := map[string]bool{}
	byPath := map[string]candidate{}
	for _, c := range cands {
		byPath[c.path] = c
	}

	rep := &Report{Files: make([]FileResult, len(set.Files))}
	found := make([]string, len(set.Files))

	for i, f := range set.Files {
		// Prefer the real name when it also matches by content, then any
		// candidate with the same size and 16k hash (an obfuscated name),
		// then the real name holding damaged data.
		target := ""
		if o.Target != nil {
			target = o.Target(f)
		}

		if c, ok := byPath[target]; ok && !used[target] && c.size == f.Size && c.h16k == f.MD5_16k {
			found[i] = target
		}

		if found[i] == "" {
			for _, c := range cands {
				if !used[c.path] && c.size == f.Size && c.h16k == f.MD5_16k {
					found[i] = c.path
					break
				}
			}
		}

		if found[i] == "" {
			if _, ok := byPath[target]; ok && !used[target] {
				found[i] = target
			}
		}

		if found[i] == "" {
			rep.Files[i] = missing(f, set.SliceSize)
			continue
		}

		used[found[i]] = true
	}

	if err := checkAll(ctx, fsys, set, found, rep.Files, o); err != nil {
		return nil, err
	}

	// A file whose first 16 KiB is damaged and whose name is obfuscated
	// matches nothing above. Downloads keep their exact size, so try the
	// leftover candidates of that size and keep one with any good slice.
	for i, r := range rep.Files {
		if r.Status != Missing || r.File.Slices == nil {
			continue
		}

		for _, c := range cands {
			if used[c.path] || c.size != r.File.Size {
				continue
			}

			res, err := check(ctx, fsys, c.path, r.File, set.SliceSize, o.Hasher)
			if err != nil {
				return nil, err
			}

			if len(res.Bad) < r.File.SliceCount(set.SliceSize) {
				used[c.path] = true
				rep.Files[i] = res

				break
			}
		}
	}

	for _, r := range rep.Files {
		rep.Needed += r.BadSlices
	}

	return rep, nil
}

// checkAll checks every file that has a candidate, several at a time, and
// stores the results by index. It returns the error of the earliest file
// that failed.
func checkAll(ctx context.Context, fsys fs.FS, set *Set, found []string, out []FileResult, o VerifyOptions) error {
	workers := o.Workers
	if workers <= 0 {
		workers = defaultWorkers()
	}

	return forEach(ctx, len(found), checksAtOnce(set, found, workers), func(ctx context.Context, i int) error {
		if found[i] == "" {
			return nil
		}

		var err error
		out[i], err = check(ctx, fsys, found[i], set.Files[i], set.SliceSize, o.Hasher)

		return err
	})
}

// checksAtOnce is how many of the files found are checked at the same
// time: as many as the workers allow, and no more than keep the blocks
// they hold within hashMemory.
func checksAtOnce(set *Set, found []string, workers int) int {
	// A file is hashed by one goroutine where its two MD5s can be paired
	// and by two elsewhere.
	perFile := 2
	if md5Paired {
		perFile = 1
	}

	// A file the set has no slice checksums for is hashed whole, which
	// holds more blocks than a paired file does. One such file sets the
	// bound for all, since any of the files may run beside it.
	memory := planHash(set.SliceSize, true).memory(set.SliceSize)

	for i, p := range found {
		if p != "" && set.Files[i].Slices == nil {
			memory = max(memory, planHash(set.SliceSize, false).memory(set.SliceSize))

			break
		}
	}

	return int(max(1, min(int64(workers/perFile), hashMemory/memory)))
}

// forEach calls f for every index below n on up to workers goroutines and
// returns the error of the lowest index that failed. The first failure
// cancels the context the others run with. When ctx ends before every
// index was handed out it returns ctx's error, so that a caller never
// takes the indexes that were not reached for done.
func forEach(parent context.Context, n, workers int, f func(ctx context.Context, i int) error) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	var (
		wg   sync.WaitGroup
		next atomic.Int64
		errs = make([]error, n)
	)

	for range max(1, min(workers, n)) {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}

				if errs[i] = f(ctx, i); errs[i] != nil {
					cancel()
				}
			}
		})
	}

	wg.Wait()

	// A call that failed only because another's failure cancelled it is
	// not the cause.
	var cancelled error

	for _, err := range errs {
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}

		if err != nil && cancelled == nil {
			cancelled = err
		}
	}

	if cancelled != nil {
		return cancelled
	}

	// Nothing failed, so only parent can have stopped the workers early.
	if next.Load() < int64(n) {
		return parent.Err()
	}

	return nil
}

func missing(f *File, sliceSize int64) FileResult {
	return FileResult{File: f, Status: Missing, Bad: allSlices(f, sliceSize), BadSlices: f.SliceCount(sliceSize)}
}

func allSlices(f *File, sliceSize int64) []int {
	bad := make([]int, f.SliceCount(sliceSize))
	for i := range bad {
		bad[i] = i
	}

	return bad
}

func describe(fsys fs.FS, p string) (candidate, error) {
	fi, err := fs.Stat(fsys, p)
	if err != nil {
		return candidate{}, err
	}

	if !fi.Mode().IsRegular() {
		return candidate{}, fs.ErrNotExist
	}

	f, err := fsys.Open(p)
	if err != nil {
		return candidate{}, err
	}

	defer func() { _ = f.Close() }()

	h := md5.New() //nolint:gosec // see import
	if _, err := io.CopyN(h, f, hash16k); err != nil && !errors.Is(err, io.EOF) {
		return candidate{}, err
	}

	c := candidate{path: p, size: fi.Size()}
	copy(c.h16k[:], h.Sum(nil))

	return c, nil
}

// check compares the file at p with f slice by slice and as a whole. A
// matching size and first 16 KiB only find the candidate; every byte is
// hashed before a file counts as OK, here or, with a Hasher, when it was
// written.
func check(ctx context.Context, fsys fs.FS, p string, f *File, sliceSize int64, h *Hasher) (FileResult, error) {
	res := FileResult{File: f, Found: p, Status: OK}

	bad, whole, wholeOK, err := hashCandidate(ctx, fsys, p, f, sliceSize, h)
	if err != nil {
		return res, err
	}

	res.Bad = bad

	// Without slice checksums any content mismatch means rebuilding it all.
	// With them, a mismatch here means a collision; rebuild it all too.
	if wholeOK && whole != f.MD5 {
		res.Bad = allSlices(f, sliceSize)
	}

	res.BadSlices = len(res.Bad)

	// A file with the right content and the wrong length (trailing bytes, or
	// a missing tail that was all zeros) only needs truncating.
	if res.BadSlices > 0 || !sameSize(fsys, p, f.Size) {
		res.Status = Damaged
	}

	return res, nil
}

// hashCandidate is hashFile for the file at p, continued from what h hashed
// of it while it was written, if anything. When h hashed it by slice and
// the slices prove the file, the file's own MD5 is not computed and is
// returned as the one the set gives; see sliced.check.
func hashCandidate(ctx context.Context, fsys fs.FS, p string, f *File, sliceSize int64, h *Hasher) (bad []int, whole [16]byte, wholeOK bool, err error) {
	// Hashing that ran past the declared size took in bytes that are not
	// the file's.
	if sl, ok := h.sliced(p, sliceSize); ok {
		bad, judged, err := sl.check(ctx, fsys, p, f, sliceSize)
		if err != nil || judged {
			return bad, f.MD5, err == nil && len(bad) == 0, err
		}
	}

	st, resumed := h.state(p, sliceSize)
	if resumed && st.off > f.Size {
		resumed = false
	}

	if resumed && st.off == f.Size {
		return st.finish(ctx, nil, f.Size, sliceSize, f.Slices)
	}

	r, err := fsys.Open(p)
	if err != nil {
		return nil, whole, false, err
	}

	defer func() { _ = r.Close() }()

	if resumed && st.off > 0 {
		s, ok := r.(io.Seeker)
		if !ok {
			return hashFile(ctx, r, f.Size, sliceSize, f.Slices)
		}

		if _, err := s.Seek(st.off, io.SeekStart); err != nil {
			return nil, whole, false, err
		}

		return st.finish(ctx, r, f.Size, sliceSize, f.Slices)
	}

	return hashFile(ctx, r, f.Size, sliceSize, f.Slices)
}

func sameSize(fsys fs.FS, p string, size int64) bool {
	fi, err := fs.Stat(fsys, p)
	return err == nil && fi.Size() == size
}
