//go:build integration

package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/tmuxtest"
)

// stubModel stands in for a provider on loopback. The words of the latest user
// message script what it does.
type stubModel struct {
	mu      sync.Mutex
	bodies  []string
	pause   chan struct{}
	retried bool
}

func (s *stubModel) seen() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.bodies, "\n")
}

func (s *stubModel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
		Tools []any `json:"tools"`
	}
	var raw json.RawMessage
	json.NewDecoder(r.Body).Decode(&raw)
	json.Unmarshal(raw, &in)
	var user, last string
	retry := false
	for _, m := range in.Messages {
		if m.Role == "user" {
			b, _ := json.Marshal(m.Content)
			user = string(b)
		}
		last = m.Role
	}
	// A request without tools is the title generator's.
	if len(in.Tools) == 0 {
		user = ""
	} else {
		s.mu.Lock()
		s.bodies = append(s.bodies, string(raw))
		if strings.Contains(user, "RETRY") && !s.retried {
			retry, s.retried = true, true
		}
		s.mu.Unlock()
	}
	if retry {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"fixture rate limit"}}`)
		return
	}
	if strings.Contains(user, "FAIL") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":{"message":"stub rejected the key"}}`)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(delta map[string]any, finish any) {
		b, _ := json.Marshal(map[string]any{"id": "x", "object": "chat.completion.chunk", "created": 1, "model": "m",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
		fmt.Fprintf(w, "data: %s\n\n", b)
		w.(http.Flusher).Flush()
	}
	call := func(name string, args any) {
		b, _ := json.Marshal(args)
		send(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0,
			"id": fmt.Sprint("call_", time.Now().UnixNano()), "type": "function",
			"function": map[string]any{"name": name, "arguments": string(b)}}}}, nil)
		send(map[string]any{}, "tool_calls")
	}
	switch {
	case last == "user" && strings.Contains(user, "DURABLE-PAUSE"):
		send(map[string]any{"role": "assistant", "content": "Stored before the kill."}, nil)
		call("shell", map[string]string{"command": "echo should-not-run"})
	case last == "user" && strings.Contains(user, "CHILD"):
		call("subagent", map[string]string{"agent": "general", "prompt": "BASH from child", "description": "Run a child command", "model": "stub/m"})
	case last != "tool" && strings.Contains(user, "BASH"):
		call("shell", map[string]string{"command": "echo from-the-tool"})
	case last != "tool" && strings.Contains(user, "ASK"):
		call("question", map[string]any{"questions": []any{
			map[string]any{"question": "Pick?", "header": "Pick", "multiple": true, "options": []any{
				map[string]string{"label": "A", "description": "a"}, map[string]string{"label": "B", "description": "b"}}},
			map[string]any{"question": "Which?", "header": "Which", "options": []any{
				map[string]string{"label": "One", "description": "one"}, map[string]string{"label": "Two", "description": "two"}}},
			map[string]any{"question": "Why?", "header": "Why", "options": []any{
				map[string]string{"label": "x", "description": "x"}}},
		}})
	case strings.Contains(user, "LONG"):
		// More than a pipe holds.
		send(map[string]any{"role": "assistant", "content": strings.Repeat("long ", 60000) + "end of it"}, nil)
		send(map[string]any{}, "stop")
	default:
		for i, word := range []string{"Hel", "lo ", "wor", "ld"} {
			send(map[string]any{"role": "assistant", "content": word}, nil)
			if strings.Contains(user, "PAUSE") && i == 2 {
				select {
				case <-r.Context().Done():
					return
				case <-s.pause:
				}
			}
			if strings.Contains(user, "SLOW") && i == 2 {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(30 * time.Second):
				}
			}
		}
		send(map[string]any{}, "stop")
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

type world struct {
	t       *testing.T
	ctx     context.Context
	agents  *runs.Manager
	store   *board.Store
	control *launch.Controller
	model   *stubModel
	folder  int64
	cards   int
	adapter *Adapter
	root    string
}

