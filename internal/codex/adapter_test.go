package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

var rule = strings.Repeat("─", 60)

// The screens below are those of Codex 0.174.0, with paths shortened.
const trustFrame = `
  Folder access
  /work/repo

  Trust this folder? Codex can read, edit, and run files here, subject to your permission
  settings. Your trust decision will be saved.

› 1. Trust and continue
  2. Back to Agent Command Center

  enter continue · esc back · ⌃c quit


`

func composerFrame(input string) string {
	return "• Mock reply.\n\n  1. one\n  2. two\n\n" + rule + "\n› " + input + "\n" + rule +
		"\n  GPT-6-Sol default · /work/repo\n  ← for agents · ? for shortcuts\n"
}

func ultraComposerFrame(input string) string {
	return "› HELLO\n\n• Mock reply.\n\n" + rule + "\n» " + input + "\n" + rule +
		"\n  GPT-6.2 Sol ultra · /work/repo · HELLO\n  ← for agents · ? for shortcuts\n"
}

func approvalFrame(cursor int) string {
	options := []string{"Yes, proceed (y)",
		"Yes, and don't ask again for commands that start with `touch /x` (p)",
		"No, and tell Codex what to do differently (esc)"}
	out := "  1. prose above\n\n  Would you like to run the following command?\n\n  Reason: Entering plan mode needs permissions\n\n  $ touch /x\n\n"
	for i, o := range options {
		mark := "  "
		if i == cursor {
			mark = "› "
		}
		out += mark + string(rune('1'+i)) + ". " + o + "\n"
	}
	return out + "\n  Press enter to confirm or esc to cancel\n"
}

func formFrame(number, cursor int) string {
	questions := []string{"Which color?", "Which size?"}
	options := [][]string{{"Red                first", "Blue               second"}, {"Small              first", "Large              second"}}
	last := "answer"
	if number == 2 {
		last = "all"
	}
	out := "  1. prose above\n\n  Question " + string(rune('0'+number)) + "/2 (2 unanswered)\n  " + questions[number-1] + "\n\n"
	for i, o := range append(options[number-1], "None of the above  Optionally, add details in notes (tab)") {
		mark := "    "
		if i == cursor {
			mark = "  › "
		}
		out += mark + string(rune('1'+i)) + ". " + o + "\n"
	}
	return out + "\n  tab to add notes | enter to submit " + last + " | esc to interrupt\n"
}

func TestScreens(t *testing.T) {
	for name, c := range map[string]struct {
		frame string
		want  kind
	}{
		"trust":            {trustFrame, trustScreen},
		"composer":         {composerFrame(placeholder), composerScreen},
		"folded paste":     {composerFrame("[Pasted Content 2509 chars]"), composerScreen},
		"approval":         {approvalFrame(0), approvalScreen},
		"question":         {formFrame(1, 0), questionScreen},
		"selection":        {"  Select a model\n\n› 1. one\n  2. two\n\n  Press enter to confirm or esc to go back\n", selectionScreen},
		"markdown list":    {"  Pick:\n  1. one\n  2. two\n", unknown},
		"no cursor":        {"  Select\n\n  1. one\n  2. two\n\n  Press enter to confirm or esc to go back\n", unknown},
		"invalid cursor":   {"  Select\n\n» 1. one\n  2. two\n\n  Press enter to confirm or esc to go back\n", unknown},
		"no footer":        {"  Select\n\n› 1. one\n  2. two\n", unknown},
		"sign in":          {"  Sign in with ChatGPT\n\n› 1. Sign in\n  2. Provide an API key\n\n  enter to continue\n", selectionScreen},
		"stale scrollback": {approvalFrame(0) + "\nsome later output\n", unknown},
		"stale trust":      {trustFrame + "\n" + composerFrame(placeholder), composerScreen},
		"shell":            {"$ ls\n› \n", unknown},
		// Drawn under load before the trust dialog, which then replaces it.
		"starting composer": {"  >_ OpenAI Codex (v0.174.0)\n\n" + rule + "\n› " + placeholder + "\n" + rule + "\n  ? for shortcuts\n", unknown},
	} {
		if got := parse(c.frame).kind; got != c.want {
			t.Errorf("%s: kind %d, want %d", name, got, c.want)
		}
	}
}

func TestUltraComposer(t *testing.T) {
	working := strings.Replace(ultraComposerFrame(placeholder), "• Mock reply.", "• Working (2s · esc to interrupt)", 1)
	queued := strings.Replace(ultraComposerFrame(""), "• Mock reply.", "  ? 2 questions\n    ⇧← to answer", 1)
	for _, tc := range []struct {
		name, frame, input string
		count              int
		key                string
	}{
		{"idle", ultraComposerFrame(placeholder), placeholder, 0, ""},
		{"one line", ultraComposerFrame("hello draft"), "hello draft", 0, ""},
		{"multiple lines", ultraComposerFrame("one\n  two\n  three"), "one\ntwo\nthree", 0, ""},
		{"working", working, placeholder, 0, ""},
		{"queued", queued, "", 2, "S-Left"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := parse(tc.frame)
			if sc.kind != composerScreen || sc.input != tc.input || sc.asyncCount != tc.count || sc.openKey != tc.key {
				t.Fatalf("unexpected screen: %+v", sc)
			}
		})
	}
}

func TestUltraMarkIsNotAPromptHead(t *testing.T) {
	frame := "» Transcript text\n" + ultraComposerFrame("hello draft")
	if got := heads(parse(frame)); !slices.Equal(got, []string{"› HELLO", "• Mock reply."}) {
		t.Fatalf("unexpected heads: %q", got)
	}
}

func TestInputKeepsLeadingGlyph(t *testing.T) {
	form := formFrame(1, 0)
	for _, input := range []string{"» quoted text", "› quoted text"} {
		for _, frame := range []string{composerFrame(input), ultraComposerFrame(input)} {
			sc := parse(frame)
			if sc.kind != composerScreen || sc.input != input {
				t.Fatalf("composer input %q, want %q (kind %d)", sc.input, input, sc.kind)
			}
		}
		notes := strings.TrimRight(form, "\n")
		notes = notes[:strings.LastIndex(notes, "\n")] +
			"\n" + rule + "\n› " + input + "\n" + rule + "\n  tab or esc to clear notes\n"
		sc := parse(notes)
		if sc.kind != questionScreen || !sc.notes || sc.input != input {
			t.Fatalf("notes input %q, want %q (kind %d)", sc.input, input, sc.kind)
		}
	}
}

func observe(t *testing.T, a *Adapter, run runs.Run, frame, cursor string) launch.Observation {
	t.Helper()
	seen, err := a.Observe(context.Background(), run, frame, cursor)
	if err != nil {
		t.Fatal(err)
	}
	return seen
}

func TestTrustPrompt(t *testing.T) {
	a := New(Options{Home: t.TempDir()})
	p := observe(t, a, runs.Run{}, trustFrame, "").Trust
	if p == nil || p.Dir != "/work/repo" || !p.Selected || p.Highlighted != "› 1. Trust and continue" ||
		strings.Contains(p.Text, cursorMark) {
		t.Fatalf("prompt %+v", p)
	}
	moved := strings.Replace(strings.Replace(trustFrame, "› 1.", "  1.", 1), "  2.", "› 2.", 1)
	q := observe(t, a, runs.Run{}, moved, "").Trust
	if q == nil || q.Selected || q.Text != p.Text || !slices.Equal(q.Move, []string{"Up"}) {
		t.Fatalf("moved prompt %+v", q)
	}
}

// rollout writes the record of a session started by the run "r".
func rollout(t *testing.T, home, name, cwd, card string, at time.Time, more ...string) string {
	t.Helper()
	return rolloutOf(t, home, name, cwd, card, "r", at, more...)
}

