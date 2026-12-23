package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// fetchCmd copies every release's NZB and checksums from the description
// server of a benchnntp on another machine (its -meta-addr), and makes
// the release directories benchrun expects, with an empty file of the
// right size in place of each finished file.
func fetchCmd(args []string) error {
	fs := flag.NewFlagSet("fetch", flag.ExitOnError)
	from := fs.String("from", "", "the description server, such as http://192.168.1.10:1191")
	out := fs.String("out", "", "directory to write the release directories under")
	_ = fs.Parse(args)

	if *from == "" || *out == "" {
		return errors.New("fetch needs -from and -out")
	}

	names, err := fetchAll(*from, *out)
	for _, name := range names {
		fmt.Println(name)
	}

	return err
}

// fetchAll fetches every release the server at base lists into out and
// returns the names of those it finished.
func fetchAll(base, out string) ([]string, error) {
	base = strings.TrimSuffix(base, "/")
	client := &http.Client{Timeout: 5 * time.Minute}

	get := func(path string) ([]byte, error) {
		resp, err := client.Get(base + path)
		if err != nil {
			return nil, err
		}

		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("GET %s: %s", path, resp.Status)
		}

		return io.ReadAll(io.LimitReader(resp.Body, 1<<30))
	}

	list, err := get("/")
	if err != nil {
		return nil, err
	}

	var names []string

	for _, name := range strings.Fields(string(list)) {
		if name != filepath.Base(name) || strings.HasPrefix(name, ".") {
			return names, fmt.Errorf("the server lists a release named %q", name)
		}

		if err := fetchRelease(get, filepath.Join(out, name), name); err != nil {
			return names, fmt.Errorf("release %s: %w", name, err)
		}

		names = append(names, name)
	}

	return names, nil
}

func fetchRelease(get func(string) ([]byte, error), dir, name string) error {
	if err := os.MkdirAll(filepath.Join(dir, "expected"), 0o755); err != nil {
		return err
	}

	for remote, local := range map[string]string{"nzb": name + ".nzb", "expected.sha256": "expected.sha256"} {
		raw, err := get("/" + name + "/" + remote)
		if err != nil {
			return err
		}

		if err := os.WriteFile(filepath.Join(dir, local), raw, 0o644); err != nil {
			return err
		}
	}

	sizes, err := get("/" + name + "/expected.sizes")
	if err != nil {
		return err
	}

	for line := range strings.SplitSeq(strings.TrimSpace(string(sizes)), "\n") {
		num, file, ok := strings.Cut(line, "  ")

		size, err := strconv.ParseInt(num, 10, 64)
		if !ok || err != nil || size < 0 || file != filepath.Base(file) || strings.HasPrefix(file, ".") {
			return fmt.Errorf("bad size line %q", line)
		}

		// A hole of the right size: benchrun takes sizes from these files
		// and the bytes from expected.sha256.
		if err := sparseFile(filepath.Join(dir, "expected", file), size); err != nil {
			return err
		}
	}

	return nil
}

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
