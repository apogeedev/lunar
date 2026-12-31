package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/fileopen"
	"github.com/apogeedev/lunar/internal/runs"
)

func TestOpenFileAPI(t *testing.T) {
	ctx := context.Background()
	store, err := board.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	agents := testRuns(t)

	// A file in a run's folder, in a registered one, in one since removed, and elsewhere.
	file := map[string]string{}
	for _, name := range []string{"run", "registered", "gone", "elsewhere"} {
		dir, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		file[name] = filepath.Join(dir, "a.md")
		if err := os.WriteFile(file[name], nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"registered", "gone"} {
		if _, err := store.AddFolder(ctx, filepath.Dir(file[name])); err != nil {
			t.Fatal(err)
		}
	}
	// Its path now leads elsewhere, so the folder is no longer available.
	if err := os.RemoveAll(filepath.Dir(file["gone"])); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(file["elsewhere"]), filepath.Dir(file["gone"])); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file["elsewhere"], filepath.Join(filepath.Dir(file["run"]), "out.md")); err != nil {
		t.Fatal(err)
	}
	registered := filepath.Dir(file["registered"])
	escape := filepath.Join(registered, "escape.md")
	if err := os.Symlink(file["elsewhere"], escape); err != nil {
		t.Fatal(err)
	}
	// A run that cannot start needs no session.
	if _, err := agents.Start(ctx, runs.Spec{CardID: "c", Cwd: filepath.Dir(file["run"]), Runtime: "claude"}, "",
		func(runs.Run) (runs.Command, error) { return runs.Command{}, runs.ErrNoRuntime }); !errors.Is(err, runs.ErrNoRuntime) {
		t.Skipf("no run to link from: %v", err)
	}
	run, err := agents.Latest(ctx, "c")
	if err != nil {
		t.Fatal(err)
	}

	var ran [][]string
	var failure error
	opener := &fileopen.Opener{OS: "darwin", Run: func(_ context.Context, args ...string) error {
		ran = append(ran, args)
		return failure
	}}
	mux := http.NewServeMux()
	registerFiles(mux, "token", store, agents, opener)
	post := func(token, body string) (int, string) {
		req := httptest.NewRequest("POST", "http://127.0.0.1/api/files/open", strings.NewReader(body))
		req.Header.Set(sessionHeader, token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var out struct{ Error string }
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out.Error
	}
	openBody := func(target, run string, outside *bool) string {
		raw, _ := json.Marshal(struct {
			Target  string `json:"target"`
			Run     string `json:"run"`
			Outside *bool  `json:"outside,omitempty"`
		}{target, run, outside})
		return string(raw)
	}
	body := func(target, run string) string { return openBody(target, run, nil) }
	check := func(name, token, body string, status int, code string, opened ...string) {
		t.Helper()
		ran = nil
		gotStatus, gotCode := post(token, body)
		if gotStatus != status || gotCode != code {
			t.Errorf("%s: %d %q, want %d %q", name, gotStatus, gotCode, status, code)
		}
		if len(opened) == 0 && ran != nil || len(opened) > 0 && (len(ran) != 1 || !slices.Equal(ran[0], opened)) {
			t.Errorf("%s: ran %q, want %q", name, ran, opened)
		}
	}

	check("no token", "", body(file["registered"], ""), http.StatusForbidden, "no_session")
	check("wrong token", "other", body(file["registered"], ""), http.StatusForbidden, "no_session")
	check("registered folder", "token", body(file["registered"], ""), http.StatusNoContent, "", file["registered"])
	check("run folder", "token", body(file["run"]+":12", run.ID), http.StatusNoContent, "", file["run"])
	check("registered folder from a run", "token", body(file["registered"], run.ID), http.StatusNoContent, "", file["registered"])
	check("run folder without the run", "token", body(file["run"], ""), http.StatusForbidden, "file_not_allowed")
	check("elsewhere", "token", body(file["elsewhere"], run.ID), http.StatusForbidden, "file_not_allowed")
	check("absolute symlink leaves the registered folder", "token", body(escape, ""), http.StatusForbidden, "file_not_allowed")
	dotdot := registered + string(filepath.Separator) + ".." + string(filepath.Separator) +
		filepath.Base(filepath.Dir(file["elsewhere"])) + string(filepath.Separator) + filepath.Base(file["elsewhere"])
	check("absolute traversal leaves the registered folder", "token", body(dotdot, ""), http.StatusForbidden, "file_not_allowed")
	check("unavailable folder", "token", body(file["gone"], run.ID), http.StatusForbidden, "file_not_allowed")
	check("unknown run", "token", body(file["registered"], "none"), http.StatusNotFound, "run_not_found")
	check("missing file", "token", body(file["registered"]+"x", ""), http.StatusNotFound, "file_not_found")
	check("relative path", "token", body("./a.md:12", run.ID), http.StatusNoContent, "", file["run"])
	check("relative path that leads outside", "token", body("../"+filepath.Base(filepath.Dir(file["elsewhere"]))+"/a.md", run.ID), http.StatusForbidden, "file_not_allowed")
	check("relative symlink that leads outside", "token", body("out.md", run.ID), http.StatusForbidden, "file_not_allowed")
	check("relative path from an unknown run", "token", body("a.md", "none"), http.StatusNotFound, "run_not_found")
	outside, inside := true, false
	check("outside false", "token", openBody(file["elsewhere"], run.ID, &inside), http.StatusForbidden, "file_not_allowed")
	check("outside with run", "token", openBody(file["elsewhere"], run.ID, &outside), http.StatusNoContent, "", file["elsewhere"])
	check("outside without run", "token", openBody(file["elsewhere"], "", &outside), http.StatusNoContent, "", file["elsewhere"])
	check("outside via relative path", "token", openBody("../"+filepath.Base(filepath.Dir(file["elsewhere"]))+"/a.md", run.ID, &outside), http.StatusNoContent, "", file["elsewhere"])
	check("outside via symlink", "token", openBody("out.md", run.ID, &outside), http.StatusNoContent, "", file["elsewhere"])
	check("ordinary open after override", "token", body(file["elsewhere"], run.ID), http.StatusForbidden, "file_not_allowed")
	savedBody := fmt.Sprintf(`{"target":%q,"saved":true}`, file["elsewhere"])
	check("saved file outside registered folders", "token", savedBody, http.StatusNoContent, "", file["elsewhere"])
	check("saved file with no token", "", savedBody, http.StatusForbidden, "no_session")
	check("missing saved file", "token", fmt.Sprintf(`{"target":%q,"saved":true}`, file["elsewhere"]+"x"), http.StatusNotFound, "file_not_found")
	check("relative saved file", "token", `{"target":"a.md","saved":true}`, http.StatusBadRequest, "invalid")
	check("saved file with a run", "token", fmt.Sprintf(`{"target":%q,"saved":true,"run":%q}`, file["elsewhere"], run.ID), http.StatusBadRequest, "invalid")
	check("saved file with outside true", "token", fmt.Sprintf(`{"target":%q,"saved":true,"outside":true}`, file["elsewhere"]), http.StatusBadRequest, "invalid")
	check("saved file with outside false", "token", fmt.Sprintf(`{"target":%q,"saved":true,"outside":false}`, file["elsewhere"]), http.StatusNoContent, "", file["elsewhere"])
	check("ordinary open after saved file", "token", body(file["elsewhere"], ""), http.StatusForbidden, "file_not_allowed")
	check("outside with no token", "", openBody(file["elsewhere"], run.ID, &outside), http.StatusForbidden, "no_session")
	check("outside with wrong token", "other", openBody(file["elsewhere"], run.ID, &outside), http.StatusForbidden, "no_session")
	check("outside with unknown run", "token", openBody(file["elsewhere"], "none", &outside), http.StatusNotFound, "run_not_found")
	check("missing outside file", "token", openBody(file["elsewhere"]+"x", run.ID, &outside), http.StatusNotFound, "file_not_found")
	// Neither the process's directory nor a registered folder stands in for the run's.
	t.Chdir(filepath.Dir(file["registered"]))
	check("relative path without a run", "token", body("a.md", ""), http.StatusBadRequest, "invalid")
	check("outside relative path without a run", "token", openBody("a.md", "", &outside), http.StatusBadRequest, "invalid")
	check("malformed", "token", "nonsense", http.StatusBadRequest, "invalid")
	failure = errors.New("no app")
	check("failing open", "token", body(file["registered"], ""), http.StatusInternalServerError, "internal", file["registered"])
	opener.OS = "linux"
	check("other system", "token", body(file["registered"], ""), http.StatusNotImplemented, "open_unsupported")
	check("outside on other system", "token", openBody(file["elsewhere"], "", &outside), http.StatusNotImplemented, "open_unsupported")
	check("saved file on other system", "token", savedBody, http.StatusNotImplemented, "open_unsupported")
}

