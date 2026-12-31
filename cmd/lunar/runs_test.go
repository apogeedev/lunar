package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/runtimes"
	"github.com/apogeedev/lunar/internal/tmuxtest"
)

func runBoard(t *testing.T) *board.Store {
	t.Helper()
	store, err := board.Open(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func testRuns(t *testing.T) *runs.Manager {
	t.Helper()
	return testRunsIn(t, t.TempDir())
}

// testRunsIn is testRuns with its store in dir.
func testRunsIn(t *testing.T, dir string) *runs.Manager {
	t.Helper()
	// Its teardown stops the tmux server once the runs' cleanups have run.
	sockets := tmuxtest.Dir(t, "lr")
	m, err := runs.Open(context.Background(), dir, runs.Options{SocketDir: sockets})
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
	store := runBoard(t)
	registerRuns(mux, "token", store, agents, control, func(string) {})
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

	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run, err := agents.Start(ctx, runs.Spec{CardID: "c", Cwd: cwd, Runtime: "fixture"}, "launch-key",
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
	if err := agents.MarkReady(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	for _, event := range []struct{ key, kind, data string }{
		{"work", runs.EventStatus, `{"state":"working"}`},
		{"first", runs.EventRequest, `{"id":"q1","type":"question","async":true,"questions":[{"question":"Format?"},{"question":"Detail?"}]}`},
		{"second", runs.EventRequest, `{"id":"q2","type":"question","async":true,"questions":[{"question":"Name?"}]}`},
	} {
		if _, _, err := agents.Append(ctx, run.ID, event.key, event.kind, json.RawMessage(event.data)); err != nil {
			t.Fatal(err)
		}
	}
	do("GET", "/api/runs", "token", http.StatusOK, `"activity":"working"`)
	do("GET", "/api/runs", "token", http.StatusOK, `"questionIds":["q1","q2"]`)
	if _, _, err := agents.Append(ctx, run.ID, "withdraw", runs.EventResolved, json.RawMessage(`{"id":"q1","outcome":"withdrawn"}`)); err != nil {
		t.Fatal(err)
	}
	do("GET", "/api/runs", "token", http.StatusOK, `"questionIds":["q2"]`)

	do("GET", "/api/runs/other/interaction", "token", http.StatusNotFound, "run_not_found")
	do("GET", "/api/runs/other/events", "token", http.StatusNotFound, "run_not_found")
	do("POST", "/api/runs/other/end", "token", http.StatusNotFound, "run_not_found")
	do("POST", "/api/runs/"+run.ID+"/end", "token", http.StatusOK, `"endReason":"stopped"`)
	do("GET", "/api/runs", "token", http.StatusOK, `{"runs":[]}`)
	do("GET", "/api/cards/c/run", "token", http.StatusOK, `"state":"ended"`)
}

func interruptTestRun(t *testing.T, agents *runs.Manager, run runs.Run) {
	t.Helper()
	ctx := t.Context()
	if err := agents.MarkReady(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		pid, err := agents.WorkerPID(ctx, run.ID)
		if err == nil {
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			break
		}
		if !errors.Is(err, runs.ErrNotFound) || time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		if err := agents.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := agents.Run(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Interrupted {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("run did not become interrupted: %+v", got)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestInterruptedRunAPI(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	ctx := t.Context()
	agents := testRuns(t)
	control := launch.New(agents, nil, launch.Options{})
	mux := http.NewServeMux()
	store := runBoard(t)
	registerRuns(mux, "token", store, agents, control, func(string) {})
	registerInteraction(mux, "token", control)
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	start := func(card string) runs.Run {
		run, err := agents.Start(ctx, runs.Spec{CardID: card, Cwd: cwd, Runtime: "fixture"}, "",
			func(runs.Run) (runs.Command, error) { return runs.Command{Argv: []string{"/bin/sleep", "60"}}, nil })
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	source, live := start("interrupted"), start("live")
	interruptTestRun(t, agents, source)
	request := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1"+path, nil)
		req.Header.Set(sessionHeader, "token")
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, res.Code, res.Body)
		}
		return res
	}
	poll := func() ([]runs.Run, []runs.Run) {
		var result struct {
			Runs, Interrupted []runs.Run
		}
		res := request("GET", "/api/runs")
		if err := json.NewDecoder(res.Body).Decode(&result); err != nil {
			t.Fatal(err)
		}
		return result.Runs, result.Interrupted
	}
	running, interrupted := poll()
	if len(running) != 1 || running[0].ID != live.ID || len(interrupted) != 1 || interrupted[0].ID != source.ID {
		t.Fatalf("live = %+v, interrupted = %+v", running, interrupted)
	}
	for range 2 {
		request("POST", "/api/runs/"+source.ID+"/end")
	}
	if running, interrupted = poll(); len(running) != 1 || running[0].ID != live.ID || len(interrupted) != 0 {
		t.Fatalf("after End: live = %+v, interrupted = %+v", running, interrupted)
	}
	exact := request("GET", "/api/cards/"+source.CardID+"/runs/"+source.ID)
	if !strings.Contains(exact.Body.String(), `"endReason":"exited"`) {
		t.Fatalf("history lost: %s", exact.Body)
	}
}

func TestCardHistoryAPI(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	ctx := context.Background()
	dir := t.TempDir()
	agents := testRunsIn(t, dir)
	mux := http.NewServeMux()
	store := runBoard(t)
	registerRuns(mux, "token", store, agents, launch.New(agents, nil, launch.Options{}), func(string) {})
	get := func(path, token string, status int, contains ...string) {
		t.Helper()
		req := httptest.NewRequest("GET", "http://127.0.0.1"+path, nil)
		req.Header.Set(sessionHeader, token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		for _, want := range contains {
			if rec.Code != status || !strings.Contains(rec.Body.String(), want) {
				t.Errorf("GET %s: status %d, body %q, want %q", path, rec.Code, rec.Body.String(), want)
			}
		}
	}
	sleep := func(runs.Run) (runs.Command, error) { return runs.Command{Argv: []string{"/bin/sleep", "60"}}, nil }
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	spec := runs.Spec{CardID: "c", Cwd: cwd, Runtime: "fixture"}
	parent, err := agents.Start(ctx, spec, "", sleep)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { agents.End(ctx, parent.ID) })
	for _, key := range []string{"one", "two"} {
		if _, _, err := agents.Append(ctx, parent.ID, key, "notice", json.RawMessage(`{"text":"`+key+`"}`)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := agents.End(ctx, parent.ID); err != nil {
		t.Fatal(err)
	}
	child, err := agents.StartContinuation(ctx, spec, "", runs.Continuation{ParentID: parent.ID, Kind: runs.Native}, sleep)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { agents.End(ctx, child.ID) })

	list, exact := "/api/cards/c/runs", "/api/cards/c/runs/"+parent.ID
	for _, path := range []string{list, exact, exact + "/events"} {
		get(path, "wrong", http.StatusForbidden, "no_session")
	}
	get("/api/cards/none/runs", "token", http.StatusOK, `{"runs":[],"total":0}`)
	get(list+"?limit=1", "token", http.StatusOK, `"total":2`, `"id":"`+child.ID+`"`, `"id":"`+parent.ID+`"`,
		`"parentRuntime":"fixture"`)
	get(list+"?limit=0", "token", http.StatusBadRequest, "invalid")
	get(list+"?before=missing", "token", http.StatusNotFound, "run_not_found")
	get(exact, "token", http.StatusOK, `"ancestry":[]`, `"ancestryBroken":false`, `"id":"`+parent.ID+`"`)
	get("/api/cards/c/runs/"+child.ID, "token", http.StatusOK, `"through":2`, `"sourceSeq":2`)
	get(exact+"/events?before=2", "token", http.StatusOK, `"text":"one"`)
	for _, path := range []string{"/api/cards/other/runs/" + parent.ID, "/api/cards/other/runs/" + parent.ID + "/events",
		"/api/cards/c/runs/missing", "/api/cards/c/runs/missing/events"} {
		get(path, "token", http.StatusNotFound, `{"error":"run_not_found"}`)
	}

	// A stored native edge to another runtime is not followed, and the child's
	// own record stays readable.
	other := spec
	other.Runtime = "other"
	if _, err := agents.End(ctx, child.ID); err != nil {
		t.Fatal(err)
	}
	wrong, err := agents.Start(ctx, other, "", sleep)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agents.End(ctx, wrong.ID); err != nil {
		t.Fatal(err)
	}
	last, err := agents.StartContinuation(ctx, spec, "", runs.Continuation{ParentID: child.ID, Kind: runs.Native}, sleep)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { agents.End(ctx, last.ID) })
	if _, _, err := agents.Append(ctx, last.ID, "own", "notice", json.RawMessage(`{"text":"own"}`)); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "runs", "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE runs SET parent_run_id = ?, source_seq = 0 WHERE id = ?`, wrong.ID, last.ID); err != nil {
		t.Fatal(err)
	}
	exact = "/api/cards/c/runs/" + last.ID
	get(exact, "token", http.StatusOK, `"ancestry":[]`, `"ancestryBroken":true`, `"id":"`+last.ID+`"`)
	get(exact+"/events", "token", http.StatusOK, `"text":"own"`)
}

func TestReadingHistoryReportsTheCard(t *testing.T) {
	agents := testRuns(t)
	// A run that cannot start needs no session.
	_, err := agents.Start(context.Background(), runs.Spec{CardID: "c", Cwd: t.TempDir(), Runtime: "claude"}, "",
		func(runs.Run) (runs.Command, error) { return runs.Command{}, runs.ErrNoRuntime })
	if !errors.Is(err, runs.ErrNoRuntime) {
		t.Skipf("no run to read: %v", err)
	}
	var opened []string
	mux := http.NewServeMux()
	store := runBoard(t)
	registerRuns(mux, "token", store, agents, nil, func(id string) { opened = append(opened, id) })
	for _, card := range []string{"c", "none"} {
		req := httptest.NewRequest("GET", "http://127.0.0.1/api/cards/"+card+"/runs", nil)
		req.Header.Set(sessionHeader, "token")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body)
		}
	}
	if len(opened) != 1 || opened[0] != "c" {
		t.Errorf("opened %v", opened)
	}
}

func TestNoticeSummarizers(t *testing.T) {
	var auth runtimes.AuthState
	claude, opencode := runtimes.Row{ID: "claude"}, runtimes.Row{ID: "opencode"}
	changes := 0
	detect := noticeSummarizers(func(context.Context) runtimes.Snapshot {
		codex := runtimes.Row{ID: "codex"}
		codex.Auth.State = auth
		return runtimes.Snapshot{Runtimes: []runtimes.Row{claude, codex, opencode}}
	}, func() { changes++ })
	for i, step := range []struct {
		auth runtimes.AuthState
		want int
	}{{runtimes.AuthSignedOut, 1}, {runtimes.AuthSignedOut, 1}, {runtimes.AuthSignedIn, 2}, {runtimes.AuthSignedIn, 2}, {runtimes.AuthSignedOut, 3}} {
		auth = step.auth
		if detect(context.Background()); changes != step.want {
			t.Errorf("step %d: %d changes, want %d", i, changes, step.want)
		}
	}
	claude.Auth.State = runtimes.AuthSignedIn
	detect(t.Context())
	opencode.Version.Value = "2.5.1"
	detect(t.Context())
	if changes != 5 {
		t.Errorf("got %d changes, want 5", changes)
	}
}

func TestSummaryDisabledInHistory(t *testing.T) {
	dir := t.TempDir()
	agents := testRunsIn(t, dir)
	store := runBoard(t)
	mux := http.NewServeMux()
	registerRuns(mux, "token", store, agents, nil, func(string) {})
	registerSettings(mux, store, agents, nil)
	db, err := sql.Open("sqlite", filepath.Join(dir, "runs", "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, runtime := range []string{"fixture", "codex", "claude", "opencode"} {
		if _, err := db.Exec(`INSERT INTO runs(id,card_id,cwd,runtime,model,effort,mode,state,socket,created_at)
			VALUES(?, 'c','/',?,'m','high','auto','ended','',1)`, runtime, runtime); err != nil {
			t.Fatal(err)
		}
	}
	check := func(disabled string) {
		t.Helper()
		rec := call(mux, "GET", "/api/cards/c/runs", "", "", sessionHeader, "token")
		var out struct {
			Runs []struct {
				Runtime         string
				SummaryDisabled *bool
			}
		}
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil || len(out.Runs) != 4 {
			t.Fatal(rec.Body)
		}
		for _, run := range out.Runs {
			if (run.SummaryDisabled != nil) != (run.Runtime == disabled) || run.SummaryDisabled != nil && !*run.SummaryDisabled {
				t.Errorf("disabled %s: %s", disabled, rec.Body)
			}
		}
	}
	check("opencode")
	// An unavailable model is still enabled. No worker tick has occurred.
	rec := call(mux, "PUT", "/api/settings/summarization", "", `{"summarization":{"codex":"codex","claude":"disabled","opencode":"opencode","openCodeModel":"missing/model"}}`)
	if rec.Code != 204 {
		t.Fatal(rec.Body)
	}
	check("claude")
	run, err := agents.Run(t.Context(), "opencode")
	if err != nil || run.SummaryWork.Stage != runs.SummarySkipped {
		t.Fatalf("missed disabled end: %+v %v", run, err)
	}
}
