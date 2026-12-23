package nntpd

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// MetaHandler serves what a client on another machine needs to download
// the releases under dir and check the result, and nothing else:
//
//	/                        the release names, one per line
//	/NAME/nzb                the NZB
//	/NAME/expected.sha256    the finished files' checksums
//	/NAME/expected.sizes     their sizes, as "SIZE  NAME" lines
//
// It is for the two-machine set-up, where the releases are generated on
// the machine that serves them. It has no authentication, like the rest
// of a bench server, and serves only these files.
func MetaHandler(dir string) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			http.Error(w, "cannot list releases", http.StatusInternalServerError)
			return
		}

		for _, e := range entries {
			if _, err := os.Stat(filepath.Join(dir, e.Name(), e.Name()+".nzb")); err == nil && e.IsDir() {
				_, _ = fmt.Fprintln(w, e.Name())
			}
		}
	})

	mux.HandleFunc("GET /{name}/{file}", func(w http.ResponseWriter, r *http.Request) {
		name, file := r.PathValue("name"), r.PathValue("file")

		// Names come from the URL: only a plain directory name is looked
		// up, and only the three files are served from it.
		if name != filepath.Base(name) || strings.HasPrefix(name, ".") || strings.ContainsAny(name, `/\`) {
			http.NotFound(w, r)
			return
		}

		switch file {
		case "nzb":
			http.ServeFile(w, r, filepath.Join(dir, name, name+".nzb"))
		case "expected.sha256":
			http.ServeFile(w, r, filepath.Join(dir, name, "expected.sha256"))
		case "expected.sizes":
			entries, err := os.ReadDir(filepath.Join(dir, name, "expected"))
			if err != nil {
				http.NotFound(w, r)
				return
			}

			for _, e := range entries {
				if fi, err := e.Info(); err == nil && fi.Mode().IsRegular() {
					_, _ = fmt.Fprintf(w, "%d  %s\n", fi.Size(), e.Name())
				}
			}
		default:
			http.NotFound(w, r)
		}
	})

	return mux
}
