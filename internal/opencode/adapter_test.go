package opencode

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/tmuxtest"
)

const fakeSession = "ses_test"

func fakeRun(t *testing.T, handler http.Handler) (*Adapter, runs.Run) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "opencode" || pass != testSecret || !strings.HasPrefix(r.URL.Path, "/api/") {
			t.Errorf("unauthenticated or unversioned request: %s", r.URL.Path)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	port := server.Listener.Addr().(*net.TCPAddr).Port
	a := NewAdapter(t.TempDir())
	run := runs.Run{ID: "test", State: runs.Ready}
	if err := os.MkdirAll(a.runDir(run.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.runDir(run.ID), "password"), []byte(testSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.save(run.ID, runState{API: 2, Port: port, Session: fakeSession, Created: true, Standing: "standing"}); err != nil {
		t.Fatal(err)
	}
	stopAdapter(t, a, run)
	return a, run
}

func stopAdapter(t *testing.T, a *Adapter, run runs.Run) {
	t.Helper()
	t.Cleanup(func() { a.run(run.ID).stop() })
}

func runMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/event", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"server.connected\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	mux.HandleFunc("GET /api/session", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[],"cursor":{}}`)
	})
	mux.HandleFunc("GET /api/session/active", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":{}}`)
	})
	return mux
}

func noRequests(mux *http.ServeMux) {
	for _, route := range []string{"permission", "form"} {
		mux.HandleFunc("GET /api/session/{session}/"+route, func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `{"data":[]}`)
		})
	}
}

func observeRun(t *testing.T, a *Adapter, run runs.Run, cursor string) launch.Observation {
	t.Helper()
	seen, err := a.Observe(t.Context(), run, "", cursor)
	if err != nil || seen.Phase == launch.Booting {
		t.Fatalf("observe: %+v, %v", seen, err)
	}
	return seen
}

func TestMessagePagesAndRestart(t *testing.T) {
	mux := runMux()
	noRequests(mux)
	var total atomic.Int32
	total.Store(206)
	mux.HandleFunc("GET /api/session/{session}/message", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		order := query.Get("order")
		offset := 0
		count := int(total.Load())
		if next := query.Get("cursor"); next != "" {
			if order != "" {
				t.Error("order sent with cursor")
			}
			order, next, _ = strings.Cut(next, ":")
			offset, _ = strconv.Atoi(next)
		}
		var messages []map[string]any
		for i := offset; i < min(offset+200, count); i++ {
			n := i
			if order == "desc" {
				n = count - 1 - i
			}
			if n == 205 {
				messages = append(messages, map[string]any{"id": "msg_205", "type": "idle", "outcome": "succeeded"})
			} else {
				messages = append(messages, map[string]any{"id": fmt.Sprintf("msg_%d", n), "type": "user", "text": fmt.Sprintf("turn %d", n)})
			}
		}
		cursor := map[string]string{}
		if offset+200 < count {
			cursor["next"] = fmt.Sprintf("%s:%d", order, offset+200)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": messages, "cursor": cursor})
	})
	a, run := fakeRun(t, mux)
	first := observeRun(t, a, run, "")
	check := func(recs []launch.Record, from, until int) {
		t.Helper()
		user := from
		for _, r := range recs {
			if r.Kind == "message" {
				if r.Accepts != fmt.Sprintf("turn %d", user) {
					t.Fatalf("expected turn %d, got %s", user, r.Payload)
				}
				user++
			}
		}
		if user != until {
			t.Fatalf("recorded through turn %d, expected %d", user, until)
		}
	}
	check(first.Records, 0, 205)
	// More than one page arrives while Lunar is away.
	total.Store(409)
	next := NewAdapter(a.dir)
	stopAdapter(t, next, run)
	second := observeRun(t, next, run, first.Cursor)
	check(second.Records, 206, 409)
	if again := observeRun(t, next, run, second.Cursor); len(again.Records) != 0 {
		t.Fatalf("duplicated %d records", len(again.Records))
	}
}

