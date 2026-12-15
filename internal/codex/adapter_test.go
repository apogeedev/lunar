package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"lunar/internal/launch"
	"lunar/internal/runs"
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
		frame = strings.NewReplacer("› "+placeholder+"\n", "›\n", "› "+notesHint+"\n", "›\n").Replace(frame)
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
	// answers counts the rows of the log that say an approval was answered.
	answers int
}

// logRow is a row of Codex's log, as 0.177.4 writes it, about the nth thing the
// user did.
func logRow(n int, op, rest string) string { return logRowAt(scriptStart, n, op, rest) }

// logRowAt is logRow at a time in Unix milliseconds.
func logRowAt(at int64, n int, op, rest string) string {
	return time.UnixMilli(at).UTC().Format("2006-01-02T15:04:05.000000Z") + fmt.Sprintf(`  INFO session_loop{thread_id=01a27682-65f2-7cc2-9b7c-405d17637e52}:submission_dispatch{`+
		`otel.name="op.dispatch.%s" submission.id="01a27682-7e22-7e33-a696-%012x" codex.op="%s"}: codex_core::session::handlers: %s`, op, n, op, rest)
}

// logs gives the run a Codex that keeps a log, with the turn in it.
func (f *following) logs() *following {
	f.t.Helper()
	f.a.opts.Dir = f.t.TempDir()
	if err := os.MkdirAll(f.a.logDir(f.run), 0o700); err != nil {
		f.t.Fatal(err)
	}
	f.log(logRow(0, "turn_input", "new"))
	return f
}

func (f *following) log(row string) {
	f.t.Helper()
	w, err := os.OpenFile(filepath.Join(f.a.logDir(f.run), logName), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = w.WriteString(row + "\n")
		err = errors.Join(err, w.Close())
	}
	if err != nil {
		f.t.Error(err)
	}
}

// took logs that Codex took an answer to the approval on screen, when answer
// gives one.
func (f *following) took() {
	f.t.Helper()
	f.tookAt(f.clock - 4500)
}

func (f *following) tookAt(at int64) {
	f.t.Helper()
	f.answers++
	f.log(logRowAt(at, f.answers, "exec_approval", "new"))
	f.log(logRowAt(at, f.answers, "exec_approval", "close time.busy=13.2µs time.idle=19.0µs"))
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
	f := &following{t: t, a: New(Options{Home: home, Timeout: 50 * time.Millisecond}), run: run, path: path, clock: scriptStart + 100}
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
			var got struct{ ID, Outcome string }
			if err := json.Unmarshal(r.Payload, &got); err != nil {
				f.t.Fatal(err)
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
			// Without a log, what begins sooner may be an earlier dialog's.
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
		f.see(said(composerFrame(placeholder), approved, approved))
		if _, _, resolved := f.see(said(composerFrame(placeholder), approved, approved), ran, ranToo); !slices.Equal(resolved, []string{first.ID + " allowed", id + " allowed"}) {
			t.Fatal(name, resolved)
		}
	}
}

// A dialog as tall as the pane hides what Codex says of the one before it, and
// its log tells the two apart.
func TestScriptDialogFillsThePane(t *testing.T) {
	tall := strings.TrimPrefix(scriptFrame(0), turn)
	if got := heads(parse(tall)); len(got) != 0 {
		t.Fatal(got)
	}
	for name, byLunar := range map[string]bool{"answered by Lunar": true, "answered in tmux": false} {
		f := follow(t, scriptCall).logs()
		first := f.asked(tall)
		// Lunar has not looked since it was answered, nor does the log say so yet.
		ran := f.waited(ranCommand("completed", "touch /x"))
		if byLunar {
			f.answer(first, tall, "allow")
			ran = at(scriptStart, f.clock-4400, ranCommand("completed", "touch /x"))
			f.took()
		} else {
			late := make(chan struct{})
			go func() {
				defer close(late)
				time.Sleep(logged / 3)
				f.took()
			}()
			f.refuses(first, tall)
			<-late
		}
		f.refuses(first, tall)
		// This screen may have been read before the answer. The next was not.
		if id, published, resolved := f.see(tall); id != first.ID || len(published)+len(resolved) != 0 {
			t.Fatal(name, id, published, resolved)
		}
		f.refuses(first, tall)
		id, published, resolved := f.see(tall)
		if id == first.ID || len(published) != 1 || published[0].ID != id || !slices.Equal(resolved, []string{first.ID + " closed"}) {
			t.Fatal(name, id, published, resolved)
		}
		f.refuses(first, tall)
		if again, published, resolved := f.see(tall); again != id || len(published)+len(resolved) != 0 {
			t.Fatal(name, again, published, resolved)
		}
		// The second is answered while the command of the first still runs.
		f.answer(published[0], tall, "allow")
		f.took()
		ranToo := at(scriptStart, f.clock-4400, ranCommand("completed", "touch /x"))
		f.see(composerFrame(placeholder))
		if _, _, resolved := f.see(composerFrame(placeholder), ran, ranToo); !slices.Equal(resolved, []string{first.ID + " allowed", id + " allowed"}) {
			t.Fatal(name, resolved)
		}
	}
}