func rolloutOf(t *testing.T, home, name, cwd, card, run string, at time.Time, more ...string) string {
	t.Helper()
	dir := filepath.Join(home, "sessions", time.Now().Format("2006/01/02"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	user, _ := json.Marshal(opening + card + ", in the Draft column.\n" + launch.RunMark(run) + separator + "hello")
	lines := append([]string{
		`{"type":"session_meta","payload":{"id":"` + name + `","cwd":"` + cwd + `","thread_source":"user","timestamp":"` + at.UTC().Format(time.RFC3339Nano) + `"}}`,
		`{"type":"event_msg","payload":{"type":"task_started"}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"u","content":[{"type":"text","text":` + string(user) + `}]}}}`,
	}, more...)
	path := filepath.Join(dir, "rollout-"+name+".jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const escalate = `{"type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"c1","arguments":"{\"cmd\":\"touch /x\"}"}}`

func TestBindsOnlyThisRunsSession(t *testing.T) {
	home := t.TempDir()
	now := time.Now()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: now}
	rollout(t, home, "earlier", "/work/repo", "x-1", now.Add(-time.Minute))
	rollout(t, home, "elsewhere", "/work/other", "x-1", now.Add(time.Second))
	rollout(t, home, "othercard", "/work/repo", "x-10", now.Add(time.Second))
	// Same directory and card, another invocation, and first by name.
	rolloutOf(t, home, "another", "/work/repo", "x-1", "other-run", now.Add(time.Second), escalate)
	a := New(Options{Home: home})
	if seen := observe(t, a, run, "", ""); seen.RuntimeSession != "" || len(seen.Records) != 0 {
		t.Fatalf("bound to %q", seen.RuntimeSession)
	}
	path := rollout(t, home, "mine", "/work/repo", "x-1", now.Add(time.Second))
	seen := observe(t, a, run, "", "")
	var kinds []string
	for _, r := range seen.Records {
		kinds = append(kinds, r.Kind)
	}
	if seen.RuntimeSession != "mine" || !slices.Equal(kinds, []string{"status", "message"}) ||
		!strings.HasSuffix(seen.Records[1].Accepts, separator+"hello") {
		t.Fatalf("session %q, records %v", seen.RuntimeSession, kinds)
	}
	// A line still being written waits for its end.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.WriteString(escalate[:20])
	half := observe(t, a, run, "", seen.Cursor)
	f.WriteString(escalate[20:] + "\n")
	if whole := observe(t, a, run, "", half.Cursor); len(half.Records) != 0 || len(whole.Records) != 1 {
		t.Fatal("partial line handled wrongly", half.Records, whole.Records)
	}
}

func TestPermissionIdentity(t *testing.T) {
	home := t.TempDir()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
	path := rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second), escalate)
	a := New(Options{Home: home})
	first := observe(t, a, run, approvalFrame(0), "")
	id := first.SelectorRequestID
	if id == "" || first.Phase != launch.Selector {
		t.Fatalf("no request: %+v", first)
	}
	moved := observe(t, a, run, approvalFrame(2), first.Cursor)
	if moved.SelectorRequestID != id || len(moved.Records) != 0 {
		t.Fatal("moving the cursor changed the request", moved.Records)
	}
	gone := observe(t, a, run, composerFrame(placeholder), moved.Cursor)
	if len(gone.Records) != 1 || gone.Records[0].Kind != runs.EventResolved {
		t.Fatal("dismissal not resolved", gone.Records)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.WriteString(strings.Replace(escalate, "c1", "c2", 1) + "\n")
	if next := observe(t, a, run, approvalFrame(0), gone.Cursor); next.SelectorRequestID == id {
		t.Fatal("a new tool call kept the old ID")
	}
	// Without a session of its own a selector is not a request.
	other := observe(t, New(Options{Home: t.TempDir()}), run, approvalFrame(0), "")
	if other.Phase != launch.Booting || len(other.Records) != 0 {
		t.Fatal("startup selector became a request", other)
	}
}

// pane is a scripted terminal: each write moves to the next frame.
type pane struct {
	frames []string
	writes []string
}

// real marks a frame whose input box holds what reads like a hint as typed
// text, which Codex does not draw faint.
const real = "\x00"

func (p *pane) Frame(context.Context) (string, error) {
	return strings.TrimSuffix(p.frames[0], real), nil
}

func (p *pane) Solid(context.Context) (string, error) {
	frame, typed := strings.CutSuffix(p.frames[0], real)
	if !typed {
		frame = strings.NewReplacer("› "+placeholder+"\n", "›\n", "› "+notesHint+"\n", "›\n",
			"» "+placeholder+"\n", "»\n",
			". Other\n", ".\n", "  Type your answer\n", "\n").Replace(frame)
	}
	return frame, nil
}

func (p *pane) wrote(what string) error {
	p.writes = append(p.writes, what)
	if len(p.frames) > 1 {
		p.frames = p.frames[1:]
	}
	return nil
}

func (p *pane) Keys(_ context.Context, keys ...string) error { return p.wrote(strings.Join(keys, " ")) }
func (p *pane) Paste(_ context.Context, text string) error   { return p.wrote("paste:" + text) }

func TestRespondChecksTheDialog(t *testing.T) {
	home := t.TempDir()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
	rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second), escalate,
		`{"type":"response_item","payload":{"type":"function_call","name":"request_user_input","call_id":"c","arguments":"{\"questions\":[{\"question\":\"Which color?\"}]}"}}`)
	a := New(Options{Home: home, Timeout: 50 * time.Millisecond})
	form := request{ID: "c", Type: "question", Questions: []question{
		{Question: "Which color?", Options: []choice{{Label: "Red", Description: "first"}, {Label: "Blue", Description: "second"}}},
		{Question: "Which size?", Options: []choice{{Label: "Small", Description: "first"}, {Label: "Large", Description: "second"}}},
	}}
	raw, _ := json.Marshal(form)
	answer := launch.Answer{Answers: []launch.Reply{{Selected: []string{"Blue"}}, {Selected: []string{"Small"}}}}
	p := &pane{frames: []string{formFrame(1, 0), formFrame(1, 1), formFrame(2, 0), composerFrame(placeholder)}}
	if err := a.Respond(context.Background(), run, p, raw, answer); err != nil {
		t.Fatal(err)
	}
	if want := []string{"Down", "Enter", "Enter"}; !slices.Equal(p.writes, want) {
		t.Fatalf("wrote %v", p.writes)
	}
	unsupported := launch.Answer{Answers: []launch.Reply{{Selected: []string{"Green"}}, {Selected: []string{"Small"}}}}
	shown := parse(strings.Replace(approvalFrame(0), "touch /x", "rm -rf /y", 2))
	permission, _ := json.Marshal(dialogRequest(&state{}, shown, "c1"))
	for name, c := range map[string]struct {
		frame   string
		request []byte
		answer  launch.Answer
	}{
		"unsupported choice": {formFrame(1, 0), raw, unsupported},
		"half answered":      {formFrame(2, 0), raw, answer},
		"another command":    {approvalFrame(0), permission, launch.Answer{Outcome: "allow"}},
		"dismissed":          {composerFrame(placeholder), permission, launch.Answer{Outcome: "allow"}},
		"trust":              {trustFrame, permission, launch.Answer{Outcome: "allow"}},
	} {
		p := &pane{frames: []string{c.frame}}
		err := a.Respond(context.Background(), run, p, c.request, c.answer)
		if !errors.Is(err, runs.ErrNotSent) || len(p.writes) != 0 {
			t.Errorf("%s: err %v, wrote %v", name, err, p.writes)
		}
	}
}

func TestSubmit(t *testing.T) {
	a := New(Options{Timeout: 50 * time.Millisecond})
	ctx := context.Background()
	send := func(text string, frames ...string) (*pane, error) {
		p := &pane{frames: frames}
		return p, a.Submit(ctx, runs.Run{ID: "r"}, p, text)
	}
	empty := composerFrame(placeholder)
	p, err := send("!rm x", empty, composerFrame("!rm x"), empty)
	if err != nil || !slices.Equal(p.writes, []string{"paste: !rm x", "Enter"}) {
		t.Fatal(err, p.writes)
	}
	long := strings.Repeat("é", 2000)
	if _, err := send(long, empty, composerFrame("[Pasted Content 2000 chars]"), empty); err != nil {
		t.Fatal(err)
	}
	// A tall paste that is not folded scrolls.
	if _, err := send(strings.Repeat("line\n", 60)+"end", empty, composerFrame("line      ↑\n  line\n  end"), empty); err != nil {
		t.Fatal(err)
	}
	// An unconfirmed paste is never submitted, and is not "not sent".
	p, err = send("hello", empty, composerFrame("[Pasted Content 9 chars]"))
	if err == nil || errors.Is(err, runs.ErrNotSent) || len(p.writes) != 1 {
		t.Fatal(err, p.writes)
	}
	for _, frame := range []string{composerFrame("a draft"), trustFrame, approvalFrame(0)} {
		if p, err = send("hello", frame); !errors.Is(err, runs.ErrNotSent) || len(p.writes) != 0 {
			t.Fatal(err, p.writes)
		}
	}
}

// The hint of an empty composer can be typed, or be the message itself.
func TestSubmitTellsTheHintFromTypedText(t *testing.T) {
	a := New(Options{Timeout: 50 * time.Millisecond})
	send := func(text string, frames ...string) (*pane, error) {
		p := &pane{frames: frames}
		return p, a.Submit(context.Background(), runs.Run{ID: "r"}, p, text)
	}
	empty := composerFrame(placeholder)
	p, err := send(placeholder, empty, empty+real, empty)
	if err != nil || !slices.Equal(p.writes, []string{"paste:" + placeholder, "Enter"}) {
		t.Fatal(err, p.writes)
	}
	// A draft that reads like the hint is left alone.
	if p, err = send("DO-NOT-COMBINE", empty+real); !errors.Is(err, runs.ErrNotSent) || len(p.writes) != 0 {
		t.Fatal(err, p.writes)
	}
	// Until the paste is drawn, the hint is not taken for it.
	for _, text := range []string{placeholder, "do anything"} {
		p, err = send(text, empty, empty)
		if !errors.Is(err, launch.ErrUnconfirmed) || len(p.writes) != 1 {
			t.Fatal(text, err, p.writes)
		}
	}
}

func TestSubmitUltra(t *testing.T) {
	a := New(Options{Timeout: 50 * time.Millisecond})
	ctx := context.Background()
	empty := ultraComposerFrame(placeholder)
	p := &pane{frames: []string{empty, ultraComposerFrame("hello"), empty}}
	if err := a.Submit(ctx, runs.Run{ID: "r"}, p, "hello"); err != nil || !slices.Equal(p.writes, []string{"paste:hello", "Enter"}) {
		t.Fatal(err, p.writes)
	}
	for _, frame := range []string{ultraComposerFrame("a draft"), empty + real} {
		p := &pane{frames: []string{frame}}
		if err := a.Submit(ctx, runs.Run{ID: "r"}, p, "hello"); !errors.Is(err, runs.ErrNotSent) || len(p.writes) != 0 {
			t.Fatal(err, p.writes)
		}
	}
}

func TestCommand(t *testing.T) {
	a := New(Options{Binary: "sh", Home: "/home/codex"})
	command := func(mode, model, effort string) string {
		c, err := a.Command(context.Background(), launch.Start{Run: runs.Run{Spec: runs.Spec{Mode: mode, Model: model, Effort: effort}}})
		if err != nil {
			t.Fatal(err)
		}
		// An inherited NO_COLOR would hide the composer from the adapter.
		if !filepath.IsAbs(c.Argv[0]) || !slices.Contains(c.Env, "CODEX_HOME=/home/codex") || !slices.Equal(c.Argv[:3], []string{"/usr/bin/env", "-u", "NO_COLOR"}) {
			t.Fatal(c)
		}
		return strings.Join(c.Argv[4:], " ")
	}
	auto := command("auto", "gpt-6-sol", "high")
	for _, want := range []string{"--no-daemon", "--sandbox workspace-write --ask-for-approval on-request",
		"--model=gpt-6-sol", `model_reasoning_effort="high"`} {
		if !strings.Contains(auto, want) {
			t.Error("missing", want, "in", auto)
		}
	}
	yolo := command("yolo", "", "")
	if !strings.Contains(yolo, "--dangerously-bypass-approvals-and-sandbox") || strings.Contains(yolo, "--model") ||
		strings.Contains(yolo, "effort") || strings.Contains(yolo, "--sandbox") {
		t.Error(yolo)
	}
}

func TestApprovalChangedUnderTheAnswer(t *testing.T) {
	home := t.TempDir()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
	rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second), escalate)
	a := New(Options{Home: home, Timeout: 50 * time.Millisecond})
	raw, _ := json.Marshal(dialogRequest(&state{}, parse(approvalFrame(0)), "c1"))
	other := func(cursor int) string {
		return strings.Replace(approvalFrame(cursor), "Entering plan mode", "Deleting everything", 1)
	}
	for name, c := range map[string]struct {
		frames  []string
		outcome string
		writes  []string
	}{
		"before the first key": {[]string{other(0)}, "allow", nil},
		"as the cursor moves":  {[]string{approvalFrame(0), approvalFrame(1), other(2)}, "deny", []string{"Down", "Down"}},
	} {
		p := &pane{frames: c.frames}
		err := a.Respond(context.Background(), run, p, raw, launch.Answer{Outcome: c.outcome})
		if err == nil || !slices.Equal(p.writes, c.writes) {
			t.Errorf("%s: err %v, wrote %v", name, err, p.writes)
		}
	}
}

// appendTo adds a line to a rollout.
func appendTo(t *testing.T, path, line string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(line + "\n"); err != nil {
		t.Fatal(err)
	}
}

func TestApprovalBelongsToOneCall(t *testing.T) {
	home := t.TempDir()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
	path := rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second), escalate)
	a := New(Options{Home: home})
	first := observe(t, a, run, approvalFrame(0), "")
	id := first.SelectorRequestID
	if id == "" {
		t.Fatal("no request")
	}
	// Unrelated calls, and the result of one, leave the approval as it was.
	for _, unrelated := range []string{
		`{"type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"c2","arguments":"{\"cmd\":\"ls\"}"}}`,
		`{"type":"response_item","payload":{"type":"function_call","name":"view_image","call_id":"c3","arguments":"{}"}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"c2","status":"completed","command":["ls"]}}}`,
	} {
		appendTo(t, path, unrelated)
		next := observe(t, a, run, approvalFrame(0), first.Cursor)
		if next.SelectorRequestID != id {
			t.Fatal("rekeyed by", unrelated)
		}
		for _, r := range next.Records {
			if r.Kind == runs.EventRequest || r.Kind == runs.EventResolved {
				t.Fatalf("%s %s", r.Kind, r.Payload)
			}
		}
		first = next
	}
	// A second call that reads the same makes the dialog ambiguous.
	appendTo(t, path, strings.Replace(escalate, "c1", "c4", 1))
	twice := observe(t, a, run, approvalFrame(0), first.Cursor)
	if twice.SelectorRequestID != "" || len(twice.Records) != 2 || twice.Records[1].Kind != runs.EventResolved {
		t.Fatalf("ambiguous: %q %v", twice.SelectorRequestID, twice.Records)
	}
	// So does a command that no open call asked for.
	foreign := strings.Replace(approvalFrame(0), "touch /x", "touch /y", 2)
	if seen := observe(t, a, run, foreign, twice.Cursor); seen.SelectorRequestID != "" {
		t.Fatal("bound a command nothing asked for")
	}
}

func TestQuestionNeedsItsForm(t *testing.T) {
	home := t.TempDir()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
	args, _ := json.Marshal(`{"questions":[{"id":"q1","question":"Which color?","options":[{"label":"Red","description":"first"},{"label":"Blue","description":"second"}]},{"id":"q2","question":"Which size?","options":[{"label":"Small","description":"first"},{"label":"Large","description":"second"}]}]}`)
	path := rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second),
		`{"type":"response_item","payload":{"type":"function_call","name":"request_user_input","call_id":"q","arguments":`+string(args)+`}}`)
	a := New(Options{Home: home})
	cursor := ""
	requests := func(frame string, want int, owned bool) {
		t.Helper()
		seen := observe(t, a, run, frame, cursor)
		cursor = seen.Cursor
		n := 0
		for _, r := range seen.Records {
			if r.Kind == runs.EventRequest {
				n++
			}
		}
		if n != want || (seen.SelectorRequestID == "q") != owned {
			t.Fatalf("%d requests, owner %q, frame\n%s", n, seen.SelectorRequestID, frame)
		}
	}
	requests(composerFrame(placeholder), 0, false)
	different := strings.Replace(strings.Replace(formFrame(1, 0), "Red    ", "Redwood", 1), "Blue     ", "Blueberry", 1)
	requests(different, 0, false)
	// The same words, divided otherwise between label and description.
	merged := strings.Replace(formFrame(1, 0), "Red                first", "Red first", 1)
	requests(merged, 0, false)
	requests(formFrame(1, 0), 1, true)
	requests("half drawn", 0, false)
	requests(formFrame(1, 1), 0, true)
	p := &pane{frames: []string{different}}
	form := observe(t, a, run, "", "").Cursor
	var s state
	if err := json.Unmarshal([]byte(form), &s); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(s.Asking)
	err := a.Respond(context.Background(), run, p, raw,
		launch.Answer{Answers: []launch.Reply{{Selected: []string{"Red"}}, {Selected: []string{"Small"}}}})
	if !errors.Is(err, runs.ErrNotSent) || len(p.writes) != 0 {
		t.Fatal(err, p.writes)
	}
	// Answered where Lunar never saw the form, it is still recapped.
	appendTo(t, path, `{"type":"response_item","payload":{"type":"function_call_output","call_id":"q","output":"{\"answers\":{}}"}}`)
	unseen := observe(t, a, run, "", "")
	var kinds []string
	for _, r := range unseen.Records {
		kinds = append(kinds, r.Kind)
	}
	if !slices.Equal(kinds[len(kinds)-2:], []string{runs.EventRequest, runs.EventResolved}) {
		t.Fatal(kinds)
	}
}

// scripted is a pane that does something at its n-th write, and may refuse one.
type scripted struct {
	pane
	before func(n int) error
	n      int
}

func (p *scripted) Keys(ctx context.Context, keys ...string) error {
	p.n++
	if err := p.before(p.n); err != nil {
		return err
	}
	return p.pane.Keys(ctx, keys...)
}

func TestIdenticalDialogOfAnotherCall(t *testing.T) {
	home := t.TempDir()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
	path := rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second), escalate)
	a := New(Options{Home: home, Timeout: 50 * time.Millisecond})
	raw, _ := json.Marshal(dialogRequest(&state{}, parse(approvalFrame(0)), "c1"))
	// As the cursor moves, c1 ends and c2 asks the very same.
	p := &scripted{pane: pane{frames: []string{approvalFrame(0), approvalFrame(1), approvalFrame(2)}}}
	p.before = func(n int) error {
		if n == 2 {
			appendTo(t, path, `{"type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"\"\""}}`)
			appendTo(t, path, strings.Replace(escalate, "c1", "c2", 1))
		}
		return nil
	}
	err := a.Respond(context.Background(), run, p, raw, launch.Answer{Outcome: "deny"})
	if !errors.Is(err, launch.ErrUnconfirmed) || !slices.Equal(p.writes, []string{"Down", "Down"}) {
		t.Fatal(err, p.writes)
	}
	// Replaced before the first key, nothing is written.
	again := &pane{frames: []string{approvalFrame(0)}}
	err = a.Respond(context.Background(), run, again, raw, launch.Answer{Outcome: "allow"})
	if !errors.Is(err, runs.ErrNotSent) || len(again.writes) != 0 {
		t.Fatal(err, again.writes)
	}
}

// A run started before Lunar was restarted with another CODEX_HOME is still
// found, followed and answered where it was.
func TestRunKeepsItsHome(t *testing.T) {
	home := t.TempDir()
	restarted := func() *Adapter { return New(Options{Home: t.TempDir(), Timeout: 50 * time.Millisecond}) }
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
	// Nothing is recorded yet while the folder waits to be trusted.
	waiting := observe(t, New(Options{Home: home}), run, trustFrame, "")
	path := rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second), escalate)
	found := observe(t, restarted(), run, approvalFrame(0), waiting.Cursor)
	if found.RuntimeSession != "s" || found.SelectorRequestID == "" {
		t.Fatalf("not found after a restart: %+v", found)
	}
	// A cursor from before the home was kept has the path alone.
	var old state
	if err := json.Unmarshal([]byte(found.Cursor), &old); err != nil || old.Path != path {
		t.Fatal(old.Path, err)
	}
	old.Home = ""
	before, _ := json.Marshal(old)
	raw, _ := json.Marshal(dialogRequest(&state{}, parse(approvalFrame(0)), "c1"))
	for _, cursor := range []string{found.Cursor, string(before)} {
		a := restarted()
		observe(t, a, run, approvalFrame(0), cursor)
		p := &pane{frames: []string{approvalFrame(0)}}
		if err := a.Respond(context.Background(), run, p, raw, launch.Answer{Outcome: "allow"}); err != nil ||
			!slices.Equal(p.writes, []string{"Enter"}) {
			t.Fatal(err, p.writes)
		}
	}
	// The rollout there is still read anew: once the call has ended, or the
	// file is another run's, nothing is written.
	for _, change := range []func(){
		func() {
			appendTo(t, path, `{"type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"\"\""}}`)
		},
		func() {
			rolloutOf(t, home, "s", "/work/repo", "x-1", "other-run", time.Now().Add(time.Second), escalate)
		},
	} {
		a := restarted()
		observe(t, a, run, approvalFrame(0), found.Cursor)
		change()
		p := &pane{frames: []string{approvalFrame(0)}}
		if err := a.Respond(context.Background(), run, p, raw, launch.Answer{Outcome: "allow"}); !errors.Is(err, runs.ErrNotSent) || len(p.writes) != 0 {
			t.Fatal(err, p.writes)
		}
	}
}

// A crash can happen after spawn and before the first Observe writes a cursor.
// The restarted adapter must find the worker's rollout from the saved home.
func TestRunKeepsHomeBeforeFirstObservation(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo", Mode: "auto"}, CreatedAt: time.Now()}
	started := New(Options{Binary: "/usr/bin/true", Home: home, Dir: dir})
	command, err := started.Command(context.Background(), launch.Start{Run: run})
	if err != nil || !slices.Contains(command.Env, "CODEX_HOME="+home) {
		t.Fatal(command, err)
	}
	rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second), escalate)
	restarted := New(Options{Home: t.TempDir(), Dir: dir, Timeout: 50 * time.Millisecond})
	found := observe(t, restarted, run, approvalFrame(0), "")
	if found.RuntimeSession != "s" || found.SelectorRequestID == "" {
		t.Fatalf("not found before a cursor: %+v", found)
	}
	raw, _ := json.Marshal(dialogRequest(&state{}, parse(approvalFrame(0)), "c1"))
	p := &pane{frames: []string{approvalFrame(0)}}
	if err := restarted.Respond(context.Background(), run, p, raw, launch.Answer{Outcome: "allow"}); err != nil ||
		!slices.Equal(p.writes, []string{"Enter"}) {
		t.Fatal(err, p.writes)
	}
	// Runs predating the saved home still use the current adapter home.
	legacy := New(Options{Home: home, Dir: t.TempDir()})
	if got := observe(t, legacy, run, approvalFrame(0), ""); got.RuntimeSession != "s" {
		t.Fatal(got)
	}
}

func TestCommandMustBeProved(t *testing.T) {
	frame := func(rows ...string) screen {
		return parse("  Would you like to run the following command?\n\n  $ " + strings.Join(rows, "\n") +
			"\n\n› 1. Yes, proceed (y)\n  2. No (esc)\n\n  Press enter to confirm or esc to cancel\n")
	}
	long := "echo " + strings.Repeat("a", 185)
	for _, c := range []struct {
		command string
		rows    []string
		want    bool
	}{
		{"printf 'A B'", []string{"printf 'A B'"}, true},
		{"printf 'AB'", []string{"printf 'A B'"}, false},
		{"printf 'A  B'", []string{"printf 'A B'"}, false},
		{"echo one\n  two\n\necho  3\n", []string{"echo one", "    two", "", "  echo  3"}, true},
		{"echo one\ntwo", []string{"echo one", "    two"}, false},
		{"echo onetwo", []string{"echo one", "  two"}, false},
		{"echo one two", []string{"echo one", "  two"}, false},
		{long + "    tail-word", []string{long, "  tail-word"}, true},
		{long + "tail-word", []string{long, "  tail-word"}, false},
		{"echo '" + long + " tail-word'", []string{"echo '" + long, "  tail-word'"}, false},
		{"a\tb", []string{"ab"}, false},
		// A full row may have split a word.
		{strings.Repeat("a", 194) + " b", []string{strings.Repeat("a", 194), "  b"}, false},
	} {
		if got := proves(frame(c.rows...).commandRows, c.command); got != c.want {
			t.Errorf("%q shown as %q: %v", c.command, c.rows, got)
		}
	}
}

// A folded kickoff whose Enter is refused by a redraw, as seen under load, or
// that is slow to show, is still submitted exactly once.
func TestFoldedKickoffSubmission(t *testing.T) {
	a := New(Options{Timeout: 50 * time.Millisecond})
	text := strings.Repeat("x", 2251)
	empty, folded := composerFrame(placeholder), composerFrame("[Pasted Content 2251 chars]")
	p := &scripted{pane: pane{frames: []string{empty, folded, empty}}}
	p.before = func(n int) error {
		if n < 3 {
			return runs.ErrNotSent
		}
		return nil
	}
	if err := a.Submit(context.Background(), runs.Run{}, p, text); err != nil ||
		!slices.Equal(p.writes, []string{"paste:" + text, "Enter"}) {
		t.Fatal(err, p.writes)
	}
	// Refused throughout, delivery stays unknown: the paste did happen.
	p = &scripted{pane: pane{frames: []string{empty, folded}}, before: func(int) error { return runs.ErrNotSent }}
	err := a.Submit(context.Background(), runs.Run{}, p, text)
	if !errors.Is(err, launch.ErrUnconfirmed) || errors.Is(err, runs.ErrNotSent) {
		t.Fatal(err)
	}
}

// A command that has its result takes no decision, even while its dialog is
// still drawn and its output not yet recorded.
func TestCompletedCallTakesNoApproval(t *testing.T) {
	home := t.TempDir()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
	path := rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second), escalate)
	a := New(Options{Home: home})
	first := observe(t, a, run, approvalFrame(0), "")
	raw := first.Records[len(first.Records)-1].Payload
	appendTo(t, path, `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"c1","status":"completed","command":["touch","/x"]}}}`)
	next := observe(t, a, run, approvalFrame(0), first.Cursor)
	for _, r := range next.Records {
		if r.Kind == runs.EventRequest {
			t.Fatalf("published %s", r.Payload)
		}
	}
	p := &pane{frames: []string{approvalFrame(0)}}
	err := a.Respond(context.Background(), run, p, raw, launch.Answer{Outcome: "allow"})
	if next.SelectorRequestID != "" || !errors.Is(err, runs.ErrNotSent) || len(p.writes) != 0 {
		t.Fatal(next.SelectorRequestID, err, p.writes)
	}
}

// A dialog is not put down to a call that shows nothing of it.
func TestApprovalNeedsAMatchingCall(t *testing.T) {
	home := t.TempDir()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
	rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second),
		`{"type":"response_item","payload":{"type":"function_call","name":"view_image","call_id":"v","arguments":"{}"}}`)
	a := New(Options{Home: home})
	edit := func(about string) string {
		return "  " + editsTitle + "\n\n" + about + "› 1. Yes, proceed (y)\n  2. No (esc)\n\n  Press enter to confirm or esc to cancel\n"
	}
	for _, frame := range []string{approvalFrame(0), edit(""), edit("  Destination: /work/repo/a\n\n")} {
		seen := observe(t, a, run, frame, "")
		for _, r := range seen.Records {
			if r.Kind == runs.EventRequest {
				t.Fatalf("published %s", r.Payload)
			}
		}
		raw, _ := json.Marshal(dialogRequest(&state{}, parse(frame), "v"))
		p := &pane{frames: []string{frame}}
		err := a.Respond(context.Background(), run, p, raw, launch.Answer{Outcome: "allow"})
		if seen.SelectorRequestID != "" || !errors.Is(err, runs.ErrNotSent) || len(p.writes) != 0 {
			t.Fatal(seen.SelectorRequestID, err, p.writes)
		}
	}
}

func TestEditApprovalShowsEveryFile(t *testing.T) {
	s := &state{Calls: []call{{ID: "p", Files: []string{"/work/repo/b", "/work/repo/c"}}}}
	shown := func(files ...string) screen {
		about := ""
		for _, f := range files {
			about += "  Destination: /work/repo/" + f + "\n"
		}
		return parse("  " + editsTitle + "\n\n" + about + "\n› 1. Yes, proceed (y)\n  2. No (esc)\n\n  Press enter to confirm or esc to cancel\n")
	}
	if got := bind(s, shown("b", "c")); got != "p" {
		t.Errorf("its own files: bound %q", got)
	}
	for _, files := range [][]string{{"a", "b"}, {"b"}, {"b", "c", "d"}} {
		if got := bind(s, shown(files...)); got != "" {
			t.Errorf("%v: bound %q", files, got)
		}
	}
}

func TestQuestionKeepsItsWords(t *testing.T) {
	rows := func(question string) []string {
		return parse(strings.Replace(formFrame(1, 0), "Which color?", question, 1)).questionRows
	}
	long := strings.Repeat("z", 196)
	for _, c := range []struct {
		question, shown string
		want            bool
	}{
		{"Pick A B?", "Pick A B?", true},
		{"Pick A B?", "Pick AB?", false},
		{"Pick AB?", "Pick A B?", false},
		{"Pick A B?", "Pick A\n  B?", true},
		{"Pick AB?", "Pick A\n  B?", false},
		{"Pick  two:\n\n  one?", "Pick  two:\n\n    one?", true},
		{long + " b?", long + "\n  b?", false},
	} {
		if got := asks(rows(c.shown), c.question); got != c.want {
			t.Errorf("%q shown as %q: %v", c.question, c.shown, got)
		}
	}
}

// A destination is the whole path, resolved from the turn's directory, and each
// file of the patch has its own, when published and again when answered.
func TestEditApprovalDestinations(t *testing.T) {
	edit := func(about ...string) string {
		return "  " + editsTitle + "\n\n  " + strings.Join(about, "\n  ") +
			"\n\n› 1. Yes, proceed (y)\n  2. No (esc)\n\n  Press enter to confirm or esc to cancel\n"
	}
	to := func(paths ...string) string {
		for i := range paths {
			paths[i] = "Destination: " + paths[i]
		}
		return edit(paths...)
	}
	for name, c := range map[string]struct {
		patch string
		frame string
		want  bool
	}{
		"relative":          {`*** Add File: b`, to("/work/repo/sub/b"), true},
		"parent":            {`*** Add File: ../b`, to("/work/repo/b"), true},
		"move":              {`*** Update File: b\n*** Move to: /else/c`, to("/else/c", "/work/repo/sub/b"), true},
		"same suffix":       {`*** Add File: b`, to("/work/other/b"), false},
		"run directory":     {`*** Add File: b`, to("/work/repo/b"), false},
		"one file twice":    {`*** Add File: b\n*** Add File: c`, to("/work/repo/sub/b", "/work/repo/sub/b"), false},
		"move not shown":    {`*** Update File: b\n*** Move to: c`, to("/work/repo/sub/b"), false},
		"wrapped":           {`*** Add File: b c`, edit("Destination: /work/repo/sub/b", "c"), false},
		"on the next row":   {`*** Add File: b`, edit("Destination:", "/work/repo/sub/b"), false},
		"wrapped, and sole": {`*** Add File: b`, edit("Destination:", "/work/other/b"), false},
	} {
		home := t.TempDir()
		run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
		path := rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second),
			`{"type":"turn_context","payload":{"cwd":"/work/repo/sub"}}`)
		appendTo(t, path, `{"type":"response_item","payload":{"type":"custom_tool_call","name":"apply_patch","call_id":"p","input":"*** Begin Patch\n`+c.patch+`\n*** End Patch"}}`)
		a := New(Options{Home: home, Timeout: 50 * time.Millisecond})
		seen := observe(t, a, run, c.frame, "")
		raw, _ := json.Marshal(dialogRequest(&state{}, parse(c.frame), "p"))
		p := &pane{frames: []string{c.frame}}
		err := a.Respond(context.Background(), run, p, raw, launch.Answer{Outcome: "allow"})
		if (seen.SelectorRequestID != "") != c.want || (err == nil) != c.want || (len(p.writes) != 0) != c.want {
			t.Errorf("%s: published %q, err %v, wrote %v", name, seen.SelectorRequestID, err, p.writes)
		}
	}
}

// A question whose form has gone is reported off screen, and is still recapped
// when its answer is recorded.
func TestQuestionLeavesWithItsForm(t *testing.T) {
	home := t.TempDir()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
	args, _ := json.Marshal(`{"questions":[{"id":"q1","question":"Which color?","options":[{"label":"Red","description":"first"},{"label":"Blue","description":"second"}]},{"id":"q2","question":"Which size?","options":[{"label":"Small","description":"first"},{"label":"Large","description":"second"}]}]}`)
	path := rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second),
		`{"type":"response_item","payload":{"type":"function_call","name":"request_user_input","call_id":"q","arguments":`+string(args)+`}}`)
	a := New(Options{Home: home})
	shown := observe(t, a, run, formFrame(1, 0), "")
	if shown.OffScreen != "" || shown.SelectorRequestID != "q" {
		t.Fatalf("%+v", shown)
	}
	cursor := shown.Cursor
	for _, frame := range []string{composerFrame(placeholder), "half drawn", ""} {
		gone := observe(t, a, run, frame, cursor)
		cursor = gone.Cursor
		if gone.OffScreen != "q" || len(gone.Records) != 0 {
			t.Fatalf("%q: %+v", frame, gone)
		}
	}
	appendTo(t, path, `{"type":"response_item","payload":{"type":"function_call_output","call_id":"q","output":"{\"answers\":{\"q1\":{\"answers\":[\"Red\"]},\"q2\":{\"answers\":[]}}}"}}`)
	done := observe(t, a, run, composerFrame(placeholder), cursor)
	if done.OffScreen != "" || len(done.Records) != 1 || done.Records[0].Kind != runs.EventResolved ||
		!strings.Contains(string(done.Records[0].Payload), `"selected":["Red"]`) {
		t.Fatalf("%+v", done)
	}
}

// Notes stand alone only where the form showed the row that takes them, and the
// row is not recorded as a choice.
func TestQuestionSaysWhereNotesStandAlone(t *testing.T) {
	args, _ := json.Marshal(`{"questions":[{"id":"q1","question":"Which color?","other":true,"options":[{"label":"Red","description":"first"},{"label":"Blue","description":"second"}]},{"id":"q2","question":"Which size?","other":true,"options":[{"label":"Small","description":"first"},{"label":"Large","description":"second"}]}]}`)
	without := strings.Replace(formFrame(1, 0), "    3. None of the above  Optionally, add details in notes (tab)\n", "", 1)
	for frame, want := range map[string]int{formFrame(1, 0): 1, without: 0} {
		home := t.TempDir()
		run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
		path := rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second),
			`{"type":"response_item","payload":{"type":"function_call","name":"request_user_input","call_id":"q","arguments":`+string(args)+`}}`)
		a := New(Options{Home: home})
		shown := observe(t, a, run, frame, "")
		asked := string(shown.Records[len(shown.Records)-1].Payload)
		if got := strings.Count(asked, `"other":true`); got != want {
			t.Fatalf("%d questions take notes alone, want %d: %s", got, want, asked)
		}
		appendTo(t, path, `{"type":"response_item","payload":{"type":"function_call_output","call_id":"q","output":"{\"answers\":{\"q1\":{\"answers\":[\"None of the above\",\"user_note: x\"]},\"q2\":{\"answers\":[\"Small\"]}}}"}}`)
		done := observe(t, a, run, composerFrame(placeholder), shown.Cursor)
		if got := string(done.Records[0].Payload); !strings.Contains(got, `{"selected":[],"text":"x"}`) {
			t.Fatal(got)
		}
	}
}

func TestResultIsCheckedAgainstWhatWasSent(t *testing.T) {
	a := New(Options{})
	sent := launch.Answer{Answers: []launch.Reply{{Selected: []string{"Blue"}}, {Text: " a note\n"}}}
	for answers, same := range map[string]bool{
		`[{"selected":["Blue"]},{"selected":[],"text":"a note"}]`: true,
		`[{"selected":["Red"]},{"selected":[],"text":"a note"}]`:  false,
		`[{"selected":["Blue"]},{"selected":[],"text":"other"}]`:  false,
		`[{"selected":["Blue"]}]`:                                 false,
	} {
		in := `{"id":"q","outcome":"answered","answers":` + answers + `}`
		got := string(a.Check(sent, json.RawMessage(in)))
		// One sent as an outcome alone names no choice to compare.
		if got := string(a.Check(launch.Answer{Outcome: "allow"}, json.RawMessage(in))); got != in {
			t.Errorf("%s, sent as an outcome: %s", answers, got)
		}
		if same != (got == in) || !same && (!strings.Contains(got, `"error"`) || strings.Contains(got, "answers\":")) {
			t.Errorf("%s: %s", answers, got)
		}
	}
}

// A form is offered only where Lunar can start filling it in.
func TestQuestionTakenUpInTmux(t *testing.T) {
	home := t.TempDir()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
	args, _ := json.Marshal(`{"questions":[{"id":"q1","question":"Which color?","options":[{"label":"Red","description":"first"},{"label":"Blue","description":"second"}]},{"id":"q2","question":"Which size?","options":[{"label":"Small","description":"first"},{"label":"Large","description":"second"}]}]}`)
	rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second),
		`{"type":"response_item","payload":{"type":"function_call","name":"request_user_input","call_id":"q","arguments":`+string(args)+`}}`)
	a := New(Options{Home: home})
	notes := formFrame(1, 0)
	notes = notes[:strings.LastIndex(strings.TrimRight(notes, "\n"), "\n")] +
		"\n" + rule + "\n› Add notes\n" + rule + "\n  tab or esc to clear notes\n"
	if sc := parse(notes); sc.kind != questionScreen || !sc.notes {
		t.Fatalf("not a notes box: %+v", sc)
	}
	cursor := observe(t, a, run, formFrame(1, 0), "").Cursor
	for _, frame := range []string{formFrame(2, 0), notes, formFrame(1, 1)} {
		seen := observe(t, a, run, frame, cursor)
		cursor = seen.Cursor
		offered := frame == formFrame(1, 1)
		if (seen.SelectorRequestID == "q") != offered || (seen.OffScreen == "") != offered || len(seen.Records) != 0 {
			t.Fatalf("selector %q, off screen %q, frame\n%s", seen.SelectorRequestID, seen.OffScreen, frame)
		}
	}
}

// An approval or selection is withdrawn while its frame cannot be verified, and
// is the same request when it can again.
func TestDialogOffScreen(t *testing.T) {
	home := t.TempDir()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
	rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second), escalate)
	a := New(Options{Home: home})
	selection := "  Select a model\n\n› 1. one\n  2. two\n\n  Press enter to confirm or esc to go back\n"
	for _, dialog := range []string{approvalFrame(0), selection} {
		first := observe(t, a, run, dialog, "")
		id, cursor := first.SelectorRequestID, first.Cursor
		if id == "" || first.OffScreen != "" {
			t.Fatalf("not offered: %+v", first)
		}
		for _, frame := range []string{"", "something else entirely\n", dialog} {
			seen := observe(t, a, run, frame, cursor)
			cursor = seen.Cursor
			back := frame == dialog
			want := id
			if back {
				want = ""
			}
			if seen.OffScreen != want || (seen.SelectorRequestID == id) != back || len(seen.Records) != 0 {
				t.Fatalf("off screen %q, selector %q, records %v, frame\n%s", seen.OffScreen, seen.SelectorRequestID, seen.Records, frame)
			}
		}
	}
}

// A model announcement takes nothing from Lunar, which says what to do instead.
func TestModelAnnouncement(t *testing.T) {
	frame := "\n  Meet GPT-6 Sol\n\n  Our latest Sol is more intelligent.\n\n" +
		"› 1. Try new model\n  2. Use existing model\n\n  enter/esc confirm · ⌃c quit\n\n\n"
	run := runs.Run{Socket: "/tmp/it's.sock", Pane: runs.Pane{PaneID: "%3"}}
	seen := observe(t, New(Options{Home: t.TempDir()}), run, frame, "")
	if seen.Phase != launch.Booting || seen.SelectorRequestID != "" || len(seen.Records) != 0 ||
		!strings.Contains(seen.Blocked, `tmux -S '/tmp/it'\''s.sock' attach -t '%3'`) {
		t.Fatalf("%+v", seen)
	}
	other := strings.Replace(frame, "Use existing model", "Sign in", 1)
	if seen := observe(t, New(Options{Home: t.TempDir()}), run, other, ""); seen.Blocked != "" {
		t.Fatal("another screen taken for the announcement")
	}
}

