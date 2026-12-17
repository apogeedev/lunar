// Package liveweb serves the web page from a directory, read again on every
// request, so that a reload shows an edit. Only development builds import it.
package liveweb

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Dir is the files of a directory. Nothing outside it can be opened, through a
// symbolic link either. Names that start with "." or "_" do not exist, as
// go:embed leaves them out of the other builds. Errors name the whole path.
type Dir string

func (d Dir) Open(name string) (fs.File, error) {
	file, err := d.open(name)
	if err != nil {
		var inner *fs.PathError
		if errors.As(err, &inner) {
			err = inner.Err
		}
		return nil, &fs.PathError{Op: "open", Path: filepath.Join(string(d), filepath.FromSlash(name)), Err: err}
	}
	return file, nil
}

func (d Dir) open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, fs.ErrInvalid
	}
	if name != "." {
		for part := range strings.SplitSeq(name, "/") {
			if part[0] == '.' || part[0] == '_' {
				return nil, fs.ErrNotExist
			}
		}
	}
	// Opened each time, as a checkout of another branch may replace it.
	root, err := os.OpenRoot(string(d))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.Open(name)
}

// Handler serves web. Where a file server would answer a missing file with a
// bare 404, or a missing index.html with a listing, it says what is missing, in
// the response and in log.
func Handler(web fs.FS, log io.Writer) http.Handler {
	files := http.FileServerFS(web)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if err := servable(web, name); err != nil {
			fmt.Fprintln(log, "lunar: page file missing:", err)
			http.Error(w, "Lunar development build: page file missing: "+err.Error(), http.StatusNotFound)
			return
		}
		files.ServeHTTP(w, r)
	})
}

func servable(web fs.FS, name string) error {
	if name == "" {
		name = "."
	}
	info, err := fs.Stat(web, name)
	if err == nil && info.IsDir() {
		_, err = fs.Stat(web, path.Join(name, "index.html"))
	}
	return err
}