// reel is a terminal whose screen moves on with each read, as one that changes
// by itself: the last frame stays. read, if set, runs before the nth read.
type reel struct {
	frames []string
	reads  int
	read   func(n int)
	writes []string
}

func (r *reel) Frame(context.Context) (string, error) {
	r.reads++
	if r.read != nil {
		r.read(r.reads)
	}
	frame := r.frames[min(r.reads, len(r.frames))-1]
	return frame, nil
}

func (r *reel) Solid(ctx context.Context) (string, error) { return r.Frame(ctx) }

func (r *reel) Keys(_ context.Context, keys ...string) error {
	r.writes = append(r.writes, strings.Join(keys, " "))
	return nil
}

func (r *reel) Paste(_ context.Context, text string) error {
	r.writes = append(r.writes, "paste:"+text)
	return nil
}

// While Respond waits for the log, the dialog can leave: it then acts on no
// screen read before the wait.
func TestRespondReadsAgainAfterWaitingForTheLog(t *testing.T) {
	tall := strings.TrimPrefix(scriptFrame(0), turn)
	moved := strings.Replace(strings.Replace(tall, "› 1. ", "  1. ", 1), "  2. ", "› 2. ", 1)
	if parse(moved).cursor != 1 {
		t.Fatal("the second row is not highlighted")
	}
	for name, c := range map[string]struct {
		outcome string
		frames  []string
		// output is the read before which the script's output is recorded.
		output int
		want   error
		wrote  []string
	}{
		"gone before the first key":       {"allow", []string{tall, composerFrame(placeholder)}, 2, runs.ErrNotSent, nil},
		"ended before the first key":      {"allow", []string{tall, tall}, 2, runs.ErrNotSent, nil},
		"gone after the cursor moved":     {"always", []string{tall, tall, moved, composerFrame(placeholder)}, 4, launch.ErrUnconfirmed, []string{"Down"}},
		"ended after the cursor moved":    {"always", []string{tall, tall, moved, moved}, 4, launch.ErrUnconfirmed, []string{"Down"}},
		"still there after both waits":    {"always", []string{tall, tall, moved, moved}, 0, nil, []string{"Down", "Enter"}},
		"still there after the first one": {"allow", []string{tall, tall}, 0, nil, []string{"Enter"}},
	} {
		f := follow(t, scriptCall).logs()
		req := f.asked(tall)
		raw, _ := json.Marshal(req)
		r := &reel{frames: c.frames, read: func(n int) {
			if n == c.output {
				appendTo(t, f.path, scriptOutput)
			}
		}}
		answer := launch.Answer{Outcome: c.outcome}
		if c.outcome == "always" {
			answer = launch.Answer{Answers: []launch.Reply{{Selected: []string{req.Options[1].Label}}}}
		}
		err := f.a.Respond(context.Background(), f.run, r, raw, answer)
		if c.want == nil && err != nil || c.want != nil && !errors.Is(err, c.want) || !slices.Equal(r.writes, c.wrote) {
			t.Errorf("%s: %v, wrote %v", name, err, r.writes)
		}
		if c.want == launch.ErrUnconfirmed && errors.Is(err, runs.ErrNotSent) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// An answer logged after the screen was read, and before the log, may be to
// the dialog on that screen: its request takes no answer, and the next look
// gives the dialog then on screen a request of its own.
func TestScriptAnsweredBeforeItsScreenWasObserved(t *testing.T) {
	tall := strings.TrimPrefix(scriptFrame(0), turn)
	f := follow(t, scriptCall).logs()
	first := f.asked(tall)
	f.took()
	if id, published, resolved := f.see(tall); id != first.ID || len(published)+len(resolved) != 0 {
		t.Fatal(id, published, resolved)
	}
	// The screen of the second is read, which is then answered in tmux.
	f.took()
	id, published, resolved := f.see(tall)
	if id != "" || len(published) != 1 || !slices.Equal(resolved, []string{first.ID + " closed"}) {
		t.Fatal(id, published, resolved)
	}
	second := published[0]
	f.refuses(second, tall)
	// A third just like it now shows.
	id, published, resolved = f.see(tall)
	if id == "" || id == second.ID || id == first.ID || len(published) != 1 || published[0].ID != id ||
		!slices.Equal(resolved, []string{second.ID + " closed"}) {
		t.Fatal(id, published, resolved)
	}
	f.refuses(first, tall)
	f.refuses(second, tall)
	f.answer(published[0], tall, "allow")
	f.took()
}

// Lunar's own answer to the dialog before is the one answer that can come
// between reading the next screen and the log.
func TestScriptAnswerOfTheDialogBefore(t *testing.T) {
	tall := strings.TrimPrefix(scriptFrame(0), turn)
	other := strings.Replace(tall, "touch /x", "touch /y", 1)
	f := follow(t, scriptCall).logs()
	first := f.asked(tall)
	f.answer(first, tall, "allow")
	f.took()
	id, published, resolved := f.see(other)
	if id == "" || len(published) != 1 || published[0].ID != id || !slices.Equal(resolved, []string{first.ID + " closed"}) {
		t.Fatal(id, published, resolved)
	}
	// Two answers since are one too many.
	f.took()
	f.took()
	id, published, _ = f.see(tall)
	if id != "" || len(published) != 1 {
		t.Fatal(id, published)
	}
	f.refuses(published[0], tall)
}

// Where neither the screen nor the log would show that another dialog took its
// place, a script's dialog is published but takes no answer.
func TestScriptDialogThatCannotBeTraced(t *testing.T) {
	tall := strings.TrimPrefix(scriptFrame(0), turn)
	for name, f := range map[string]*following{
		"no log":     follow(t, scriptCall),
		"silent log": follow(t, scriptCall).logs(),
	} {
		if name == "silent log" {
			if err := os.Truncate(filepath.Join(f.a.logDir(f.run), logName), 0); err != nil {
				t.Fatal(err)
			}
			f.log("2026-12-14T21:43:08.034890Z  WARN codex_core: something else")
		}
		for _, frame := range []string{tall, editFrame("/work/repo/a")} {
			seen := observe(t, f.a, f.run, frame, "")
			if len(seen.Records) == 0 {
				t.Fatal(name, ": not published")
			}
			var req request
			last := seen.Records[len(seen.Records)-1]
			if err := json.Unmarshal(last.Payload, &req); err != nil || last.Kind != runs.EventRequest ||
				seen.SelectorRequestID != "" || seen.OffScreen != req.ID {
				t.Fatalf("%s: %+v, %v", name, seen, err)
			}
			f.refuses(req, frame)
		}
		// Below a message that is still there, nothing can have been said unseen.
		id := f.asked(scriptFrame(0))
		f.answer(id, scriptFrame(0), "allow")
	}
	// The log that told of it has gone.
	f := follow(t, scriptCall).logs()
	req := f.asked(tall)
	if err := os.RemoveAll(f.a.logDir(f.run)); err != nil {
		t.Fatal(err)
	}
	f.refuses(req, tall)
}

func TestLogTellsOfAnswers(t *testing.T) {
	path := filepath.Join(t.TempDir(), logName)
	write := func(rows string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(rows), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	id := func(n int) string { return submission.FindStringSubmatch(logRow(n, "exec_approval", "new"))[2] }
	turn := logRow(1, "turn_input", "new") + "\n"
	for name, c := range map[string]struct {
		rows string
		want answers
	}{
		"empty":                {"", answers{}},
		"another filter":       {"2026-12-14T21:43:08Z  WARN codex_core: x\n", answers{}},
		"a turn":               {turn, answers{Works: true}},
		"a command":            {turn + logRow(2, "exec_approval", "new") + "\n", answers{Works: true, Last: id(2), Count: 1}},
		"a patch":              {turn + logRow(2, "patch_approval", "new") + "\n", answers{Works: true, Last: id(2), Count: 1}},
		"rows of two in a mix": {logRow(2, "exec_approval", "new") + "\n" + logRow(3, "exec_approval", "new") + "\n" + logRow(2, "exec_approval", "close") + "\n", answers{Works: true, Last: id(3), Count: 2}},
		"quoted":               {turn + "2026-12-14T21:43:08Z  INFO x: " + logRow(2, "exec_approval", "new") + "\n", answers{Works: true}},
		"a row half written":   {turn + logRow(2, "exec_approval", "new"), answers{Works: true}},
	} {
		write(c.rows)
		var got answers
		got.read(path)
		if got.Offset != int64(strings.LastIndex(c.rows, "\n")+1) {
			t.Errorf("%s: read to %d", name, got.Offset)
		}
		if len(got.times) != c.want.Count || slices.ContainsFunc(got.times, func(at int64) bool { return at != scriptStart }) {
			t.Errorf("%s: answered at %v", name, got.times)
		}
		if len(got.Recent) != c.want.Count {
			t.Errorf("%s: recent answers %v", name, got.Recent)
		}
		if got.Offset, got.times, got.Recent = 0, nil, nil; !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v", name, got)
		}
	}
	// It is read on from where it was, and anew once replaced.
	var got answers
	write(turn + logRow(2, "exec_approval", "new"))
	got.read(path)
	write(turn + logRow(2, "exec_approval", "new") + "\n")
	if got.read(path); got.Last != id(2) {
		t.Fatalf("%+v", got)
	}
	write(logRow(3, "exec_approval", "new") + "\n")
	if got.read(path); got.Last != id(3) {
		t.Fatalf("%+v", got)
	}
}

// A run's Codex logs to a directory of the run, which goes with it.
func TestRunKeepsItsLogApart(t *testing.T) {
	a := New(Options{Binary: "sh", Home: "/home/codex", Dir: t.TempDir()})
	run := runs.Run{ID: "r", Spec: runs.Spec{Mode: "auto"}}
	c, err := a.Command(context.Background(), launch.Start{Run: run})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(a.opts.Dir, "r", "log")
	if !slices.Contains(c.Argv, fmt.Sprintf("log_dir=%q", dir)) {
		t.Fatal(c.Argv)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatal(info, err)
	}
	if err := a.End(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(a.opts.Dir, "r", "home")); err != nil {
		t.Fatal(err)
	}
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
	} {
		d := shown{Heads: c.before, Height: len(c.after)}
		if c.taller {
			d.Height--
		}
		if got, sure := d.receipts(screen{rows: c.after}); got != c.want || got == "" && sure != (name == "nothing new" || name == "only a message was added") {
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
		f := follow(t, scriptCall).logs()
		req := f.asked(c.first)
		f.took()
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

// A patch does not tell when it began, so one that ends while the dialog of
// another with the same files waits leaves that as it is.
func TestScriptPatchOfTheSameFiles(t *testing.T) {
	frame := editFrame("/work/repo/a")
	patched := func(began int64) string {
		return at(scriptStart, began, ranInScript("completed", `{"/work/repo/a":{"type":"add"}}`))
	}
	f := follow(t, scriptCall).logs()
	req := f.asked(frame)
	for range 2 {
		if id, published, resolved := f.see(frame, patched(scriptStart+1500)); id != req.ID || len(published)+len(resolved) != 0 {
			t.Fatal(id, published, resolved)
		}
	}
	// Nor is it a sign once the dialog was answered in tmux.
	g := follow(t, scriptCall).logs()
	was := g.asked(frame)
	g.took()
	if _, _, resolved := g.see(composerFrame(placeholder), patched(scriptStart+1500)); !slices.Equal(resolved, []string{was.ID + " closed"}) {
		t.Fatal(resolved)
	}
	// What Lunar let through is its own, and the next one just like it another.
	f.answer(req, frame, "allow")
	f.took()
	id, published, resolved := f.see(frame, patched(f.clock-4400))
	if !slices.Equal(resolved, []string{req.ID + " allowed"}) || len(published) != 1 || id == req.ID {
		t.Fatal(id, published, resolved)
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
	const moved = `{"/work/repo/a":{"type":"update","unified_diff":"","move_path":"/work/repo/b"}}`
	for name, c := range map[string]struct {
		frame  string
		answer string
		line   string
		want   string
	}{
		"its command":           {scriptFrame(0), "allow", ranCommand("completed", "touch /x"), "allowed"},
		"failed":                {scriptFrame(0), "allow", ranCommand("failed", "touch /x"), "allowed"},
		"declined":              {scriptFrame(0), "deny", ranCommand("declined", "touch /x"), "denied"},
		"not what was pressed":  {scriptFrame(0), "allow", ranCommand("declined", "touch /x"), ""},
		"another command":       {scriptFrame(0), "allow", ranCommand("completed", "ls"), ""},
		"another, declined":     {scriptFrame(0), "deny", ranCommand("declined", "ls"), ""},
		"a longer command":      {scriptFrame(0), "allow", ranCommand("completed", "touch /x /y"), ""},
		"a patch":               {scriptFrame(0), "allow", ranInScript("completed", `{"/x":{"type":"add"}}`), ""},
		"its files":             {editFrame("/work/repo/a", "/work/repo/b"), "allow", ranInScript("completed", moved), "allowed"},
		"its files, denied":     {editFrame("/work/repo/a", "/work/repo/b"), "deny", ranInScript("declined", moved), "denied"},
		"other files":           {editFrame("/work/repo/a"), "allow", ranInScript("completed", moved), ""},
		"unnamed files":         {editFrame(), "allow", ranInScript("completed", moved), ""},
		"no files":              {editFrame(), "allow", ranInScript("completed", `{}`), ""},
		"a command for an edit": {editFrame("/work/repo/a"), "allow", ranCommand("completed", "touch /work/repo/a"), ""},
	} {
		var want []string
		// Answered by Lunar, while it is on screen.
		f := follow(t, scriptCall).logs()
		req := f.asked(c.frame)
		f.answer(req, c.frame, c.answer)
		f.took()
		id, _, resolved := f.see(c.frame, f.waited(c.line))
		if c.want != "" {
			want = []string{req.ID + " " + c.want}
		}
		if !slices.Equal(resolved, want) || c.want == "" && id != req.ID {
			t.Errorf("%s: on screen %q, resolved %v", name, id, resolved)
		}
		// After it has left.
		f = follow(t, scriptCall).logs()
		req = f.asked(c.frame)
		f.answer(req, c.frame, c.answer)
		f.took()
		line := f.waited(c.line)
		if _, _, resolved := f.see(composerFrame(placeholder)); !slices.Equal(resolved, []string{req.ID + " closed"}) {
			t.Errorf("%s: left as %v", name, resolved)
		}
		if _, _, resolved := f.see(composerFrame(placeholder), line); !slices.Equal(resolved, want) {
			t.Errorf("%s: after it left, resolved %v", name, resolved)
		}
		// After its script ended, the same is another call's.
		f = follow(t, scriptCall).logs()
		req = f.asked(c.frame)
		f.answer(req, c.frame, c.answer)
		f.took()
		if _, _, resolved := f.see(composerFrame(placeholder), scriptOutput, f.waited(c.line)); !slices.Equal(resolved, []string{req.ID + " closed"}) {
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
	f := follow(t, scriptCall).logs()
	slow := f.asked(scriptFrame(0, "sleep 9")).ID
	slept := f.waited(ranCommand("completed", "sleep 9"))
	f.took()
	quick, published, resolved := f.see(scriptFrame(0, "echo B"))
	if quick == "" || quick == slow || len(published) != 1 || !slices.Equal(resolved, []string{slow + " closed"}) {
		t.Fatal(quick, published, resolved)
	}
	for _, c := range []struct{ frame, line, want string }{
		{scriptFrame(0, "echo B"), f.waited(ranCommand("completed", "echo free")), ""},
		{composerFrame(placeholder), at(scriptStart, f.clock+3000, ranCommand("completed", "echo B")), quick + " allowed"},
		{composerFrame(placeholder), slept, slow + " allowed"},
	} {
		if strings.HasPrefix(c.want, quick) {
			f.took()
		}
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
		f := follow(t, scriptCall).logs()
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
		f.tookAt(f.clock)
		if _, _, resolved := f.see(composerFrame(placeholder), line); !slices.Equal(resolved, []string{req.ID + " closed"}) {
			t.Errorf("%s: left as %v", name, resolved)
		}
		if _, _, resolved := f.see(composerFrame(placeholder), at(scriptStart, f.clock-5000, ran)); !slices.Equal(resolved, []string{req.ID + " allowed"}) {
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

// What Lunar approved is known to have been answered once Codex logs it, however
// soon, and an identical dialog that follows is not it still waiting.
func TestScriptApprovedByLunar(t *testing.T) {
	f := follow(t, scriptCall).logs()
	req := f.asked(scriptFrame(0))
	f.clock = scriptStart + 150
	raw, _ := json.Marshal(req)
	if err := f.a.Respond(context.Background(), f.run, &pane{frames: []string{scriptFrame(0)}}, raw, launch.Answer{Outcome: "allow"}); err != nil {
		t.Fatal(err)
	}
	f.tookAt(scriptStart + 160)
	f.clock += 500
	f.see(scriptFrame(0))
	id, published, resolved := f.see(scriptFrame(0), at(scriptStart, scriptStart+200, ranCommand("completed", "touch /x")))
	if !slices.Equal(resolved, []string{req.ID + " allowed"}) || len(published) != 1 || id == req.ID {
		t.Fatal(id, published, resolved)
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
	f := follow(t, scriptCall).logs()
	const command = "if true; then\n  echo  one\n\n  echo two\nfi"
	req := f.asked(scriptFrame(0, strings.Split(command, "\n")...))
	if req.Command != command {
		t.Fatalf("%q", req.Command)
	}
	f.took()
	if _, _, resolved := f.see(composerFrame(placeholder), f.waited(ranCommand("completed", command))); !slices.Equal(resolved, []string{req.ID + " allowed"}) {
		t.Fatal(resolved)
	}
	// Where the indentation cannot be told, all of the command is still there.
	odd := strings.Replace(scriptFrame(0, "echo one", "echo two", "echo three"), "  echo two", " echo two", 1)
	if req := follow(t, scriptCall).asked(odd); req.Command != "echo one\necho two\necho three" {
		t.Fatalf("%q", req.Command)
	}
}

// A request that may have been published for a dialog already answered is
// never settled by a command: whatever shows next, it closes.
func TestScriptUnsureDialogIsSettledByNothing(t *testing.T) {
	tall := strings.TrimPrefix(scriptFrame(0), turn)
	other := strings.Replace(tall, "touch /x", "touch /y", 1)
	for name, next := range map[string]string{
		"composer":       composerFrame(placeholder),
		"another dialog": strings.Replace(tall, "touch /x", "touch /z", 1),
		"the same":       tall,
	} {
		f := follow(t, scriptCall).logs()
		first := f.asked(other)
		f.took()
		if id, published, resolved := f.see(other); id != first.ID || len(published)+len(resolved) != 0 {
			t.Fatal(name, id, published, resolved)
		}
		// The screen of the second is read, which is then answered in tmux.
		f.took()
		id, published, resolved := f.see(tall)
		if id != "" || len(published) != 1 || !slices.Equal(resolved, []string{first.ID + " closed"}) {
			t.Fatal(name, id, published, resolved)
		}
		second := published[0]
		// A third, never seen, is answered too, and its command ends after the
		// second was seen.
		f.took()
		_, _, resolved = f.see(next, f.waited(ranCommand("completed", "touch /x")))
		if !slices.Equal(resolved, []string{second.ID + " closed"}) {
			t.Fatal(name, resolved)
		}
		_, _, resolved = f.see(composerFrame(placeholder), scriptOutput)
		if slices.ContainsFunc(resolved, func(r string) bool { return strings.HasPrefix(r, second.ID) }) {
			t.Fatal(name, resolved)
		}
	}
}

// Two commands that read the same, the second approved without Lunar seeing
// its dialog: whichever is over first, only the one that began before the
// second answer is put down to the request that Lunar saw.
func TestScriptUnseenTwinIsOverFirst(t *testing.T) {
	idle := composerFrame(placeholder)
	tall := strings.TrimPrefix(scriptFrame(0), turn)
	for name, c := range map[string]struct {
		logs, byLunar bool
		frame         string
	}{
		"log, answered by Lunar":      {true, true, scriptFrame(0)},
		"log, answered in tmux":       {true, false, scriptFrame(0)},
		"log, fills the pane":         {true, true, tall},
		"receipts, answered by Lunar": {false, true, scriptFrame(0)},
		"receipts, answered in tmux":  {false, false, scriptFrame(0)},
	} {
		for _, early := range []bool{false, true} {
			f := follow(t, scriptCall)
			if c.logs {
				f.logs()
			}
			req := f.asked(c.frame)
			if c.byLunar {
				f.answer(req, c.frame, "allow")
			} else {
				f.see(c.frame)
			}
			// The second is answered just before a look, or well before it.
			first, between := f.clock-4500, int64(3000)
			if early {
				between = 4400
			}
			slow := at(scriptStart, first+20, ranCommand("completed", "touch /x"))
			fast := at(scriptStart, first+between+20, ranCommand("completed", "touch /x"))
			if c.logs {
				f.tookAt(first)
			}
			var got []string
			see := func(frame string, lines ...string) {
				_, published, resolved := f.see(frame, lines...)
				if len(published) != 0 {
					t.Fatal(name, published)
				}
				got = append(got, resolved...)
			}
			after := said(idle, approved, approved)
			if early {
				// The answer is not told yet when its command is over.
				see(said(idle, approved), fast)
			}
			if c.logs {
				f.tookAt(first + between)
			}
			if early {
				see(after)
			} else {
				see(after, fast)
			}
			see(after)
			if !slices.Equal(got, []string{req.ID + " closed"}) {
				t.Errorf("%s, early %v: the second settled the first: %v", name, early, got)
			}
			got = nil
			see(after, slow)
			see(after)
			// Receipts do not tell when the second was answered.
			var want []string
			if c.logs {
				want = []string{req.ID + " allowed"}
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s, early %v: its own command resolved %v", name, early, got)
			}
		}
	}
}

// Of two results at hand before the log tells of the second answer, the one
// that began first is kept.
func TestScriptResultsHeldForTheLog(t *testing.T) {
	f := follow(t, scriptCall).logs()
	req := f.asked(scriptFrame(0))
	f.answer(req, scriptFrame(0), "allow")
	f.took()
	now := f.clock
	ran := func(began int64) string { return at(scriptStart, began, ranCommand("completed", "touch /x")) }
	idle := composerFrame(placeholder)
	if _, _, resolved := f.see(idle, ran(now+120), ran(now-100), scriptOutput); !slices.Equal(resolved, []string{req.ID + " closed"}) {
		t.Fatal(resolved)
	}
	f.tookAt(now - 105)
	// Both began after the second answer, so neither is surely the first's.
	if _, _, resolved := f.see(idle); len(resolved) != 0 {
		t.Fatal(resolved)
	}
	var s state
	if err := json.Unmarshal([]byte(f.cursor), &s); err != nil || len(s.Scripted) != 0 {
		t.Fatalf("kept %+v, %v", s.Scripted, err)
	}

	f = follow(t, scriptCall).logs()
	req = f.asked(scriptFrame(0))
	f.answer(req, scriptFrame(0), "allow")
	f.took()
	now = f.clock
	f.see(idle, ran(now+1000), ran(now-100), scriptOutput)
	f.tookAt(now + 990)
	if _, _, resolved := f.see(idle); !slices.Equal(resolved, []string{req.ID + " allowed"}) {
		t.Fatal(resolved)
	}
}

// Pressing a key is not yet an answer: until Codex takes it, and for a moment
// after, the command of an earlier dialog that Lunar missed can begin.
func TestScriptEarlierTwinBeginsAfterTheKey(t *testing.T) {
	const took = scriptStart + 200
	idle := composerFrame(placeholder)
	command := func(began int64) string { return at(scriptStart, began, ranCommand("completed", "touch /x")) }
	patched := func(began int64) string {
		return at(scriptStart, began, ranInScript("completed", `{"/work/repo/a":{"type":"add"}}`))
	}
	edit := editFrame("/work/repo/a")
	// looks are the results that each look after the answer finds.
	for name, c := range map[string]struct {
		frame string
		noLog bool
		looks [][]string
		want  string
	}{
		"before Codex took the key":   {frame: scriptFrame(0), looks: [][]string{{command(took - 30)}}},
		"its own follows":             {frame: scriptFrame(0), looks: [][]string{{command(took - 30)}, {command(took + 30)}}, want: "allowed"},
		"its own is over in the look": {frame: scriptFrame(0), looks: [][]string{{command(took - 30), command(took + 30)}}, want: "allowed"},
		"its own is over first":       {frame: scriptFrame(0), looks: [][]string{{command(took + 30)}, {command(took - 30)}}, want: "allowed"},
		"its own was over first":      {frame: scriptFrame(0), looks: [][]string{{command(took + 30), command(took - 30)}}, want: "allowed"},
		"after Codex took the key":    {frame: scriptFrame(0), looks: [][]string{{command(took + 10)}}},
		"both after":                  {frame: scriptFrame(0), looks: [][]string{{command(took + 10)}, {command(took + 30)}}},
		"too late for the earlier":    {frame: scriptFrame(0), looks: [][]string{{command(took + startup)}}, want: "allowed"},
		"asked for after the earlier": {frame: scriptFrame(0), looks: [][]string{{at(scriptStart+120, took+30, ranCommand("completed", "touch /x"))}}, want: "allowed"},
		"a patch before":              {frame: edit, looks: [][]string{{patched(took - 30)}}},
		// A patch tells only when it was over, so either may be the earlier one's.
		"a patch before, then its own":  {frame: edit, looks: [][]string{{patched(took - 30)}, {patched(took + 30)}}},
		"a patch asked for after it":    {frame: edit, looks: [][]string{{at(scriptStart+120, took+30, ranInScript("completed", `{"/work/repo/a":{"type":"add"}}`))}}, want: "allowed"},
		"no log":                        {frame: scriptFrame(0), noLog: true, looks: [][]string{{command(took - 30)}}},
		"no log, its own soon after it": {frame: scriptFrame(0), noLog: true, looks: [][]string{{command(took + 30)}}},
	} {
		f := follow(t, scriptCall)
		tookAt := func(int64) {}
		if !c.noLog {
			f.logs()
			tookAt = f.tookAt
		}
		f.clock = scriptStart + 105
		f.see(idle)
		tookAt(scriptStart + 110)
		f.clock = scriptStart + 120
		f.see(idle)
		f.clock = scriptStart + 130
		req := f.asked(c.frame)
		f.clock = scriptStart + 160 + 4500
		f.answer(req, c.frame, "allow")
		tookAt(took)
		f.clock = scriptStart + 1500
		after := idle
		if c.noLog {
			after = said(idle, approved)
		}
		var got []string
		for _, lines := range append(c.looks, nil, []string{scriptOutput}, nil) {
			_, _, resolved := f.see(after, lines...)
			got = append(got, resolved...)
		}
		want := []string{req.ID + " closed"}
		if c.want != "" {
			want = append(want, req.ID+" "+c.want)
		}
		// One that is settled at once never closes undecided.
		if !slices.Equal(got, want) && !(c.want != "" && slices.Equal(got, want[1:])) {
			t.Errorf("%s: resolved %v, want %v", name, got, want)
		}
		var s state
		if err := json.Unmarshal([]byte(f.cursor), &s); err != nil || len(s.Scripted) != 0 {
			t.Errorf("%s: kept %+v, %v", name, s.Scripted, err)
		}
	}
}

// A patch does not say when it began, so one that was let through long before
// the dialog showed can be over after that dialog's answer was taken.
func TestScriptEarlierPatchIsOverLast(t *testing.T) {
	idle, edit := composerFrame(placeholder), editFrame("/work/repo/a")
	patched := func(asked, over int64) string {
		return at(asked, over, ranInScript("completed", `{"/work/repo/a":{"type":"add"}}`))
	}
	for name, c := range map[string]struct {
		looks [][]string
		want  string
	}{
		"the earlier":               {looks: [][]string{{patched(scriptStart, scriptStart+2100)}}},
		"the earlier, after a look": {looks: [][]string{nil, {patched(scriptStart, scriptStart+2100)}}},
		"both":                      {looks: [][]string{{patched(scriptStart, scriptStart+2100)}, {patched(scriptStart, scriptStart+2200)}}},
		"asked for with the answer": {looks: [][]string{{patched(scriptStart+110, scriptStart+2100)}}},
		"asked for after it":        {looks: [][]string{{patched(scriptStart+1700, scriptStart+2100)}}, want: "allowed"},
		"the earlier, then one asked for after it": {looks: [][]string{
			{patched(scriptStart, scriptStart+2100)}, {patched(scriptStart+1700, scriptStart+2200)}}, want: "allowed"},
	} {
		f := follow(t, scriptCall).logs()
		f.clock = scriptStart + 105
		f.see(idle)
		f.tookAt(scriptStart + 110)
		f.clock = scriptStart + 120
		f.see(idle)
		f.clock = scriptStart + 1800
		req := f.asked(edit)
		f.clock = scriptStart + 1850 + 4500
		f.answer(req, edit, "allow")
		f.tookAt(scriptStart + 1900)
		f.clock = scriptStart + 3500
		var got []string
		for _, lines := range append(c.looks, nil, []string{scriptOutput}, nil) {
			_, _, resolved := f.see(idle, lines...)
			got = append(got, resolved...)
		}
		want := []string{req.ID + " closed"}
		if c.want != "" {
			want = append(want, req.ID+" "+c.want)
		}
		// One that is settled at once never closes undecided.
		if !slices.Equal(got, want) && !(c.want != "" && slices.Equal(got, want[1:])) {
			t.Errorf("%s: resolved %v, want %v", name, got, want)
		}
	}
}

// An answer logged only after the next dialog was seen is not that one's, and
// neither is one that someone gave just before Lunar's key.
func TestScriptAnswerFromBeforeTheKey(t *testing.T) {
	for name, early := range map[string]int64{"logged late": scriptStart + 90, "ahead of Lunar": scriptStart + 155} {
		f := follow(t, scriptCall).logs()
		req := f.asked(scriptFrame(0))
		f.clock = scriptStart + 160 + 4500
		f.answer(req, scriptFrame(0), "allow")
		f.tookAt(early)
		f.clock = scriptStart + 1500
		line := at(scriptStart, scriptStart+170, ranCommand("completed", "touch /x"))
		var got []string
		for _, lines := range [][]string{{line}, nil} {
			_, _, resolved := f.see(composerFrame(placeholder), lines...)
			got = append(got, resolved...)
		}
		if !slices.Equal(got, []string{req.ID + " closed"}) {
			t.Errorf("%s: resolved %v", name, got)
		}
	}
}
