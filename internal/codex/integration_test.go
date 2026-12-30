//go:build integration

package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/tmuxtest"
)

// asked is the model Codex named on the turn ending REPEAT-MODEL.
var asked atomic.Value

// model answers the installed Codex in place of a provider. The last user
// message picks what it does, so no account, quota or network is involved.
func model(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, `{"models":[]}`)
		return
	}
	var body struct {
		Model string `json:"model"`
		Input []struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"input"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	last, prompt := "", ""
	replyCount := 0
	for _, in := range body.Input {
		if in.Role == "user" && len(in.Content) > 0 {
			if strings.HasPrefix(in.Content[0].Text, "<send_user_message_question_reply>") {
				replyCount++
			} else {
				prompt, replyCount = in.Content[0].Text, 0
			}
		}
	}
	for i := len(body.Input) - 1; i >= 0 && last == ""; i-- {
		in := body.Input[i]
		switch {
		case strings.HasSuffix(in.Type, "_output"):
			last = "done"
		case in.Role == "user" && len(in.Content) > 0:
			last = in.Content[0].Text
		}
	}
	if strings.HasSuffix(last, "REPEAT-MODEL") {
		asked.Store(body.Model)
	}
	call := fmt.Sprintf("call_%d", time.Now().UnixNano())
	function := func(name string, args any) map[string]any {
		raw, _ := json.Marshal(args)
		return map[string]any{"type": "function_call", "call_id": call, "name": name, "arguments": string(raw)}
	}
	item := map[string]any{"type": "message", "role": "assistant", "id": "msg_" + call,
		"content": []any{map[string]any{"type": "output_text", "text": "Mock reply.\n\n1. one\n2. two"}}}
	var second map[string]any
	// Codex asks for a session title with the message quoted.
	switch title := strings.HasPrefix(last, "Generate a concise"); {
	case title:
	case strings.HasSuffix(last, "ASYNC-TWO"):
		item = function(asyncTool, map[string]any{"questions": []any{
			map[string]any{"title": "Which shape?", "options": []string{"Circle", "Square"}},
		}})
		second = function(asyncTool, map[string]any{"questions": []any{
			map[string]any{"title": "Which texture?", "options": []string{"Smooth", "Rough"}},
		}})
		second["call_id"] = call + "_second"
	case strings.HasSuffix(last, "ASYNC"):
		item = function(asyncTool, map[string]any{"questions": []any{
			map[string]any{"title": "Which `format`?", "options": []string{
				"`PDF`", "HTML", "Text", "Markdown", "CSV", "JSON", "XML", "YAML", "TOML", "EPUB",
			}},
			map[string]any{"title": "Which detail?", "options": []string{"Brief", "Full"}},
			map[string]any{"title": "What else?"},
		}})
	case strings.HasSuffix(last, "ASK"):
		options := func(a, b string) []any {
			return []any{map[string]any{"label": a, "description": "first"}, map[string]any{"label": b, "description": "second"}}
		}
		item = function("request_user_input", map[string]any{"questions": []any{
			map[string]any{"id": "q1", "header": "Color", "question": "Which color?", "options": options("Red", "Blue")},
			map[string]any{"id": "q2", "header": "Size", "question": "Which size?", "options": options("Small", "Large")},
		}})
	case strings.HasSuffix(last, "ESCALATE"):
		item = function("exec_command", map[string]any{"cmd": "echo escalated\n\necho  twice", "sandbox_permissions": "require_escalated",
			"justification": "May I run this outside the sandbox?"})
	case strings.HasSuffix(last, "SCRIPT"):
		item = map[string]any{"type": "custom_tool_call", "call_id": call, "name": "exec", "input": `const echo = (word) => tools.exec_command({cmd: "echo " + word + "\n  echo  twice",
  sandbox_permissions: "require_escalated", justification: "May the script run this?"});
text(await echo("scripted")); text(await echo("scripted"));`}
	case strings.HasSuffix(last, "OVERLAP"):
		// Time for the message to be seen delivered before any dialog shows.
		time.Sleep(2 * time.Second)
		item = map[string]any{"type": "custom_tool_call", "call_id": call, "name": "exec", "input": `const run = (why) => tools.exec_command({cmd: "sleep 4; echo overlapped",
  sandbox_permissions: "require_escalated", justification: why, yield_time_ms: 20000});
text(JSON.stringify(await Promise.all([run("reason A"), run("reason B")])));`}
	case strings.HasSuffix(last, "CROSSED"):
		// Whichever is approved first is over last.
		time.Sleep(2 * time.Second)
		item = map[string]any{"type": "custom_tool_call", "call_id": call, "name": "exec", "input": `const run = (why) => tools.exec_command({cmd: "if mkdir first-crossed 2>/dev/null; then sleep 10; echo slow-crossed; else echo fast-crossed; fi",
  sandbox_permissions: "require_escalated", justification: why, yield_time_ms: 20000});
text(JSON.stringify(await Promise.all([run("crossed A"), run("crossed B")])));`}
	case strings.HasSuffix(last, "TWINS"), strings.HasSuffix(last, "TWINS-QUICK"), strings.HasSuffix(last, "TWINS-TALL"):
		command, reason := "sleep 8; echo twin", "Either twin?"
		switch {
		case strings.HasSuffix(last, "QUICK"):
			command = "echo twin"
		case strings.HasSuffix(last, "TALL"):
			// The dialog fills the pane.
			command, reason = "echo >> started; sleep 12; echo twin", strings.Repeat("Long reason ", 620)
		}
		time.Sleep(2 * time.Second)
		item = map[string]any{"type": "custom_tool_call", "call_id": call, "name": "exec", "input": `const run = () => tools.exec_command({cmd: "` + command + `",
  sandbox_permissions: "require_escalated", justification: "` + reason + `", yield_time_ms: 20000});
text(JSON.stringify(await Promise.all([run(), run()])));`}
	}
	w.Header().Set("content-type", "text/event-stream")
	send := func(kind string, v map[string]any) {
		v["type"] = kind
		raw, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, raw)
		w.(http.Flusher).Flush()
	}
	send("response.created", map[string]any{"response": map[string]any{"id": call}})
	if last != prompt && (strings.HasSuffix(prompt, "ASYNC") && replyCount < 3 || strings.HasSuffix(prompt, "ASYNC-TWO")) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(8 * time.Second):
		}
	}
	if strings.HasSuffix(last, "SLOW") {
		select {
		case <-r.Context().Done():
		case <-time.After(time.Minute):
		}
	}
	send("response.output_item.done", map[string]any{"item": item})
	if second != nil {
		send("response.output_item.done", map[string]any{"item": second})
	}
	send("response.completed", map[string]any{"response": map[string]any{"id": call, "usage": map[string]any{
		"input_tokens": 1, "input_tokens_details": nil, "output_tokens": 1, "output_tokens_details": nil, "total_tokens": 2}}})
}

