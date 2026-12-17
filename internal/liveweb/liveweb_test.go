package liveweb

import (
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func get(h http.Handler, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", target, nil))
	return rec
}

// checkout has a page in web, and files beside it that must stay out of reach.
func checkout(t *testing.T) (top, web string) {
	top = t.TempDir()
	web = filepath.Join(top, "web")
	write(t, filepath.Join(web, "index.html"), "page")
	write(t, filepath.Join(web, "a.js"), "one")
	for _, secret := range []string{"go.mod", ".git/config", ".bdd/bdd.sqlite", "web/.env", "web/_draft.js", "web/sub/file.js"} {
		write(t, filepath.Join(top, secret), "secret")
	}
	return top, web
}

func TestEditsShowWithoutARestart(t *testing.T) {
	_, web := checkout(t)
	h := Handler(Dir(web), t.Output())
	if rec := get(h, "/a.js"); rec.Body.String() != "one" {
		t.Fatalf("a.js: %d %q", rec.Code, rec.Body)
	}
	write(t, filepath.Join(web, "a.js"), "two")
	write(t, filepath.Join(web, "new.js"), "new")
	for target, want := range map[string]string{"/": "page", "/a.js": "two", "/new.js": "new"} {
		if rec := get(h, target); rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Errorf("%s: %d %q, want %q", target, rec.Code, rec.Body, want)
		}
	}
}

func TestNothingOutsideTheDirectory(t *testing.T) {
	top, web := checkout(t)
	for link, to := range map[string]string{
		"up.js": "../go.mod", "absolute.js": filepath.Join(top, "go.mod"), "top": "..", "git": "../.git",
	} {
		if err := os.Symlink(to, filepath.Join(web, link)); err != nil {
			t.Fatal(err)
		}
	}
	h := Handler(Dir(web), t.Output())
	for _, target := range []string{
		"/../go.mod", "/%2e%2e/go.mod", "/..%2fgo.mod", "/sub/../../go.mod", "/..%5cgo.mod", "//" + top + "/go.mod",
		"/.git/config", "/../.git/config", "/../.bdd/bdd.sqlite", "/.env", "/_draft.js",
		"/up.js", "/absolute.js", "/top/", "/top/go.mod", "/git/config",
		"/sub/", // no listings
	} {
		if rec := get(h, target); rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("%s: %d %q", target, rec.Code, rec.Body)
		}
	}
	for _, name := range []string{"../go.mod", "/go.mod", "", "sub/../../go.mod", filepath.Join(top, "go.mod")} {
		if _, err := Dir(web).Open(name); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("open %q: %v", name, err)
		}
	}
}

func TestMissingFilesAreNamed(t *testing.T) {
	_, web := checkout(t)
	var log strings.Builder
	h := Handler(Dir(web), &log)
	if err := os.Remove(filepath.Join(web, "index.html")); err != nil {
		t.Fatal(err)
	}
	for target, file := range map[string]string{"/": "index.html", "/gone.js": "gone.js"} {
		rec := get(h, target)
		path := filepath.Join(web, file)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), path) || !strings.Contains(log.String(), path) {
			t.Errorf("%s: %d %q, log %q", target, rec.Code, rec.Body, log.String())
		}
	}
	if _, err := fs.Stat(Dir(filepath.Join(web, "nowhere")), "index.html"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing directory: %v", err)
	}
}