func TestMessagePayloads(t *testing.T) {
	var m message
	err := json.Unmarshal([]byte(`{
		"id":"msg_a","type":"assistant","time":{"completed":42},
		"retry":{"attempt":2,"error":{"message":"retry me"}},
		"content":[{"type":"text","text":"Hello world"},
		{"type":"tool","id":"a","name":"shell","state":{"status":"completed","input":{"command":"pwd"},"content":[{"type":"text","text":"out"}]}},
		{"type":"tool","id":"b","name":"shell","state":{"status":"error","input":{},"error":{"type":"tool","message":"denied"}}}]
	}`), &m)
	if err != nil {
		t.Fatal(err)
	}
	b := batch{seen: make(map[string]bool)}
	b.text(textID(m.ID, 0), "Hello ", true)
	b.message(m, nil)
	b.retry(m, nil, 0)
	b.idle(message{ID: "msg_idle", Outcome: "failed", Error: &sessionError{Message: "provider failed"}})
	want := []string{
		`message {"id":"msg_a:0","partial":true,"role":"assistant","text":"Hello "}`,
		`message {"id":"msg_a:0","partial":false,"role":"assistant","text":"Hello world"}`,
		`tool_call {"id":"msg_a:a","input":{"command":"pwd"},"name":"shell"}`,
		`tool_result {"id":"msg_a:a","output":"out"}`,
		`tool_call {"id":"msg_a:b","input":{},"name":"shell"}`,
		`tool_result {"error":true,"id":"msg_a:b","output":"denied"}`,
		`status {"error":"retry me","stalled":true,"state":"working"}`,
		`status {"state":"working"}`,
		`status {"error":"provider failed","state":"idle"}`,
	}
	var got []string
	for _, r := range b.records {
		got = append(got, r.Kind+" "+string(r.Payload))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("payloads:\n%s", strings.Join(got, "\n"))
	}
}

func dropResponse(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		conn.Close()
	}
}

func TestLostPromptResponseReusesID(t *testing.T) {
	mux := runMux()
	mux.HandleFunc("PUT /api/experimental/session/{session}/instructions/entries/lunar.standing", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	var mu sync.Mutex
	var ids []string
	delivered := map[string]string{}
	mux.HandleFunc("POST /api/session/{session}/prompt", func(w http.ResponseWriter, r *http.Request) {
		var prompt submittedPrompt
		if err := json.NewDecoder(r.Body).Decode(&prompt); err != nil {
			t.Error(err)
		}
		mu.Lock()
		defer mu.Unlock()
		ids = append(ids, prompt.ID)
		delivered[prompt.ID] = prompt.Text
		if len(ids) <= 2 {
			dropResponse(w)
			return
		}
		fmt.Fprint(w, `{"data":{}}`)
	})
	a, run := fakeRun(t, mux)
	const text = "  exact prompt\n"
	if err := a.Submit(t.Context(), run, nil, text); err == nil || errors.Is(err, runs.ErrNotSent) {
		t.Fatalf("expected ambiguous delivery, got %v", err)
	}
	next := NewAdapter(a.dir)
	stopAdapter(t, next, run)
	if err := next.Submit(t.Context(), run, nil, text); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ids) != 3 || len(delivered) != 1 || !strings.HasPrefix(ids[0], "msg_") || delivered[ids[0]] != text {
		t.Fatalf("prompt replay: %v, %v", ids, delivered)
	}
}

