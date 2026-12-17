//go:build liveweb && !production

package main

import (
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"

	"github.com/apogeedev/lunar/internal/liveweb"
)

// A development build, as docs/DEVELOPMENT.md describes. It differs from the
// others in its page, and as a command also in its origin and data root, so that
// it can run next to the user's Lunar. It does not read LUNAR_DATA, which may
// name the user's board.
const (
	defaultAddr = "127.0.0.1:7430"
	defaultData = ".lunar-dev"
	dataDefault = "~/" + defaultData
)

func dataFromEnv() string { return "" }

// liveWebDir is cmd/lunar/web in the checkout, set by the linker. Nothing can
// name another directory at run time.
var liveWebDir string

// pageFiles is the page in the checkout, read again on each request.
func pageFiles() (fs.FS, error) {
	if !filepath.IsAbs(liveWebDir) {
		return nil, fmt.Errorf("this development build does not know its checkout; build it with make dev-web or make dev-mac")
	}
	return liveweb.Dir(liveWebDir), nil
}

func pageHandler(web fs.FS) http.Handler { return liveweb.Handler(web, os.Stderr) }
