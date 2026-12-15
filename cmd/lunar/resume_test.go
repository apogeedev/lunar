package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

func TestResumeAPI(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	ctx := context.Background()
	agents := testRuns(t)
	control := launch.New(agents, nil, launch.Options{})
	mux := http.NewServeMux()
	registerResume(mux, "token", agents, control)
	do := func(method, path, token, body string, status int, contains ...string) {
		t.Helper()
		req := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
		req.Header.Set(sessionHeader, token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Errorf("%s %s: status %d, body %q", method, path, rec.Code, rec.Body.String())
		}
		for _, want := range contains {
			if !strings.Contains(rec.Body.String(), want) {
				t.Errorf("%s %s: body %q lacks %q", method, path, rec.Body.String(), want)
			}
		}
	}
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	start := func(card, key string) runs.Run {
		t.Helper()
		run, err := agents.Start(ctx, runs.Spec{CardID: card, Cwd: cwd, Runtime: "fixture"}, key,
			func(runs.Run) (runs.Command, error) { return runs.Command{Argv: []string{"/bin/sleep", "60"}}, nil })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { agents.End(ctx, run.ID) })
		return run
	}
	older := start("c", "k1")
	if _, err := agents.End(ctx, older.ID); err != nil {
		t.Fatal(err)
	}
	live := start("c", "k2")
	elsewhere := start("d", "k3")

	for _, route := range [][2]string{{"GET", "/resume"}, {"GET", "/briefing?runtime=codex"}, {"POST", "/resume"}} {
		do(route[0], "/api/cards/c/runs/"+older.ID+route[1], "wrong", "{}", http.StatusForbidden, "no_session")
	}

	// What can be done: the live run is named, and a runtime without forks has
	// no native resume.
	base := "/api/cards/c/runs/" + older.ID
	do("GET", base+"/resume", "token", "", http.StatusOK, `"live":{`, `"id":"`+live.ID+`"`, `"nativeReason":"no_fork"`)
	do("GET", "/api/cards/c/runs/"+live.ID+"/resume", "token", "", http.StatusOK, `"nativeReason":"live"`)

	// Another card's run, and one that does not exist, are the same unknown run.
	do("GET", "/api/cards/c/runs/"+elsewhere.ID+"/resume", "token", "", http.StatusNotFound, "run_not_found")
	do("GET", "/api/cards/c/runs/nope/resume", "token", "", http.StatusNotFound, "run_not_found")
	do("GET", "/api/cards/c/runs/"+elsewhere.ID+"/briefing?runtime=codex", "token", "", http.StatusNotFound, "run_not_found")
	do("POST", "/api/cards/c/runs/"+elsewhere.ID+"/resume", "token", `{"key":"a","mode":"native"}`, http.StatusNotFound, "run_not_found")

	// A briefing is for a runtime, and a run that is live has none.
	do("GET", base+"/briefing", "token", "", http.StatusBadRequest, "invalid")
	do("GET", base+"/briefing?runtime=codex", "token", "", http.StatusUnprocessableEntity, "no_context")

	// Bad requests reserve nothing.
	do("POST", base+"/resume", "token", `{"key":"a","mode":"other"}`, http.StatusBadRequest, "invalid")
	do("POST", base+"/resume", "token", `{"key":"a","mode":"handoff"}`, http.StatusBadRequest, "invalid")
	do("POST", base+"/resume", "token", `not json`, http.StatusBadRequest, "invalid")
	do("POST", base+"/resume", "token", `{"mode":"native"}`, http.StatusBadRequest, "invalid")

	// A live source cannot be continued, and neither can anything while one
	// run holds the card: the holder is named for Jump to live conversation.
	do("POST", "/api/cards/c/runs/"+live.ID+"/resume", "token", `{"key":"a","mode":"native"}`, http.StatusConflict,
		`"error":"card_busy"`, `"id":"`+live.ID+`"`)
	if got, err := agents.Latest(ctx, "c"); err != nil || got.ID != live.ID {
		t.Fatalf("a refused resume reserved a run: %+v, %v", got, err)
	}
}
