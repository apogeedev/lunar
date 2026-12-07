package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"lunar/internal/launch"
	"lunar/internal/runs"
)

func testRuns(t *testing.T) *runs.Manager {
	t.Helper()
	// Short, because of the socket path limit.
	sockets, err := os.MkdirTemp("/tmp", "lr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockets) })
	m, err := runs.Open(context.Background(), t.TempDir(), runs.Options{SocketDir: sockets})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

func TestRunAPI(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	ctx := context.Background()
	agents := testRuns(t)
	mux := http.NewServeMux()
	control := launch.New(agents, nil, launch.Options{})
	registerRuns(mux, "token", agents, control)
	registerInteraction(mux, "token", control)
	do := func(method, path, token string, status int, contains string) {
		t.Helper()
		req := httptest.NewRequest(method, "http://127.0.0.1"+path, nil)
		req.Header.Set(sessionHeader, token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != status || !strings.Contains(rec.Body.String(), contains) {
			t.Errorf("%s %s: status %d, body %q", method, path, rec.Code, rec.Body.String())
		}
	}
	do("GET", "/api/runs", "token", http.StatusOK, `{"runs":[]}`)
	do("GET", "/api/cards/c/run", "token", http.StatusOK, "null")

	run, err := agents.Start(ctx, runs.Spec{CardID: "c", Cwd: t.TempDir(), Runtime: "fixture"}, "launch-key",
		func(runs.Run) (runs.Command, error) { return runs.Command{Argv: []string{"/bin/sleep", "60"}}, nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { agents.End(ctx, run.ID) })
	if _, _, err := agents.Append(ctx, run.ID, "k", "text", json.RawMessage(`{"t":1}`)); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/runs", "/api/cards/c/run", "/api/runs/" + run.ID + "/events"} {
		do("GET", path, "wrong", http.StatusForbidden, "no_session")
	}
	do("POST", "/api/runs/"+run.ID+"/end", "", http.StatusForbidden, "no_session")
	do("GET", "/api/runs", "token", http.StatusOK, `"id":"`+run.ID+`"`)
	do("GET", "/api/cards/c/run?key=launch-key", "token", http.StatusOK, `"id":"`+run.ID+`"`)
	do("GET", "/api/cards/c/run?key=other", "token", http.StatusOK, "null")
	do("GET", "/api/cards/other/run?key=launch-key", "token", http.StatusOK, "null")
	do("GET", "/api/runs", "token", http.StatusOK, `"activity":"starting"`)
	do("GET", "/api/runs/"+run.ID+"/events?after=0", "token", http.StatusOK, `"payload":{"t":1}`)
	do("GET", "/api/runs/"+run.ID+"/events?after=1", "token", http.StatusOK, `{"events":[]}`)
	do("GET", "/api/runs/"+run.ID+"/events?after=x", "token", http.StatusBadRequest, "invalid")
	for _, route := range [][2]string{{"POST", "/api/cards/c/run"}, {"GET", "/api/runs/x/interaction"},
		{"POST", "/api/runs/x/trust"}, {"PUT", "/api/runs/x/queue"}, {"DELETE", "/api/runs/x/inputs/i"},
		{"POST", "/api/runs/x/interrupt"}, {"POST", "/api/runs/x/requests/r"}} {
		do(route[0], route[1], "wrong", http.StatusForbidden, "no_session")
	}
	do("GET", "/api/runs/"+run.ID+"/interaction", "token", http.StatusOK, `"kickoff":null`)
	do("GET", "/api/runs/other/interaction", "token", http.StatusNotFound, "run_not_found")
	do("GET", "/api/runs/other/events", "token", http.StatusNotFound, "run_not_found")
	do("POST", "/api/runs/other/end", "token", http.StatusNotFound, "run_not_found")
	do("POST", "/api/runs/"+run.ID+"/end", "token", http.StatusOK, `"endReason":"stopped"`)
	do("GET", "/api/runs", "token", http.StatusOK, `{"runs":[]}`)
	do("GET", "/api/cards/c/run", "token", http.StatusOK, `"state":"ended"`)
}