// An answer map that is not for exactly the questions asked confirms none.
func TestAnswersForOtherQuestions(t *testing.T) {
	args, _ := json.Marshal(`{"questions":[{"id":"q1","question":"Which color?","options":[{"label":"Red","description":"first"}]}]}`)
	for _, output := range []string{
		`{"answers":{"q1":{"answers":["Red"]},"unasked":{"answers":["x"]}}}`,
		`{"answers":{"unasked":{"answers":["Red"]}}}`,
		`{"answers":{}}`,
	} {
		home := t.TempDir()
		run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
		quoted, _ := json.Marshal(output)
		rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second),
			`{"type":"response_item","payload":{"type":"function_call","name":"request_user_input","call_id":"q","arguments":`+string(args)+`}}`,
			`{"type":"response_item","payload":{"type":"function_call_output","call_id":"q","output":`+string(quoted)+`}}`)
		seen := observe(t, New(Options{Home: home}), run, composerFrame(placeholder), "")
		var resolved []string
		for _, r := range seen.Records {
			if r.Kind == runs.EventResolved {
				resolved = append(resolved, string(r.Payload))
			}
		}
		if len(resolved) != 1 || !strings.Contains(resolved[0], `"error"`) || strings.Contains(resolved[0], `"answers":`) {
			t.Errorf("%s: %q", output, resolved)
		}
	}
}

