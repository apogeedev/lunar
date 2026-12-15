//go:build integration

package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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
	mu     sync.Mutex
	bodies []string
}

func (s *stubModel) seen() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.bodies, "\n")
}

// count is the number of agent requests the model has served.
func (s *stubModel) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

// request is the body of the i-th agent request, or "" if there is none yet.
func (s *stubModel) request(i int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i < 0 || i >= len(s.bodies) {
		return ""
	}
	return s.bodies[i]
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
		s.mu.Unlock()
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
	case last != "tool" && strings.Contains(user, "BASH"):
		call("bash", map[string]string{"command": "echo from-the-tool", "description": "echo"})
	case last != "tool" && strings.Contains(user, "ASK"):
		call("question", map[string]any{"questions": []any{
			map[string]any{"question": "Pick?", "header": "Pick", "multiple": true, "options": []any{
				map[string]string{"label": "A", "description": "a"}, map[string]string{"label": "B", "description": "b"}}},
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

func newWorld(t *testing.T) *world {
	for _, bin := range []string{"opencode", "tmux"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Fatalf("%s is not on PATH", bin)
		}
	}
	model := &stubModel{}
	server := httptest.NewServer(model)
	t.Cleanup(server.Close)

	home := t.TempDir()
	for key, dir := range map[string]string{"HOME": "", "XDG_CONFIG_HOME": ".config",
		"XDG_DATA_HOME": ".local/share", "XDG_CACHE_HOME": ".cache", "XDG_STATE_HOME": ".local/state"} {
		t.Setenv(key, filepath.Join(home, dir))
	}
	config := `{"model":"stub/m","small_model":"stub/m","permission":{"bash":"ask","edit":"deny"},
		"provider":{"stub":{"npm":"@ai-sdk/openai-compatible","options":{"baseURL":"` + server.URL + `/v1","apiKey":"k"},
		"models":{"m":{"variants":{"high":{"reasoningEffort":"high"}}}}}}}`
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

func (w *world) launch(prompt string) runs.Run {
	w.t.Helper()
	w.cards++
	card, err := w.store.CreateCard(w.ctx, "demo", fmt.Sprint("card ", w.cards), "")
	if err != nil {
		w.t.Fatal(err)
	}
	run, err := w.control.Launch(w.ctx, launch.Request{Key: card.ID, CardID: card.ID, FolderID: w.folder,
		Runtime: "opencode", Model: "stub/m", Effort: "high", Prompt: prompt})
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
	for deadline := time.Now().Add(45 * time.Second); ; time.Sleep(100 * time.Millisecond) {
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

const idle = `status {"state":"idle"}`

func TestIntegrationOpenCodeAdapter(t *testing.T) {
	w := newWorld(t)
	prompt := "BASH please\n  indented ünïcode $(false) ;"
	first, second := w.launch(prompt), w.launch("ASK me")

	// No trust dialog: readiness leads straight to the kickoff.
	a := w.until(first.ID, "permission", asking)
	b := w.until(second.ID, "question", asking)
	if a.Kickoff.State != runs.Delivered || b.Kickoff.State != runs.Delivered || a.Trust != nil {
		t.Fatalf("kickoffs: %+v %+v", a.Kickoff, b.Kickoff)
	}
	if a.Run.RuntimeSession == "" || a.Run.RuntimeSession == b.Run.RuntimeSession {
		t.Fatalf("sessions: %q %q", a.Run.RuntimeSession, b.Run.RuntimeSession)
	}
	seen := w.model.seen()
	if !strings.Contains(seen, "You were started from Lunar on card") || !strings.Contains(seen, `"reasoning_effort":"high"`) {
		t.Fatal("system context or variant did not reach the model")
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
	w.until(first.ID, "rejection", has(`"outcome":"reject"`, "rejected permission", `"error":true`, idle))
	if err := w.control.Respond(w.ctx, first.ID, a.Request.ID, launch.Answer{Outcome: "once"}); err == nil {
		t.Fatal("a stale request took an answer")
	}

	answers := []launch.Reply{{Selected: []string{"A", "B"}}, {Selected: []string{"x"}, Text: "because, A"}}
	if err := w.control.Respond(w.ctx, second.ID, b.Request.ID, launch.Answer{Answers: answers}); err != nil {
		t.Fatal(err)
	}
	w.until(second.ID, "answer", has(`"outcome":"answered"`, `"text":"because, A"`, "Hello world", idle))

	// A follow-up is delivered after the idle report, and a provider error shows.
	if err := w.control.Send(w.ctx, second.ID, launch.Input{ID: "f1", Text: "FAIL now"}); err != nil {
		t.Fatal(err)
	}
	w.until(second.ID, "provider error", has("stub rejected the key"))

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

func TestIntegrationOpenCodeYOLO(t *testing.T) {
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

// Ending a YOLO run must not approve what it was waiting on.
func TestIntegrationOpenCodeYOLOEnd(t *testing.T) {
	w := newWorld(t)
	if err := w.store.SetPermissionMode(w.ctx, board.ModeYOLO); err != nil {
		t.Fatal(err)
	}
	run := w.launch("BASH")
	// Ticks stop at the first sight of the permission. One that comes before the
	// next tick is still unanswered.
	var srv *Server
	var session string
	for deadline := time.Now().Add(45 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		st, s, err := w.adapter.open(run.ID)
		if err == nil && st.Session != "" {
			srv, session = s, st.Session
			if p, err := srv.pending(w.ctx, session, newLiveRun()); err == nil && len(p) > 0 {
				break
			}
		}
		view, err := w.control.View(w.ctx, run.ID)
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("no permission: %+v %v", view, err)
		}
		if view.Kickoff.State != runs.Delivered {
			if err := w.control.Step(w.ctx, run.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	req, err := http.NewRequestWithContext(w.ctx, "GET", srv.base+"/event", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(srv.user, srv.pass)
	stream, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	events := make(chan string)
	go func() {
		b, _ := io.ReadAll(stream.Body)
		events <- string(b)
	}()
	if _, err := w.control.End(w.ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if got := <-events; strings.Contains(got, "permission.replied") {
		t.Fatalf("ending approved a tool: %s", got)
	}
}

// restart replaces the controller and adapter, as a restart of Lunar does.
func (w *world) restart() {
	w.adapter = NewAdapter(w.adapter.dir)
	w.control = launch.New(w.agents, w.store, launch.Options{Workspace: w.root,
		Adapters: map[string]launch.Adapter{"opencode": w.adapter}})
}

// An acknowledged decision reaches the transcript even if Lunar restarts, or the
// run ends, before the next poll.
func TestIntegrationOpenCodeUnpolledDecisions(t *testing.T) {
	w := newWorld(t)
	respond := func(prompt string, ans launch.Answer) runs.Run {
		run := w.launch(prompt)
		view := w.until(run.ID, "request", asking)
		if err := w.control.Respond(w.ctx, run.ID, view.Request.ID, ans); err != nil {
			t.Fatal(err)
		}
		return run
	}
	question := respond("ASK", launch.Answer{Outcome: "reject"})
	w.restart()
	w.until(question.ID, "rejected question", has(`"outcome":"rejected"`))
	permission := respond("BASH", launch.Answer{Outcome: "reject"})
	w.restart()
	w.until(permission.ID, "rejected permission", has(`"outcome":"reject"`, "rejected permission"))

	answered := respond("ASK", launch.Answer{Answers: []launch.Reply{
		{Selected: []string{"B", "A"}}, {Text: "x, né"}}})
	if _, err := w.agents.End(w.ctx, answered.ID); err != nil {
		t.Fatal(err)
	}
	if err := w.control.Tick(w.ctx); err != nil {
		t.Fatal(err)
	}
	w.control.Wait()
	want := `"outcome":"answered","answers":[{"selected":["B","A"]},{"selected":[],"text":"x, né"}]`
	if events := w.events(answered.ID); !strings.Contains(events, want) {
		t.Fatal(events)
	}
}

// A reply finished while Lunar was away is recorded, once, though its server is
// gone when Lunar returns.
func TestIntegrationOpenCodeUnpolledReply(t *testing.T) {
	w := newWorld(t)
	run := w.launch("Hi")
	w.until(run.ID, "first reply", has("Hello world", idle))
	run, err := w.agents.Run(w.ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.adapter.Submit(w.ctx, run, nil, "LONG"); err != nil {
		t.Fatal(err)
	}
	st, srv, err := w.adapter.open(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for done := false; !done; time.Sleep(100 * time.Millisecond) {
		var messages []message
		if err := srv.call(w.ctx, "GET", "/session/"+st.Session+"/message", nil, &messages); err != nil {
			t.Fatal(err)
		}
		done = len(messages) == 4 && messages[3].Info.Time.Completed != 0
	}
	if _, err := w.agents.End(w.ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(w.events(run.ID), "end of it") {
		t.Fatal("the reply was polled")
	}
	w.restart()
	if err := w.control.Tick(w.ctx); err != nil {
		t.Fatal(err)
	}
	w.control.Wait()
	events := w.events(run.ID)
	if strings.Count(events, "end of it") != 1 || strings.Count(events, `"partial":false,"role":"assistant","text":"Hello world"`) != 1 {
		t.Fatalf("%.3000s", events)
	}
}

// An export that hangs holds up no other run.
func TestIntegrationOpenCodeSlowExport(t *testing.T) {
	w := newWorld(t)
	ended, other := w.launch("Hi"), w.launch("Hi")
	w.until(ended.ID, "first reply", has("Hello world", idle))
	w.until(other.ID, "first reply", has("Hello world", idle))

	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	w.adapter.Path = filepath.Join(dir, "opencode")
	if err := os.WriteFile(w.adapter.Path, []byte("#!/bin/sh\n: >\"${0%/*}/started\"\nexec /bin/sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := w.agents.End(w.ctx, ended.ID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(w.ctx)
	defer func() { cancel(); w.control.Wait() }()
	if err := w.control.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatal("no export")
		}
	}
	if err := w.agents.PutQueued(w.ctx, other.ID, "q1", "", "meanwhile"); err != nil {
		t.Fatal(err)
	}
	begun := time.Now()
	for {
		if err := w.control.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		view, err := w.control.View(w.ctx, other.ID)
		if err != nil {
			t.Fatal(err)
		}
		if view.Queue.State == runs.Delivered {
			break
		}
		if time.Since(begun) > exportBound/2 {
			t.Fatalf("queue = %+v", view.Queue)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
