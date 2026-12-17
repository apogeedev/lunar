//go:build liveweb && !production

package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// As the linker does for a real build.
func init() {
	dir, err := filepath.Abs("web")
	if err != nil {
		panic(err)
	}
	liveWebDir = dir
}

func TestLivePageNextToTheAPI(t *testing.T) {
	old := liveWebDir
	t.Cleanup(func() { liveWebDir = old })
	liveWebDir = t.TempDir()
	index := filepath.Join(liveWebDir, "index.html")
	write := func(body string) {
		if err := os.WriteFile(index, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("first")
	app := testApplication(t, t.TempDir(), testOptions(t))
	write("second")
	if rec := ask(app, "GET", "/", "", ""); rec.Body.String() != "second" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("page after an edit: %q, %v", rec.Body, rec.Header())
	}
	if rec := ask(app, "GET", "/api/board", "", ""); rec.Code != http.StatusOK {
		t.Errorf("board: %d", rec.Code)
	}
	if err := os.Remove(index); err != nil {
		t.Fatal(err)
	}
	if rec := ask(app, "GET", "/", "", ""); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), index) {
		t.Errorf("missing page: %d %q", rec.Code, rec.Body)
	}
	if _, err := openApplication(t.Context(), t.TempDir(), testOptions(t)); err == nil || !strings.Contains(err.Error(), index) {
		t.Errorf("start without a page: %v", err)
	}
}

func TestLiveBuildIgnoresLunarData(t *testing.T) {
	t.Setenv("LUNAR_DATA", t.TempDir())
	if got := dataFromEnv(); got != "" {
		t.Errorf("data root %q", got)
	}
}