type session struct {
	t    *testing.T
	ctx  context.Context
	m    *runs.Manager
	c    *launch.Controller
	run  runs.Run
	sent int
}

// until drives the run until ok.
func (s *session) until(what string, ok func(launch.View) bool) launch.View {
	s.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if err := s.c.Step(s.ctx, s.run.ID); err != nil {
			s.t.Log("step:", err)
		}
		v, err := s.c.View(s.ctx, s.run.ID)
		if err != nil {
			s.t.Fatal(err)
		}
		if ok(v) {
			return v
		}
		if time.Now().After(deadline) {
			frame := s.frame()
			raw, _ := json.Marshal(v)
			s.t.Fatalf("no %s\nview %s\nevents %s\nframe:\n%s", what, raw, s.events(), frame)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (s *session) frame() string {
	term, err := s.m.Terminal(s.ctx, s.run.ID)
	if err != nil {
		return ""
	}
	frame, _ := term.Frame(s.ctx)
	return frame
}

// press types a key as someone attached to the pane would.
func (s *session) press(key string) {
	s.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		term, err := s.m.Terminal(s.ctx, s.run.ID)
		if err == nil {
			if _, err = term.Frame(s.ctx); err == nil {
				err = term.Keys(s.ctx, key)
			}
		}
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatal("press ", key, ": ", err)
		}
	}
}

func (s *session) events() string {
	page, err := s.m.Events(s.ctx, s.run.ID, runs.Page{})
	if err != nil {
		s.t.Fatal(err)
	}
	var b strings.Builder
	for _, e := range page {
		fmt.Fprintf(&b, "%s %s\n", e.Kind, e.Payload)
	}
	return b.String()
}

func (s *session) send(text string) {
	s.t.Helper()
	s.sent++
	if err := s.c.Send(s.ctx, s.run.ID, launch.Input{ID: fmt.Sprint("in", s.sent), Replaces: s.queued(), Text: text}); err != nil {
		s.t.Fatal(err)
	}
}

// queued is the ID of the message still waiting, which a send replaces.
func (s *session) queued() string {
	v, err := s.c.View(s.ctx, s.run.ID)
	if err != nil {
		s.t.Fatal(err)
	}
	if v.Queue == nil || v.Queue.State != runs.Queued {
		return ""
	}
	return v.Queue.ID
}

func (s *session) idle(what string) {
	s.t.Helper()
	s.until(what+" delivered and over", func(v launch.View) bool {
		in := v.Queue
		if s.sent == 0 {
			in = v.Kickoff
		}
		activity, err := s.m.Activity(s.ctx, v.Run)
		if err != nil {
			s.t.Fatal(err)
		}
		return in != nil && in.State == runs.Delivered && activity.State == runs.ActivityIdle
	})
}