func TestLostFormResponseRecoveredWithoutResending(t *testing.T) {
	mux := runMux()
	var mu sync.Mutex
	var posted int
	var answer formAnswer
	const formJSON = `{"id":"frm_question","sessionID":"ses_test","title":"Questions","metadata":{"kind":"question"},
		"fields":[{"key":"q0","type":"string","title":"Choice","description":"Pick one","options":[{"value":"a","label":"A"}]},
			{"key":"q1","type":"multiselect","title":"Many","description":"Pick more","custom":true,
			"options":[{"value":"b","label":"B"},{"value":"c","label":"C"}]}]}`
	mux.HandleFunc("GET /api/session/{session}/permission", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[]}`)
	})
	mux.HandleFunc("GET /api/session/{session}/message", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[],"cursor":{}}`)
	})
	mux.HandleFunc("GET /api/session/{session}/form", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if posted > 0 {
			fmt.Fprint(w, `{"data":[]}`)
		} else {
			fmt.Fprint(w, `{"data":[`+formJSON+`]}`)
		}
	})
	mux.HandleFunc("GET /api/session/{session}/form/frm_question", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"state": map[string]any{"status": "answered", "answer": answer},
		}})
	})
	mux.HandleFunc("POST /api/session/{session}/form/frm_question/reply", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		posted++
		var in struct{ Answer formAnswer }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
		}
		answer = in.Answer
		dropResponse(w)
	})
	a, run := fakeRun(t, mux)
	first := observeRun(t, a, run, "")
	if first.SelectorRequestID != "frm_question" || len(first.Records) != 1 || first.Records[0].Kind != "request" {
		t.Fatalf("form observation: %+v", first)
	}
	payload := first.Records[0].Payload
	ans := launch.Answer{Answers: []launch.Reply{
		{Selected: []string{"A"}}, {Selected: []string{"B", "C"}, Text: "custom"},
	}}
	if err := a.Respond(t.Context(), run, nil, payload, ans); err == nil || errors.Is(err, runs.ErrNotSent) {
		t.Fatalf("expected ambiguous delivery, got %v", err)
	}
	next := NewAdapter(a.dir)
	stopAdapter(t, next, run)
	if err := next.Respond(t.Context(), run, nil, payload, ans); !errors.Is(err, launch.ErrStale) {
		t.Fatalf("expected stale request, got %v", err)
	}
	second := observeRun(t, next, run, first.Cursor)
	want := `{"id":"frm_question","outcome":"answered","answers":[{"selected":["A"]},{"selected":["B","C"],"text":"custom"}]}`
	if len(second.Records) != 1 || second.Records[0].Kind != "resolved" || string(second.Records[0].Payload) != want {
		t.Fatalf("recap: %+v", second.Records)
	}
	mu.Lock()
	defer mu.Unlock()
	if posted != 1 || string(answer["q0"]) != `"a"` || string(answer["q1"]) != `["b","c","custom"]` {
		t.Fatalf("wire answer received %d times: %s", posted, answer)
	}
}

