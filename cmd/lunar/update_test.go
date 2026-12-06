package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lunar/internal/board"
	"lunar/internal/runtimes"
)

func updateHandler(t *testing.T, scripts map[string]string) (http.Handler, string) {
	t.Helper()
	bin := t.TempDir()
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	store, err := board.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	opts := runtimes.Options{Path: bin, Env: []string{}, Timeout: 3 * time.Second}
	flows := newOnboarding(opts)
	t.Cleanup(flows.Close)
	h, err := newHandler(store, appDetect(opts), flows, opts)
	if err != nil {
		t.Fatal(err)
	}
	return h, bin
}

func postUpdate(t *testing.T, h http.Handler, id string, withSession bool) *httptest.ResponseRecorder {
	t.Helper()
	if withSession {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1:7420/api/session", nil))
		var sess struct{ Token string }
		json.Unmarshal(rec.Body.Bytes(), &sess)
		req := httptest.NewRequest("POST", "http://127.0.0.1:7420/api/runtimes/"+id+"/update", nil)
		req.Header.Set(sessionHeader, sess.Token)
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		return out
	}
	out := httptest.NewRecorder()
	h.ServeHTTP(out, httptest.NewRequest("POST", "http://127.0.0.1:7420/api/runtimes/"+id+"/update", nil))
	return out
}

// A Claude update runs only claude's own updater, and readiness comes from the
// re-probed executable, not from the updater's exit.
func TestUpdateEndpointReprobesTheNamedRuntime(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "ver")
	other := filepath.Join(dir, "codex-ran")
	os.WriteFile(state, []byte("2.0.0"), 0o600)
	h, _ := updateHandler(t, map[string]string{
		"claude": `case "$1" in
--version) /bin/cat ` + state + `;;
update) echo 2.2.0 > ` + state + `;;
auth) echo '{"loggedIn":true}';;
esac`,
		"codex": "echo ran >> " + other + "\necho 'codex 0.200.0'",
	})
	if rec := postUpdate(t, h, "claude", false); rec.Code != http.StatusForbidden {
		t.Fatalf("without session: %d", rec.Code)
	}
	rec := postUpdate(t, h, "claude", true)
	var res runtimes.UpdateResult
	json.Unmarshal(rec.Body.Bytes(), &res)
	if rec.Code != 200 || res.State != runtimes.Updated || res.Row.ID != "claude" || res.Row.Version.State != runtimes.VersionSupported {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(other); err == nil {
		t.Fatal("another runtime was run")
	}
}

func TestUpdateEndpointFailureKeepsGuidanceAndOthersUsable(t *testing.T) {
	h, _ := updateHandler(t, map[string]string{
		"claude": `case "$1" in
--version) echo 2.0.0;;
update) echo "EACCES secret" >&2; exit 1;;
auth) echo '{"loggedIn":true}';;
esac`,
	})
	rec := postUpdate(t, h, "claude", true)
	var res runtimes.UpdateResult
	json.Unmarshal(rec.Body.Bytes(), &res)
	if res.State != runtimes.UpdateManual || !strings.Contains(res.Guidance, "package manager") || strings.Contains(rec.Body.String(), "EACCES") {
		t.Fatalf("%s", rec.Body)
	}
	if res.Row.Version.State != runtimes.VersionOutdated {
		t.Fatalf("row %+v", res.Row.Version)
	}
	if rec := postUpdate(t, h, "nope", true); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown runtime: %d", rec.Code)
	}
}

// OpenCode installed somewhere Lunar cannot map to a channel gets guidance
// instead of a guessed command.
func TestUpdateEndpointOpenCodeUnknownChannel(t *testing.T) {
	h, _ := updateHandler(t, map[string]string{"opencode": "case \"$1\" in --version) echo 1.0.0;; esac"})
	rec := postUpdate(t, h, "opencode", true)
	var res runtimes.UpdateResult
	json.Unmarshal(rec.Body.Bytes(), &res)
	if rec.Code != 200 || res.State != runtimes.UpdateManual || res.Guidance == "" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}