// TestIntegrationCodexSession runs the installed codex through the shared
// controller: trust, kickoff, follow-ups, questions, approvals, interrupt, end.
func TestIntegrationCodexSession(t *testing.T) {
	for _, bin := range []string{"codex", "tmux", "git"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Fatal(err)
		}
	}
	// Codex draws its composer without rules under NO_COLOR.
	t.Setenv("NO_COLOR", "1")
	server := httptest.NewServer(http.HandlerFunc(model))
	defer server.Close()
	ctx := context.Background()

	home, dir, root := t.TempDir(), t.TempDir(), t.TempDir()
	// A repository is what Codex asks to trust.
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	// The bundled gpt-5.5 entry takes blocking questions only. Enable the
	// async tool in this disposable catalog so the stand-in can invoke both.
	modelsCommand := exec.Command("codex", "debug", "models", "--bundled")
	modelsCommand.Dir = dir
	modelsCommand.Env = append(os.Environ(), "CODEX_HOME="+home)
	catalog, err := modelsCommand.Output()
	if err != nil {
		t.Fatal(err)
	}
	var models struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(catalog, &models); err != nil {
		t.Fatal(err)
	}
	for _, m := range models.Models {
		if m["slug"] == "gpt-5.5" {
			m["experimental_supported_tools"] = []string{"request_user_input_async"}
		}
	}
	catalog, err = json.Marshal(models)
	if err != nil {
		t.Fatal(err)
	}
	catalogPath := filepath.Join(home, "models.json")
	if err := os.WriteFile(catalogPath, catalog, 0o600); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`model_provider = "mock"
model_catalog_json = %q
cli_auth_credentials_store = "file"
[model_providers.mock]
name = "mock"
base_url = %q
wire_api = "responses"
[analytics]
enabled = false
[features]
default_mode_request_user_input = true
code_mode = true
`, catalogPath, server.URL+"/v1")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	// Its teardown stops the tmux server after the deferred calls below.
	sockets := tmuxtest.Dir(t, "lunar-it-")
	store, err := board.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m, err := runs.Open(ctx, root, runs.Options{SocketDir: sockets})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	folder, err := store.AddFolder(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	card, err := store.CreateCard(ctx, "", "Try Codex", "details")
	if err != nil {
		t.Fatal(err)
	}
	options := launch.Options{Workspace: root, Adapters: map[string]launch.Adapter{"codex": New(Options{Home: home})}}
	s := &session{t: t, ctx: ctx, m: m, c: launch.New(m, store, options)}
	prompt := "  look at this\n\tindented $HOME `x` — ünï\n" + strings.Repeat("a long line to fold\n", 80)
	s.run, err = s.c.Launch(ctx, launch.Request{Key: "k", CardID: card.ID, FolderID: folder.ID, Runtime: "codex",
		Model: "gpt-5.5", Effort: "low", Prompt: prompt})
	if err != nil {
		t.Fatal(err)
	}
	defer m.End(ctx, s.run.ID)

	trust := s.until("trust dialog", func(v launch.View) bool { return v.Trust != nil }).Trust
	if err := s.c.Trust(ctx, s.run.ID, trust.ID); err != nil {
		t.Fatal("trust: ", err)
	}
	// Codex then announces a newer model than the one selected. Nothing is
	// pressed or pasted there; the user is told, and the message waits.
	blocked := s.until("model announcement", func(v launch.View) bool { return v.Blocked != "" })
	if blocked.Run.State != runs.Starting || blocked.Kickoff.State != runs.Queued ||
		blocked.Kickoff.Text != prompt || blocked.Request != nil || !strings.Contains(blocked.Blocked, "attach -t") {
		t.Fatalf("blocked launch: %+v %+v", blocked, blocked.Kickoff)
	}
	s.press("Down")
	s.until("existing model highlighted", func(launch.View) bool { return strings.Contains(s.frame(), "› 2. Use existing") })
	s.press("Enter")
	s.idle("long kickoff")
	if v, err := s.c.View(ctx, s.run.ID); err != nil || v.Blocked != "" {
		t.Fatal("still blocked: ", v.Blocked, err)
	}
	// The kickoff ends in a newline, which Codex trims. It is there once, as
	// Codex recorded it, and no notice repeats it.
	if got := s.events(); strings.Count(got, strings.Repeat(`a long line to fold\n`, 79)+"a long line to fold") != 1 {
		t.Fatal("trimmed kickoff not recorded once:\n", got)
	}
	s.send("ASYNC")
	async := s.until("async question", func(v launch.View) bool {
		sc := parse(s.frame())
		return len(v.Questions) == 1 && sc.kind == composerScreen && sc.asyncCount == 3 && sc.openKey != ""
	})
	qid := async.Questions[0].ID
	if async.Activity != runs.ActivityWorking || async.Request != nil {
		t.Fatalf("async request blocked the turn: %+v", async)
	}
	if got := s.events(); strings.Contains(got, "request_user_input_async") || strings.Contains(got, "accepted") ||
		strings.Count(got, "Which `format`?") != 1 {
		t.Fatal("async question was recorded more than once:\n", got)
	}
	// Recreate the adapter and controller, with only the stored cursor.
	options.Adapters = map[string]launch.Adapter{"codex": New(Options{Home: home})}
	s.c = launch.New(m, store, options)
	asyncAnswer := launch.Answer{Answers: []launch.Reply{
		{Selected: []string{"HTML"}},
		{Text: "  !custom detail\n\n1. first\n2. second  "},
		{Text: " /several lines\n  with indentation "},
	}}
	if err := s.c.Respond(ctx, s.run.ID, qid, asyncAnswer); err != nil {
		t.Fatalf("async answer: %v\n%s", err, s.frame())
	}
	s.idle("async answers")
	if got := s.events(); !strings.Contains(got, `"answers":[{"selected":["HTML"]},{"selected":[],"text":"!custom detail\n\n1. first\n2. second"},{"selected":[],"text":"/several lines\n  with indentation"}]`) ||
		strings.Contains(got, "send_user_message_question_reply") {
		t.Fatal("async answers missing or duplicated:\n", got)
	}
	asyncPath, err := sourceRollout(home, async.Run.RuntimeSession)
	if err != nil {
		t.Fatal(err)
	}
	asyncLog, err := os.ReadFile(asyncPath)
	if err != nil {
		t.Fatal(err)
	}
	envelopes := 0
	for row := range strings.SplitSeq(string(asyncLog), "\n") {
		if strings.Contains(row, `"type":"response_item"`) && strings.Contains(row, "<send_user_message_question_reply>") {
			envelopes++
		}
	}
	if envelopes != len(asyncAnswer.Answers) {
		t.Fatalf("got %d reply envelopes, want %d", envelopes, len(asyncAnswer.Answers))
	}

	if err := s.c.Respond(ctx, s.run.ID, qid, asyncAnswer); err == nil {
		t.Fatal("a repeated async answer was accepted")
	}

	s.send("ASYNC-TWO")
	two := s.until("two async calls", func(v launch.View) bool {
		return len(v.Questions) == 2 && strings.Contains(s.frame(), "? 2 questions")
	})
	// A user draft under the queue survives answering and closing it.
	s.press("x")
	s.until("draft under questions", func(launch.View) bool { return strings.Contains(s.frame(), "› x") })
	asyncEarlier, asyncLater := two.Questions[0], two.Questions[1]
	var asyncOffered request
	if err := json.Unmarshal(asyncLater.Payload, &asyncOffered); err != nil {
		t.Fatal(err)
	}
	if err := s.c.Respond(ctx, s.run.ID, asyncLater.ID,
		launch.Answer{Answers: []launch.Reply{{Selected: []string{asyncOffered.Questions[0].Options[0].Label}}}}); err != nil {
		t.Fatalf("answer later question: %v\n%s", err, s.frame())
	}
	s.until("first question and draft kept", func(v launch.View) bool {
		frame := s.frame()
		return len(v.Questions) == 1 && v.Questions[0].ID == asyncEarlier.ID &&
			v.Questions[0].Answer == "" && strings.Contains(frame, "? 1 question") && strings.Contains(frame, "› x")
	})
	s.press("S-Left")
	s.until("open last question", func(launch.View) bool { return parse(s.frame()).kind == asyncScreen })
	// This is the terminal user's Skip key, deliberately outside Lunar's
	// interaction API and restricted to the disposable tmux server.
	attached, err := s.m.Run(ctx, s.run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(ctx, "tmux", "-S", attached.Socket, "send-keys", "-t", attached.Pane.PaneID, "C-]").CombinedOutput(); err != nil {
		t.Fatalf("terminal skip: %v, %s", err, out)
	}
	s.until("terminal skip withdrawn", func(v launch.View) bool {
		return len(v.Questions) == 0 && strings.Contains(s.frame(), "› x")
	})
	if err := s.c.Respond(ctx, s.run.ID, asyncEarlier.ID, launch.Answer{Answers: []launch.Reply{{Text: "late"}}}); !errors.Is(err, launch.ErrStale) {
		t.Fatalf("skipped question was not stale: %v", err)
	}
	s.press("C-c")
	s.idle("skipped async turn")

	s.send("REPEAT-MODEL")
	s.idle("model check")
	if got := asked.Load(); got != "gpt-5.5" {
		t.Fatal("selected model not kept: ", got)
	}
	if got := s.events(); !strings.Contains(got, "a long line to fold") || strings.Contains(got, opening) {
		t.Fatal("kickoff not recorded, or recorded with Lunar's briefing:\n", got)
	}

	for _, text := range []string{"!echo not a shell command", "/status", "  padded @file\n\n", " repeat ", "repeat\n", "repeat"} {
		s.send(text)
		s.idle(text)
	}
	// A literal continuation-line glyph is user content, not the composer's
	// leading cursor marker.
	unicode := "first line\n› second line"
	s.send(unicode)
	s.idle("multiline glyph")
	if got := strings.Count(s.events(), `"text":"first line\n› second line"`); got != 1 {
		t.Fatal("multiline glyph arrived ", got, " times:\n", s.events())
	}

	// Codex trims a message: all inside it arrives exactly, once, and no notice
	// repeats it as written.
	for _, m := range []struct{ written, received string }{
		{"  first\n    second", "first\n    second"},
		{"finish  \n\n", "finish"},
	} {
		s.send(m.written)
		s.idle(m.received)
		message, _ := json.Marshal(m.received)
		written, _ := json.Marshal(m.written)
		got := s.events()
		if n := strings.Count(got, `"text":`+string(message)); n != 1 {
			t.Fatal(string(message), " recorded ", n, " times in\n", got)
		}
		if inner := strings.Trim(string(written), `"`); strings.Contains(got, inner) {
			t.Fatal("repeated as written in\n", got)
		}
	}

	// The words of the empty composer's hint are a message like any other.
	s.send(placeholder)
	s.idle("the hint as a message")
	if got := strings.Count(s.events(), `"text":"`+placeholder+`"`); got != 1 {
		t.Fatal("arrived ", got, " times:\n", s.events())
	}
	// Typed in tmux and not sent, they are a draft that nothing is added to.
	for _, key := range strings.Split(placeholder, "") {
		if key == " " {
			key = "Space"
		}
		s.press(key)
	}
	drawn := func(launch.View) bool { return strings.Contains(s.frame(), "› "+placeholder) }
	s.until("draft", drawn)
	s.send("DO-NOT-COMBINE")
	for range 5 {
		s.until("draft kept", drawn)
		time.Sleep(100 * time.Millisecond)
	}
	if frame, got := s.frame(), s.events(); strings.Contains(frame, "COMBINE") || strings.Contains(got, "COMBINE") {
		t.Fatal("added to a draft:\n", frame, got)
	}
	s.press("C-c")
	s.idle("message after the draft")

	s.send("ASK")
	asked := s.until("question", func(v launch.View) bool { return v.Request != nil }).Request
	// Another server instance carries the question on.
	s.c = launch.New(m, store, options)
	answer := launch.Answer{Answers: []launch.Reply{{Selected: []string{"Blue"}, Text: "my note"}, {Selected: []string{"Large"}}}}
	if err := s.c.Respond(ctx, s.run.ID, asked.ID, answer); err != nil {
		t.Fatal("answer: ", err)
	}
	s.idle("answered turn")
	if got := s.events(); !strings.Contains(got, `{"selected":["Blue"],"text":"my note"},{"selected":["Large"]}`) {
		t.Fatal("answers not recorded:\n", got)
	}
	if err := s.c.Respond(ctx, s.run.ID, asked.ID, answer); err == nil {
		t.Fatal("a late answer was accepted")
	}

	// resolved lists the outcomes recorded for a request.
	resolved := func(id string) string {
		var got []string
		for _, l := range strings.Split(s.events(), "\n") {
			if _, after, ok := strings.Cut(l, fmt.Sprintf(`"id":%q,"outcome":"`, id)); ok {
				got = append(got, strings.TrimSuffix(after, `"}`))
			}
		}
		return strings.Join(got, ",")
	}
	// named is a resolution that gives the choice Lunar made.
	named := func(outcome, id string) string {
		label := map[string]string{"allowed": "Yes, proceed", "denied": "No, and tell Codex what to do differently"}[outcome]
		return fmt.Sprintf(`{"answers":[{"selected":[%q]}],"id":%q,"outcome":%q}`, label, id, outcome)
	}
	// lastEnd is how the rollout says the last turn ended.
	lastEnd := func() (last string) {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(home, "sessions", "*", "*", "*", "*.jsonl"))
		if err != nil || len(files) != 1 {
			t.Fatal("rollouts ", files, err)
		}
		raw, err := os.ReadFile(files[0])
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range strings.Split(string(raw), "\n") {
			var e struct {
				Payload struct {
					Type string `json:"type"`
				} `json:"payload"`
			}
			if json.Unmarshal([]byte(l), &e) == nil && (e.Payload.Type == "task_complete" || e.Payload.Type == "turn_aborted") {
				last = e.Payload.Type
			}
		}
		return last
	}
	for _, outcome := range []string{"allow", "deny"} {
		s.send("ESCALATE")
		pending := s.until("approval", func(v launch.View) bool { return v.Request != nil && v.Request.ID != asked.ID }).Request
		if err := s.c.Respond(ctx, s.run.ID, pending.ID, launch.Answer{Outcome: outcome}); err != nil {
			t.Fatal(outcome, ": ", err)
		}
		s.until(outcome, func(v launch.View) bool {
			activity, _ := m.Activity(ctx, v.Run)
			return v.Request == nil && activity.State == runs.ActivityIdle
		})
		if got, want := resolved(pending.ID), map[string]string{"allow": "allowed", "deny": "denied"}[outcome]; !strings.HasSuffix(got, want) ||
			!strings.Contains(s.events(), named(want, pending.ID)) {
			t.Fatalf("%s resolved %q in\n%s", outcome, got, s.events())
		}
		// The proof by a call's output rests on a denial ending the turn.
		if last, want := lastEnd(), map[string]string{"allow": "task_complete", "deny": "turn_aborted"}[outcome]; last != want {
			t.Fatalf("after %s the turn ended with %q", outcome, last)
		}
		asked = pending
	}
	got := s.events()
	for _, want := range []string{`"type":"permission"`, `"outcome":"allowed"`, `"outcome":"denied"`, "escalated"} {
		if !strings.Contains(got, want) {
			t.Fatal("missing ", want, " in\n", got)
		}
	}

	// A script asks twice for the very same, under one call: the first is
	// allowed and runs, the second is another request and is denied.
	s.send("SCRIPT")
	// What begins sooner after a dialog shows may be another's.
	settled := func() { time.Sleep(startup * time.Millisecond) }
	for _, outcome := range []string{"allow", "deny"} {
		pending := s.until("approval of a script", func(v launch.View) bool { return v.Request != nil && v.Request.ID != asked.ID }).Request
		if !strings.Contains(string(pending.Payload), `"command":"echo scripted\n  echo  twice"`) ||
			!strings.Contains(string(pending.Payload), "May the script run this?") {
			t.Fatalf("not what the script asked for: %s", pending.Payload)
		}
		if activity, err := m.Activity(ctx, s.run); err != nil || activity.State != runs.ActivityAttention {
			t.Fatal("activity ", activity.State, err)
		}
		settled()
		if err := s.c.Respond(ctx, s.run.ID, pending.ID, launch.Answer{Outcome: outcome}); err != nil {
			t.Fatal(outcome, " to a script: ", err)
		}
		want := named(map[string]string{"allow": "allowed", "deny": "denied"}[outcome], pending.ID)
		s.until(outcome+" to a script", func(launch.View) bool { return strings.Contains(s.events(), want) })
		asked = pending
	}
	s.idle("script")

	// A script asks for the same twice at once. The first is approved in tmux
	// before Lunar looks, and is over while the second still waits.
	s.send("OVERLAP")
	s.until("overlap delivered", func(v launch.View) bool { return v.Queue != nil && v.Queue.State == runs.Delivered })
	shows := func(reasons ...string) string {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			for _, reason := range reasons {
				if strings.Contains(s.frame(), "Reason: "+reason) {
					return reason
				}
			}
		}
		t.Fatal("no dialog for ", reasons, " in\n", s.frame())
		return ""
	}
	other := map[string]string{"reason A": "reason B", "reason B": "reason A"}[shows("reason A", "reason B")]
	before := strings.Count(s.events(), `"outcome":"allowed"`)
	s.press("Enter")
	shows(other)
	waiting := s.until("approval of the second", func(v launch.View) bool { return v.Request != nil }).Request
	if !strings.Contains(string(waiting.Payload), other) {
		t.Fatalf("not the second: %s", waiting.Payload)
	}
	s.until("first over", func(launch.View) bool { return strings.Contains(s.events(), `"output":"overlapped\n"`) })
	for range 5 {
		v := s.until("a look", func(launch.View) bool { return true })
		if v.Request == nil || v.Request.ID != waiting.ID || strings.Count(s.events(), `"outcome":"allowed"`) != before {
			t.Fatalf("the first settled the second: %+v\n%s", v.Request, s.events())
		}
	}
	if err := s.c.Respond(ctx, s.run.ID, waiting.ID, launch.Answer{Outcome: "allow"}); err != nil {
		t.Fatal("allow the second: ", err)
	}
	s.until("second allowed", func(launch.View) bool {
		return strings.Contains(s.events(), named("allowed", waiting.ID))
	})
	s.idle("overlap")

	// Nothing but what Codex says of the first tells the second from it. The
	// second is answered while the command of the first still runs.
	ran := func() int { return strings.Count(s.events(), `"output":"twin\n"`) }
	s.send("TWINS")
	first := s.until("approval of a twin", func(v launch.View) bool { return v.Request != nil }).Request
	settled()
	if err := s.c.Respond(ctx, s.run.ID, first.ID, launch.Answer{Outcome: "allow"}); err != nil {
		t.Fatal("allow a twin: ", err)
	}
	second := s.until("approval of the other twin", func(v launch.View) bool { return v.Request != nil && v.Request.ID != first.ID }).Request
	settled()
	// The command of the first is known for its own only if Lunar looked again
	// after it began, and before the second was answered.
	for range 3 {
		s.until("a look", func(launch.View) bool { return true })
	}
	if err := s.c.Respond(ctx, s.run.ID, second.ID, launch.Answer{Outcome: "allow"}); err != nil {
		t.Fatal("allow the other twin: ", err)
	}
	// Codex says that the first was approved before its command is over.
	if got := resolved(first.ID); ran() != 0 || !strings.HasSuffix(got, "allowed") || !strings.Contains(s.events(), named("allowed", first.ID)) {
		t.Fatalf("the first was over, %d ran, resolved %q", ran(), got)
	}
	s.idle("twins")
	if a, b := resolved(first.ID), resolved(second.ID); ran() != 2 || !strings.HasSuffix(a, "allowed") || !strings.HasSuffix(b, "allowed") ||
		strings.Count(a, "allowed") != 1 || strings.Count(b, "allowed") != 1 {
		t.Fatalf("%d ran, resolved %q and %q", ran(), a, b)
	}

	// The second of two is approved in tmux without Lunar seeing it, and is over
	// first. What Codex says on screen settles the first, which Lunar answered, and
	// neither command adds to that.
	s.send("CROSSED")
	first = s.until("approval of the slow one", func(v launch.View) bool { return v.Request != nil }).Request
	unseen := "crossed A"
	if strings.Contains(string(first.Payload), unseen) {
		unseen = "crossed B"
	}
	if err := s.c.Respond(ctx, s.run.ID, first.ID, launch.Answer{Outcome: "allow"}); err != nil {
		t.Fatal("allow the slow one: ", err)
	}
	shows(unseen)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "first-crossed")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the slow one did not start in\n", s.frame())
		}
	}
	s.press("Enter")
	s.until("the fast one over", func(launch.View) bool { return strings.Contains(s.events(), `"output":"fast-crossed\n"`) })
	for range 5 {
		s.until("a look", func(launch.View) bool { return true })
		if got := resolved(first.ID); strings.Count(got, "allowed") != 1 || strings.Contains(s.events(), `"output":"slow-crossed\n"`) {
			t.Fatalf("the first not settled once, or both were over: %q\n%s", got, s.events())
		}
		time.Sleep(250 * time.Millisecond)
	}
	s.idle("crossed")
	if got := resolved(first.ID); strings.Count(got, "allowed") != 1 || !strings.Contains(s.events(), named("allowed", first.ID)) {
		t.Fatalf("the slow one resolved %q\n%s", got, s.events())
	}

	// Dialogs that fill the pane hide what Codex says of the first, and leave the
	// screen as it was when the second takes its place. They are published, but
	// answered in tmux only, and nothing is said of how they went.
	s.send("TWINS-TALL")
	tall := ""
	s.until("approval of a tall twin", func(v launch.View) bool {
		if v.Request != nil {
			t.Fatalf("offered %s", v.Request.Payload)
		}
		for _, l := range strings.Split(s.events(), "\n") {
			if raw, ok := strings.CutPrefix(l, runs.EventRequest+" "); ok && strings.Contains(raw, "Long reason") {
				var req request
				if err := json.Unmarshal([]byte(raw), &req); err != nil {
					t.Fatal(err)
				}
				tall = req.ID
			}
		}
		return tall != ""
	})
	if activity, err := m.Activity(ctx, s.run); err != nil || activity.State != runs.ActivityAttention {
		t.Fatal("activity ", activity.State, err)
	}
	frame := s.frame()
	if got := heads(parse(frame)); len(got) != 0 {
		t.Fatal("the dialog leaves room for ", got)
	}
	for n := range 2 {
		if err := s.c.Respond(ctx, s.run.ID, tall, launch.Answer{Outcome: "allow"}); err == nil {
			t.Fatal("answered a dialog that cannot be told from the next")
		}
		if s.frame() != frame {
			t.Fatal("the dialog can be told by its screen:\n", s.frame())
		}
		s.press("Enter")
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if raw, _ := os.ReadFile(filepath.Join(dir, "started")); len(raw) == n+1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("not ", n+1, " started in\n", s.frame())
			}
		}
	}
	s.idle("tall twins")
	if got := resolved(tall); got != "closed" {
		t.Fatalf("a tall twin resolved %q\n%s", got, s.events())
	}

	// The first is approved and the second denied in tmux between two looks.
	s.send("TWINS-QUICK")
	first = s.until("approval of a quick twin", func(v launch.View) bool { return v.Request != nil }).Request
	receipts := func(what string) {
		t.Helper()
		count := func() int { return strings.Count(s.frame(), what) }
		was := count()
		s.press(map[string]string{"✔ You approved": "Enter", "✗ You": "Escape"}[what])
		for deadline := time.Now().Add(10 * time.Second); count() <= was; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("no ", what, " in\n", s.frame())
			}
		}
	}
	receipts("✔ You approved")
	receipts("✗ You")
	s.idle("quick twins")
	if got := resolved(first.ID); got == "" || strings.Contains(got, "denied") {
		t.Fatalf("the denial of the second was put down to the first: %q\n%s", got, s.events())
	}

	// A form that was taken up in tmux is offered only while Lunar could fill it
	// in from the start, and an approval only while its pane can be read.
	s.send("ASK")
	form := s.until("second question", func(v launch.View) bool { return v.Request != nil }).Request.ID
	withdrawn := func(what, shows string) {
		t.Helper()
		s.until(what, func(v launch.View) bool { return v.Request == nil && strings.Contains(s.frame(), shows) })
	}
	offered := func(id string) {
		t.Helper()
		s.until("offered again", func(v launch.View) bool { return v.Request != nil && v.Request.ID == id })
	}
	s.press("Tab")
	withdrawn("notes box", "clear notes")
	s.press("Escape")
	offered(form)
	s.press("Enter")
	withdrawn("later page", "Question 2/2")
	if err := s.c.Respond(ctx, s.run.ID, form, answer); err == nil {
		t.Fatal("answered a form already advanced")
	}
	s.press("Enter")
	s.idle("form answered in tmux")
	if got := s.events(); !strings.Contains(got, `"answers":[{"selected":["Red"]`) {
		t.Fatal("terminal answers not recorded:\n", got)
	}

	s.send("ESCALATE")
	held := s.until("third approval", func(v launch.View) bool { return v.Request != nil }).Request.ID
	tmux := func(args ...string) {
		t.Helper()
		args = append([]string{"-S", s.run.Socket}, args...)
		if out, err := exec.Command("tmux", args...).CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
	}
	// The run of Launch's return does not yet know its pane.
	if s.run, err = m.Run(ctx, s.run.ID); err != nil {
		t.Fatal(err)
	}
	tmux("copy-mode", "-t", s.run.Pane.PaneID)
	s.until("unreadable pane", func(v launch.View) bool { return v.Request == nil })
	// Nor does a restarted Lunar offer it, before or after looking.
	s.c = launch.New(m, store, options)
	if v, err := s.c.View(ctx, s.run.ID); err != nil || v.Request != nil {
		t.Fatal("offered unseen after a restart: ", v.Request, err)
	}
	s.until("still unreadable", func(v launch.View) bool { return v.Request == nil })
	tmux("send-keys", "-X", "-t", s.run.Pane.PaneID, "cancel")
	offered(held)
	if err := s.c.Respond(ctx, s.run.ID, held, launch.Answer{Outcome: "deny"}); err != nil {
		t.Fatal(err)
	}
	s.until("denied again", func(v launch.View) bool {
		activity, _ := m.Activity(ctx, v.Run)
		return v.Request == nil && activity.State == runs.ActivityIdle
	})

	s.send("SLOW")
	s.until("working", func(v launch.View) bool {
		activity, _ := m.Activity(ctx, v.Run)
		return activity.State == runs.ActivityWorking
	})
	if err := s.c.Interrupt(ctx, s.run.ID, ""); err != nil {
		t.Fatal("interrupt: ", err)
	}
	s.idle("interrupted turn")
	// Another server instance does not say so again.
	s.c = launch.New(m, store, options)
	s.send("after the interrupt")
	s.idle("turn after the interrupt")
	const interrupted = `notice {"text":"Interrupted"}`
	// Declining a command above interrupted its turn too, so look only after the
	// stopped message.
	if _, after, found := strings.Cut(s.events(), `"text":"SLOW"`); !found || strings.Count(after, interrupted) != 1 {
		t.Fatal("interrupt not shown once, after its message:\n", s.events())
	}

	if _, err := s.c.End(ctx, s.run.ID); err != nil {
		t.Fatal(err)
	}
}