// A remote run's links name files on its machine. None of them is opened here,
// even where the same path is under a registered folder, whether the run is
// live, disconnected or ended.
func TestOpenFileRefusesRemoteRuns(t *testing.T) {
	ctx := context.Background()
	store, err := board.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	agents := testRuns(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "a.md")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddFolder(ctx, dir); err != nil {
		t.Fatal(err)
	}
	// The remote directory has the same path as the registered folder.
	where := runs.RemoteTarget{Installation: "i1", Machine: "m1", Target: "t1", Label: "lab", Cwd: dir}
	run, err := agents.ReserveRemote(ctx, runs.Spec{CardID: "c", Runtime: "claude"}, where, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var ran [][]string
	opener := &fileopen.Opener{OS: "darwin", Run: func(_ context.Context, args ...string) error {
		ran = append(ran, args)
		return nil
	}}
	mux := http.NewServeMux()
	registerFiles(mux, "token", store, agents, opener)
	check := func(name, target string, outside bool) {
		t.Helper()
		body := map[string]any{"target": target, "run": run.ID}
		if outside {
			body["outside"] = true
		}
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", "http://127.0.0.1/api/files/open", strings.NewReader(string(raw)))
		req.Header.Set(sessionHeader, "token")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var out struct{ Error string }
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if rec.Code != http.StatusConflict || out.Error != "remote_run" || ran != nil {
			t.Errorf("%s: %d %q, opened %q", name, rec.Code, out.Error, ran)
		}
	}
	for _, step := range []func() error{
		func() error { return nil },
		func() error { _, err := agents.RemoteDisconnected(ctx, run.ID); return err },
		func() error { _, err := agents.OrphanRemote(ctx, run.ID); return err },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
		check("absolute path under a registered folder", file, false)
		check("relative path", "a.md", false)
		check("outside override", file, true)
	}
}

func TestPublishDownloadConcurrent(t *testing.T) {
	dir := t.TempDir()
	name := "recording.wav"
	original := filepath.Join(dir, name)
	if err := os.WriteFile(original, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 2 {
		temp := filepath.Join(dir, fmt.Sprintf(".tmp-%d", i))
		if err := os.WriteFile(temp, []byte(fmt.Sprint(i)), 0o600); err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			if _, err := publishDownload(t.Context(), temp, dir, name); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	got, err := os.ReadFile(original)
	if err != nil || string(got) != "original" {
		t.Fatalf("original: %q %v", got, err)
	}
	a, errA := os.ReadFile(filepath.Join(dir, "recording 2.wav"))
	b, errB := os.ReadFile(filepath.Join(dir, "recording 3.wav"))
	if errA != nil || errB != nil || string(a)+string(b) != "01" && string(a)+string(b) != "10" {
		t.Fatalf("concurrent publications: %q %q %v %v", a, b, errA, errB)
	}
}

func TestDownloadDiskErrors(t *testing.T) {
	for err, want := range map[error]string{
		syscall.ENOSPC: "downloads_full", syscall.EDQUOT: "downloads_full",
		syscall.EACCES: "downloads_denied", syscall.EROFS: "downloads_denied",
		syscall.ENOENT: "downloads_unavailable",
	} {
		got := downloadDiskError(&os.PathError{Op: "write", Path: "fixture", Err: err})
		if got != want {
			t.Errorf("%v: %q, want %q", err, got, want)
		}
	}
}
