package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/apogeedev/lunar/internal/folderpick"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/runtimes"
	"github.com/apogeedev/lunar/internal/tmuxtest"
)

// testOptions keep an application away from the installed CLIs, the chooser and
// real tmux sessions.
func testOptions(t *testing.T) applicationOptions {
	t.Helper()
	return applicationOptions{
		Picker:   pickFunc(func(context.Context) (string, error) { return "", folderpick.ErrCancelled }),
		Runtimes: runtimes.Options{Path: t.TempDir(), Env: []string{}},
		Runs:     runs.Options{SocketDir: tmuxtest.Dir(t, "lr")},
		Log:      t.Output(),
	}
}

// testApplication opens an application on root, which the test need not stop.
func testApplication(t *testing.T, root string, opts applicationOptions) *application {
	t.Helper()
	app, err := openApplication(context.Background(), root, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.Stop() })
	return app
}

type pickFunc func(context.Context) (string, error)

func (f pickFunc) Pick(ctx context.Context) (string, error) { return f(ctx) }

// ask sends one request from the app page to the application's handler.
func ask(app *application, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set(sessionHeader, token)
	}
	rec := httptest.NewRecorder()
	app.Handler.ServeHTTP(rec, req)
	return rec
}

// openFiles are the write-ahead logs under root. SQLite removes one when the last
// connection to its database closes, so there are none once the cards are closed.
func openFiles(t *testing.T, root string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if strings.HasSuffix(path, "-wal") {
			found = append(found, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestApplicationServesAndStopsWithoutASocket(t *testing.T) {
	root, opts := t.TempDir(), testOptions(t)
	app := testApplication(t, root, opts)
	app.Start(context.Background())

	if rec := ask(app, "GET", "/", "", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<title>Overview · Lunar</title>") ||
		rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("page: %d %v", rec.Code, rec.Header())
	}
	if rec := ask(app, "POST", "/api/projects", "", `{"name":"Atlas"}`); rec.Code != http.StatusCreated {
		t.Errorf("create project: %d %s", rec.Code, rec.Body)
	}
	if rec := ask(app, "GET", "/api/board", "", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"slug":"atlas"`) {
		t.Errorf("board: %d %s", rec.Code, rec.Body)
	}
	// A desktop observer reads the same store.
	if b, err := app.Board.Read(context.Background()); err != nil || len(b.Lanes) != 2 || b.Lanes[1].Slug != "atlas" {
		t.Errorf("observed board %+v, %v", b, err)
	}

	for _, token := range []string{"", "wrong"} {
		if rec := ask(app, "GET", "/api/runs", token, ""); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "no_session") {
			t.Errorf("token %q: %d %s", token, rec.Code, rec.Body)
		}
	}
	var session struct{ Token string }
	if err := json.Unmarshal(ask(app, "GET", "/api/session", "", "").Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	if rec := ask(app, "GET", "/api/runs", session.Token, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `{"runs":[]}`) {
		t.Errorf("runs: %d %s", rec.Code, rec.Body)
	}

	if len(openFiles(t, root)) == 0 {
		t.Error("no write-ahead log while running: openFiles cannot tell that stores are closed")
	}
	for range 2 {
		if err := app.Stop(); err != nil {
			t.Fatal(err)
		}
	}
	if left := openFiles(t, root); len(left) > 0 {
		t.Errorf("still open after Stop: %v", left)
	}
	if _, err := app.Runs.Live(context.Background()); err == nil {
		t.Error("the run store is open after Stop")
	}

	again := testApplication(t, root, opts)
	if rec := ask(again, "GET", "/api/board", "", ""); !strings.Contains(rec.Body.String(), `"slug":"atlas"`) {
		t.Errorf("board after a restart: %s", rec.Body)
	}
}

func TestApplicationUsesTheHostsServices(t *testing.T) {
	dir, opts := t.TempDir(), testOptions(t)
	opts.Web = fstest.MapFS{"index.html": {Data: []byte("another page")}}
	type key struct{}
	opts.Picker = pickFunc(func(ctx context.Context) (string, error) {
		if ctx.Value(key{}) != "request" {
			return "", errors.New("not the request's context")
		}
		return dir, nil
	})
	app := testApplication(t, t.TempDir(), opts)
	if rec := ask(app, "GET", "/", "", ""); rec.Body.String() != "another page" {
		t.Errorf("page %q", rec.Body)
	}
	req := httptest.NewRequest("POST", "http://127.0.0.1/api/folders/pick", nil)
	rec := httptest.NewRecorder()
	app.Handler.ServeHTTP(rec, req.WithContext(context.WithValue(req.Context(), key{}, "request")))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), filepath.Base(dir)) {
		t.Errorf("pick: %d %s", rec.Code, rec.Body)
	}
}

// The answers of a native chooser, through the route that Settings and New
// conversation share.
func TestFolderPickWithAHostsChooser(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(dir, "Über uns 日本")
	shut := filepath.Join(dir, "shut")
	for _, path := range []string{folder, shut} {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(folder, filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shut, 0); err != nil {
		t.Fatal(err)
	}

	var answer string
	var failure error
	var open chan struct{} // if set, receives once the chooser shows, which then waits
	picker := folderpick.NewWith(func(ctx context.Context) (string, error) {
		if open != nil {
			open <- struct{}{}
			<-ctx.Done()
			return "", ctx.Err()
		}
		return answer, failure
	})
	opts := testOptions(t)
	opts.Picker = picker
	app := testApplication(t, t.TempDir(), opts)
	pick := func(name string, status int, contains string) {
		t.Helper()
		rec := ask(app, "POST", "/api/folders/pick", "", "")
		if rec.Code != status || !strings.Contains(rec.Body.String(), contains) {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}

	answer = folder
	pick("folder", http.StatusOK, `"id":1,"name":"Über uns 日本"`)
	pick("the same again", http.StatusOK, `"id":1,`)
	answer = filepath.Join(dir, "alias")
	pick("a link to it", http.StatusOK, `"id":1,"name":"Über uns 日本"`)
	if os.Geteuid() != 0 {
		answer = shut
		pick("unreadable folder", http.StatusUnprocessableEntity, "folder_unavailable")
	}
	failure = folderpick.ErrCancelled
	pick("cancelled", http.StatusNoContent, "")
	failure = errors.New("no panel")
	pick("failed", http.StatusInternalServerError, "internal")

	open = make(chan struct{})
	first := make(chan int, 1)
	go func() { first <- ask(app, "POST", "/api/folders/pick", "", "").Code }()
	<-open
	pick("second chooser", http.StatusConflict, "picker_busy")
	picker.Close()
	if code := <-first; code != http.StatusNoContent {
		t.Errorf("chooser dismissed by quitting: %d", code)
	}
	pick("after quitting", http.StatusNoContent, "")
	if rec := ask(app, "GET", "/api/settings", "", ""); strings.Count(rec.Body.String(), `"id":`) != 1 {
		t.Errorf("folders: %s", rec.Body)
	}
}

func TestApplicationStartupFailureClosesWhatItOpened(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, root string, opts *applicationOptions)
		repair func(t *testing.T, root string, opts *applicationOptions)
	}{
		{"runs", func(t *testing.T, root string, _ *applicationOptions) {
			if err := os.WriteFile(filepath.Join(root, "runs"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, func(t *testing.T, root string, _ *applicationOptions) {
			if err := os.Remove(filepath.Join(root, "runs")); err != nil {
				t.Fatal(err)
			}
		}},
		{"page", func(_ *testing.T, _ string, opts *applicationOptions) { opts.Web = fstest.MapFS{} },
			func(_ *testing.T, _ string, opts *applicationOptions) { opts.Web = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := t.TempDir(), testOptions(t)
			tc.damage(t, root, &opts)
			if app, err := openApplication(context.Background(), root, opts); err == nil || app != nil {
				t.Fatalf("opened %v, %v", app, err)
			}
			if _, err := os.Stat(filepath.Join(root, ".bdd", "bdd.sqlite")); err != nil {
				t.Errorf("failed before the board was open: %v", err)
			}
			if left := openFiles(t, root); len(left) > 0 {
				t.Errorf("still open: %v", left)
			}
			tc.repair(t, root, &opts)
			testApplication(t, root, opts)
		})
	}
	if _, err := openApplication(context.Background(), "relative", testOptions(t)); err == nil {
		t.Error("relative root accepted")
	}
}

func TestApplicationCancellation(t *testing.T) {
	root, opts := t.TempDir(), testOptions(t)
	ctx, cancel := context.WithCancel(context.Background())
	app := testApplication(t, root, opts)
	app.Start(ctx)
	cancel()
	// The background work ends by itself; the stores stay for requests in flight.
	ended := make(chan struct{})
	go func() { app.background.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("background work goes on after cancellation")
	}
	if rec := ask(app, "GET", "/api/board", "", ""); rec.Code != http.StatusOK {
		t.Errorf("board before Stop: %d", rec.Code)
	}
	if err := app.Stop(); err != nil {
		t.Fatal(err)
	}

	if _, err := openApplication(ctx, t.TempDir(), opts); !errors.Is(err, context.Canceled) {
		t.Errorf("opening under a cancelled context: %v", err)
	}
	if left := openFiles(t, root); len(left) > 0 {
		t.Errorf("still open: %v", left)
	}
}

// A host that drains its requests before Stop must not wait for the chooser.
func TestApplicationCancelEndsAnOpenChooser(t *testing.T) {
	bin := t.TempDir()
	opened := filepath.Join(bin, "opened")
	script := "#!/bin/sh\n: > '" + opened + "'\nexec /bin/sleep 60\n"
	if err := os.WriteFile(filepath.Join(bin, "osascript"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	opts := testOptions(t)
	opts.Picker = nil
	app := testApplication(t, t.TempDir(), opts)
	answered := make(chan struct{})
	go func() { ask(app, "POST", "/api/folders/pick", "", ""); close(answered) }()
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(opened); err == nil {
			break
		}
		if time.Since(start) > 10*time.Second {
			t.Fatal("the chooser never opened")
		}
	}
	app.Cancel()
	select {
	case <-answered:
	case <-time.After(10 * time.Second):
		t.Fatal("the request still waits for the chooser")
	}
	if rec := ask(app, "GET", "/api/board", "", ""); rec.Code != http.StatusOK {
		t.Errorf("board before Stop: %d", rec.Code)
	}
	app.Cancel()
	if err := app.Stop(); err != nil {
		t.Error(err)
	}
}

func TestApplicationStopLeavesAgentsInTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	ctx, root, opts := context.Background(), t.TempDir(), testOptions(t)
	cwd, err := filepath.EvalSymlinks(t.TempDir()) // a run's directory is a resolved one
	if err != nil {
		t.Fatal(err)
	}
	app := testApplication(t, root, opts)
	run, err := app.Runs.Start(ctx, runs.Spec{CardID: "c", Cwd: cwd, Runtime: "none", Mode: "auto"}, "",
		func(runs.Run) (runs.Command, error) { return runs.Command{Argv: []string{"/bin/sleep", "60"}}, nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Stop(); err != nil {
		t.Fatal(err)
	}

	if app.Start(ctx); app.cancel != nil {
		t.Error("background work started after Stop")
	}

	again := testApplication(t, root, opts)
	if err := again.Runs.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if live, err := again.Runs.Live(ctx); err != nil || len(live) != 1 || live[0].ID != run.ID || live[0].Disconnected {
		t.Errorf("live after a restart: %+v, %v", live, err)
	}
	if _, err := again.Runs.End(ctx, run.ID); err != nil {
		t.Error(err)
	}
}
