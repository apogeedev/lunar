package claude

// The installed Claude Code, driven through the shared controller, with a local
// server standing in for the model. Nothing reaches a provider: the CLI gets a
// disposable profile, a made-up key and a loopback base URL.
//
//	LUNAR_CLAUDE_E2E=1 go test -run E2E -v ./internal/claude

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
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/tmuxtest"
)

func ask(text, header string, multi, previews bool, choices ...string) map[string]any {
	var options []map[string]string
	for _, c := range choices {
		o := map[string]string{"label": c, "description": "About " + c}
		if previews {
			o["preview"] = "sample of " + c
		}
		options = append(options, o)
	}
	return map[string]any{"question": text, "header": header, "multiSelect": multi, "options": options}
}

func form(q ...map[string]any) any { return map[string]any{"questions": q} }

var scenarios = map[string]struct {
	tool  string
	input any
}{
	"one": {askTool, form(ask("Which letter?", "Letter", false, false, "Alpha", "Beta", "Gamma"))},
	"many": {askTool, form(
		ask("First colour?", "Colour", false, false, "Red", "Green"),
		ask("Which fruits, if any?", "Fruit", true, false, "Apple", "Banana", "Cherry"),
		ask("Which shape?", "Shape", false, false, "Round", "Square"),
		ask("Last size?", "Size", false, false, "Small", "Large"))},
	"multi":   {askTool, form(ask("Which tools?", "Tools", true, false, "Saw", "Drill", "File"))},
	"preview": {askTool, form(ask("Which layout?", "Layout", false, true, "Grid", "List"), ask("Which theme?", "Theme", false, true, "Dark", "Light"))},
	"bash":    {"Bash", map[string]string{"command": "python3 -c 'print(1)' && rm -rf ./no-such-directory", "description": "Remove a build directory"}},
	"later":   {"Bash", map[string]any{"command": "sleep 2", "run_in_background": true}},
	"lines":   {"Bash", map[string]string{"command": "python3 -c 1\nnode -e 2 && rm -rf ./no-such-directory\n\n  echo done"}},
}

var reminder = regexp.MustCompile(`(?s)^<system-reminder>.*</system-reminder>\s*$`)

// lastText is the last text of a message that is not Claude Code's own.
func lastText(content json.RawMessage) (out string) {
	var blocks []struct{ Type, Text string }
	if json.Unmarshal(content, &out) == nil || json.Unmarshal(content, &blocks) != nil {
		return out
	}
	for _, b := range blocks {
		if b.Type == "text" && !reminder.MatchString(b.Text) {
			out = b.Text
		}
	}
	return out
}

// model answers a turn by the "scen:name" word in it, and a tool result with a
// short reply.
func model(t *testing.T, got func(text, raw string)) *httptest.Server {
	var n atomic.Int64
	var writing atomic.Value
	planFile := regexp.MustCompile("/[^ \"\\\\]*/plans/[A-Za-z0-9_.-]+[.]md")
	word := regexp.MustCompile(`scen:(\w+)`)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model    string `json:"model"`
			Tools    []any  `json:"tools"`
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("content-type", "application/json")
		if r.Method != http.MethodPost || strings.Contains(r.URL.Path, "count_tokens") {
			io.WriteString(w, `{"input_tokens":1}`)
			return
		}
		var last []byte
		for _, m := range body.Messages {
			if m.Role == "user" {
				last = m.Content
			}
		}
		if len(body.Tools) > 0 {
			got(lastText(last), string(raw))
		}
		block := map[string]any{"type": "text", "text": ""}
		delta := map[string]any{"type": "text_delta", "text": "Choose:\n\n1. Yes\n2. No\n\nDone."}
		stop := "end_turn"
		// After a refusal the next message follows the tool result.
		fresh := string(last)
		if i := strings.LastIndex(fresh, `"tool_result"`); i >= 0 {
			fresh = fresh[i:]
		}
		if m := word.FindStringSubmatch(fresh); m != nil && len(body.Tools) > 0 {
			if s, ok := scenarios[m[1]]; ok {
				input, _ := json.Marshal(s.input)
				block = map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%04d", n.Add(1)), "name": s.tool, "input": map[string]any{}}
				delta = map[string]any{"type": "input_json_delta", "partial_json": string(input)}
				stop = "tool_use"
			}
		}
		// A plan is written to the file plan mode names, then offered.
		if file := planFile.Find(raw); file != nil && strings.Contains(string(last), "scen:plan\"") {
			block = map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%04d", n.Add(1)), "name": "Write", "input": map[string]any{}}
			input, _ := json.Marshal(map[string]string{"file_path": string(file), "content": "# The plan\n\n1. Do it\n"})
			delta, stop = map[string]any{"type": "input_json_delta", "partial_json": string(input)}, "tool_use"
			writing.Store(block["id"].(string))
		} else if id, _ := writing.Load().(string); id != "" && strings.Contains(string(last), `"`+id+`"`) {
			writing.Store("")
			block = map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%04d", n.Add(1)), "name": planTool, "input": map[string]any{}}
			delta, stop = map[string]any{"type": "input_json_delta", "partial_json": "{}"}, "tool_use"
		}
		if strings.Contains(string(last), "slowly") {
			time.Sleep(8 * time.Second)
		}
		w.Header().Set("content-type", "text/event-stream")
		message := map[string]any{"id": fmt.Sprintf("msg_%d", n.Add(1)), "type": "message", "role": "assistant", "model": body.Model,
			"content": []any{}, "stop_reason": nil, "usage": map[string]int{"input_tokens": 1, "output_tokens": 1}}
		for _, e := range []map[string]any{
			{"type": "message_start", "message": message},
			{"type": "content_block_start", "index": 0, "content_block": block},
			{"type": "content_block_delta", "index": 0, "delta": delta},
			{"type": "content_block_stop", "index": 0},
			{"type": "message_delta", "delta": map[string]any{"stop_reason": stop}, "usage": map[string]int{"output_tokens": 1}},
			{"type": "message_stop"},
		} {
			data, _ := json.Marshal(e)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e["type"], data)
		}
	}))
}