// A turn the user stopped says so once, before the agent is idle. One that ended
// otherwise does not.
func TestAbortedTurn(t *testing.T) {
	const (
		interrupted = `{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"t","reason":"interrupted","started_at":0,"completed_at":0,"duration_ms":84}}`
		idle        = `status {"state":"idle"}`
		notice      = `notice {"text":"Interrupted"}`
	)
	for name, c := range map[string]struct {
		line string
		want []string
	}{
		"interrupted":  {interrupted, []string{notice, idle}},
		"other reason": {`{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"t","reason":"replaced"}}`, []string{idle}},
		"no reason":    {`{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"t"}}`, []string{idle}},
		"completed":    {`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"t","reason":"interrupted"}}`, []string{idle}},
	} {
		home := t.TempDir()
		run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
		path := rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second))
		before := observe(t, New(Options{Home: home}), run, "", "").Cursor
		appendTo(t, path, c.line)
		seen := observe(t, New(Options{Home: home}), run, "", before)
		var got []string
		for _, r := range seen.Records {
			got = append(got, r.Kind+" "+string(r.Payload))
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
		// A restarted Lunar carries on after it, and one that had not stored the
		// cursor reads the same entries under the same keys.
		if again := observe(t, New(Options{Home: home}), run, "", seen.Cursor); len(again.Records) != 0 {
			t.Errorf("%s: then %v", name, again.Records)
		}
		again := observe(t, New(Options{Home: home}), run, "", before).Records
		if !slices.EqualFunc(again, seen.Records, func(a, b launch.Record) bool { return a.SourceKey == b.SourceKey }) {
			t.Errorf("%s: read again as %v, want %v", name, again, seen.Records)
		}
	}
}

// A Lunar from before the notice may have stored that a stopped turn left the
// agent idle, but not the cursor after it. Reading the line again adds the
// notice alone.
func TestAbortedTurnStoredBeforeTheNotice(t *testing.T) {
	home := t.TempDir()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
	path := rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second))
	before := observe(t, New(Options{Home: home}), run, "", "").Cursor
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	appendTo(t, path, `{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"t","reason":"interrupted"}}`)

	// As the run store does, the first event with a key is kept.
	const idle = `status {"state":"idle"}`
	stored := map[string]string{fmt.Sprintf("codex:s:%d:0", info.Size()): idle}
	got := []string{idle}
	for range 3 {
		for _, r := range observe(t, New(Options{Home: home}), run, "", before).Records {
			if _, ok := stored[r.SourceKey]; !ok {
				event := r.Kind + " " + string(r.Payload)
				stored[r.SourceKey] = event
				got = append(got, event)
			}
		}
	}
	if want := []string{idle, `notice {"text":"Interrupted"}`}; !slices.Equal(got, want) {
		t.Errorf("stored %q, want %q", got, want)
	}
}

// Codex 0.174.0 says why a turn failed only where it says that the turn is over.
func TestFailedTurn(t *testing.T) {
	const (
		failed   = `{"type":"event_msg","payload":{"type":"task_complete","turn_id":"t","last_agent_message":null,"error":{"message":"Out of quota.","codex_error_info":"usage_limit_exceeded"}}}`
		reported = `{"type":"event_msg","payload":{"type":"error","message":"Out of quota."}}`
		idle     = `status {"state":"idle"}`
		failure  = `status {"error":"Out of quota.","state":"idle"}`
		notice   = `notice {"text":"Out of quota."}`
	)
	for name, c := range map[string]struct{ lines, want []string }{
		"failed":           {[]string{failed}, []string{failure}},
		"each failure":     {[]string{failed, failed}, []string{failure, failure}},
		"reported before":  {[]string{reported, failed}, []string{notice, idle}},
		"then a new one":   {[]string{reported, failed, failed}, []string{notice, idle, failure}},
		"succeeded":        {[]string{`{"type":"event_msg","payload":{"type":"task_complete","last_agent_message":"Done."}}`}, []string{idle}},
		"null error":       {[]string{`{"type":"event_msg","payload":{"type":"task_complete","error":null}}`}, []string{idle}},
		"unknown as error": {[]string{`{"type":"event_msg","payload":{"type":"task_complete","error":"text"}}`}, []string{idle}},
	} {
		home := t.TempDir()
		run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
		path := rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second))
		a := New(Options{Home: home})
		cursor := observe(t, a, run, "", "").Cursor
		var got []string
		// Each line is read on its own, so what is remembered is in the cursor.
		for _, line := range c.lines {
			appendTo(t, path, line)
			seen := observe(t, a, run, "", cursor)
			cursor = seen.Cursor
			for _, r := range seen.Records {
				got = append(got, r.Kind+" "+string(r.Payload))
			}
		}
		if again := observe(t, a, run, "", cursor); !slices.Equal(got, c.want) || len(again.Records) != 0 {
			t.Errorf("%s: %q, want %q, then %v", name, got, c.want, again.Records)
		}
	}
}