func TestDriveCreatesOneSessionAndOmitsUnsupportedVariant(t *testing.T) {
	mux := runMux()
	noRequests(mux)
	mux.HandleFunc("GET /api/model", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"org/chat","providerID":"local","variants":[{"id":"low"}]}]}`)
	})
	mux.HandleFunc("GET /api/session/{id}/message", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[],"cursor":{}}`)
	})
	var creates atomic.Int32
	mux.HandleFunc("POST /api/session", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID    string
			Model modelRef
		}
		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil || request.ID != fakeSession || request.Model != (modelRef{ID: "org/chat", ProviderID: "local"}) {
			t.Errorf("session create: %+v (%v)", request, err)
		}
		if creates.Add(1) == 1 {
			dropResponse(w)
			return
		}
		fmt.Fprint(w, `{"data":{"id":"ses_test"}}`)
	})
	a, run := fakeRun(t, mux)
	run.Model, run.Effort = "local/org/chat", "high"
	st, err := a.state(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	st.Created = false
	if err := a.save(run.ID, st); err != nil {
		t.Fatal(err)
	}
	seen, err := a.Observe(t.Context(), run, "", "")
	if err != nil || seen.Phase != launch.Booting || creates.Load() != 0 {
		t.Fatalf("read-only startup observation: %+v, %v (%d writes)", seen, err, creates.Load())
	}
	if err := a.Drive(t.Context(), run); err == nil {
		t.Fatal("missing ambiguous create result")
	}
	next := NewAdapter(a.dir)
	stopAdapter(t, next, run)
	if err := next.Drive(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	seen = observeRun(t, next, run, "")
	if seen.RuntimeSession != fakeSession || creates.Load() != 2 {
		t.Fatalf("create recovery: session %s, %d posts", seen.RuntimeSession, creates.Load())
	}
}

func TestStreamUsesTextOrdinalsAndIgnoresGaps(t *testing.T) {
	l := liveRun{text: make(map[string]streamText)}
	l.event(fakeSession, []byte(`{"type":"session.text.delta","data":{"sessionID":"ses_test","assistantMessageID":"msg_a","ordinal":0,"delta":"missing start"}}`))
	l.event(fakeSession, []byte(`{"type":"session.text.started","data":{"sessionID":"ses_test","assistantMessageID":"msg_a","ordinal":0}}`))
	l.event(fakeSession, []byte(`{"type":"session.text.delta","data":{"sessionID":"ses_other","assistantMessageID":"msg_a","ordinal":0,"delta":"other session"}}`))
	l.event(fakeSession, []byte(`{"type":"session.text.delta","data":{"sessionID":"ses_test","assistantMessageID":"msg_a","ordinal":0,"delta":"streamed"}}`))
	m := message{ID: "msg_a", Type: "assistant", Content: []contentBlock{{Type: "reasoning"}, {Type: "text"}}}
	b := batch{seen: make(map[string]bool)}
	b.message(m, l.text)
	if len(b.records) != 1 || string(b.records[0].Payload) != `{"id":"msg_a:0","partial":true,"role":"assistant","text":"streamed"}` {
		t.Fatalf("streamed payload: %+v", b.records)
	}
	m.Content[1].Text, m.Time.Completed = "stored", 1
	b.message(m, l.text)
	b.message(m, l.text)
	if len(b.records) != 2 || string(b.records[1].Payload) != `{"id":"msg_a:0","partial":false,"role":"assistant","text":"stored"}` {
		t.Fatalf("final payload: %+v", b.records)
	}
}

func TestOpenCode1RunCanEndWithoutReopeningItsSession(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	ctx := t.Context()
	sockets := tmuxtest.Dir(t, "lunar-oc-")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	manager, err := runs.Open(ctx, root, runs.Options{SocketDir: sockets})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { manager.Close() })
	store, err := board.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	a := NewAdapter(filepath.Join(root, "opencode"))
	a.Path = filepath.Join(root, "should-never-start")
	c := launch.New(manager, store, launch.Options{Adapters: map[string]launch.Adapter{"opencode": a}})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("contacted the legacy server: %s", r.URL.Path)
		http.NotFound(w, r)
	}))
	t.Cleanup(api.Close)
	spec := runs.Spec{CardID: "legacy", Runtime: "opencode", Cwd: root, Mode: "auto"}
	run, err := manager.StartWithKickoff(ctx, spec, "old", runs.Kickstart{Input: runs.Input{Text: "Earlier turn", Wire: "Earlier turn"}}, func(run runs.Run) (runs.Command, error) {
		if err := os.MkdirAll(a.runDir(run.ID), 0o700); err != nil {
			return runs.Command{}, err
		}
		state := fmt.Sprintf(`{"port":%d,"session":"ses_old","sent":{"old":{"wire":[["old answer"]]}}}`, api.Listener.Addr().(*net.TCPAddr).Port)
		for name, value := range map[string]string{"state.json": state, "password": testSecret} {
			if err := os.WriteFile(filepath.Join(a.runDir(run.ID), name), []byte(value), 0o600); err != nil {
				return runs.Command{}, err
			}
		}
		return runs.Command{Argv: []string{"/bin/sleep", "60"}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.Append(ctx, run.ID, "legacy-message", "message", json.RawMessage(`{"role":"assistant","text":"Earlier reply"}`)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := c.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if ended, err := c.End(ctx, run.ID); err != nil || ended.Live() {
		t.Fatalf("End: %+v, %v", ended, err)
	}
	if state, err := manager.Interaction(ctx, run.ID); err != nil || !state.Closed {
		t.Fatalf("old interaction is still open: %+v, %v", state, err)
	}
	if _, err := os.Stat(filepath.Join(a.runDir(run.ID), "password")); !os.IsNotExist(err) {
		t.Fatalf("legacy credential remains: %v", err)
	}
	events, err := manager.Events(ctx, run.ID, runs.Page{After: new(int64), Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	var notices, earlier int
	for _, event := range events {
		if event.Kind == "notice" && strings.Contains(string(event.Payload), "started with OpenCode 1") {
			notices++
		}
		if event.Kind == "message" && strings.Contains(string(event.Payload), "Earlier reply") {
			earlier++
		}
	}
	if notices != 1 || earlier != 1 {
		t.Fatalf("expected one notice and the earlier reply: %+v", events)
	}
	if err := a.CheckFork(ctx, runs.Run{ID: run.ID, RuntimeSession: "ses_old"}, ""); !errors.Is(err, launch.ErrNativeUnavailable) {
		t.Fatalf("legacy fork: %v", err)
	}
	next, err := manager.Start(ctx, spec, "new", func(runs.Run) (runs.Command, error) {
		return runs.Command{Argv: []string{"/bin/sleep", "60"}}, nil
	})
	if err != nil || next.ID == run.ID || !next.Live() {
		t.Fatalf("card could not start a new run: %+v, %v", next, err)
	}
	if _, err := manager.End(ctx, next.ID); err != nil {
		t.Fatal(err)
	}
}