type e2e struct {
	t    *testing.T
	m    *runs.Manager
	c    *launch.Controller
	run  runs.Run
	sent int

	mu   sync.Mutex
	got  []string // what the model was sent, a text for each call
	raws []string // and each call's whole request
}

func startE2E(t *testing.T, prompt string) *e2e {
	return startE2EWithMode(t, prompt, board.ModeAuto)
}

func startE2EWithMode(t *testing.T, prompt string, mode board.PermissionMode) *e2e {
	if os.Getenv("LUNAR_CLAUDE_E2E") == "" {
		t.Skip("set LUNAR_CLAUDE_E2E=1 to drive the installed claude")
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	root, _ := filepath.EvalSymlinks(t.TempDir())
	sockets := tmuxtest.Dir(t, "lunar-it-") // a name offline.sh lets through
	e := &e2e{t: t}
	server := model(t, func(text, raw string) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.got = append(e.got, text)
		e.raws = append(e.raws, raw)
	})
	home, config, folder := filepath.Join(root, "home"), filepath.Join(root, "config"), filepath.Join(root, "project")
	for _, dir := range []string{home, config, folder} {
		os.MkdirAll(dir, 0o700)
	}
	key := "sk-ant-fake-000000000000000000000000"
	state, _ := json.Marshal(map[string]any{"hasCompletedOnboarding": true, "theme": "dark",
		"customApiKeyResponses": map[string]any{"approved": []string{key[len(key)-20:]}}})
	os.WriteFile(filepath.Join(config, ".claude.json"), state, 0o600)
	// The worker's environment is built from nothing.
	bin := filepath.Join(root, "claude")
	script := "#!/bin/sh\nexec env -i PATH=" + quote(os.Getenv("PATH")) + " HOME=" + quote(home) + " TERM=xterm-256color LANG=en_US.UTF-8" +
		" CLAUDE_CONFIG_DIR=" + quote(config) + " ANTHROPIC_BASE_URL=" + server.URL + " ANTHROPIC_API_KEY=" + key +
		" CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 DISABLE_AUTOUPDATER=1 DISABLE_TELEMETRY=1 " + quote(claude) + ` "$@"` + "\n"
	os.WriteFile(bin, []byte(script), 0o700)

	store, err := board.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	m, err := runs.Open(ctx, root, runs.Options{SocketDir: sockets})
	if err != nil {
		t.Fatal(err)
	}
	adapter := New(Options{Dir: filepath.Join(root, "adapter"), Bin: bin, Config: config})
	e.m, e.c = m, launch.New(m, store, launch.Options{Workspace: root, Adapters: map[string]launch.Adapter{"claude": adapter}})
	t.Cleanup(func() {
		if t.Failed() && e.run.ID != "" {
			if term, err := m.Terminal(ctx, e.run.ID); err == nil {
				frame, _ := term.Frame(ctx)
				t.Log(frame)
			}
			events, _ := m.Events(ctx, e.run.ID, runs.Page{})
			for _, ev := range events {
				t.Log(ev.Seq, ev.Kind, string(ev.Payload))
			}
		}
		if e.run.ID != "" {
			e.c.End(ctx, e.run.ID)
		}
		server.Close()
		m.Close()
		store.Close()
	})
	if err := store.SetPermissionMode(ctx, mode); err != nil {
		t.Fatal(err)
	}
	added, err := store.AddFolder(ctx, folder)
	if err != nil {
		t.Fatal(err)
	}
	card, err := store.CreateCard(ctx, "", "Try it", "")
	if err != nil {
		t.Fatal(err)
	}
	e.run, err = e.c.Launch(ctx, launch.Request{Key: "k", CardID: card.ID, FolderID: added.ID, Runtime: "claude",
		Model: "sonnet", Effort: "low", Prompt: prompt, Mode: mode})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *e2e) until(what string, ok func(launch.View) bool) launch.View {
	e.t.Helper()
	ctx := context.Background()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if err := errors.Join(e.m.Reconcile(ctx), e.c.Tick(ctx)); err != nil {
			e.t.Fatal(err)
		}
		v, err := e.c.View(ctx, e.run.ID)
		if err != nil {
			e.t.Fatal(err)
		}
		if ok(v) {
			return v
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("never %s: %+v %+v %+v", what, v.Kickoff, v.Queue, v.Request)
		}
	}
}