// A handoff's context can quote an earlier first turn, separator and all.
func TestSeparatorInsideTheContext(t *testing.T) {
	home := t.TempDir()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
	a := New(Options{Home: home})
	history := opening + "x-1, in the Draft column.\n" + launch.RunMark("older") + separator + "an old request"
	prompt := "where were we?" + separator + "and after"
	wire := a.FirstTurn(opening+"x-1, in the Draft column.\n\n"+history+"\n"+launch.RunMark("r"), prompt)
	user, _ := json.Marshal(wire)
	path := rollout(t, home, "mine", "/work/repo", "x-1", time.Now().Add(time.Second))
	lines, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old, _ := json.Marshal(opening + "x-1, in the Draft column.\n" + launch.RunMark("r") + separator + "hello")
	if err := os.WriteFile(path, []byte(strings.Replace(string(lines), string(old), string(user), 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	run.Lineage = &runs.Lineage{ParentID: "older", Kind: runs.Handoff}
	seen := observe(t, a, run, "", "")
	if seen.RuntimeSession != "mine" {
		t.Fatalf("session %q", seen.RuntimeSession)
	}
	receipts := 0
	for _, r := range seen.Records {
		if strings.Contains(string(r.Payload), "an old request") {
			t.Fatalf("inherited briefing recorded: %s", r.Payload)
		}
		if strings.Contains(string(r.Payload), handoffReceipt) {
			receipts++
		}
	}
	if receipts != 1 {
		t.Fatalf("%d receipts", receipts)
	}
	last := seen.Records[len(seen.Records)-1]
	var shown struct{ Text string }
	if err := json.Unmarshal(last.Payload, &shown); err != nil || shown.Text != prompt || last.Accepts != wire {
		t.Fatalf("shown %q, accepts %q, %v", shown.Text, last.Accepts, err)
	}
}

// scriptCall is a script that has yet to end, as Codex records it.
const scriptCall = `{"type":"response_item","payload":{"type":"custom_tool_call","status":"completed","call_id":"call_1","name":"exec",` +
	`"input":"const r=await tools.exec_command({cmd:\"touch /x\",sandbox_permissions:\"require_escalated\",justification:\"May I?\"});text(r)\n"}}`

const scriptOutput = `{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"call_1","output":"done"}}`

// scriptFrame is the dialog of a command that a script asked for, as Codex
// 0.177.4 draws it, the rows after the first in the column of the "$".
func scriptFrame(cursor int, command ...string) string {
	if len(command) == 0 {
		command = []string{"touch /x"}
	}
	return turn + strings.NewReplacer("  Reason:", "  Environment: local\n\n  Reason:",
		"$ touch /x", "$ "+strings.Join(command, "\n  ")).Replace(approvalFrame(cursor))
}

// turn opens the screen of a turn, above the receipts of its approvals.
const turn = "› Run it\n\n"

const (
	approved = "✔ You approved codex to run touch /x this time"
	canceled = "✗ You canceled the request to run touch /x"
)

// said is a frame of the turn below the receipts, as Codex 0.177.4 draws them.
func said(frame string, receipts ...string) string {
	return turn + strings.Join(receipts, "\n\n") + "\n\n" + strings.TrimPrefix(frame, turn)
}

// ranInScript is the record of a command or, with no argv, of a patch that a
// script ran.
func ranInScript(status string, changes string, argv ...string) string {
	item := map[string]any{"type": "CommandExecution", "id": "exec-1", "status": status, "command": argv}
	if changes != "" {
		item = map[string]any{"type": "FileChange", "id": "exec-1", "status": status, "changes": json.RawMessage(changes)}
	}
	raw, _ := json.Marshal(object{"type": "event_msg", "payload": object{"type": "item_completed", "item": item}})
	return string(raw)
}

func ranCommand(status, command string) string {
	return ranInScript(status, "", "/bin/zsh", "-lc", command)
}

// following is an adapter at a rollout, observed frame by frame.
type following struct {
	t      *testing.T
	a      *Adapter
	run    runs.Run
	path   string
	cursor string
	// clock is the adapter's, in Unix milliseconds. Each look takes 5s.
	clock int64
	// named is the choice that the last resolution of each request gives.
	named map[string]string
}

// refuses fails unless Lunar presses nothing for req on these screens.
func (f *following) refuses(req request, frame string) {
	f.t.Helper()
	raw, _ := json.Marshal(req)
	for _, outcome := range []string{"allow", "deny"} {
		p := &pane{frames: []string{frame}}
		if err := f.a.Respond(context.Background(), f.run, p, raw, launch.Answer{Outcome: outcome}); !errors.Is(err, runs.ErrNotSent) || len(p.writes) != 0 {
			f.t.Fatalf("%s: err %v, wrote %v", outcome, err, p.writes)
		}
	}
}

// scriptStart is when the clock starts, and a script asks for all it runs at once.
const scriptStart = 1_800_000_000_000

// at is a record of ranInScript with the times Codex gives it: when the command
// or patch was asked for, and when it was let through or refused.
func at(asked, began int64, record string) string {
	var l struct {
		Type    string `json:"type"`
		Payload object `json:"payload"`
	}
	if err := json.Unmarshal([]byte(record), &l); err != nil {
		panic(err)
	}
	item := l.Payload["item"].(object)
	l.Payload["started_at_ms"], l.Payload["completed_at_ms"] = asked, began
	if item["type"] == "CommandExecution" && item["status"] != "declined" {
		item["duration"] = object{"secs": 1, "nanos": 250_000_000}
		l.Payload["completed_at_ms"] = began + 1250
	}
	raw, _ := json.Marshal(l)
	return string(raw)
}

// waited is at for what was asked for with the script and began just now, which
// is after the last look.
func (f *following) waited(record string) string { return at(scriptStart, f.clock-2000, record) }

func follow(t *testing.T, more ...string) *following {
	t.Helper()
	home := t.TempDir()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
	path := rollout(t, home, "s", "/work/repo", "x-1", time.Now().Add(time.Second), more...)
	f := &following{t: t, a: New(Options{Home: home, Timeout: 50 * time.Millisecond}), run: run, path: path, clock: scriptStart + 100, named: map[string]string{}}
	f.a.now = func() time.Time { return time.UnixMilli(f.clock) }
	return f
}

// see observes frame after the rollout gained lines. It returns the request on
// screen, what was published, and what was resolved, as "id outcome".
func (f *following) see(frame string, lines ...string) (id string, published []request, resolved []string) {
	f.t.Helper()
	for _, l := range lines {
		appendTo(f.t, f.path, l)
	}
	seen := observe(f.t, f.a, f.run, frame, f.cursor)
	f.cursor = seen.Cursor
	f.clock += 5000
	for _, r := range seen.Records {
		switch r.Kind {
		case runs.EventRequest:
			var req request
			if err := json.Unmarshal(r.Payload, &req); err != nil {
				f.t.Fatal(err)
			}
			published = append(published, req)
		case runs.EventResolved:
			var got struct {
				ID, Outcome string
				Answers     []launch.Reply
			}
			if err := json.Unmarshal(r.Payload, &got); err != nil {
				f.t.Fatal(err)
			}
			f.named[got.ID] = ""
			if len(got.Answers) == 1 && len(got.Answers[0].Selected) == 1 && got.Answers[0].Text == "" {
				f.named[got.ID] = got.Answers[0].Selected[0]
			} else if got.Answers != nil {
				f.t.Fatalf("resolved with %s", r.Payload)
			}
			resolved = append(resolved, got.ID+" "+got.Outcome)
		}
	}
	return seen.SelectorRequestID, published, resolved
}

// answer has Lunar answer req, the dialog of frame, whose first row is
// highlighted, half a second before the next look.
func (f *following) answer(req request, frame, outcome string) {
	f.t.Helper()
	raw, _ := json.Marshal(req)
	p := &pane{frames: []string{frame}}
	if outcome == "deny" {
		for i := 1; i < len(req.Options); i++ {
			was, now := fmt.Sprintf("› %d. ", i), fmt.Sprintf("  %d. ", i+1)
			frame = strings.Replace(strings.Replace(frame, was, " "+strings.TrimPrefix(was, "›"), 1), now, "› "+now[2:], 1)
			p.frames = append(p.frames, frame)
		}
	}
	at := f.clock
	f.clock -= 4500
	if err := f.a.Respond(context.Background(), f.run, p, raw, launch.Answer{Outcome: outcome}); err != nil {
		f.t.Fatal(err)
	}
	f.clock = at
}

// asked is see for a frame that must publish one request and resolve nothing.
func (f *following) asked(frame string, lines ...string) request {
	f.t.Helper()
	id, published, resolved := f.see(frame, lines...)
	if len(published) != 1 || published[0].ID != id || id == "" || len(resolved) != 0 {
		f.t.Fatalf("on screen %q, published %+v, resolved %v", id, published, resolved)
	}
	return published[0]
}

func TestScriptApproval(t *testing.T) {
	f := follow(t, scriptCall)
	req := f.asked(scriptFrame(0))
	var labels []string
	for _, o := range req.Options {
		labels = append(labels, o.Label)
	}
	if req.Type != "permission" || req.Command != "touch /x" || req.Call != "call_1" ||
		req.Title != "Would you like to run the following command?\nEntering plan mode needs permissions" ||
		!slices.Equal(labels, []string{"Yes, proceed", "Yes, and don't ask again for commands that start with `touch /x`",
			"No, and tell Codex what to do differently"}) {
		t.Fatalf("%+v", req)
	}
	if id, published, resolved := f.see(scriptFrame(2)); id != req.ID || len(published)+len(resolved) != 0 {
		t.Fatal("moving the cursor changed the request", id, published, resolved)
	}
	raw, _ := json.Marshal(req)
	pick := func(label string) launch.Answer {
		return launch.Answer{Answers: []launch.Reply{{Selected: []string{label}}}}
	}
	for name, c := range map[string]struct {
		answer launch.Answer
		writes []string
	}{
		"allow":           {launch.Answer{Outcome: "allow"}, []string{"Enter"}},
		"yes":             {pick(labels[0]), []string{"Enter"}},
		"don't ask again": {pick(labels[1]), []string{"Down", "Enter"}},
		"deny":            {launch.Answer{Outcome: "deny"}, []string{"Down", "Down", "Enter"}},
		"no":              {pick(labels[2]), []string{"Down", "Down", "Enter"}},
	} {
		p := &pane{}
		for i := range c.writes {
			p.frames = append(p.frames, scriptFrame(i))
		}
		if err := f.a.Respond(context.Background(), f.run, p, raw, c.answer); err != nil || !slices.Equal(p.writes, c.writes) {
			t.Errorf("%s: err %v, wrote %v", name, err, p.writes)
		}
	}
}

func TestScriptApprovalChangedUnderTheAnswer(t *testing.T) {
	other := func(cursor int) string { return scriptFrame(cursor, "rm -rf /y") }
	for name, c := range map[string]struct {
		frames []string
		ends   int // the write before which the script ends, 0 for before all
		err    error
		writes []string
	}{
		"another dialog":              {[]string{other(0)}, -1, runs.ErrNotSent, nil},
		"script over":                 {[]string{scriptFrame(0)}, 0, runs.ErrNotSent, nil},
		"another dialog after a key":  {[]string{scriptFrame(0), scriptFrame(1), other(2)}, -1, launch.ErrUnconfirmed, []string{"Down", "Down"}},
		"script over after a key":     {[]string{scriptFrame(0), scriptFrame(1), scriptFrame(2)}, 2, launch.ErrUnconfirmed, []string{"Down", "Down"}},
		"dialog gone after the first": {[]string{scriptFrame(0), composerFrame(placeholder)}, -1, launch.ErrUnconfirmed, []string{"Down"}},
	} {
		f := follow(t, scriptCall)
		raw, _ := json.Marshal(f.asked(scriptFrame(0)))
		if c.ends == 0 {
			appendTo(t, f.path, scriptOutput)
		}
		p := &scripted{pane: pane{frames: c.frames}, before: func(n int) error {
			if n == c.ends {
				appendTo(t, f.path, scriptOutput)
			}
			return nil
		}}
		err := f.a.Respond(context.Background(), f.run, p, raw, launch.Answer{Outcome: "deny"})
		if !errors.Is(err, c.err) || !slices.Equal(p.writes, c.writes) {
			t.Errorf("%s: err %v, wrote %v", name, err, p.writes)
		}
	}
}

// A script that asks twice for the very same makes two requests of it.
func TestScriptAsksTwice(t *testing.T) {
	for name, seenToLeave := range map[string]bool{"seen to leave": true, "ran in between": false} {
		f := follow(t, scriptCall)
		first := f.asked(scriptFrame(0))
		second := ""
		ran := f.waited(ranCommand("completed", "touch /x"))
		if seenToLeave {
			if _, _, resolved := f.see(said(composerFrame(placeholder), approved)); !slices.Equal(resolved, []string{first.ID + " closed"}) {
				t.Fatal(name, resolved)
			}
			second = f.asked(said(scriptFrame(0), approved)).ID
		}
		// What ran is the first; the second waits.
		id, published, resolved := f.see(said(scriptFrame(0), approved), ran)
		if !seenToLeave {
			// Only the next screen tells that the second was not answered by then.
			if !slices.Equal(resolved, []string{first.ID + " closed"}) {
				t.Fatal(name, resolved)
			}
			var more []request
			if id, more, resolved = f.see(said(scriptFrame(0), approved)); len(more) != 0 {
				t.Fatal(name, more)
			}
		}
		if !slices.Equal(resolved, []string{first.ID + " allowed"}) || seenToLeave && (id != second || len(published) != 0) ||
			!seenToLeave && len(published) != 1 {
			t.Fatal(name, id, published, resolved)
		}
		second = id
		if second == first.ID {
			t.Fatal(name, ": one ID for both")
		}
		raw, _ := json.Marshal(first)
		p := &pane{frames: []string{said(scriptFrame(0), approved)}}
		if err := f.a.Respond(context.Background(), f.run, p, raw, launch.Answer{Outcome: "allow"}); !errors.Is(err, runs.ErrNotSent) || len(p.writes) != 0 {
			t.Fatal(name, ": the first answered the second", err, p.writes)
		}
		if _, _, resolved := f.see(said(composerFrame(placeholder), approved, canceled), f.waited(ranCommand("declined", "touch /x"))); !slices.Equal(resolved, []string{second + " denied"}) {
			t.Fatal(name, resolved)
		}
	}
}

// Once Codex says that the first was answered, the same dialog is the second's,
// though what the first let through still runs.
func TestScriptAsksAgainWhileTheFirstRuns(t *testing.T) {
	for name, answered := range map[string]bool{"answered by Lunar": true, "answered in tmux": false} {
		f := follow(t, scriptCall)
		first := f.asked(scriptFrame(0))
		ran := f.waited(ranCommand("completed", "touch /x"))
		next := said(scriptFrame(0), approved)
		if answered {
			f.answer(first, scriptFrame(0), "allow")
			// What begins sooner may be an earlier dialog's.
			ran = at(scriptStart, f.clock-3900, ranCommand("completed", "touch /x"))
		} else {
			// Lunar has not looked since: what it shows is not the dialog asked about.
			raw, _ := json.Marshal(first)
			p := &pane{frames: []string{next}}
			if err := f.a.Respond(context.Background(), f.run, p, raw, launch.Answer{Outcome: "deny"}); !errors.Is(err, runs.ErrNotSent) || len(p.writes) != 0 {
				t.Fatal(name, err, p.writes)
			}
		}
		// Until it says so, the request stays.
		if id, published, resolved := f.see(scriptFrame(0)); id != first.ID || len(published)+len(resolved) != 0 {
			t.Fatal(name, id, published, resolved)
		}
		if !answered {
			ran = f.waited(ranCommand("completed", "touch /x"))
		}
		id, published, resolved := f.see(next)
		if id == first.ID || len(published) != 1 || published[0].ID != id || !slices.Equal(resolved, []string{first.ID + " closed"}) {
			t.Fatal(name, id, published, resolved)
		}
		// The second still waits, so nothing else was answered by then.
		f.see(next)
		f.answer(published[0], next, "allow")
		ranToo := at(scriptStart, f.clock-4400, ranCommand("completed", "touch /x"))
		if _, _, resolved := f.see(said(composerFrame(placeholder), approved, approved)); !slices.Equal(resolved, []string{id + " allowed"}) {
			t.Fatal(name, resolved)
		}
		if _, _, resolved := f.see(said(composerFrame(placeholder), approved, approved), ran, ranToo); !slices.Equal(resolved, []string{first.ID + " allowed"}) {
			t.Fatal(name, resolved)
		}
	}
}

// Where the screen would not show that another dialog took its place, a script's
// dialog is published but takes no answer, and nothing is told of how it went.
func TestScriptDialogThatCannotBeTraced(t *testing.T) {
	tall := strings.TrimPrefix(scriptFrame(0), turn)
	if got := heads(parse(tall)); len(got) != 0 {
		t.Fatal(got)
	}
	edit := turn + editFrame("/work/repo/a")
	patched := ranInScript("completed", `{"/work/repo/a":{"type":"add"}}`)
	for name, c := range map[string]struct{ frame, line string }{
		"fills the pane": {tall, ranCommand("completed", "touch /x")},
		"a patch":        {edit, patched},
	} {
		f := follow(t, scriptCall)
		seen := observe(t, f.a, f.run, c.frame, "")
		f.cursor = seen.Cursor
		f.clock += 5000
		var req request
		last := seen.Records[len(seen.Records)-1]
		if err := json.Unmarshal(last.Payload, &req); err != nil || last.Kind != runs.EventRequest ||
			seen.SelectorRequestID != "" || seen.OffScreen != req.ID {
			t.Fatalf("%s: %+v, %v", name, seen, err)
		}
		f.refuses(req, c.frame)
		// Another just like it may be what shows now.
		if _, published, resolved := f.see(c.frame, f.waited(c.line)); len(published)+len(resolved) != 0 {
			t.Fatal(name, published, resolved)
		}
		f.refuses(req, c.frame)
		var got []string
		for _, line := range []string{f.waited(c.line), scriptOutput} {
			_, _, resolved := f.see(said(composerFrame(placeholder), approved), line)
			got = append(got, resolved...)
		}
		if !slices.Equal(got, []string{req.ID + " closed"}) {
			t.Errorf("%s: resolved %v", name, got)
		}
	}
	// Below a message that is still there, nothing can have been said unseen.
	f := follow(t, scriptCall)
	f.answer(f.asked(scriptFrame(0)), scriptFrame(0), "allow")
}

// A screen that cannot be compared with the one before says nothing, but the next
// can still tell how it went.
func TestScriptScreenThatTellsNothing(t *testing.T) {
	idle := composerFrame(placeholder)
	for name, c := range map[string]struct {
		next string
		want string
	}{
		"the next one tells": {said(idle, approved), "allowed"},
		"two were answered":  {said(idle, approved, approved), "allowed"},
		// Older rows came back, and stay.
		"below older rows":       {"› Older\n\n• Done\n\n" + said(idle, approved), "allowed"},
		"two answers below them": {"› Older\n\n• Done\n\n" + said(idle, approved, approved), "allowed"},
		"none tells":             {idle, ""},
	} {
		f := follow(t, scriptCall)
		req := f.asked(scriptFrame(0))
		f.answer(req, scriptFrame(0), "allow")
		var got []string
		for i, frame := range []string{idle, c.next, c.next, c.next, c.next} {
			var lines []string
			if i == 0 {
				lines = []string{f.waited(ranCommand("completed", "touch /x")), scriptOutput}
			}
			_, _, resolved := f.see(frame, lines...)
			got = append(got, resolved...)
		}
		want := []string{req.ID + " answered"}
		if c.want != "" {
			want = append(want, req.ID+" "+c.want)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: resolved %v, want %v", name, got, want)
		}
		var s state
		if err := json.Unmarshal([]byte(f.cursor), &s); err != nil || len(s.Scripted) != 0 {
			t.Errorf("%s: kept %+v, %v", name, s.Scripted, err)
		}
	}
}

// Where nothing above the dialog is as it was, it may be the next one just like
// it, so it gets a request of its own, and the old one answers nothing.
func TestScriptDialogUnderOtherRows(t *testing.T) {
	f := follow(t, scriptCall)
	first := f.asked(scriptFrame(0))
	other := "• Hello\n\n" + strings.TrimPrefix(scriptFrame(0), turn)
	f.refuses(first, other)
	id, published, resolved := f.see(other)
	if len(published) != 1 || id != published[0].ID || id == first.ID || !slices.Equal(resolved, []string{first.ID + " closed"}) {
		t.Fatal(id, published, resolved)
	}
	f.refuses(first, other)
	if again, published, resolved := f.see(other); again != id || len(published)+len(resolved) != 0 {
		t.Fatal(again, published, resolved)
	}
	f.answer(published[0], other, "allow")
}

func TestReceipts(t *testing.T) {
	const prompt, other = "› Run it", "✔ You approved codex to run ls this time"
	for name, c := range map[string]struct {
		before, after []string
		taller        bool
		want          string
	}{
		"nothing new":              {[]string{prompt, approved}, []string{prompt, approved}, false, ""},
		"approved":                 {[]string{prompt}, []string{prompt, approved, canceled}, false, "allowed"},
		"denied":                   {[]string{prompt, approved}, []string{prompt, approved, canceled}, false, "denied"},
		"scrolled":                 {[]string{prompt, other, "• Hello"}, []string{"• Hello", canceled}, false, "denied"},
		"approved, scrolled":       {[]string{prompt, other}, []string{other, approved}, false, "allowed"},
		"maybe another's denial":   {[]string{prompt, approved}, []string{approved, canceled}, false, undecidable},
		"older ones back in view":  {[]string{approved}, []string{approved, approved}, true, ""},
		"nothing in common":        {[]string{prompt}, []string{approved}, false, ""},
		"nothing to compare":       {nil, []string{approved}, false, ""},
		"only a message was added": {[]string{prompt}, []string{prompt, "• Hello"}, false, ""},
		"older rows above":         {[]string{prompt, other}, []string{"› Go", approved, prompt, other, canceled}, false, "denied"},
		"older below the top one":  {[]string{"› Go", prompt, other}, []string{"› Go", "• Hello", prompt, other, approved}, false, "allowed"},
		"older, nothing new":       {[]string{"› Go", prompt}, []string{"› Go", "• Hello", prompt}, false, ""},
		"not below all it had":     {[]string{"› Go", other, prompt}, []string{"• Hello", prompt, approved}, false, ""},
		"no prompt to go by":       {[]string{"• Hello"}, []string{other, "• Hello", approved}, false, ""},
	} {
		d := shown{Heads: c.before, Height: len(c.after)}
		if c.taller {
			d.Height--
		}
		if got, sure := d.receipts(screen{rows: c.after}); got != c.want || got == "" && sure != slices.Contains([]string{"nothing new", "only a message was added", "older, nothing new"}, name) {
			t.Errorf("%s: %q, sure %v", name, got, sure)
		}
	}
}

// A denial is put down to the dialog that Codex shows was denied.
func TestScriptDenialIsNotAnothers(t *testing.T) {
	end := []string{scriptOutput, `{"type":"event_msg","payload":{"type":"turn_aborted","reason":"interrupted"}}`}
	idle := composerFrame(placeholder)
	tail := strings.TrimPrefix(said(idle, approved, canceled), turn)
	for name, c := range map[string]struct {
		first string // the dialog as first seen
		next  string
		late  bool // the next screen was read before the denial was recorded
		want  string
	}{
		"its own":                       {scriptFrame(0), said(idle, canceled), false, "denied"},
		"its own, screen read before":   {scriptFrame(0), said(idle, canceled), true, "denied"},
		"another's":                     {scriptFrame(0), said(idle, approved, canceled), false, ""},
		"another's, screen read before": {scriptFrame(0), said(idle, approved, canceled), true, ""},
		"nobody's":                      {scriptFrame(0), idle, false, ""},
		"nobody's, screen read before":  {scriptFrame(0), idle, true, ""},
		// The first receipt may have scrolled away.
		"not all in view": {strings.TrimPrefix(said(scriptFrame(0), approved), turn), tail, false, ""},
	} {
		f := follow(t, scriptCall)
		// One that cannot be told from the next takes no answer, but is published.
		_, published, _ := f.see(c.first)
		if len(published) != 1 {
			t.Fatal(name, published)
		}
		req := published[0]
		lines := append([]string{at(scriptStart, scriptStart+900, ranCommand("declined", "touch /x"))}, end...)
		var resolved []string
		if c.late {
			_, _, resolved = f.see(c.first, lines...)
			_, _, more := f.see(c.next)
			resolved = append(resolved, more...)
		} else {
			_, _, resolved = f.see(c.next, lines...)
		}
		if !slices.Contains(resolved, req.ID+" denied") == (c.want == "denied") || slices.Contains(resolved, req.ID+" allowed") ||
			c.want == "" && !slices.Equal(resolved, []string{req.ID + " closed"}) {
			t.Errorf("%s: resolved %v", name, resolved)
		}
		var s state
		if err := json.Unmarshal([]byte(f.cursor), &s); err != nil || len(s.Scripted) != 0 {
			t.Errorf("%s: kept %+v, %v", name, s.Scripted, err)
		}
	}
}

// editFrame is the dialog of an edit.
func editFrame(files ...string) string {
	about := ""
	for _, file := range files {
		about += "  Destination: " + file + "\n"
	}
	return "  " + editsTitle + "\n\n" + about + "\n› 1. Yes, proceed (y)\n  2. No (esc)\n\n  Press enter to confirm or esc to cancel\n"
}

// Only what a dialog showed says how it went, on screen or after it has left.
func TestScriptResultSettlesItsOwnDialog(t *testing.T) {
	for name, c := range map[string]struct {
		answer string
		line   string
		want   string
	}{
		"its command":          {"allow", ranCommand("completed", "touch /x"), "allowed"},
		"failed":               {"allow", ranCommand("failed", "touch /x"), "allowed"},
		"declined":             {"deny", ranCommand("declined", "touch /x"), "denied"},
		"not what was pressed": {"allow", ranCommand("declined", "touch /x"), ""},
		"another command":      {"allow", ranCommand("completed", "ls"), ""},
		"another, declined":    {"deny", ranCommand("declined", "ls"), ""},
		"a longer command":     {"allow", ranCommand("completed", "touch /x /y"), ""},
		"a patch":              {"allow", ranInScript("completed", `{"/x":{"type":"add"}}`), ""},
	} {
		// Codex does not say how the dialog was answered, only that nothing else was.
		frame, left := scriptFrame(0), turn+composerFrame(placeholder)
		// Answered by Lunar, while it is on screen. The next look tells that no
		// other was answered by then.
		f := follow(t, scriptCall)
		req := f.asked(frame)
		f.answer(req, frame, c.answer)
		_, _, resolved := f.see(frame, f.waited(c.line))
		id, _, more := f.see(frame)
		resolved = append(resolved, more...)
		var want []string
		if c.want != "" {
			want = []string{req.ID + " " + c.want}
		}
		if !slices.Equal(resolved, want) || c.want == "" && id != req.ID {
			t.Errorf("%s: on screen %q, resolved %v", name, id, resolved)
		}
		// After it has left.
		f = follow(t, scriptCall)
		req = f.asked(frame)
		f.answer(req, frame, c.answer)
		line := f.waited(c.line)
		if _, _, resolved := f.see(left); !slices.Equal(resolved, []string{req.ID + " answered"}) {
			t.Errorf("%s: left as %v", name, resolved)
		}
		if _, _, resolved := f.see(left, line); !slices.Equal(resolved, want) {
			t.Errorf("%s: after it left, resolved %v", name, resolved)
		}
		// After its script ended, the same is another call's.
		f = follow(t, scriptCall)
		req = f.asked(frame)
		f.answer(req, frame, c.answer)
		_, _, resolved = f.see(left, scriptOutput, f.waited(c.line))
		_, _, more = f.see(left)
		if resolved = append(resolved, more...); !slices.Equal(resolved, []string{req.ID + " answered"}) {
			t.Errorf("%s: after its script, resolved %v", name, resolved)
		}
	}
}

// A command answered in tmux can be over before the screen that still shows its
// dialog was read. The next screen tells whose it was.
func TestScriptApprovedInTmux(t *testing.T) {
	for name, c := range map[string]struct {
		frame string
		want  string
	}{
		"said so":              {said(composerFrame(placeholder), approved), "allowed"},
		"left without a word":  {turn + composerFrame(placeholder), "allowed"},
		"nothing left to tell": {composerFrame(placeholder), "closed"},
		"denied":               {said(composerFrame(placeholder), canceled), "closed"},
		"another just like it": {said(scriptFrame(0), approved), "allowed"},
	} {
		f := follow(t, scriptCall)
		req := f.asked(scriptFrame(0))
		if id, published, resolved := f.see(scriptFrame(0), f.waited(ranCommand("completed", "touch /x"))); id != req.ID || len(published)+len(resolved) != 0 {
			t.Fatal(name, id, published, resolved)
		}
		if id, _, resolved := f.see(c.frame); !slices.Equal(resolved, []string{req.ID + " " + c.want}) || id == req.ID {
			t.Errorf("%s: on screen %q, resolved %v", name, id, resolved)
		}
	}
}

// Commands run in parallel can outlast the dialogs of others.
func TestScriptCommandsInParallel(t *testing.T) {
	f := follow(t, scriptCall)
	slow := f.asked(scriptFrame(0, "sleep 9")).ID
	slept := f.waited(ranCommand("completed", "sleep 9"))
	next, idle := said(scriptFrame(0, "echo B"), approved), said(composerFrame(placeholder), approved, approved)
	quick, published, resolved := f.see(next)
	if quick == "" || quick == slow || len(published) != 1 || !slices.Equal(resolved, []string{slow + " closed"}) {
		t.Fatal(quick, published, resolved)
	}
	for _, c := range []struct{ frame, line, want string }{
		{next, f.waited(ranCommand("completed", "echo free")), ""},
		{idle, at(scriptStart, f.clock+3000, ranCommand("completed", "echo B")), quick + " closed"},
		// Only now is it known that no other was answered by then.
		{idle, ranCommand("completed", "echo free"), quick + " allowed"},
		{idle, slept, slow + " allowed"},
	} {
		if _, _, resolved := f.see(c.frame, c.line); strings.Join(resolved, ",") != c.want {
			t.Fatalf("%s: resolved %v", c.line, resolved)
		}
	}
	// Two that read the same are told apart by when what ran began, whichever
	// is over first.
	f = follow(t, scriptCall)
	first := f.asked(scriptFrame(0)).ID
	ran := f.waited(ranCommand("completed", "touch /x"))
	f.see(said(composerFrame(placeholder), approved))
	second := f.asked(said(scriptFrame(0), approved)).ID
	if _, _, resolved := f.see(said(composerFrame(placeholder), approved, canceled), f.waited(ranCommand("declined", "touch /x"))); !slices.Equal(resolved, []string{second + " denied"}) {
		t.Fatal(resolved)
	}
	if _, _, resolved := f.see(said(composerFrame(placeholder), approved, canceled), ran); !slices.Equal(resolved, []string{first + " allowed"}) {
		t.Fatal(resolved)
	}
}

// A script can run what the dialog on screen shows more than once. What runs
// without having waited for this dialog leaves its request as it is.
func TestScriptRunsTheSameElsewhere(t *testing.T) {
	ran := ranCommand("completed", "touch /x")
	untimed := strings.Replace(at(scriptStart, scriptStart+5000, ran), `"duration"`, `"took"`, 1)
	unknown := strings.Replace(at(scriptStart, scriptStart+5000, ran), `"secs":1`, `"secs":"1"`, 1)
	for name, line := range map[string]string{
		// Its dialog was answered in tmux before Lunar looked.
		"approved unseen":             at(scriptStart, scriptStart+50, ran),
		"approved unseen, slow start": at(scriptStart, scriptStart+400, ran),
		"refused unseen":              at(scriptStart, scriptStart+50, ranCommand("declined", "touch /x")),
		"needs no approval":           at(scriptStart+3000, scriptStart+3010, ran),
		"not timed":                   ran,
		"without a duration":          untimed,
		"of an unknown duration":      unknown,
	} {
		f := follow(t, scriptCall)
		req := f.asked(scriptFrame(0))
		for range 2 {
			if id, published, resolved := f.see(scriptFrame(0), line); id != req.ID || len(published)+len(resolved) != 0 {
				t.Errorf("%s: on screen %q, published %+v, resolved %v", name, id, published, resolved)
			}
		}
		// The request can still be answered, and its own command settles it.
		raw, _ := json.Marshal(req)
		p := &pane{frames: []string{scriptFrame(0)}}
		if err := f.a.Respond(context.Background(), f.run, p, raw, launch.Answer{Outcome: "allow"}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		idle := turn + composerFrame(placeholder)
		if _, _, resolved := f.see(idle, line); !slices.Equal(resolved, []string{req.ID + " answered"}) {
			t.Errorf("%s: left as %v", name, resolved)
		}
		if _, _, resolved := f.see(idle, at(scriptStart, f.clock-5000, ran)); !slices.Equal(resolved, []string{req.ID + " allowed"}) {
			t.Errorf("%s: its own command resolved %v", name, resolved)
		}
	}
	// One that began while the dialog was seen waiting is not its either.
	f := follow(t, scriptCall)
	req := f.asked(scriptFrame(0))
	began := f.clock - 2000
	f.see(scriptFrame(0))
	if id, _, resolved := f.see(scriptFrame(0), at(scriptStart, began, ran)); id != req.ID || len(resolved) != 0 {
		t.Fatal(id, resolved)
	}
}

func TestScriptApprovalNeedsOneScript(t *testing.T) {
	second := strings.Replace(scriptCall, "call_1", "call_2", 1)
	direct := func(id string) string { return strings.Replace(escalate, "c1", id, 1) }
	cut := "  " + editsTitle + "\n\n  Destination: /work/repo/a\n  b\n\n› 1. Yes, proceed (y)\n  2. No (esc)\n\n  Press enter to confirm or esc to cancel\n"
	for name, c := range map[string]struct {
		lines []string
		frame string
		call  string
	}{
		"one":                 {[]string{scriptCall}, scriptFrame(0), "call_1"},
		"none":                {[]string{strings.Replace(scriptCall, `"exec"`, `"wait"`, 1)}, scriptFrame(0), ""},
		"over":                {[]string{scriptCall, scriptOutput, direct("c9")}, scriptFrame(0, "ls"), ""},
		"two":                 {[]string{scriptCall, second}, scriptFrame(0), ""},
		"cut":                 {[]string{scriptCall}, cut, ""},
		"a call's own":        {[]string{scriptCall, direct("c1")}, scriptFrame(0), "c1"},
		"two calls' own":      {[]string{scriptCall, direct("c1"), direct("c2")}, scriptFrame(0), ""},
		"not the call's own":  {[]string{scriptCall, direct("c1")}, scriptFrame(0, "ls"), "call_1"},
		"one left of the two": {[]string{scriptCall, second, scriptOutput}, scriptFrame(0), "call_2"},
	} {
		id, published, _ := follow(t, c.lines...).see(c.frame)
		if c.call == "" && (id != "" || len(published) != 0) ||
			c.call != "" && (len(published) != 1 || published[0].Call != c.call) {
			t.Errorf("%s: on screen %q, published %+v", name, id, published)
		}
	}
}

// A cursor saved before scripts were told apart knows the call by its name.
func TestScriptInAnOlderCursor(t *testing.T) {
	f := follow(t, scriptCall)
	info, err := os.Stat(f.path)
	if err != nil {
		t.Fatal(err)
	}
	f.cursor = fmt.Sprintf(`{"home":%q,"path":%q,"offset":%d,"session":"s","cwd":"/work/repo","calls":[{"id":"call_1","name":"exec"}]}`,
		f.a.opts.Home, f.path, info.Size())
	if req := f.asked(scriptFrame(0)); req.Command != "touch /x" || req.Call != "call_1" {
		t.Fatalf("%+v", req)
	}
}

func TestScriptCommandKeepsItsLines(t *testing.T) {
	f := follow(t, scriptCall)
	const command = "if true; then\n  echo  one\n\n  echo two\nfi"
	req := f.asked(scriptFrame(0, strings.Split(command, "\n")...))
	if req.Command != command {
		t.Fatalf("%q", req.Command)
	}
	idle := said(composerFrame(placeholder), approved)
	f.see(idle, f.waited(ranCommand("completed", command)))
	if _, _, resolved := f.see(idle); !slices.Equal(resolved, []string{req.ID + " allowed"}) {
		t.Fatal(resolved)
	}
	// Where the indentation cannot be told, all of the command is still there.
	odd := strings.Replace(scriptFrame(0, "echo one", "echo two", "echo three"), "  echo two", " echo two", 1)
	if req := follow(t, scriptCall).asked(odd); req.Command != "echo one\necho two\necho three" {
		t.Fatalf("%q", req.Command)
	}
}

// Two commands that read the same, the second approved without Lunar seeing
// its dialog: the screen does not tell when that was, so whichever is over
// first, neither is put down to the request that Lunar saw.
func TestScriptUnseenTwinIsOverFirst(t *testing.T) {
	idle := composerFrame(placeholder)
	after := said(idle, approved, approved)
	for name, byLunar := range map[string]bool{"answered by Lunar": true, "answered in tmux": false} {
		for _, early := range []bool{false, true} {
			f := follow(t, scriptCall)
			req := f.asked(scriptFrame(0))
			if byLunar {
				f.answer(req, scriptFrame(0), "allow")
			} else {
				f.see(scriptFrame(0))
			}
			first := f.clock - 4500
			slow := at(scriptStart, first+20, ranCommand("completed", "touch /x"))
			fast := at(scriptStart, first+3020, ranCommand("completed", "touch /x"))
			var got []string
			see := func(frame string, lines ...string) {
				_, published, resolved := f.see(frame, lines...)
				if len(published) != 0 {
					t.Fatal(name, published)
				}
				got = append(got, resolved...)
			}
			if early {
				// The second answer does not show yet when its command is over.
				see(said(idle, approved), fast)
				see(after)
			} else {
				see(after, fast)
			}
			see(after, slow)
			see(after)
			// What Codex says first is of Lunar's answer; the commands add nothing.
			want := " closed"
			if byLunar {
				want = " allowed"
			}
			if !slices.Equal(got, []string{req.ID + want}) {
				t.Errorf("%s, early %v: resolved %v", name, early, got)
			}
		}
	}
}

// Pressing a key is not yet an answer: until Codex takes it, and for a moment
// after, the command of an earlier dialog that Lunar missed can begin.
func TestScriptEarlierTwinBeginsAfterTheKey(t *testing.T) {
	const first = scriptStart + 130
	command := func(began int64) string { return at(scriptStart, began, ranCommand("completed", "touch /x")) }
	// looks are the results that each look after the answer finds.
	for name, c := range map[string]struct {
		looks [][]string
		want  string
	}{
		"soon after the key":          {looks: [][]string{{command(first + 40)}}},
		"two soon after it":           {looks: [][]string{{command(first + 40)}, {command(first + 100)}}},
		"just too soon":               {looks: [][]string{{command(first + startup - 1)}}},
		"too late for the earlier":    {looks: [][]string{{command(first + startup)}}, want: "allowed"},
		"its own follows":             {looks: [][]string{{command(first + 40)}, {command(first + startup)}}, want: "allowed"},
		"its own is over in the look": {looks: [][]string{{command(first + 40), command(first + startup)}}, want: "allowed"},
		"its own is over first":       {looks: [][]string{{command(first + startup)}, {command(first + 40)}}, want: "allowed"},
	} {
		f := follow(t, scriptCall)
		f.see(composerFrame(placeholder))
		f.clock = first
		req := f.asked(scriptFrame(0))
		f.clock = first + 30 + 4500
		f.answer(req, scriptFrame(0), "allow")
		f.clock = scriptStart + 1500
		var got []string
		for _, lines := range append(c.looks, nil, []string{scriptOutput}, nil) {
			_, _, resolved := f.see(turn+composerFrame(placeholder), lines...)
			got = append(got, resolved...)
		}
		want := []string{req.ID + " answered"}
		if c.want != "" {
			want = append(want, req.ID+" "+c.want)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: resolved %v, want %v", name, got, want)
		}
		var s state
		if err := json.Unmarshal([]byte(f.cursor), &s); err != nil || len(s.Scripted) != 0 {
			t.Errorf("%s: kept %+v, %v", name, s.Scripted, err)
		}
	}
}

const (
	yesLabel   = "Yes, proceed"
	againLabel = "Yes, and don't ask again for commands that start with `touch /x`"
	noLabel    = "No, and tell Codex what to do differently"

	directOutput = `{"type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"done"}}`
	replied      = `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"m","content":[{"type":"Text","text":"Done"}]}}}`
	nextCall     = `{"type":"response_item","payload":{"type":"function_call","name":"update_plan","call_id":"c9","arguments":"{}"}}`
	complete     = `{"type":"event_msg","payload":{"type":"task_complete"}}`
	aborted      = `{"type":"event_msg","payload":{"type":"turn_aborted","reason":"interrupted"}}`
	started2     = `{"type":"event_msg","payload":{"type":"task_started"}}`
)

// press has Lunar choose label in the dialog of req, which frame draws with the
// cursor on a row, so long before the next look.
func (f *following) press(req request, frame func(cursor int) string, label string, before int64) {
	f.t.Helper()
	target := slices.IndexFunc(req.Options, func(o choice) bool { return o.Label == label })
	p := &pane{}
	for i := range target + 1 {
		p.frames = append(p.frames, frame(i))
	}
	raw, _ := json.Marshal(req)
	at := f.clock
	f.clock -= before
	if err := f.a.Respond(context.Background(), f.run, p, raw, launch.Answer{Answers: []launch.Reply{{Selected: []string{label}}}}); err != nil {
		f.t.Fatal(err)
	}
	f.clock = at
}

// restart replaces the adapter, which then knows only the cursor.
func (f *following) restart() {
	f.a = New(Options{Home: f.a.opts.Home, Timeout: 50 * time.Millisecond})
	f.a.now = func() time.Time { return time.UnixMilli(f.clock) }
}

// asking are the two ways to the same dialog: a call of its own, and a script.
var asking = map[string]struct {
	call, output string
	frame        func(cursor int) string
}{
	"direct": {escalate, directOutput, func(cursor int) string { return turn + approvalFrame(cursor) }},
	"script": {scriptCall, scriptOutput, func(cursor int) string { return scriptFrame(cursor) }},
}

// How a dialog that Lunar answered went, by what each look after it finds.
func TestAnswerIsTold(t *testing.T) {
	type look struct {
		frame string
		lines []string
	}
	// The screen of neither says how the dialog was answered.
	idle, elsewhere := turn+composerFrame(placeholder), composerFrame(placeholder)
	const output = "output" // stands for that of the call
	for name, c := range map[string]struct {
		press string
		looks []look
		want  string // the outcomes, in order
		named bool
	}{
		// The report: all is read in the look that first finds the dialog gone.
		"output, then a message":    {yesLabel, []look{{idle, []string{output, replied}}}, "allowed", true},
		"output, then a call":       {yesLabel, []look{{idle, []string{output, nextCall}}}, "allowed", true},
		"output, then the end":      {yesLabel, []look{{idle, []string{output, complete}}}, "allowed", true},
		"don't ask again":           {againLabel, []look{{idle, []string{output, complete}}}, "allowed", true},
		"nothing above to compare":  {yesLabel, []look{{elsewhere, []string{output, replied}}}, "allowed", true},
		"output alone":              {yesLabel, []look{{idle, []string{output}}, {idle, nil}}, "answered", false},
		"the proof in a later look": {yesLabel, []look{{idle, nil}, {idle, []string{output}}, {idle, []string{replied}}}, "answered allowed", true},
		"a message, no output":      {yesLabel, []look{{idle, []string{replied}}}, "answered", false},
		"output, then stopped":      {yesLabel, []look{{idle, []string{output, aborted}}, {idle, []string{started2, replied, complete}}}, "answered", false},
		"receipt":                   {yesLabel, []look{{said(idle, approved), nil}, {idle, []string{output, complete}}}, "allowed", true},
		"receipt after the end":     {yesLabel, []look{{elsewhere, []string{output, aborted}}, {said(idle, approved), nil}}, "answered allowed", true},
		"receipt of a later turn":   {yesLabel, []look{{idle, []string{aborted}}, {said(idle + "\n› More\n\n" + approved + "\n\n" + idle), nil}}, "answered", false},
		"receipt of a denial":       {yesLabel, []look{{said(idle, canceled), []string{aborted}}}, "denied", false},
		"denied":                    {noLabel, []look{{idle, []string{output, aborted}}}, "denied", true},
		"denied, no output":         {noLabel, []look{{idle, nil}, {idle, []string{aborted}}}, "answered denied", true},
		"denied, by receipt":        {noLabel, []look{{said(idle, canceled), nil}, {said(idle, canceled), []string{aborted}}}, "denied", true},
		"denied, but approved":      {noLabel, []look{{said(idle, approved), []string{output, complete}}}, "allowed", false},
		"denied, but it went on":    {noLabel, []look{{idle, []string{output, replied}}, {idle, []string{aborted}}}, "answered", false},
		"denied, and completed":     {noLabel, []look{{idle, []string{complete}}}, "answered", false},
	} {
		for kind, d := range asking {
			for _, restarts := range []bool{false, true} {
				f := follow(t, d.call)
				req := f.asked(d.frame(0))
				// This look stores the press, the dialog still on its way out.
				f.press(req, d.frame, c.press, 500)
				id, published, resolved := f.see(d.frame(0))
				if id != req.ID || len(published)+len(resolved) != 0 {
					t.Fatal(name, kind, id, published, resolved)
				}
				var got []string
				for _, l := range c.looks {
					if restarts {
						f.restart()
					}
					var lines []string
					for _, line := range l.lines {
						if line == output {
							line = d.output
						}
						lines = append(lines, line)
					}
					_, _, resolved := f.see(l.frame, lines...)
					got = append(got, resolved...)
				}
				for i := range got {
					got[i] = strings.TrimPrefix(got[i], req.ID+" ")
				}
				want := ""
				if c.named {
					want = c.press
				}
				if strings.Join(got, " ") != c.want || f.named[req.ID] != want {
					t.Errorf("%s, %s, restarts %v: %q naming %q, want %q naming %q", name, kind, restarts, got, f.named[req.ID], c.want, want)
				}
			}
		}
	}
}

// The order of the report, with no look between the key and the dialog's leaving.
func TestAnswerAndOutputInOneLook(t *testing.T) {
	for kind, d := range asking {
		f := follow(t, d.call)
		req := f.asked(d.frame(0))
		f.press(req, d.frame, yesLabel, 4500)
		if _, _, resolved := f.see(composerFrame(placeholder), d.output, replied, complete); !slices.Equal(resolved, []string{req.ID + " allowed"}) || f.named[req.ID] != yesLabel {
			t.Errorf("%s: resolved %v, naming %q", kind, resolved, f.named[req.ID])
		}
	}
}

// A stopped turn can be read with a screen that still shows the dialog. The next
// one tells whether it has left.
func TestDenialReadBeforeItsScreen(t *testing.T) {
	for kind, d := range asking {
		for next, want := range map[string]string{turn + composerFrame(placeholder): " denied", d.frame(0): ""} {
			f := follow(t, d.call)
			req := f.asked(d.frame(0))
			f.press(req, d.frame, noLabel, 500)
			if _, _, resolved := f.see(d.frame(0), aborted); !slices.Equal(resolved, []string{req.ID + " answered"}) {
				t.Fatal(kind, resolved)
			}
			_, _, resolved := f.see(next)
			if strings.Join(resolved, " ") != strings.TrimSuffix(req.ID+want, req.ID) || want != "" && f.named[req.ID] != noLabel {
				t.Errorf("%s: then resolved %v, naming %q", kind, resolved, f.named[req.ID])
			}
		}
	}
}

// A direct call's own result settles its dialog, whoever answered it.
func TestDirectResultSettlesItsDialog(t *testing.T) {
	ran := func(status string) string {
		return strings.Replace(ranCommand(status, "touch /x"), `"exec-1"`, `"c1"`, 1)
	}
	frame := asking["direct"].frame
	for name, c := range map[string]struct{ press, line, want, named string }{
		"in tmux":              {"", ran("completed"), "allowed", ""},
		"in tmux, denied":      {"", ran("declined"), "denied", ""},
		"in tmux, no result":   {"", aborted, "closed", ""},
		"in tmux, output only": {"", directOutput, "closed", ""},
		"yes":                  {yesLabel, ran("completed"), "allowed", yesLabel},
		"yes, and it failed":   {yesLabel, ran("failed"), "allowed", yesLabel},
		"no":                   {noLabel, ran("declined"), "denied", noLabel},
		"yes, yet declined":    {yesLabel, ran("declined"), "denied", ""},
		"no, yet it ran":       {noLabel, ran("completed"), "allowed", ""},
	} {
		f := follow(t, escalate)
		req := f.asked(frame(0))
		if c.press != "" {
			f.press(req, frame, c.press, 4500)
		}
		_, _, resolved := f.see(composerFrame(placeholder), c.line)
		_, _, more := f.see(composerFrame(placeholder), directOutput, complete)
		if resolved = append(resolved, more...); !slices.Equal(resolved, []string{req.ID + " " + c.want}) || f.named[req.ID] != c.named {
			t.Errorf("%s: resolved %v, naming %q", name, resolved, f.named[req.ID])
		}
	}
}

// A dialog that stays after the key did not take it. How it is answered then, in
// tmux, is not Lunar's choice.
func TestAnswerNotTaken(t *testing.T) {
	idle := turn + composerFrame(placeholder)
	for kind, d := range asking {
		for name, c := range map[string]struct {
			press, frame string
			lines        []string
			want         string
		}{
			"approved":      {yesLabel, said(idle, approved), []string{d.output, replied}, "closed"},
			"went on":       {yesLabel, idle, []string{d.output, replied}, "closed"},
			"stopped":       {noLabel, idle, []string{aborted}, "closed"},
			"then approved": {noLabel, said(idle, approved), []string{d.output, complete}, "closed"},
		} {
			for _, restarts := range []bool{false, true} {
				f := follow(t, d.call)
				req := f.asked(d.frame(0))
				f.press(req, d.frame, c.press, grace+1)
				if id, _, resolved := f.see(d.frame(0)); id != req.ID || len(resolved) != 0 {
					t.Fatal(kind, name, id, resolved)
				}
				if restarts {
					f.restart()
				}
				_, _, resolved := f.see(c.frame, c.lines...)
				if !slices.Equal(resolved, []string{req.ID + " " + c.want}) || f.named[req.ID] != "" {
					t.Errorf("%s, %s: resolved %v, naming %q", kind, name, resolved, f.named[req.ID])
				}
			}
		}
	}
	// What ran still shows that it was approved.
	f := follow(t, scriptCall)
	req := f.asked(scriptFrame(0))
	f.press(req, asking["script"].frame, yesLabel, grace+1)
	f.see(scriptFrame(0))
	ran := f.waited(ranCommand("completed", "touch /x"))
	f.see(said(idle, approved), ran)
	if _, _, resolved := f.see(said(idle, approved)); !slices.Equal(resolved, []string{req.ID + " allowed"}) || f.named[req.ID] != "" {
		t.Errorf("resolved %v, naming %q", resolved, f.named[req.ID])
	}
}

// A press on one of two identical prompts of a script is never the other's.
func TestAnswerIsNotItsTwins(t *testing.T) {
	frame := asking["script"].frame
	idle := composerFrame(placeholder)
	f := follow(t, scriptCall)
	first := f.asked(frame(0))
	f.press(first, frame, againLabel, 500)
	second, published, resolved := f.see(said(frame(0), approved))
	if len(published) != 1 || second == first.ID || !slices.Equal(resolved, []string{first.ID + " allowed"}) || f.named[first.ID] != againLabel {
		t.Fatal(second, published, resolved, f.named)
	}
	// The second is answered in tmux.
	_, _, resolved = f.see(said(idle, approved, approved), scriptOutput, complete)
	if !slices.Equal(resolved, []string{second + " closed"}) || f.named[second] != "" {
		t.Fatal(resolved, f.named)
	}
	// Or by Lunar with No, which says nothing more of the first.
	f = follow(t, scriptCall)
	first = f.asked(frame(0))
	f.press(first, frame, yesLabel, 500)
	_, published, _ = f.see(said(frame(0), approved))
	f.press(published[0], func(cursor int) string { return said(frame(cursor), approved) }, noLabel, 500)
	_, _, resolved = f.see(said(idle, approved, canceled), scriptOutput, aborted)
	if !slices.Equal(resolved, []string{published[0].ID + " denied"}) || f.named[published[0].ID] != noLabel || f.named[first.ID] != yesLabel {
		t.Fatal(resolved, f.named)
	}
}

// A cursor of before Lunar's answers were kept still loads, and what it has of one
// to a script counts as it did.
func TestAnswerInAnOlderCursor(t *testing.T) {
	f := follow(t, scriptCall)
	req := f.asked(scriptFrame(0))
	f.press(req, asking["script"].frame, yesLabel, 500)
	f.see(scriptFrame(0))
	var old map[string]any
	if err := json.Unmarshal([]byte(f.cursor), &old); err != nil || old["presses"] == nil {
		t.Fatal(f.cursor, err)
	}
	delete(old, "presses")
	raw, _ := json.Marshal(old)
	f.cursor = string(raw)
	f.restart()
	idle := turn + composerFrame(placeholder)
	if _, _, resolved := f.see(idle, f.waited(ranCommand("completed", "touch /x"))); !slices.Equal(resolved, []string{req.ID + " closed"}) {
		t.Fatal(resolved)
	}
	if _, _, resolved := f.see(idle); !slices.Equal(resolved, []string{req.ID + " allowed"}) || f.named[req.ID] != "" {
		t.Fatal(resolved, f.named)
	}
}

// A selection is no approval: which row was chosen is not recorded.
func TestSelectionIsStillClosed(t *testing.T) {
	frame := func(cursor int) string {
		rows := []string{"  1. Yes", "  2. No"}
		rows[cursor] = "›" + rows[cursor][1:]
		return "  Go on?\n\n" + strings.Join(rows, "\n") + "\n\n  Press enter to confirm or esc to go back\n"
	}
	f := follow(t)
	req := f.asked(frame(0))
	f.press(req, frame, "No", 500)
	if _, _, resolved := f.see(composerFrame(placeholder), aborted); !slices.Equal(resolved, []string{req.ID + " closed"}) || f.named[req.ID] != "" {
		t.Fatal(resolved, f.named)
	}
}

// Codex 0.179.0 frames from the stand-in model, with transcript rows omitted.
func asyncComposer(count int, key, draft string) string {
	prefix := ""
	if count > 0 {
		noun := "questions"
		if count == 1 {
			noun = "question"
		}
		prefix = fmt.Sprintf("  ? %d %s\n    %s to answer\n\n", count, noun, key)
	}
	return prefix + rule + "\n› " + draft + "\n" + rule + "\n  GPT-5.5 low · /work/repo\n  ← for agents · ? for shortcuts\n"
}

const asyncFirst = `
  1 of 3
  Which format?

  › 1. PDF
    2. HTML
    3. Other

  enter submit   ⌃] skip   ⇧→ main prompt   ⇧← next question
`

const asyncSecond = `
  1 of 2
  Which detail?

  › 1. Brief
    2. Full
    3. Other

  enter submit   ⌃] skip   ⇧→ main prompt   ⇧← next question
`

const asyncFreeFrame = `
  2 of 2

  What else?

  Type your answer

  enter submit   ⌃] skip   ⇧→ prev question
`

const asyncCall = `{"type":"response_item","payload":{"type":"function_call","name":"request_user_input_async","call_id":"ask","arguments":"{}"}}`
const asyncItem = `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"ask","delivery":"async","questions":[{"title":"Which **format**?","options":["PDF","HTML"]},{"title":"Which detail?","options":["Brief","Full"]},{"title":"What else?"}],"content":[{"type":"Text","text":"Question copy"}]}}}`
const asyncAccepted = `{"type":"response_item","payload":{"type":"function_call_output","call_id":"ask","output":"{\"accepted\":true}"}}`

func asyncReply(t *testing.T, id string, index int, text string) string {
	t.Helper()
	key, _ := json.Marshal([]any{asyncTool, id, index})
	replies, _ := json.Marshal([]object{{"answer": text, "question": "truncated title", "questionItemId": string(key)}})
	envelope := "<send_user_message_question_reply>\n" + string(replies) + "\n</send_user_message_question_reply>"
	line, _ := json.Marshal(object{"type": "event_msg", "payload": object{"type": "item_completed", "item": object{
		"type": "UserMessage", "content": []object{{"type": "text", "text": envelope}},
	}}})
	return string(line)
}

func addRollout(t *testing.T, path string, lines ...string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		t.Fatal(err)
	}
}

func TestAsyncQuestionRollout(t *testing.T) {
	home, now := t.TempDir(), time.Now()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: now}
	path := rollout(t, home, "session", "/work/repo", "x-1", now, asyncCall)
	a := New(Options{Home: home})
	a.now = func() time.Time { return now }
	seen := observe(t, a, run, "", "")
	if len(seen.Records) != 2 {
		t.Fatal(seen.Records)
	}
	addRollout(t, path, asyncItem, asyncAccepted, asyncReply(t, "ask", 0, "HTML"),
		`{"type":"event_msg","payload":{"type":"stream_error","message":"retrying","will_retry":true}}`)
	seen = observe(t, a, run, asyncComposer(2, "⇧←", placeholder), seen.Cursor)
	if got := string(seen.Records[0].Payload); len(seen.Records) != 2 || seen.Records[0].Kind != runs.EventRequest ||
		!strings.Contains(got, `"async":true`) || !strings.Contains(got, `"label":"HTML"`) {
		t.Fatal(seen.Records)
	}
	// A restart between screen observations retains the recorded partial reply.
	a = New(Options{Home: home})
	a.now = func() time.Time { return now.Add(time.Second) }
	seen = observe(t, a, run, asyncComposer(0, "", placeholder), seen.Cursor)
	if len(seen.Records) != 0 {
		t.Fatal("one missing summary withdrew the questions", seen.Records)
	}
	seen = observe(t, a, run, asyncComposer(0, "", placeholder), seen.Cursor)
	if len(seen.Records) != 1 || !strings.Contains(string(seen.Records[0].Payload),
		`"answers":[{"selected":["HTML"]},null,null],"async":true,"id":"ask","outcome":"withdrawn"`) {
		t.Fatal("withdrawal lost its partial reply", seen.Records)
	}
	addRollout(t, path, asyncReply(t, "ask", 1, "Brief"), asyncReply(t, "ask", 2, "/custom\nanswer"),
		asyncReply(t, "unknown", 0, "Readable"),
		strings.ReplaceAll(asyncCall, "\"ask\"", "\"rejected\""),
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"rejected","output":"rejected"}}`)
	seen = observe(t, a, run, "", seen.Cursor)
	if len(seen.Records) != 4 {
		t.Fatal(seen.Records)
	}
	if got := string(seen.Records[0].Payload); !strings.Contains(got, `"outcome":"answered"`) ||
		!strings.Contains(got, `{"selected":[],"text":"/custom\nanswer"}`) {
		t.Fatal(got)
	}
	if r := seen.Records[1]; r.Kind != "message" || r.Accepts != "" ||
		!strings.Contains(string(r.Payload), "Readable") || strings.Contains(string(r.Payload), "questionItemId") {
		t.Fatal(r)
	}
	if seen.Records[2].Kind != "tool_call" || seen.Records[3].Kind != "tool_result" ||
		!strings.Contains(string(seen.Records[3].Payload), `"error":true`) {
		t.Fatal(seen.Records)
	}
}

func TestAsyncQuestionKeys(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: time.Now()}
	item := strings.NewReplacer("**format**", "`format`", `"PDF"`, "\"`PDF`\"").Replace(asyncItem)
	rollout(t, home, "session", "/work/repo", "x-1", run.CreatedAt, asyncCall, item, asyncAccepted)
	collapsed := asyncComposer(3, "⇧←", "my existing draft")
	html := strings.NewReplacer("› 1. PDF", "  1. PDF", "  2. HTML", "› 2. HTML").Replace(asyncFirst)
	other := strings.NewReplacer("› 1. Brief", "  1. Brief", "  3. Other", "› 3. Other").Replace(asyncSecond)
	free := strings.ReplaceAll(asyncFreeFrame, "  2 of 2\n\n", "")
	free = strings.ReplaceAll(free, "prev question", "main prompt")
	otherText := "1. first\n2. second"
	answer := launch.Answer{Answers: []launch.Reply{{Selected: []string{"HTML"}}, {Text: otherText}, {Text: "/free\nnext"}}}
	a := New(Options{Home: home, Timeout: 40 * time.Millisecond})
	seen := observe(t, a, run, collapsed, "")
	req := seen.Records[len(seen.Records)-1].Payload
	if sc := parse(asyncFreeFrame); sc.kind != asyncScreen || asyncScreenPosition(sc, 2) != 1 {
		t.Fatalf("free text frame: %+v", sc)
	}
	for _, tc := range []struct {
		name   string
		frames []string
		writes []string
		ok     bool
	}{
		{"all",
			[]string{collapsed, asyncFirst, html, asyncSecond,
				strings.NewReplacer("› 1. Brief", "  1. Brief", "  2. Full", "› 2. Full").Replace(asyncSecond),
				other, strings.Replace(other, "3. Other", "3. 1. first\n       2. second", 1),
				free, strings.Replace(free, "Type your answer", "/free\n  next", 1), asyncComposer(0, "", "my existing draft")},
			[]string{"S-Left", "Down", "Enter", "Down", "Down", "paste:" + otherText, "Enter", "paste:/free\nnext", "Enter"}, true},
		{"remapped", []string{asyncComposer(3, "f8", placeholder)}, nil, false},
		{"changed", []string{strings.Replace(asyncFirst, "Which format?", "Different title?", 1)}, nil, false},
		{"wrong position", []string{strings.Replace(asyncFirst, "1 of 3", "1 of 4", 1)}, nil, false},
		{"approval midway", []string{collapsed, asyncFirst, approvalFrame(0)}, []string{"S-Left", "Down"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := New(Options{Home: home, Timeout: 40 * time.Millisecond})
			observe(t, a, run, tc.frames[0], seen.Cursor)
			p := &pane{frames: tc.frames}
			err := a.Respond(ctx, run, p, req, answer)
			if tc.ok != (err == nil) || !slices.Equal(p.writes, tc.writes) || err != nil &&
				(errors.Is(err, runs.ErrNotSent) != (len(tc.writes) == 0)) {
				t.Fatalf("writes %q, err %v", p.writes, err)
			}
		})
	}
}

func TestAsyncQuestionFooterOnly(t *testing.T) {
	sc := parse("enter submit   ⌃] skip   ⇧→ main prompt   ⇧← next question")
	if sc.kind != asyncScreen || len(sc.asyncBody) != 0 || len(sc.options) != 0 {
		t.Fatalf("clipped async question: %+v", sc)
	}
}

func TestAsyncQuestionLinuxShortcuts(t *testing.T) {
	if sc := parse(asyncComposer(3, "shift+←", placeholder)); sc.kind != composerScreen ||
		sc.asyncCount != 3 || sc.openKey != "S-Left" {
		t.Fatalf("collapsed queue: %+v", sc)
	}
	sc := parse("enter submit   ctrl+] skip   shift+→ main prompt   shift+← next question")
	if sc.kind != asyncScreen || sc.closeKey != "S-Right" || sc.nextKey != "S-Left" {
		t.Fatalf("open queue: %+v", sc)
	}
}

func TestClearRecoveredAsyncDraft(t *testing.T) {
	ctx := context.Background()
	a := New(Options{Timeout: time.Millisecond})
	for effort, frame := range map[string]func(string) string{
		"low":   func(text string) string { return asyncComposer(0, "", text) },
		"ultra": ultraComposerFrame,
	} {
		t.Run(effort, func(t *testing.T) {
			for _, tc := range []struct {
				draft string
				want  []string
			}{
				{"> What else?\n\n  /one\n    two", []string{"C-c"}},
				{"Keep this draft\n\n  > What else?\n\n  /one\n    two", nil},
				{"> What else?\n\n  /one\n  two", nil},
			} {
				p := &pane{frames: []string{frame(tc.draft), frame(placeholder)}}
				a.clearRecovered(ctx, p, "What else?", "/one\n  two")
				if !slices.Equal(p.writes, tc.want) {
					t.Errorf("draft %q: got keys %q, want %q", tc.draft, p.writes, tc.want)
				}
			}
		})
	}
}

func TestAsyncQuestionWithdrawsOnTurnExit(t *testing.T) {
	for name, exit := range map[string]string{
		"complete":         `{"type":"event_msg","payload":{"type":"task_complete"}}`,
		"interrupt":        `{"type":"event_msg","payload":{"type":"turn_aborted","reason":"interrupted"}}`,
		"error":            `{"type":"event_msg","payload":{"type":"error","message":"Failed","will_retry":false}}`,
		"ordinary message": `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"UserMessage","id":"next","content":[{"type":"text","text":"next prompt"}]}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			home, now := t.TempDir(), time.Now()
			run := runs.Run{ID: "r", Spec: runs.Spec{CardID: "x-1", Cwd: "/work/repo"}, CreatedAt: now}
			path := rollout(t, home, "session", "/work/repo", "x-1", now, asyncCall, asyncItem, asyncAccepted,
				asyncReply(t, "ask", 0, "HTML"))
			a := New(Options{Home: home})
			before := observe(t, a, run, asyncComposer(2, "⇧←", placeholder), "")
			addRollout(t, path, exit)
			after := observe(t, a, run, asyncComposer(2, "⇧←", placeholder), before.Cursor)
			if len(after.Records) == 0 || after.Records[0].Kind != runs.EventResolved ||
				!strings.Contains(string(after.Records[0].Payload), `"answers":[{"selected":["HTML"]},null,null]`) ||
				!strings.Contains(string(after.Records[0].Payload), `"outcome":"withdrawn"`) {
				t.Fatal(after.Records)
			}
			p := &pane{frames: []string{asyncComposer(2, "⇧←", placeholder)}}
			err := a.Respond(context.Background(), run, p, before.Records[len(before.Records)-1].Payload,
				launch.Answer{Answers: []launch.Reply{{Text: "A"}, {Text: "B"}, {Text: "C"}}})
			if !errors.Is(err, runs.ErrNotSent) || len(p.writes) != 0 {
				t.Fatalf("stale answer: %v, keys %v", err, p.writes)
			}
		})
	}
}