func openCode2Profile(t *testing.T) (string, string) {
	t.Helper()
	home := t.TempDir()
	for key, dir := range map[string]string{"HOME": "", "XDG_CONFIG_HOME": ".config",
		"XDG_DATA_HOME": ".local/share", "XDG_CACHE_HOME": ".cache", "XDG_STATE_HOME": ".local/state"} {
		t.Setenv(key, filepath.Join(home, dir))
	}
	t.Setenv("OPENCODE_DISABLE_MODELS_FETCH", "1")
	t.Setenv("OPENCODE_DISABLE_AUTOUPDATE", "1")
	for _, key := range []string{"OPENCODE_DB", "OPENCODE_CONFIG_DIR", "OPENCODE_CONFIG", "OPENCODE_CONFIG_CONTENT"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	path, err := exec.LookPath("opencode")
	if err != nil {
		t.Fatal(err)
	}
	version, err := exec.Command(path, "--version").Output()
	if err != nil || strings.TrimSpace(string(version)) != "opencode v2.5.1" {
		t.Fatalf("put a private OpenCode 2.5.1 on PATH, got %q (%v)", version, err)
	}
	return home, path
}

func newWorld(t *testing.T, profile ...func(home string)) *world {
	for _, bin := range []string{"opencode", "tmux"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Fatalf("%s is not on PATH", bin)
		}
	}
	model := &stubModel{pause: make(chan struct{})}
	server := httptest.NewServer(model)
	t.Cleanup(server.Close)

	home, _ := openCode2Profile(t)
	for _, configure := range profile {
		configure(home)
	}
	config := `{"model":"stub/fallback","permissions":[
		{"action":"shell","resource":"*","effect":"ask"},
		{"action":"edit","resource":"*","effect":"deny"},
		{"action":"subagent","resource":"*","effect":"allow"}],
		"providers":{"stub":{"package":"aisdk:@ai-sdk/openai-compatible","settings":{"baseURL":"` + server.URL + `/v1","apiKey":"fixture"},
		"models":{"fallback":{"name":"Other model"},"m":{"capabilities":{"tools":true},"limit":{"context":32000,"output":2048},
		"variants":[{"id":"high","body":{"fixture_effort":"high"}}]}}}}}`
	if err := os.MkdirAll(filepath.Join(home, ".config/opencode"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".config/opencode/opencode.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	t.Cleanup(cancel)
	root := t.TempDir()
	store, err := board.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	// Its teardown stops the tmux server after the runs are ended below.
	socket := tmuxtest.Dir(t, "lunar-oc-")
	// Keep the process daemon's Unix socket within the fixture's short
	// disposable path, including when outbound networking is sandboxed.
	t.Setenv("OPENCODE_PTY_SOCKET_DIR", socket)
	agents, err := runs.Open(ctx, root, runs.Options{SocketDir: socket})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		live, _ := agents.Live(context.Background())
		for _, r := range live {
			agents.End(context.Background(), r.ID)
		}
		agents.Close()
	})
	folder, err := store.AddFolder(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateProject(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, ctx: ctx, root: root, agents: agents, store: store, model: model, folder: folder.ID}
	w.adapter = NewAdapter(filepath.Join(root, "runs", "opencode"))
	w.control = launch.New(agents, store, launch.Options{Workspace: root,
		Adapters: map[string]launch.Adapter{"opencode": w.adapter}})
	return w
}

// Reconnect to the original pane processes and persisted transcript.
func (w *world) restart() {
	w.adapter.mu.Lock()
	for _, l := range w.adapter.live {
		l.stop()
	}
	w.adapter.mu.Unlock()
	w.adapter = NewAdapter(w.adapter.dir)
	w.control = launch.New(w.agents, w.store, launch.Options{Workspace: w.root,
		Adapters: map[string]launch.Adapter{"opencode": w.adapter}})
}

func (w *world) launch(prompt string) runs.Run {
	w.t.Helper()
	return w.launchModel(prompt, "stub/m", "high")
}

func (w *world) launchModel(prompt, model, effort string) runs.Run {
	w.t.Helper()
	w.cards++
	card, err := w.store.CreateCard(w.ctx, "demo", fmt.Sprint("card ", w.cards), "")
	if err != nil {
		w.t.Fatal(err)
	}
	run, err := w.control.Launch(w.ctx, launch.Request{Key: card.ID, CardID: card.ID, FolderID: w.folder,
		Runtime: "opencode", Model: model, Effort: effort, Prompt: prompt})
	if err != nil {
		w.t.Fatal(err)
	}
	return run
}

func (w *world) events(id string) string {
	w.t.Helper()
	events, err := w.agents.Events(w.ctx, id, runs.Page{After: new(int64), Limit: 200})
	if err != nil {
		w.t.Fatal(err)
	}
	var b strings.Builder
	for _, e := range events {
		fmt.Fprintf(&b, "%s %s\n", e.Kind, e.Payload)
	}
	return b.String()
}

// until ticks the controller until ok holds.
func (w *world) until(id, what string, ok func(launch.View, string) bool) launch.View {
	w.t.Helper()
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if err := w.control.Tick(w.ctx); err != nil {
			w.t.Fatal(err)
		}
		view, err := w.control.View(w.ctx, id)
		if err != nil {
			w.t.Fatal(err)
		}
		events := w.events(id)
		if ok(view, events) {
			return view
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("waiting for %s: %+v\n%s", what, view, events)
		}
	}
}