func (e *e2e) trust() {
	e.t.Helper()
	v := e.until("asked for trust", func(v launch.View) bool { return v.Trust != nil })
	if err := e.c.Trust(context.Background(), e.run.ID, v.Trust.ID); err != nil {
		e.t.Fatal(err)
	}
}

func (e *e2e) events(kind string) (out []map[string]any) {
	events, err := e.m.Events(context.Background(), e.run.ID, runs.Page{})
	if err != nil {
		e.t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Kind == kind {
			var p map[string]any
			json.Unmarshal(ev.Payload, &p)
			out = append(out, p)
		}
	}
	return out
}

func (e *e2e) idle() {
	e.t.Helper()
	e.until("idle", func(v launch.View) bool {
		a, err := e.m.Activity(context.Background(), v.Run)
		return err == nil && a.State == runs.ActivityIdle
	})
}

func (e *e2e) send(text string) {
	e.t.Helper()
	e.sent++
	id := fmt.Sprintf("m%d", e.sent)
	var replaces string
	if v, _ := e.c.View(context.Background(), e.run.ID); v.Queue != nil && v.Queue.State == runs.Queued {
		replaces = v.Queue.ID
	}
	if err := e.c.Send(context.Background(), e.run.ID, launch.Input{ID: id, Replaces: replaces, Text: text}); err != nil {
		e.t.Fatal(err)
	}
	e.until("delivered "+id, func(v launch.View) bool { return v.Queue.ID == id && v.Queue.State == runs.Delivered })
}

// respond answers the outstanding request and returns how it was resolved.
func (e *e2e) respond(a launch.Answer) map[string]any {
	e.t.Helper()
	v := e.until("asked", func(v launch.View) bool { return v.Request != nil })
	if err := e.c.Respond(context.Background(), e.run.ID, v.Request.ID, a); err != nil {
		e.t.Fatal(err)
	}
	e.until("resolved", func(v launch.View) bool { return v.Request == nil })
	all := e.events(runs.EventResolved)
	return all[len(all)-1]
}

