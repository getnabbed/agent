package main

import (
	"bufio"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
)

// release is a benchgen release directory.
type release struct {
	dir  string
	name string
	nzb  string
	// expected maps a finished file's name to its SHA-256 in hex.
	expected map[string]string
	// sizes maps the same names to their sizes.
	sizes        map[string]int64
	payloadBytes int64
}

// fileCheck is the verdict on one expected file.
type fileCheck struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	OK     bool   `json:"ok"`
	// Found is the output file that matched, relative to the output
	// directory.
	Found   string `json:"found,omitempty"`
	Problem string `json:"problem,omitempty"`
}

func openRelease(dir string) (*release, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}

	r := &release{dir: dir, name: filepath.Base(dir), expected: map[string]string{}, sizes: map[string]int64{}}
	r.nzb = filepath.Join(dir, r.name+".nzb")

	if _, err := os.Stat(r.nzb); err != nil {
		return nil, fmt.Errorf("no NZB: %w", err)
	}

	f, err := os.Open(filepath.Join(dir, "expected.sha256"))
	if err != nil {
		return nil, err
	}

	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		sum, name, ok := strings.Cut(sc.Text(), "  ")
		if !ok || len(sum) != 64 {
			return nil, fmt.Errorf("expected.sha256: bad line %q", sc.Text())
		}

		fi, err := os.Stat(filepath.Join(dir, "expected", name))
		if err != nil {
			return nil, err
		}

		r.expected[name] = sum
		r.sizes[name] = fi.Size()
		r.payloadBytes += fi.Size()
	}

	if len(r.expected) == 0 {
		return nil, errors.New("expected.sha256 lists no files")
	}

	return r, sc.Err()
}

// check looks in out for each expected file by content: programs name
// their output differently, so only size and SHA-256 are compared.
func (r *release) check(out string) ([]fileCheck, bool, error) {
	bySize := map[int64][]string{}

	err := filepath.WalkDir(out, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if !d.Type().IsRegular() {
			return nil
		}

		fi, err := d.Info()
		if err != nil {
			return err
		}

		bySize[fi.Size()] = append(bySize[fi.Size()], path)

		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, false, err
	}

	var (
		checks []fileCheck
		all    = true
	)

	for name, want := range r.expected {
		c := fileCheck{Name: name, SHA256: want}
		candidates := bySize[r.sizes[name]]

		if len(candidates) == 0 {
			c.Problem = fmt.Sprintf("no output file of %d bytes", r.sizes[name])
		}

		for _, path := range candidates {
			got, err := hashFile(path)
			if err != nil {
				return nil, false, err
			}

			if got == want {
				c.OK = true
				c.Found, _ = filepath.Rel(out, path)

				break
			}

			c.Problem = fmt.Sprintf("%s has the right size but SHA-256 %s", filepath.Base(path), got[:12])
		}

		all = all && c.OK
		checks = append(checks, c)
	}

	return checks, all, nil
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}

	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

func tlsListener(ln net.Listener, cfg *tls.Config) net.Listener { return tls.NewListener(ln, cfg) }