func has(parts ...string) func(launch.View, string) bool {
	return func(_ launch.View, events string) bool {
		for _, p := range parts {
			if !strings.Contains(events, p) {
				return false
			}
		}
		return true
	}
}

func asking(v launch.View, _ string) bool { return v.Request != nil }

const idle = `"state":"idle"`

func TestIntegrationOpenCode2Adapter(t *testing.T) {
	w := newWorld(t)
	prompt := "BASH please\n  indented ünïcode $(false) ;"
	first, second := w.launch(prompt), w.launch("ASK me")

	// No trust dialog: readiness leads straight to the kickoff.
	a := w.until(first.ID, "permission", asking)
	b := w.until(second.ID, "question", asking)
	w.restart()
	if a.Kickoff.State != runs.Delivered || b.Kickoff.State != runs.Delivered || a.Trust != nil {
		t.Fatalf("kickoffs: %+v %+v", a.Kickoff, b.Kickoff)
	}
	if a.Run.RuntimeSession == "" || a.Run.RuntimeSession == b.Run.RuntimeSession {
		t.Fatalf("sessions: %q %q", a.Run.RuntimeSession, b.Run.RuntimeSession)
	}
	seen := w.model.seen()
	if !strings.Contains(seen, "You were started from Lunar on card") || !strings.Contains(seen, `"fixture_effort":"high"`) {
		st, srv, _ := w.adapter.open(first.ID)
		var info struct{ Model modelRef }
		_ = dataCall(w.ctx, srv, http.MethodGet, sessionPath(st.Session), nil, &info)
		models, _ := list[model](w.ctx, srv, "/model")
		for _, m := range models {
			if m.ProviderID == "stub" {
				t.Logf("catalog model: %+v", m.pill())
			}
		}
		t.Logf("session model: %+v", info.Model)
		t.Fatalf("standing=%t effort=%t model=%t", strings.Contains(seen, "You were started from Lunar on card"), strings.Contains(seen, `"fixture_effort":"high"`), strings.Contains(seen, `"model":"m"`))
	}
	encoded, _ := json.Marshal(prompt)
	if !strings.Contains(seen, string(encoded)) || !strings.Contains(seen, `"model":"m"`) {
		t.Fatal("the original user text did not reach the stub")
	}
	if strings.Contains(w.events(first.ID), "Pick?") || strings.Contains(w.events(second.ID), "from-the-tool") {
		t.Fatal("cross-wired records")
	}

	// Another run's request cannot be answered through this one.
	if err := w.control.Respond(w.ctx, second.ID, a.Request.ID, launch.Answer{Outcome: "once"}); err == nil {
		t.Fatal("approved another run's permission")
	}
	if err := w.control.Respond(w.ctx, first.ID, a.Request.ID, launch.Answer{Outcome: "reject"}); err != nil {
		t.Fatal(err)
	}
	w.until(first.ID, "rejection", has(`"outcome":"reject"`, "The user declined this tool call", `"error":true`, idle))
	if err := w.control.Respond(w.ctx, first.ID, a.Request.ID, launch.Answer{Outcome: "once"}); err == nil {
		t.Fatal("a stale request took an answer")
	}

	answers := []launch.Reply{{Selected: []string{"A", "B"}}, {Selected: []string{"Two"}}, {Selected: []string{"x"}, Text: "because, A"}}
	if err := w.control.Respond(w.ctx, second.ID, b.Request.ID, launch.Answer{Answers: answers}); err != nil {
		t.Fatal(err)
	}
	w.until(second.ID, "answer", has(`"outcome":"answered"`, `"text":"because, A"`, "Hello world", idle))
	if !strings.Contains(w.model.seen(), "A, B") || !strings.Contains(w.model.seen(), "because, A") || !strings.Contains(w.model.seen(), "Two") {
		t.Fatal("the choices did not reach the model")
	}

	// A follow-up is delivered after the idle report, and a provider error shows.
	if err := w.control.Send(w.ctx, second.ID, launch.Input{ID: "f1", Text: "FAIL now"}); err != nil {
		t.Fatal(err)
	}
	w.until(second.ID, "provider error", has("stub rejected the key", `"state":"idle"`))
	if err := w.control.Send(w.ctx, second.ID, launch.Input{ID: "retry", Text: "RETRY once"}); err != nil {
		t.Fatal(err)
	}
	w.until(second.ID, "retry and recovery", func(v launch.View, events string) bool {
		return v.Activity == "idle" && strings.Contains(events, "fixture rate limit") &&
			strings.Contains(events, `"stalled":true`) && strings.Count(events, `"partial":false,"role":"assistant","text":"Hello world"`) == 2
	})

	// Partial text streams; an interrupt keeps the process.
	if err := w.control.Send(w.ctx, first.ID, launch.Input{ID: "f2", Text: "SLOW"}); err != nil {
		t.Fatal(err)
	}
	w.until(first.ID, "partial text", has(`"partial":true`, `"text":"Hello wor"`))
	if err := w.control.Interrupt(w.ctx, first.ID, ""); err != nil {
		t.Fatal(err)
	}
	w.until(first.ID, "interrupt", has("Interrupted."))
	if err := w.control.Send(w.ctx, first.ID, launch.Input{ID: "f3", Text: "again"}); err != nil {
		t.Fatal(err)
	}
	w.until(first.ID, "turn after interrupt", func(v launch.View, events string) bool {
		return v.Queue != nil && v.Queue.State == runs.Delivered && strings.Contains(events, `"text":"Hello world"`)
	})

	// Interrupting a pending question closes it.
	if err := w.control.Send(w.ctx, first.ID, launch.Input{ID: "f4", Text: "ASK again"}); err != nil {
		t.Fatal(err)
	}
	q := w.until(first.ID, "second question", asking)
	if err := w.control.Interrupt(w.ctx, first.ID, q.Request.ID); err != nil {
		t.Fatal(err)
	}
	w.until(first.ID, "question closed", func(v launch.View, _ string) bool { return v.Request == nil })

	if _, err := w.control.End(w.ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if run, err := w.agents.Run(w.ctx, second.ID); err != nil || !run.Live() {
		t.Fatalf("ending one run ended another: %+v %v", run, err)
	}
}

func TestIntegrationOpenCode2YOLO(t *testing.T) {
	w := newWorld(t)
	if err := w.store.SetPermissionMode(w.ctx, board.ModeYOLO); err != nil {
		t.Fatal(err)
	}
	run := w.launch("BASH")
	w.until(run.ID, "auto-approved tool", has("from-the-tool\\n", "Hello world", idle))
	if events := w.events(run.ID); strings.Contains(events, "request {") {
		t.Fatalf("YOLO asked: %s", events)
	}
	// The denied edit tools are never offered, so auto-approval cannot reach them.
	if seen := w.model.seen(); strings.Contains(seen, `"name":"edit"`) || strings.Contains(seen, `"name":"write"`) {
		t.Fatal("a denied tool was offered")
	}
}

func TestIntegrationOpenCode2PermissionChoices(t *testing.T) {
	w := newWorld(t)
	run := w.launch("BASH first")
	view := w.until(run.ID, "allow once request", asking)
	if err := w.control.Respond(w.ctx, run.ID, view.Request.ID, launch.Answer{Outcome: "once"}); err != nil {
		t.Fatal(err)
	}
	w.until(run.ID, "allow once result", has(`"outcome":"once"`, "from-the-tool\\n", idle))
	if err := w.control.Send(w.ctx, run.ID, launch.Input{ID: "always", Text: "BASH again"}); err != nil {
		t.Fatal(err)
	}
	view = w.until(run.ID, "allow always request", asking)
	if err := w.control.Respond(w.ctx, run.ID, view.Request.ID, launch.Answer{Outcome: "always"}); err != nil {
		t.Fatal(err)
	}
	w.until(run.ID, "allow always result", has(`"outcome":"always"`))
	if err := w.control.Send(w.ctx, run.ID, launch.Input{ID: "saved", Text: "BASH with saved approval"}); err != nil {
		t.Fatal(err)
	}
	w.until(run.ID, "saved approval", func(v launch.View, events string) bool {
		return v.Request == nil && strings.Count(events, `"partial":false,"role":"assistant","text":"Hello world"`) == 3
	})
	if got := strings.Count(w.events(run.ID), "request {"); got != 2 {
		t.Fatalf("recorded %d permission requests, expected two", got)
	}
}

func TestIntegrationOpenCode2ChildRequest(t *testing.T) {
	w := newWorld(t)
	parent, sibling := w.launch("CHILD please"), w.launch("Hello sibling")
	view := w.until(parent.ID, "child permission", asking)
	var req requestPayload
	if err := json.Unmarshal(view.Request.Payload, &req); err != nil {
		t.Fatal(err)
	}
	if req.Type != "permission" || req.Session == view.Run.RuntimeSession {
		t.Fatalf("request did not belong to the child: %+v", req)
	}
	_, srv, err := w.adapter.open(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	var child struct{ ParentID string }
	if err := dataCall(w.ctx, srv, http.MethodGet, sessionPath(req.Session), nil, &child); err != nil || child.ParentID != view.Run.RuntimeSession {
		t.Fatalf("child session parent: %+v (%v)", child, err)
	}
	if strings.Contains(w.events(sibling.ID), req.ID) {
		t.Fatal("child question crossed into the sibling run")
	}
	w.restart()
	if err := w.control.Respond(w.ctx, parent.ID, view.Request.ID, launch.Answer{Outcome: "reject"}); err != nil {
		t.Fatal(err)
	}
	w.until(parent.ID, "child permission rejection", has(`"outcome":"reject"`))
}

func TestIntegrationOpenCode2RestartWhileStreaming(t *testing.T) {
	w := newWorld(t)
	run := w.launch("PAUSE here")
	w.until(run.ID, "partial reply", has(`"partial":true`, `"text":"Hello wor"`))
	live := w.adapter.run(run.ID)
	live.mu.Lock()
	subscribed := live.cancel != nil
	live.mu.Unlock()
	if !subscribed {
		t.Fatal("the OpenCode event stream was not connected")
	}
	w.restart()
	close(w.model.pause)
	w.until(run.ID, "complete reply after restart", has(`"partial":false,"role":"assistant","text":"Hello world"`, idle))
	run, err := w.agents.Run(w.ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	st, srv, err := w.adapter.open(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	messages, err := srv.messages(w.ctx, st.Session, "")
	if err != nil {
		t.Fatal(err)
	}
	var stored string
	for _, m := range messages {
		for _, part := range m.Content {
			if part.Type == "text" {
				stored += part.Text
			}
		}
	}
	events := w.events(run.ID)
	if stored != "Hello world" || strings.Count(events, `"partial":false,"role":"assistant","text":"Hello world"`) != 1 ||
		strings.Count(events, `"role":"user","text":"PAUSE here"`) != 1 {
		t.Fatalf("stored reply %q, transcript:\n%s", stored, events)
	}
}

func TestIntegrationOpenCode2Briefing(t *testing.T) {
	w := newWorld(t)
	run := w.launch("Hello")
	view := w.until(run.ID, "first reply", has("Hello world", idle))
	run = view.Run
	if err := w.adapter.SubmitBriefing(w.ctx, run, nil, "fixture briefing", "Answer this"); err != nil {
		t.Fatal(err)
	}
	waitForReplies := func(n int) {
		w.until(run.ID, "reply", func(v launch.View, events string) bool {
			return v.Activity == "idle" && strings.Count(events, `"partial":false,"role":"assistant","text":"Hello world"`) == n
		})
	}
	waitForReplies(2)
	if err := w.adapter.Submit(w.ctx, run, nil, "After briefing"); err != nil {
		t.Fatal(err)
	}
	waitForReplies(3)
	requests := strings.Split(w.model.seen(), "\n")
	if !strings.Contains(requests[len(requests)-2], "fixture briefing") ||
		!strings.Contains(requests[len(requests)-1], "supersedes the previous value") ||
		!strings.Contains(requests[len(requests)-1], "You were started from Lunar on card") {
		t.Fatal("the briefing or restored standing instructions missed their turn")
	}
}

func TestIntegrationOpenCode2UnsupportedForm(t *testing.T) {
	w := newWorld(t)
	run := w.launch("PAUSE")
	w.until(run.ID, "working turn", has(`"partial":true`))
	st, srv, err := w.adapter.open(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	body := json.RawMessage(`{"title":"Fixture number form","fields":[{"key":"number","type":"number","title":"Enter a number"}]}`)
	if err := srv.call(w.ctx, http.MethodPost, sessionPath(st.Session)+"/form", body, nil); err != nil {
		t.Fatal(err)
	}
	v := w.until(run.ID, "unsupported form notice", has("Fixture number form", "must be answered in OpenCode or interrupted"))
	if v.Request != nil {
		t.Fatal("unsupported form was offered for a decision")
	}
	if err := w.control.Interrupt(w.ctx, run.ID, ""); err != nil {
		t.Fatal(err)
	}
	w.until(run.ID, "idle after interrupt", has("Interrupted."))
	var forms []form
	if err := dataCall(w.ctx, srv, http.MethodGet, sessionPath(st.Session)+"/form", nil, &forms); err != nil || len(forms) != 0 {
		t.Fatalf("forms after interrupt: %+v (%v)", forms, err)
	}
}

func TestIntegrationOpenCode2ConcurrentStartup(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "fresh"
		if legacy {
			name = "legacy"
		}
		t.Run(name, func(t *testing.T) {
			legacyDB := os.Getenv("LUNAR_OPENCODE2_LEGACY_DB")
			if legacy && legacyDB == "" {
				t.Skip("set LUNAR_OPENCODE2_LEGACY_DB to a checkpointed copy of an OpenCode 1.x fixture containing a session")
			}
			home, path := openCode2Profile(t)
			if legacy {
				db, err := os.ReadFile(legacyDB)
				if err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(os.Getenv("XDG_DATA_HOME"), "opencode", "opencode.db"), string(db), 0o600)
			}
			t.Setenv("OPENCODE_PASSWORD", "inherited-primary")
			t.Setenv("OPENCODE_SERVER_PASSWORD", "inherited-legacy")
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			a := NewAdapter(t.TempDir())
			a.Path = path
			type result struct{ err error }
			started := make(chan result, 4)
			release := make(chan struct{})
			var peers sync.WaitGroup
			for i := 0; i < cap(started); i++ {
				peers.Go(func() {
					run := runs.Run{ID: fmt.Sprintf("peer-%d", i), Spec: runs.Spec{Cwd: home}}
					command, err := a.Command(ctx, launch.Start{Run: run})
					if err != nil {
						started <- result{err}
						return
					}
					process := exec.CommandContext(ctx, command.Argv[0], command.Argv[1:]...)
					process.Dir = home
					if err := process.Start(); err != nil {
						started <- result{err}
						return
					}
					defer func() { _ = process.Process.Kill(); _ = process.Wait() }()
					st, srv, err := a.open(run.ID)
					if err == nil {
						if st.API != 2 {
							err = fmt.Errorf("run state API = %d, want 2", st.API)
						} else {
							err = waitForMigratedServer(ctx, srv, legacy)
						}
					}
					started <- result{err}
					<-release
				})
			}
			defer func() { close(release); peers.Wait() }()
			for i := 0; i < cap(started); i++ {
				if r := <-started; r.err != nil {
					t.Errorf("a peer server failed to start: %v", r.err)
				}
			}
		})
	}
}

func waitForMigratedServer(ctx context.Context, srv *Server, legacy bool) error {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		var migration struct{ Status string }
		if err := srv.call(ctx, http.MethodGet, "/experimental/migration/v1", nil, &migration); err == nil && migration.Status == "completed" {
			if legacy {
				var sessions []struct{ ID string }
				if err := dataCall(ctx, srv, http.MethodGet, "/session", nil, &sessions); err != nil {
					return err
				}
				if len(sessions) == 0 {
					return fmt.Errorf("no migrated legacy session")
				}
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}