func compact(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestE2EYOLO(t *testing.T) {
	const prompt = "Only after consent"
	e := startE2EWithMode(t, prompt, board.ModeYOLO)
	wait := func(what string, ok func(launch.View) bool) launch.View {
		return e.until(what, func(v launch.View) bool {
			if strings.Contains(v.Blocked, "Bypass Permissions warning") {
				t.Fatal(v.Blocked)
			}
			return ok(v)
		})
	}
	v := wait("asked for folder trust", func(v launch.View) bool { return v.Trust != nil })
	e.mu.Lock()
	before := len(e.got)
	e.mu.Unlock()
	if v.Kickoff.State != runs.Queued || before != 0 {
		t.Fatalf("before trust: kickoff = %s, model requests = %d", v.Kickoff.State, before)
	}
	if err := e.c.Trust(context.Background(), e.run.ID, v.Trust.ID); err != nil {
		t.Fatal(err)
	}
	wait("kicked off", func(v launch.View) bool { return v.Kickoff.State == runs.Delivered })
	e.idle()
	for _, notice := range e.events("notice") {
		if msg, _ := notice["text"].(string); strings.Contains(msg, "Bypass Permissions warning") {
			t.Fatal(msg)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.got) != 1 || !strings.Contains(e.got[0], prompt) {
		t.Fatalf("model requests: %q", e.got)
	}
}

func TestE2EConversation(t *testing.T) {
	prompt := "-first \"line\" $HOME `x`\n    indented é漢\n\n/not a command"
	e := startE2E(t, prompt)
	e.trust()
	e.until("kicked off", func(v launch.View) bool { return v.Kickoff.State == runs.Delivered })
	e.idle()

	e.send(" !echo not a shell command")
	e.idle()
	e.send(strings.Repeat("a long folded paste, é ", 100))
	e.idle()

	e.send("please scen:one")
	got := e.respond(launch.Answer{Answers: []launch.Reply{{Selected: []string{"Beta"}}}})
	if got["error"] != nil || compact(got["answers"]) != `[{"selected":["Beta"]}]` {
		t.Fatal(compact(got))
	}
	e.idle()

	e.send("again scen:many")
	custom := `A sentence, with Large, "quotes" and é漢 — ` + strings.Repeat("long ", 30) + "end"
	got = e.respond(launch.Answer{Answers: []launch.Reply{
		{Selected: []string{"Green"}},
		{Selected: []string{"Cherry", "Apple"}, Text: "plums, and Banana"},
		{Selected: []string{"Round"}, Text: custom},
		{Selected: []string{"Large"}, Text: "   "},
	}})
	want := compact([]launch.Reply{{Selected: []string{"Green"}}, {Selected: []string{"Apple", "Cherry"}, Text: "plums, and Banana"},
		{Selected: []string{}, Text: custom}, {Selected: []string{"Large"}}})
	if got["error"] != nil || compact(got["answers"]) != want {
		t.Fatalf("%s\nwant %s", compact(got), want)
	}
	e.idle()

	e.send("more scen:multi")
	got = e.respond(launch.Answer{Answers: []launch.Reply{{Text: "only, my own"}}})
	if got["error"] != nil || compact(got["answers"]) != `[{"selected":[],"text":"only, my own"}]` {
		t.Fatal(compact(got))
	}
	e.idle()

	beforePreview := len(e.events(runs.EventResolved))
	e.send("look scen:preview")
	v := e.until("preview request or validation error", func(v launch.View) bool {
		return v.Request != nil || len(e.events(runs.EventResolved)) > beforePreview
	})
	if v.Request == nil {
		resolved := e.events(runs.EventResolved)
		if !strings.Contains(fmt.Sprint(resolved[len(resolved)-1]["error"]), "InputValidationError") {
			t.Fatal("unexpected preview result:", compact(resolved[len(resolved)-1]))
		}
	} else {
		err := e.c.Respond(context.Background(), e.run.ID, v.Request.ID,
			launch.Answer{Answers: []launch.Reply{{Text: "neither"}, {Selected: []string{"Dark"}}}})
		if !errors.Is(err, runs.ErrInvalid) {
			t.Fatal("custom answer beside previews:", err)
		}
		got = e.respond(launch.Answer{Answers: []launch.Reply{{Selected: []string{"List"}}, {Selected: []string{"Light"}}}})
		if got["error"] != nil || compact(got["answers"]) != `[{"selected":["List"]},{"selected":["Light"]}]` {
			t.Fatal(compact(got))
		}
	}
	e.idle()

	e.send("now scen:bash")
	v = e.until("asked", func(v launch.View) bool { return v.Request != nil })
	requests := e.events(runs.EventRequest)
	request := requests[len(requests)-1]
	options := request["options"].([]any)
	if request["type"] != "permission" || len(options) < 3 {
		t.Fatal(compact(request))
	}
	last := options[len(options)-1].(map[string]any)["label"].(string)
	first := v.Request.ID
	if got = e.respond(launch.Answer{Outcome: last}); got["outcome"] != "denied" {
		t.Fatal(compact(got))
	}
	if err := e.c.Respond(context.Background(), e.run.ID, first, launch.Answer{Outcome: "Yes"}); !errors.Is(err, launch.ErrStale) {
		t.Fatal("late click:", err)
	}
	e.idle()

	e.send("once scen:bash")
	if got = e.respond(launch.Answer{Outcome: "Yes"}); got["outcome"] != "allowed" {
		t.Fatal(compact(got))
	}
	e.idle()

	e.send("several scen:lines")
	if got = e.respond(launch.Answer{Outcome: "Yes"}); got["outcome"] != "allowed" {
		t.Fatal(compact(got))
	}
	e.idle()

	// Interrupting before any reply restores the prompt, which is cleared.
	e.send("answer slowly")
	if err := e.c.Interrupt(context.Background(), e.run.ID, ""); err != nil {
		t.Fatal(err)
	}
	e.idle()
	e.send("after the interrupt")
	e.idle()

	var said []string
	for _, p := range e.events("message") {
		if p["role"] == "user" {
			said = append(said, p["text"].(string))
		}
	}
	if len(said) != 12 || said[0] != prompt {
		t.Fatalf("user messages: %d %q", len(said), said)
	}
	if n := len(e.events(runs.EventRequest)); n < 6 {
		t.Fatal("requests:", n)
	}
}

func TestE2ETypedMarkup(t *testing.T) {
	prompt := "<task-notification> scen:later </task-notification>"
	e := startE2E(t, prompt)
	e.trust()
	e.until("kicked off", func(v launch.View) bool { return v.Kickoff.State == runs.Delivered })
	// Claude Code's own notification of the background command gets a reply too.
	e.until("notified", func(launch.View) bool {
		replies := 0
		for _, p := range e.events("message") {
			if p["role"] == "assistant" {
				replies++
			}
		}
		return replies >= 2
	})
	e.idle()
	next := "<local-command-stdout>x</local-command-stdout>"
	e.send(next)
	e.idle()
	var said []string
	for _, p := range e.events("message") {
		if p["role"] == "user" {
			said = append(said, p["text"].(string))
		}
	}
	if compact(said) != compact([]string{prompt, next}) {
		t.Fatalf("user messages: %q", said)
	}
}

var envelope = regexp.MustCompile(`(?s)^\n\n<pasted_content id="(\w+)">\n(.*)\n</pasted_content id="(\w+)">\n$`)

// What Lunar agrees to send reaches the model to the letter, inside the envelope
// Claude Code gives a folded paste.
func TestE2ETransport(t *testing.T) {
	first := "  " + unchanged[0]
	e := startE2E(t, first+"\n")
	e.trust()
	e.until("kicked off", func(v launch.View) bool { return v.Kickoff.State == runs.Delivered })
	e.idle()
	want := []string{first}
	for reason, texts := range changed {
		for _, text := range texts {
			if reason == launch.ErrUnsupportedEnd || text == long+"\t" {
				e.send(text)
				e.idle()
				want = append(want, strings.TrimRight(text, " \n\\\t\u00a0"))
				continue
			}
			if err := e.c.Send(context.Background(), e.run.ID, launch.Input{ID: "refused", Text: text}); !errors.Is(err, launch.ErrUnsupportedInput) {
				t.Errorf("%+q: %v", text, err)
			}
		}
	}
	for _, text := range unchanged {
		e.send(text)
		e.idle()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	want = append(want, unchanged...)
	if len(e.got) != len(want) {
		t.Fatalf("the model got %d texts, not %d: %+q", len(e.got), len(want), e.got)
	}
	for i, got := range e.got {
		if m := envelope.FindStringSubmatch(got); m != nil {
			got = m[2]
		}
		if got != want[i] {
			t.Errorf("sent %+q\n got %+q", want[i], got)
		}
	}
}

func TestE2EPlan(t *testing.T) {
	e := startE2E(t, "hello")
	e.trust()
	e.until("kicked off", func(v launch.View) bool { return v.Kickoff.State == runs.Delivered })
	e.idle()
	ctx := context.Background()
	for _, outcome := range []string{"declined", "approved"} {
		// Shift+Tab, as the user would, from accept edits into plan mode.
		term, err := e.m.Terminal(ctx, e.run.ID)
		if err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(500 * time.Millisecond) {
			frame, _ := term.Frame(ctx)
			if strings.Contains(frame, "plan mode on") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("no plan mode:", frame)
			}
			term.Keys(ctx, "BTab")
		}
		e.send("scen:plan")
		v := e.until("asked", func(v launch.View) bool {
			if v.Request == nil {
				return false
			}
			requests := e.events(runs.EventRequest)
			return requests[len(requests)-1]["type"] == "plan"
		})
		requests := e.events(runs.EventRequest)
		if plan, _ := requests[len(requests)-1]["plan"].(string); !strings.Contains(plan, "1. Do it") {
			t.Fatal(compact(requests), v.Request)
		}
		if got := e.respond(launch.Answer{Outcome: outcome}); got["outcome"] != outcome || got["error"] != nil {
			t.Fatal(compact(got))
		}
		e.idle()
	}
}
