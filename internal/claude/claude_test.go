package claude

// Quota-free checks on screens and records as Claude Code 2.1.337 shows and
// writes them.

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

var rule = strings.Repeat("─", 80)

// An earlier reply, and an old dialog, above whatever is live.
var scrollback = "⏺ Here is a list:\n\n  1. Yes\n  2. No\n\n Enter to confirm · Esc to cancel\n"

func composer(content, footer string) string {
	return scrollback + rule + "\n❯ " + content + "\n" + rule + "\n  " + footer
}

func trust(dir string, yes bool) string {
	no, ok := "❯ No, exit", "  Yes, I trust this folder"
	if yes {
		no, ok = "  No, exit", "❯ Yes, I trust this folder"
	}
	return rule + "\n Accessing workspace:\n\n " + dir + "\n\n Quick safety check: Is this a project you trust?\n\n " +
		no + "\n " + ok + "\n\n Enter to confirm · Esc to cancel\n\n\n"
}

func permissionScreen(command string, cursor int, options ...string) string {
	dashes := strings.Repeat("╌", 80)
	if strings.Contains(command, "\n") {
		command = "│ " + strings.ReplaceAll(command, "\n", "\n │ ")
	}
	out := scrollback + rule + "\n Bash command\n Remove things\n\n" + dashes + "\n " + command + "\n" + dashes + "\n\n Do you want to proceed?\n"
	for i, o := range options {
		mark := "  "
		if i == cursor {
			mark = "❯ "
		}
		out += fmt.Sprintf(" %s%d. %s\n", mark, i+1, o)
	}
	return out + "\n Esc to cancel · Tab to amend\n"
}

const planDialog = `▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔
   Ready to code?
   Here is Claude's plan:

   1. Do the first thing
  ────────────────────────────
   Would you like to proceed?

   ❯ 1. Yes, and use auto mode
     2. Yes, manually approve edits
     3. Tell Claude what to change
        shift+tab to approve with this feedback

   ctrl+g to edit in VS Code · plan.md`

var fullscreenOffer = rule + "\n  Try the new fullscreen renderer?\n\n  · Smoother scrolling\n\n" +
	"  ❯ 1. Yes, try it\n    2. Not now\n\n  enter to confirm · esc to cancel\n"

func TestScreens(t *testing.T) {
	two := []string{"Yes", "No"}
	four := []string{"Yes", "Yes, and don’t ask again for: python3", "Yes, and switch to auto mode", "No"}
	for name, tc := range map[string]struct {
		frame string
		kind  screenKind
		rows  int
	}{
		"idle composer":                  {composer("Try \"fix the tests\"", "⏵⏵ accept edits on · ? for shortcuts"), composerScreen, 0},
		"numbered text in composer":      {composer("1. one\n  2. two", "accept edits on"), composerScreen, 0},
		"markdown list alone":            {scrollback, otherScreen, 0},
		"list without a cursor":          {rule + "\n Pick\n   1. Yes\n   2. No\n", otherScreen, 0},
		"two choices":                    {permissionScreen("rm x", 0, two...), choiceScreen, 2},
		"three, cursor later":            {permissionScreen("rm x", 2, four[:3]...), choiceScreen, 3},
		"four, with a footer":            {permissionScreen("rm x", 1, four...) + " ctrl+e to explain\n", choiceScreen, 4},
		"new permission footer":          {strings.Replace(permissionScreen("rm x", 1, four...), "Esc to cancel · Tab to amend", "Tab to amend · Esc to cancel", 1), choiceScreen, 4},
		"fullscreen offer":               {fullscreenOffer, fullscreenOfferScreen, 2},
		"fullscreen offer in mixed case": {strings.ToUpper(fullscreenOffer), fullscreenOfferScreen, 2},
		"different title":                {strings.Replace(fullscreenOffer, "Try the new fullscreen renderer?", "Try a new feature?", 1), choiceScreen, 2},
		"different option":               {strings.Replace(fullscreenOffer, "Not now", "No", 1), choiceScreen, 2},
		"third option":                   {strings.Replace(fullscreenOffer, "2. Not now", "2. Not now\n    3. Never", 1), choiceScreen, 3},
		"different footer":               {strings.Replace(fullscreenOffer, confirmFooter, "esc to cancel", 1), choiceScreen, 2},
		"stale fullscreen offer":         {fullscreenOffer + composer("", "? for shortcuts"), composerScreen, 0},
		"plan review":                    {planDialog, choiceScreen, 3},
		"trust":                          {trust("/tmp/x", false), trustScreen, 2},
		"compact trust with help URL":    {compactTrust(" /tmp/x", " Files here can run code without asking. Learn more: https://code.claude.com/docs/en/permissions", false), trustScreen, 2},
		"stale trust above a composer":   {trust("/tmp/x", false) + composer("", "x"), composerScreen, 0},
		"waiting for a dialog":           {"  Waiting for permission…\n" + rule + "\n❯ \n" + rule, pendingScreen, 0},
		"shell prompt":                   {rule + "\n! ls\n" + rule + "\n  ! for shell mode", otherScreen, 0},
	} {
		if s := parseScreen(tc.frame); s.kind != tc.kind || len(s.rows) != tc.rows {
			t.Errorf("%s: kind %d with %d rows", name, s.kind, len(s.rows))
		}
	}
	if !parseScreen(composer("", "esc to interrupt")).working {
		t.Error("working composer")
	}
	if !holds("\u0647.", "\u0647\u200d.") || !holds("🧑🏽\u200d❤\ufe0f\u200d💋\u200d🧑", "🧑🏽\u200d❤\ufe0f\u200d💋\u200d🧑🏿") {
		t.Error("what tmux leaves out")
	}
	if !holds("[Pasted text #3 +2 lines]", "a\nb\nc") || holds("draft [Pasted text #3]", "x") || holds("old text new", "new") {
		t.Error("composer content")
	}
}

func TestLabelledComposer(t *testing.T) {
	ultracode := strings.Repeat("─", 76) + " ultracode ─"
	session := strings.Repeat("─", 20) + " my ─ session ──"
	for name, tc := range map[string]struct {
		frame   string
		kind    screenKind
		text    string
		working bool
	}{
		"ultracode":         {ultracode + "\n❯ \n" + rule, composerScreen, "", false},
		"session draft":     {session + "\n❯ draft é漢\n" + rule, composerScreen, "draft é漢", false},
		"multiline working": {ultracode + "\n❯ first line\n  second line\n\n  fourth line\n" + rule + "\n  esc to interrupt", composerScreen, "first line\n  second line\n\n  fourth line", true},
		"pending":           {"  Waiting for permission…\n" + session + "\n❯ \n" + rule, pendingScreen, "", false},
		"selectable footer": {session + "\n❯ \n" + rule + "\n  Enter to select", otherScreen, "", false},
		"no prompt":         {ultracode + "\nSome text\n❯ draft\n" + rule, otherScreen, "", false},
		"no closing rule":   {session + "\n❯ draft", otherScreen, "", false},
		"labelled closing":  {rule + "\n❯ draft\n" + session, otherScreen, "", false},
		"short opening":     {strings.TrimPrefix(session, "─") + "\n❯ \n" + rule, otherScreen, "", false},
		"blank label":       {rule + "   ─\n❯ \n" + rule, otherScreen, "", false},
		"no trailing rule":  {rule + " ultracode\n❯ \n" + rule, otherScreen, "", false},
		"rule in draft":     {composer("first\n"+session+"\nlast", ""), composerScreen, "first\n" + session + "\nlast", false},
	} {
		t.Run(name, func(t *testing.T) {
			if s := parseScreen(tc.frame); s.kind != tc.kind || s.text != tc.text || s.working != tc.working {
				t.Errorf("got kind %d, text %q, working %t; want kind %d, text %q, working %t",
					s.kind, s.text, s.working, tc.kind, tc.text, tc.working)
			}
		})
	}
}

// lowerKeys is a frame as Claude Code 2.1.346 draws it.
var lowerKeys = strings.NewReplacer("Enter to", "enter to", "Esc to", "esc to", "Tab to", "tab to", "Space to", "space to").Replace

func TestFootersInEitherCase(t *testing.T) {
	question := rule + "\n  Ask · Letter\n\n  Which letter?\n  ❯ 1. Alpha\n    2. Beta\n\n  ↑/↓ to navigate · Enter to select · Esc to cancel\n"
	review := rule + "\n  Ask  Letter ✔   Submit\n\n  Letter: Alpha\n\n  ❯ 1. Submit answers\n    2. Cancel\n\n  ↑/↓ to navigate · Enter to select · Esc to cancel\n"
	bypass := rule + "\n WARNING: Claude Code running in Bypass Permissions mode\n\n ❯ No, exit\n   Yes, I accept\n\n Enter to confirm · Esc to cancel"
	permission := permissionScreen("rm x", 0, "Yes", "No")
	for name, tc := range map[string]struct {
		frame string
		kind  screenKind
	}{
		"trust":                 {trust("/tmp/x", false), trustScreen},
		"bypass":                {bypass, bypassScreen},
		"question":              {question, questionScreen},
		"review":                {review, reviewScreen},
		"permission":            {permission, choiceScreen},
		"permission, tab first": {strings.Replace(permission, "Esc to cancel · Tab to amend", "Tab to amend · Esc to cancel", 1), choiceScreen},
		"plan":                  {planDialog + " · Esc to cancel", choiceScreen},
		"enter first":           {strings.Replace(permission, "Esc to cancel · Tab to amend", "Enter to confirm · Esc to cancel", 1), choiceScreen},
		// Nothing may be typed where a key would answer a dialog.
		"input in a dialog":    {composer("", "Esc to cancel"), otherScreen},
		"selector in a dialog": {composer("", "Enter to select"), otherScreen},
	} {
		lower := lowerKeys(tc.frame)
		if lower == tc.frame {
			t.Errorf("%s: no footer to change", name)
		}
		was, now := parseScreen(tc.frame), parseScreen(lower)
		if was.kind != tc.kind || now.kind != tc.kind || len(was.rows) != len(now.rows) {
			t.Errorf("%s: kind %d with %d rows, in lower case %d with %d", name, was.kind, len(was.rows), now.kind, len(now.rows))
		}
		if form := tc.kind == questionScreen || tc.kind == reviewScreen; looksLikeQuestionForm(lines(tc.frame)) != form || looksLikeQuestionForm(lines(lower)) != form {
			t.Errorf("%s: question form is not %v", name, form)
		}
	}
}

func TestClaude339QuestionScreens(t *testing.T) {
	footer := "\n  ↑/↓ to navigate · ←/→ to switch · Enter to select · Esc to cancel\n"
	single := rule + "\n  Ask · Letter\n\n  Which letter?\n  ❯ 1. Alpha\n       About Alpha\n    2. Beta\n       About Beta\n    3. Gamma\n       About Gamma\n    4. Type something else\n" + footer
	multi := rule + "\n  Ask  Colour ✔   Fruit   Shape   Size   Submit\n\n  Which fruits, if any?\n  ❯ 1. [ ] Apple\n           About Apple\n    2. [x] Banana\n           About Banana\n    3. [ ] Cherry\n           About Cherry\n    4. [ ] Type something else\n       Next\n\n  ↑/↓ to navigate · ←/→ to switch · Space to toggle · Esc to cancel\n"
	custom := strings.Replace(single, "4. Type something else", "4. A sentence, with é漢", 1)
	review := rule + "\n  Ask  Colour ✔   Fruit ✔   Shape ✔   Size ✔   Submit\n\n  Colour: Green\n  Fruit: Apple, Cherry, \"plums, and Banana\"\n  Shape: A sentence, with Large, \"quotes\" and é漢 — long\n         long end\n  Size: Large\n\n  ❯ 1. Submit answers\n    2. Cancel\n\n  ↑/↓ to navigate · ←/→ to switch · Enter to select · Esc to cancel\n"
	for name, tc := range map[string]struct {
		frame string
		kind  screenKind
		rows  int
	}{
		"single":     {single, questionScreen, 4},
		"multiple":   {multi, questionScreen, 5},
		"custom":     {custom, questionScreen, 4},
		"review":     {review, reviewScreen, 2},
		"scrollback": {single + composer("", "idle"), composerScreen, 0},
		"no cursor":  {strings.Replace(single, "❯ 1.", "  1.", 1), otherScreen, 0},
	} {
		s := parseScreen(tc.frame)
		if s.kind != tc.kind || len(s.rows) != tc.rows {
			t.Errorf("%s: kind %d rows %d", name, s.kind, len(s.rows))
		}
	}
	if !emptyField(parseScreen(single).rows[3].label) || parseScreen(multi).rows[1].checked != true {
		t.Fatal("new custom row or checkbox")
	}
	questions := []question{
		{Header: "Colour"}, {Header: "Fruit", MultiSelect: true}, {Header: "Shape"}, {Header: "Size"},
	}
	replies := []launch.Reply{{Selected: []string{"Green"}}, {Selected: []string{"Cherry", "Apple"}, Text: "plums, and Banana"}, {Text: "A sentence, with Large, \"quotes\" and é漢 — long long end"}, {Selected: []string{"Large"}}}
	for i := range questions {
		for _, label := range replies[i].Selected {
			questions[i].Options = append(questions[i].Options, option{Label: label})
		}
	}
	if !reviewed(parseScreen(review), questions, replies) {
		t.Fatal("review recap")
	}
	replies[1].Text = "different"
	if reviewed(parseScreen(review), questions, replies) {
		t.Fatal("accepted different recap")
	}
}

func TestUnknownAskLayoutDoesNotReportStale(t *testing.T) {
	r := newRig(t)
	p := &pane{frame: rule + "\n  Ask · Pick\n\n  Which?\n  ❯ 1. A\n    2. B\n\n  Press F to choose · Esc to cancel\n"}
	err := r.a.Respond(context.Background(), r.run, p, questionRequest(),
		launch.Answer{Answers: []launch.Reply{{Selected: []string{"A"}}}})
	if !errors.Is(err, runs.ErrInvalid) || !errors.Is(err, runs.ErrNotSent) || errors.Is(err, launch.ErrStale) || len(p.got) != 0 {
		t.Fatal(err, p.got)
	}
}

type rig struct {
	t      *testing.T
	a      *Adapter
	run    runs.Run
	cursor string
	log    string
	// events are the records seen so far, by source key.
	events []launch.Record
	keys   map[string]bool
}

func newRig(t *testing.T) *rig {
	root := t.TempDir()
	r := &rig{t: t, run: runs.Run{ID: "run1", Spec: runs.Spec{Cwd: root, Mode: "auto"}}, keys: map[string]bool{},
		a: New(Options{Dir: filepath.Join(root, "state"), Config: filepath.Join(root, "config"), Bin: "/bin/claude",
			Wait: 200 * time.Millisecond, Settle: time.Millisecond})}
	if _, err := r.a.Command(context.Background(), launch.Start{Run: r.run}); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(root, "config", "projects", "p")
	os.MkdirAll(project, 0o700)
	r.log = filepath.Join(project, r.a.sessionID(r.run)+".jsonl")
	return r
}

func (r *rig) append(v map[string]any) {
	b, _ := json.Marshal(v)
	f, _ := os.OpenFile(r.log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	f.Write(append(b, '\n'))
	f.Close()
}

func (r *rig) said(uuid, role string, content any) {
	r.append(map[string]any{"type": role, "uuid": uuid, "message": map[string]any{"content": content}})
}

func (r *rig) use(id, name string, input any) {
	r.said("u-"+id, "assistant", []any{map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}})
}

func (r *rig) result(id string, structured any, failed bool) {
	r.append(map[string]any{"type": "user", "uuid": "r-" + id, "toolUseResult": structured, "message": map[string]any{
		"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": "prose", "is_error": failed}}}})
}

var hookNumber int

func (r *rig) hook(event string, fields map[string]any) {
	hookNumber++
	fields["hook_event_name"], fields["session_id"] = event, r.a.sessionID(r.run)
	b, _ := json.Marshal(fields)
	os.WriteFile(filepath.Join(r.a.hooks(r.run), fmt.Sprintf("new.%04d.json", hookNumber)), b, 0o600)
}

// observe stores records as the controller does: once per source key.
func (r *rig) observe(frame string) launch.Observation {
	r.t.Helper()
	seen, err := r.a.Observe(context.Background(), r.run, frame, r.cursor)
	if err != nil {
		r.t.Fatal(err)
	}
	r.cursor = seen.Cursor
	for _, rec := range seen.Records {
		if !r.keys[rec.SourceKey] {
			r.keys[rec.SourceKey] = true
			r.events = append(r.events, rec)
		}
	}
	return seen
}

func (r *rig) of(kind string) (out []string) {
	for _, e := range r.events {
		if e.Kind == kind {
			out = append(out, string(e.Payload))
		}
	}
	return out
}

func TestCommand(t *testing.T) {
	r := newRig(t)
	run := r.run
	run.Model, run.Effort = "sonnet", "high"
	auto, err := r.a.Command(context.Background(), launch.Start{Run: run, System: "card context"})
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(auto.Argv, "\x00")
	// Keep the session ID of an existing local run across upgrades.
	for _, want := range []string{"--session-id\x00245f4f0e-9eaa-4f27-ae65-82672245908c", "--append-system-prompt\x00card context",
		"--model\x00sonnet", "--effort\x00high", "--permission-mode\x00acceptEdits", "--settings\x00{"} {
		if !strings.Contains(line, want) {
			t.Errorf("missing %q", want)
		}
	}
	run.Mode = "yolo"
	for _, tc := range []struct {
		name  string
		start launch.Start
		yolo  bool
	}{
		{name: "auto", start: launch.Start{Run: r.run, Mode: runs.StartFresh}},
		{name: "auto fork", start: launch.Start{Run: r.run, Mode: runs.StartNative, Source: &runs.Run{RuntimeSession: source}}},
		{name: "yolo", start: launch.Start{Run: run}, yolo: true},
		{name: "yolo fork", start: launch.Start{Run: run, Mode: runs.StartNative, Source: &runs.Run{RuntimeSession: source}}, yolo: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := r.a.Command(context.Background(), tc.start)
			if err != nil {
				t.Fatal(err)
			}
			if tc.yolo && (!slices.Contains(cmd.Argv, "--dangerously-skip-permissions") || slices.Contains(cmd.Argv, "--permission-mode")) {
				t.Errorf("YOLO flags: %q", cmd.Argv)
			}
			var config struct {
				Hooks                             map[string]json.RawMessage
				TUI                               string
				SkipDangerousModePermissionPrompt json.RawMessage
			}
			i := slices.Index(cmd.Argv, "--settings")
			if i < 0 || i+1 >= len(cmd.Argv) {
				t.Fatalf("missing settings: %q", cmd.Argv)
			}
			if err := json.Unmarshal([]byte(cmd.Argv[i+1]), &config); err != nil {
				t.Fatal(err)
			}
			if config.TUI != "default" {
				t.Errorf("tui = %q, want default", config.TUI)
			}
			want := ""
			if tc.yolo {
				want = "true"
			}
			if got := string(config.SkipDangerousModePermissionPrompt); got != want {
				t.Errorf("skipDangerousModePermissionPrompt = %q, want %q", got, want)
			}
			for _, event := range hookEvents {
				if _, ok := config.Hooks[event]; !ok {
					t.Errorf("missing hook %s", event)
				}
			}
		})
	}
	run.Effort = "extreme"
	if _, err := r.a.Command(context.Background(), launch.Start{Run: run}); !errors.Is(err, runs.ErrInvalid) {
		t.Error("effort:", err)
	}
	other := r.run
	other.ID = "run2"
	if r.a.sessionID(other) == r.a.sessionID(r.run) || r.a.FirstTurn("system", "prompt") != "prompt" {
		t.Error("session or first turn")
	}
}

func TestTranscriptCursorAndAcknowledgment(t *testing.T) {
	r := newRig(t)
	wire := "-a\n    b"
	r.a.note(r.run, "sent", wire)
	r.said("m1", "user", "\n\n<pasted_content id=\"ab\">\n-a\n    b\n</pasted_content id=\"ab\">\n")
	r.said("m2", "assistant", []any{map[string]any{"type": "text", "text": "hi"}})
	r.use("t1", "Read", map[string]string{"file_path": "/x"})
	// A line half written is left for the next look.
	f, _ := os.OpenFile(r.log, os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`{"type":"user","uuid":"m3","message":{"content":"lat`)
	seen := r.observe("")
	if len(seen.Records) != 3 || seen.Records[0].Accepts != wire || seen.Records[1].Accepts != "" ||
		!strings.Contains(string(seen.Records[0].Payload), `"text":"-a\n    b"`) {
		t.Fatalf("%+v", seen.Records)
	}
	f.WriteString("er\"}}\n")
	f.Close()
	r.result("t1", map[string]any{}, false)
	// A restarted adapter carries on from the cursor.
	r.a = New(r.a.opts)
	seen = r.observe("")
	if len(seen.Records) != 2 || seen.Records[0].SourceKey != "message:m3" || seen.Records[1].Kind != "tool_result" {
		t.Fatalf("%+v", seen.Records)
	}
	if len(r.observe("").Records) != 0 {
		t.Fatal("read twice")
	}
}

func TestTypedMarkupIsTheUsersOwn(t *testing.T) {
	r := newRig(t)
	human, system := map[string]any{"kind": "human"}, map[string]any{"kind": "task-notification"}
	record := func(uuid, text string, origin map[string]any, source string) {
		v := map[string]any{"type": "user", "uuid": uuid, "origin": origin, "message": map[string]any{"content": text}}
		if source != "" {
			v["promptSource"] = source
		}
		r.append(v)
	}
	literal := []string{
		"<task-notification> scen:one </task-notification>",
		"<local-command-stdout>x</local-command-stdout>",
		"<command-name>/a</command-name><command-args>b</command-args>",
		"[Request interrupted by user",
	}
	for i, text := range literal {
		r.a.note(r.run, "sent", text)
		record(fmt.Sprint("typed", i), text, human, "typed")
	}
	// What Claude Code wrote itself acknowledges nothing, even the same words.
	record("generated", literal[0], system, "system")
	record("command", "<command-name>/init</command-name>\n<command-args>now</command-args>", human, "")
	seen := r.observe("")
	var got, accepted []string
	for _, rec := range seen.Records {
		var p struct{ Role, Text string }
		json.Unmarshal(rec.Payload, &p)
		if rec.Kind != "message" || p.Role != "user" {
			t.Fatalf("%s %s", rec.Kind, rec.Payload)
		}
		got = append(got, p.Text)
		if rec.Accepts != "" {
			accepted = append(accepted, rec.Accepts)
		}
	}
	if !slices.Equal(got, append(slices.Clone(literal), "/init now")) || !slices.Equal(accepted, literal) {
		t.Fatalf("said %q accepted %q", got, accepted)
	}
	// Neither another look nor a restarted adapter repeats them.
	r.a = New(r.a.opts)
	if again := r.observe("").Records; len(again) != 0 {
		t.Fatalf("%+v", again)
	}
}

var ab = map[string]any{"questions": []any{map[string]any{"question": "Which?", "options": []any{
	map[string]any{"label": "A"}, map[string]any{"label": "B, too"}}, "multiSelect": true}}}

func TestCorrelation(t *testing.T) {
	for name, hookFirst := range map[string]bool{"hook first": true, "transcript first": false} {
		r := newRig(t)
		pre := map[string]any{"tool_name": askTool, "tool_input": ab, "tool_use_id": "q1"}
		if hookFirst {
			r.hook("PreToolUse", pre)
			r.hook("PermissionRequest", map[string]any{"tool_name": askTool, "tool_input": ab})
		} else {
			r.use("q1", askTool, ab)
		}
		r.observe("")
		r.use("q1", askTool, ab)
		r.hook("PreToolUse", pre) // duplicate
		r.observe("")
		r.result("q1", map[string]any{"answers": map[string]string{"Which?": `B, too, A`}}, false)
		r.observe("")
		// A late hook and a repeated result after a reload add nothing.
		r.hook("PreToolUse", pre)
		r.result("q1", map[string]any{"answers": map[string]string{"Which?": "A"}}, false)
		r.observe("")
		if q, a := r.of(runs.EventRequest), r.of(runs.EventResolved); len(q) != 1 || len(a) != 1 ||
			a[0] != `{"answers":[{"selected":["B, too","A"]}],"id":"q1"}` || len(r.of("tool_call")) != 0 {
			t.Errorf("%s: %q %q", name, q, a)
		}
	}
}

func TestPermissionRequests(t *testing.T) {
	r := newRig(t)
	input := map[string]string{"command": "rm -rf ./build"}
	ask := func(id string) {
		r.hook("PreToolUse", map[string]any{"tool_name": "Bash", "tool_input": input, "tool_use_id": id})
		r.hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": input})
	}
	ask("p1")
	dialog := permissionScreen("rm -rf ./build", 0, "Yes", "No")
	if seen := r.observe(dialog); seen.Phase != launch.Selector || seen.SelectorRequestID != "p1" {
		t.Fatalf("%+v", seen)
	}
	// The cursor moving changes neither the ID nor the record.
	r.observe(permissionScreen("rm -rf ./build", 1, "Yes", "No"))
	if q := r.of(runs.EventRequest); len(q) != 1 || !strings.Contains(q[0], `"options":[{"label":"Yes"},{"label":"No"}]`) {
		t.Fatalf("%q", q)
	}
	if seen := r.observe(permissionScreen("something else", 0, "Yes", "No")); seen.SelectorRequestID != "" {
		t.Fatal("claimed another dialog")
	}
	r.result("p1", "User rejected tool use", true)
	ask("p2")
	if seen := r.observe(dialog); seen.SelectorRequestID != "p2" {
		t.Fatalf("%+v", seen)
	}
	if got := r.of(runs.EventResolved); len(got) != 1 || got[0] != `{"id":"p1","outcome":"denied"}` {
		t.Fatalf("%q", got)
	}
}

func TestSubagentRefusalDoesNotStayOutstanding(t *testing.T) {
	r := newRig(t)
	input := map[string]string{"command": "make"}
	r.hook("PreToolUse", map[string]any{"tool_name": "Bash", "tool_input": input, "tool_use_id": "s1", "agent_id": "a"})
	r.hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": input, "agent_id": "a"})
	r.observe(permissionScreen("make", 0, "Yes", "No"))
	r.hook("Stop", map[string]any{})
	r.observe(composer("", "x"))
	if got := r.of(runs.EventResolved); len(got) != 1 || got[0] != `{"id":"s1","outcome":"closed"}` {
		t.Fatalf("%q", got)
	}
}

func TestTemporaryID(t *testing.T) {
	r := newRig(t)
	input := map[string]string{"command": "make"}
	r.hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": input})
	dialog := permissionScreen("make", 0, "Yes", "No")
	temporary := r.observe(dialog).SelectorRequestID
	r.use("p9", "Bash", input)
	if seen := r.observe(dialog); seen.SelectorRequestID != "p9" {
		t.Fatalf("%+v", seen)
	}
	q := r.of(runs.EventRequest)
	if len(q) != 2 || !strings.Contains(q[1], `"replaces":"`+temporary+`"`) {
		t.Fatalf("%q", q)
	}
}

func TestQuestionResults(t *testing.T) {
	for name, tc := range map[string]struct {
		result any
		failed bool
		sent   []launch.Reply
		want   string
	}{
		"confirmed":     {map[string]any{"answers": map[string]string{"Which?": `A, "x, y"`}}, false, []launch.Reply{{Selected: []string{"A"}, Text: "x, y"}}, `"answers":[{"selected":["A"],"text":"x, y"}]`},
		"tool error":    {"Error: boom", true, nil, `"error":"prose"`},
		"mismatch":      {map[string]any{"answers": map[string]string{"Which?": "A"}}, false, []launch.Reply{{Selected: []string{"B, too"}}}, `"error":"the recorded answers differ`},
		"empty map":     {map[string]any{"answers": map[string]string{}}, false, nil, `"error":"no answers were recorded"`},
		"prose only":    {"The user answered A", false, nil, `"error":"unconfirmed`},
		"unrelated key": {map[string]any{"answers": map[string]string{"unrelated": "A"}}, false, nil, `"error":"unconfirmed`},
		"extra key":     {map[string]any{"answers": map[string]string{"Which?": "A", "unrelated": "A"}}, false, nil, `"error":"unconfirmed`},
		"blank answer":  {map[string]any{"answers": map[string]string{"Which?": " "}}, false, nil, `"error":"unconfirmed`},
		"custom alone":  {map[string]any{"answers": map[string]string{"Which?": "I like B, too, honestly"}}, false, nil, `"selected":[],"text":"I like B, too, honestly"`},
	} {
		r := newRig(t)
		r.use("q1", askTool, ab)
		if tc.sent != nil {
			r.a.note(r.run, "answers", map[string]any{"id": "q1", "answers": tc.sent})
		}
		r.result("q1", tc.result, tc.failed)
		r.observe("")
		// Anything unresolved shows no selection, also to a later look.
		r.observe("")
		got := r.of(runs.EventResolved)
		if len(got) != 1 || !strings.Contains(got[0], tc.want) ||
			strings.Contains(got[0], `"error"`) && strings.Contains(got[0], `"answers":`) {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestPlanAndInterrupt(t *testing.T) {
	for text, want := range map[string]string{"# Plan": `"plan":"# Plan"`, "": "plan text is unavailable"} {
		r := newRig(t)
		r.use("e1", planTool, map[string]string{"plan": text})
		if seen := r.observe(planDialog); seen.SelectorRequestID != "e1" {
			t.Fatalf("%+v", seen)
		}
		if q := r.of(runs.EventRequest); len(q) != 2 || !strings.Contains(q[1], want) {
			t.Errorf("%q", q)
		}
		r.result("e1", "Error: it failed late", true)
		r.observe("")
		if got := r.of(runs.EventResolved); len(got) != 1 || !strings.Contains(got[0], `"outcome":"declined"`) ||
			!strings.Contains(got[0], "failed late") {
			t.Errorf("%q", got)
		}
	}
	r := newRig(t)
	r.a.note(r.run, "interrupt", "now")
	r.observe(composer("", "esc to interrupt"))
	if len(r.of(runs.EventStatus)) != 0 {
		t.Fatal("idle while still working")
	}
	r.observe(composer("", "accept edits on"))
	r.observe(composer("", "accept edits on"))
	if got := r.of(runs.EventStatus); len(got) != 1 || got[0] != `{"state":"idle"}` {
		t.Fatalf("%q", got)
	}
}

func TestBypassWarningFallback(t *testing.T) {
	r := newRig(t)
	frame := rule + "\n WARNING: Claude Code running in Bypass Permissions mode\n\n ❯ No, exit\n   Yes, I accept\n\n Enter to confirm · Esc to cancel"
	for range 2 {
		if seen := r.observe(frame); seen.Phase != launch.Booting || seen.Trust != nil || seen.Blocked != bypassWarning {
			t.Fatalf("%+v", seen)
		}
	}
	if notices := r.of("notice"); len(notices) != 1 {
		t.Fatal(notices)
	} else {
		var notice struct{ Text string }
		if err := json.Unmarshal([]byte(notices[0]), &notice); err != nil || notice.Text != bypassWarning {
			t.Fatalf("notice = %s, error = %v", notices[0], err)
		}
		for _, want := range []string{"Bypass Permissions warning", "despite Lunar's launch setting", "update Claude Code", "claude --dangerously-skip-permissions", "on the machine where the run is"} {
			if !strings.Contains(notice.Text, want) {
				t.Errorf("notice lacks %q", want)
			}
		}
	}
}

func TestFullscreenOfferFallback(t *testing.T) {
	r := newRig(t)
	r.run.Socket, r.run.Pane.PaneID = "/tmp/lunar-test.sock", "%1"
	seen := r.observe(fullscreenOffer)
	if seen.Phase != launch.Booting || seen.Trust != nil || seen.SelectorRequestID != "" || len(seen.Records) != 0 {
		t.Fatalf("offer observation: %+v", seen)
	}
	for _, want := range []string{"Claude Code is offering its fullscreen renderer", "has not sent the kickoff yet",
		r.run.Attach(), `"Not now"`, "automatically"} {
		if !strings.Contains(seen.Blocked, want) {
			t.Errorf("blocked message %q lacks %q", seen.Blocked, want)
		}
	}
	if seen := r.observe(composer("", "? for shortcuts")); seen.Phase != launch.Composer || seen.Blocked != "" {
		t.Fatalf("composer observation: %+v", seen)
	}
}

func TestTrustPrompt(t *testing.T) {
	r := newRig(t)
	r.a.opts.Settle = 20 * time.Millisecond
	if r.observe(trust("/tmp/x", false)).Phase != launch.Booting {
		t.Fatal("offered before keys are taken")
	}
	time.Sleep(30 * time.Millisecond)
	no, yes := r.observe(trust("/tmp/x", false)), r.observe(trust("/tmp/x", true))
	if no.Phase != launch.Trust || no.Trust.Dir != "/tmp/x" || no.Trust.Selected || !yes.Trust.Selected ||
		no.Trust.Text != yes.Trust.Text || no.Trust.Highlighted != " ❯ No, exit" || no.Trust.Move[0] != "Down" {
		t.Fatalf("%+v %+v", no.Trust, yes.Trust)
	}
}

// pane is a scripted terminal. react says what a key does to the screen.
type pane struct {
	frame string
	react func(p *pane, input string)
	got   []string
}

func (p *pane) Frame(context.Context) (string, error) { return p.frame, nil }
func (p *pane) Solid(context.Context) (string, error) { return p.frame, nil }
func (p *pane) Keys(_ context.Context, keys ...string) error {
	for _, k := range keys {
		p.got = append(p.got, k)
		if p.react != nil {
			p.react(p, k)
		}
	}
	return nil
}
func (p *pane) Paste(_ context.Context, text string) error {
	p.got = append(p.got, "paste:"+text)
	if p.react != nil {
		p.react(p, "paste:"+text)
	}
	return nil
}

func TestSubmitNeverSendsADraftAlong(t *testing.T) {
	r := newRig(t)
	p := &pane{frame: composer("", "x"), react: func(p *pane, in string) {
		if text, ok := strings.CutPrefix(in, "paste:"); ok {
			p.frame = composer("half typed "+text, "x")
		}
	}}
	err := r.a.Submit(context.Background(), r.run, p, "hello")
	if err == nil || errors.Is(err, runs.ErrNotSent) || slices.Contains(p.got, "Enter") {
		t.Fatal(err, p.got)
	}
	p = &pane{frame: permissionScreen("x", 0, "Yes", "No")}
	if err := r.a.Submit(context.Background(), r.run, p, "hello"); !errors.Is(err, runs.ErrNotSent) || len(p.got) != 0 {
		t.Fatal("typed into a selector:", err, p.got)
	}
}

// A space closes the emoji picker before Enter, without folding the paste.
func TestFinalShortcodeIsClosed(t *testing.T) {
	for text, want := range map[string][]string{
		emoji(799):                          {"paste:" + emoji(799) + " ", "Enter"},
		emoji(800):                          {"paste:" + strings.TrimSuffix(emoji(800), ":smile"), "paste::smile ", "Enter"},
		emoji(801):                          {"paste:" + emoji(801), "Enter"},
		emoji(793) + " :smile":              {"paste:" + emoji(793) + " ", "paste::smile ", "Enter"},
		strings.Repeat(" ", 794) + ":smile": {"paste:" + strings.Repeat(" ", 794) + ":", "paste:smile ", "Enter"},
	} {
		r, shown := newRig(t), ""
		p := &pane{frame: composer("", "x"), react: func(p *pane, in string) {
			if text, ok := strings.CutPrefix(in, "paste:"); ok {
				shown += text
				p.frame = composer(shown, "x")
				if shortcode.MatchString(shown) && !folds(shown) {
					p.frame += "\n❯ :smile: 😄"
				}
			}
		}}
		if err := r.a.Submit(context.Background(), r.run, p, text); err != nil || !slices.Equal(p.got, want) {
			t.Errorf("%q: err %v, writes %q", text, err, p.got)
		}
	}
	// Text that turns up between the two pastes is not sent along.
	r := newRig(t)
	p := &pane{frame: composer("", "x"), react: func(p *pane, in string) { p.frame = composer("half typed "+in, "x") }}
	err := r.a.Submit(context.Background(), r.run, p, emoji(800))
	if !errors.Is(err, launch.ErrUnconfirmed) || errors.Is(err, runs.ErrNotSent) || len(p.got) != 1 {
		t.Fatal(err, p.got)
	}
}

func TestLiteralPasteMarkupFailsBeforeWriting(t *testing.T) {
	for _, tag := range []string{
		"pasted_content id=\"literal\"",
		"PASTED_CONTENT id=\"literal\"",
		"Pasted_Content id=\"literal\"",
		"pasted_content/",
		"ｐａｓｔｅｄ＿ｃｏｎｔｅｎｔ id=\"literal\"",
		"pasted_\u200bcontent id=\"literal\"",
	} {
		t.Run(tag, func(t *testing.T) {
			r := newRig(t)
			p := &pane{frame: composer("", "x")}
			text := "Context:\n<" + tag + ">\nscen:one\nEnd."
			err := r.a.Submit(context.Background(), r.run, p, text)
			if !errors.Is(err, launch.ErrUnsupportedInput) || len(p.got) != 0 {
				t.Fatalf("err %v, writes %q", err, p.got)
			}
			if sent := r.a.lastNote(r.run, "sent"); sent != "" {
				t.Fatalf("unexpected send note %q", sent)
			}
		})
	}
}

// Texts as the model was seen to receive them from Claude Code 2.1.339; e2e_test
// sends the first list to the installed one.
var (
	long      = strings.Repeat("a long folded paste ", 100)
	unchanged = []string{
		" ! after a space", "   leading spaces", "\n\nleading breaks", "a  \n    b\n  c", "a\\\nb", "/usr/bin is a path",
		"1\n2\n3", "1\n2\n3\n4", long + "end", long, "\n\n  " + long, long + "e\u0301",
		// Just long enough to fold, in UTF-16 units and before accents are composed.
		strings.Repeat("x", 800) + " ", strings.Repeat("x", 849) + " ", strings.Repeat("😄", 400) + " ",
		strings.Repeat("x", 799) + "e\u0301", strings.Repeat("e\u0301", 401), strings.Repeat(" ", 797) + "exit",
		"exit now", "Exit", "exit\nnow", "/exit.", "\n\n\n\n\n/exit", "listen on :8080", "see :qa", ":smile", "vote :+1", "x\n:smi", emoji(799), emoji(800), ":" + strings.Repeat("a", 799), "a\n" + emoji(798), "😄" + emoji(798), emoji(801), "look :smile:", "fix a:b", "a :sm b", "x :smi.", "1\n2\n3\n4\n5 :smi",
		emoji(793) + " :smile", strings.Repeat(" ", 794) + ":smile",
		"\u00e9 漢 a\u00a0b", "👩\u200d👩\u200d👧 ❤\ufe0f ok", "\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645",
		long + "\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645",
		// Joiners by letters of scripts that use them.
		"API\u200c\u0647\u0627 5\u200c\u0627\u0645 \u00bb\u200c\u0647\u0627 \u0645\u06cc\u200c", "\u0647\u200d.\u0634 \u0647\u200d x", "\u0645\u064e\u200c x",
		"\u0915\u094d\u200c\u0937 \u0915\u094d\u200d\u0937 \u092e\u093e\u200c x", "\u0995\u09cd\u200d\u09b7", "\u0dc1\u0dca\u200d\u0dbb\u0dd3",
		"👍🏽\u200d💻 🙂\u200d↔\ufe0f 🧑🏽\u200d❤\ufe0f\u200d💋\u200d🧑🏿 1\ufe0f\u20e3 ❤\ufe0e ☝\ufe0f🏽", tagged("gbeng") + tagged("gbsct") + " " + tagged("gbwls"),
		// Not commands.
		"//comment", "/* c */", "/foo.bar x", "/foo, x", "/nope/bar x", "/-x", "/\u6f22\u5b57", "x /foo", "1\n2\n/foo", "/foo\n1\n2\n3", "/foo" + long + "x", "# a", "@foo", "?",
	}
	changed = map[error][]string{
		launch.ErrUnsupportedTabs:  {"all:\n\tgo build", long + "\t"},
		launch.ErrUnsupportedStart: {"! literal bang probe", "!" + long},
		launch.ErrUnsupportedExit: {"exit", "quit", ":q", ":q!", ":wq", ":wq!", " exit", "\nexit", "\u3000quit", "exit ",
			"/exit", "/quit", "/EXIT", " /exit", "/exit now", "/quit\nnow", "/e", "/ex", "/q", "/qui", strings.Repeat(" ", 796) + "exit"},
		launch.ErrUnsupportedCommand: {"/foo", "/foo bar", "/foo\nbar", "/foo:bar x", "/foo\u3000bar", "/FOO", "/1", "/_x", "/", "/ foo",
			"/clear", "/model", "/compact", "/my-skill now", " /clear", "\n/model opus", "/tmp is full"},
		launch.ErrUnsupportedEnd: {"trailing spaces probe   ", "a\n", "a\u00a0", "path\\", long + "\n", long + "\\",
			strings.Repeat("x", 799) + " ", strings.Repeat("😄", 399) + "x "},
		launch.ErrUnsupportedCharacters: {"e\u0301", "\u212b", "a\u200bb", "a\u200db", "a\u200cb", "a\u00adb", "a\u2060b", "a\u200fb",
			"a\u202eb", "a\u2028b", "a\u3164b", "a\u034fb", "a\U000e0041b", "a\U000e0100b", "a\ufeffb", long + "a\u200bb",
			strings.Repeat("x", 798) + "e\u0301", strings.Repeat("\u0958", 800), strings.Repeat("x", 900) + "a\u200cb",
			// Joiners by other letters, or with nothing to join, and selectors without an emoji.
			strings.Repeat("x", 1001) + " \u05d0\u200c\u05d1", "\u05d0\u200c\u05d1", "\u05d0\u200d\u05d1", "\u0e44\u200c\u0e17", "\u6f22\u200c\u5b57", "\u6f22\u200d\u5b57",
			"x \u200c\u0645", "1\u200d\u0645", "\u0663\u200c\u0663", "\u0645\u200c\u200c\u0645", "\u0645\u200d\ufe0f", "😄\u200c😄", "😄\u200d\u092e", "❤\ufe0e\u200d🔥",
			"1\ufe0f\u20e3\u200d😄", tagged("gbeng") + "\u200d😄", tagged("usca"), "a\ufe0fb", "1\ufe0f", "\u6f22\ufe0f", "❤\ufe0f\ufe0f", long + "a\ufe0fb"},
	}
)

// tagged is the flag emoji spelled with these tag characters.
func tagged(region string) string {
	out := "🏴"
	for _, r := range region {
		out += string(0xE0000 + r)
	}
	return out + "\U000e007f"
}

// emoji is a text of n characters that ends in an emoji's name.
func emoji(n int) string { return strings.Repeat("a", n-7) + " :smile" }

func TestTrimEnd(t *testing.T) {
	a := newRig(t).a
	for _, tc := range []struct {
		text, want string
		err        error
	}{
		{"fix the bug\n", "fix the bug", nil},
		{"fix the bug   ", "fix the bug", nil},
		{"fix the bug\n\n\n\n", "fix the bug", nil},
		{"fix the bug\t", "fix the bug", nil},
		{"fix the bug\u00a0", "fix the bug", nil},
		{"path\\", "path", nil},
		{"  a  \n    b \\ \u00a0\t\\\n", "  a  \n    b", nil},
		{long + "\n", strings.TrimSpace(long), nil},
		{long + "\\", strings.TrimSpace(long), nil},
		{long + "\t", strings.TrimSpace(long), nil},
		{strings.Repeat("😄", 399) + "x ", strings.Repeat("😄", 399) + "x", nil},
		{strings.Repeat("😄", 400) + " ", strings.Repeat("😄", 400) + " ", nil},
		{"1\n2\n3\n4 ", "1\n2\n3\n4 ", nil},
		{"\\", "\\", launch.ErrUnsupportedEnd},
		{" \\ \n", " \\ \n", launch.ErrUnsupportedEnd},
		{"exit\n", "exit", launch.ErrUnsupportedExit},
		{"exit\n\n\n", "exit", launch.ErrUnsupportedExit},
		{"/clear\n", "/clear", launch.ErrUnsupportedCommand},
		{"!ls\n", "!ls", launch.ErrUnsupportedStart},
		{"all:\n\tgo build\n", "all:\n\tgo build", launch.ErrUnsupportedTabs},
	} {
		if got := a.TrimEnd(tc.text); got != tc.want {
			t.Errorf("TrimEnd(%+q) = %+q, want %+q", tc.text, got, tc.want)
		} else if err := a.CheckText(got); !errors.Is(err, tc.err) {
			t.Errorf("CheckText(%+q) = %v, want %v", got, err, tc.err)
		}
	}
}

func TestChangedTextFailsBeforeWriting(t *testing.T) {
	for want, texts := range changed {
		for _, text := range texts {
			r := newRig(t)
			p := &pane{frame: composer("", "x")}
			err := r.a.Submit(context.Background(), r.run, p, text)
			if !errors.Is(err, want) || !errors.Is(err, launch.ErrUnsupportedInput) || len(p.got) != 0 {
				t.Errorf("%+q: err %v, writes %q", text, err, p.got)
			}
			if sent := r.a.lastNote(r.run, "sent"); sent != "" {
				t.Errorf("unexpected send note %q", sent)
			}
		}
	}
	for _, text := range unchanged {
		if err := newRig(t).a.CheckText(text); err != nil {
			t.Errorf("%+q: %v", text, err)
		}
	}
}

func TestOnlyTheSameTextAcknowledges(t *testing.T) {
	fold := func(s string) string {
		return "\n\n<pasted_content id=\"ab\">\n" + s + "\n</pasted_content id=\"ab\">\n"
	}
	for _, c := range []struct {
		wire, stored string
		same         bool
	}{
		{"a", "a", true}, {"\n a", "\n a", true}, {"a  ", "a", false}, {"!a", " !a", false}, {"a\tb", "a    b", false},
		{"\n\n a\nb ", fold("\n\n a\nb "), true}, {"a\nb ", fold("a\nb"), false},
	} {
		r := newRig(t)
		r.a.note(r.run, "sent", c.wire)
		r.said("m1", "user", c.stored)
		if seen := r.observe(""); len(seen.Records) != 1 || (seen.Records[0].Accepts == c.wire) != c.same {
			t.Errorf("%q stored as %q: %+v", c.wire, c.stored, seen.Records)
		}
	}
}

func review(answer string) string {
	return rule + "\n←  ☒ Fruit  ✔ Submit  →\n\nReview your answers\n\n ● Which?\n   → " + answer +
		"\n\n❯ 1. Submit answers\n  2. Cancel\n"
}

func questionRequest() json.RawMessage {
	b, _ := json.Marshal(map[string]any{"id": "q1", "type": "question", "questions": ab["questions"]})
	return b
}

func TestStuckReviewIsRetriedOnceAndStaysRetryable(t *testing.T) {
	r := newRig(t)
	p := &pane{frame: review("A")}
	err := r.a.Respond(context.Background(), r.run, p, questionRequest(),
		launch.Answer{Answers: []launch.Reply{{Selected: []string{"A"}}}})
	if !errors.Is(err, runs.ErrNotSent) || !errors.Is(err, launch.ErrUnconfirmed) || !slices.Equal(p.got, []string{"Enter", "Enter"}) {
		t.Fatal(err, p.got)
	}
	// Submitted without a recorded result: unconfirmed, and nothing more is
	// pressed on the composer that follows.
	p = &pane{frame: review("A"), react: func(p *pane, _ string) { p.frame = composer("", "x") }}
	err = r.a.Respond(context.Background(), r.run, p, questionRequest(),
		launch.Answer{Answers: []launch.Reply{{Selected: []string{"A"}}}})
	if !errors.Is(err, launch.ErrUnconfirmed) || errors.Is(err, runs.ErrNotSent) || !slices.Equal(p.got, []string{"Enter"}) {
		t.Fatal(err, p.got)
	}
}

// The first Enter is dropped with the review left as it was: one more submits it,
// and none follows into the composer.
func TestDroppedConfirmationIsPressedAgain(t *testing.T) {
	r := newRig(t)
	r.use("q1", askTool, ab)
	r.observe("")
	presses := 0
	p := &pane{frame: review("A"), react: func(p *pane, _ string) {
		if presses++; presses == 2 {
			p.frame = composer("", "x")
			r.result("q1", map[string]any{"answers": map[string]string{"Which?": "A"}}, false)
		}
	}}
	err := r.a.Respond(context.Background(), r.run, p, questionRequest(),
		launch.Answer{Answers: []launch.Reply{{Selected: []string{"A"}}}})
	if err != nil || !slices.Equal(p.got, []string{"Enter", "Enter"}) {
		t.Fatal(err, p.got)
	}
}

func TestRefusalsPressNothing(t *testing.T) {
	r := newRig(t)
	previews := json.RawMessage(`{"id":"q1","type":"question","questions":[{"question":"Which?","options":[{"label":"A","preview":"p"},{"label":"B"}]}]}`)
	perm := r.ask("p1", map[string]string{"command": "rm x"})
	for name, tc := range map[string]struct {
		frame   string
		request json.RawMessage
		answer  launch.Answer
		want    error
	}{
		"custom beside previews": {review("A"), previews, launch.Answer{Answers: []launch.Reply{{Text: "mine"}}}, runs.ErrInvalid},
		"choice not offered":     {review("A"), questionRequest(), launch.Answer{Answers: []launch.Reply{{Selected: []string{"Z"}}}}, runs.ErrInvalid},
		"review shows another":   {review("B, too"), questionRequest(), launch.Answer{Answers: []launch.Reply{{Selected: []string{"A"}}}}, launch.ErrUnconfirmed},
		"dialog gone":            {composer("", "x"), perm, launch.Answer{Outcome: "Yes"}, launch.ErrStale},
		"another command":        {permissionScreen("rm y", 0, "Yes", "No"), perm, launch.Answer{Outcome: "Yes"}, launch.ErrStale},
		"outcome not offered":    {permissionScreen("rm x", 0, "Yes", "No"), perm, launch.Answer{Outcome: "Always"}, runs.ErrInvalid},
	} {
		p := &pane{frame: tc.frame}
		err := r.a.Respond(context.Background(), r.run, p, tc.request, tc.answer)
		if !errors.Is(err, tc.want) || !errors.Is(err, runs.ErrNotSent) || len(p.got) != 0 {
			t.Errorf("%s: %v, pressed %q", name, err, p.got)
		}
	}
}

func TestPlanChoices(t *testing.T) {
	r := newRig(t)
	r.use("e1", planTool, map[string]string{"plan": "p"})
	plan := json.RawMessage(`{"id":"e1","type":"plan"}`)
	rows := []string{"Yes, and use auto mode", "Yes, manually approve edits", "Tell Claude what to change"}
	if planChoice(rows) != 1 || planChoice([]string{"Yes, and switch to default (ask each time)", "No"}) != 0 ||
		planChoice([]string{"Yes, and bypass permissions", "No"}) != -1 {
		t.Fatal("plan choice")
	}
	p := &pane{frame: planDialog, react: func(p *pane, key string) {
		p.frame = composer("", "x")
		r.result("e1", "User rejected tool use", true)
	}}
	if err := r.a.Respond(context.Background(), r.run, p, plan, launch.Answer{Outcome: "declined"}); err != nil ||
		!slices.Equal(p.got, []string{"Escape"}) {
		t.Fatal(err, p.got)
	}
}

func TestReplacedPermissionIsNeverConfirmed(t *testing.T) {
	for name, tc := range map[string]struct {
		next     string
		resolved bool
	}{
		// Its command holds the old one, and its cursor is where it is wanted.
		"another command": {"make clean", false},
		// Only the record of p1 tells these two apart.
		"the same command": {"make", true},
	} {
		r := newRig(t)
		perm := r.ask("p1", map[string]string{"command": "make"})
		p := &pane{frame: permissionScreen("make", 1, "Yes", "No"), react: func(p *pane, _ string) {
			p.frame = permissionScreen(tc.next, 0, "Yes", "No")
			r.result("p1", "User rejected tool use", true)
		}}
		if !tc.resolved {
			p.react = func(p *pane, _ string) { p.frame = permissionScreen(tc.next, 0, "Yes", "No") }
		}
		err := r.a.Respond(context.Background(), r.run, p, perm, launch.Answer{Outcome: "Yes"})
		if !errors.Is(err, launch.ErrStale) || !errors.Is(err, runs.ErrNotSent) || !slices.Equal(p.got, []string{"Up"}) {
			t.Errorf("%s: %v, pressed %q", name, err, p.got)
		}
	}
}

func TestRepeatedRequestGetsItsOwnTemporaryID(t *testing.T) {
	r := newRig(t)
	input := map[string]string{"command": "make"}
	dialog := permissionScreen("make", 0, "Yes", "No")
	r.hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": input})
	first := r.observe(dialog).SelectorRequestID
	if again := r.observe(dialog).SelectorRequestID; again != first {
		t.Fatal("a redraw renamed the request:", first, again)
	}
	r.use("p1", "Bash", input)
	r.observe(dialog)
	r.result("p1", "done", false)
	r.observe("")
	r.hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": input})
	second := r.observe(dialog).SelectorRequestID
	if q := r.of(runs.EventRequest); second == "" || second == first || len(q) != 3 || !strings.Contains(q[2], `"id":"`+second+`"`) {
		t.Fatal(first, second, q)
	}
}

func TestOnlyAResultRecordConfirms(t *testing.T) {
	r := newRig(t)
	r.use("other", "Bash", map[string]string{"tool_use_id": "q1"})
	if err := r.a.confirm(r.run, asked{ID: "q1"}, ""); !errors.Is(err, launch.ErrUnconfirmed) {
		t.Fatal(err)
	}
	r.result("q1", "done", false)
	if err := r.a.confirm(r.run, asked{ID: "q1"}, ""); err != nil {
		t.Fatal(err)
	}
}

func TestDroppedPasteNeverSubmitsAFoldedDraft(t *testing.T) {
	r := newRig(t)
	for _, draft := range []string{"[Pasted text #1 +2 lines]", "a\n  b\n  c"} {
		p := &pane{frame: composer(draft, "x")}
		err := r.a.Submit(context.Background(), r.run, p, "a\nb\nc")
		if !errors.Is(err, runs.ErrNotSent) || len(p.got) != 0 {
			t.Fatal(err, p.got)
		}
	}
	// The paste itself is lost: the frame does not change.
	p := &pane{frame: composer("", "x")}
	if err := r.a.Submit(context.Background(), r.run, p, "a\nb\nc"); !errors.Is(err, launch.ErrUnconfirmed) || slices.Contains(p.got, "Enter") {
		t.Fatal(err, p.got)
	}
}

func TestRespondFollowsATemporaryPermission(t *testing.T) {
	input := map[string]string{"command": "make"}
	for name, replaced := range map[string]bool{"replaced": true, "delivered": false} {
		r := newRig(t)
		// An earlier run of the same command is not this request.
		r.use("p0", "Bash", input)
		r.result("p0", "done", false)
		r.hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": input})
		first := r.observe(permissionScreen("make", 1, "Yes", "No")).SelectorRequestID
		if !strings.HasPrefix(first, temporary) {
			t.Fatal(first)
		}
		request := json.RawMessage(r.of(runs.EventRequest)[0])
		p := &pane{frame: permissionScreen("make", 1, "Yes", "No")}
		p.react = func(p *pane, key string) {
			switch {
			case key == "Up" && replaced:
				r.use("p1", "Bash", input)
				r.result("p1", "User rejected tool use", true)
				r.hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": input})
				p.frame = permissionScreen("make", 0, "Yes", "No")
			case key == "Up":
				p.frame = permissionScreen("make", 0, "Yes", "No")
			case key == "Enter":
				p.frame = composer("", "x")
				r.use("p1", "Bash", input)
				r.result("p1", "done", false)
			}
		}
		err := r.a.Respond(context.Background(), r.run, p, request, launch.Answer{Outcome: "Yes"})
		after := r.observe(p.frame)
		r.observe(p.frame)
		resolved := r.of(runs.EventResolved)
		if replaced {
			if !errors.Is(err, launch.ErrStale) || !errors.Is(err, runs.ErrNotSent) || !slices.Equal(p.got, []string{"Up"}) {
				t.Error(name, err, p.got)
			}
			// The second request waits under its own name.
			if after.SelectorRequestID == "" || after.SelectorRequestID == first ||
				strings.Contains(strings.Join(resolved, ""), after.SelectorRequestID) {
				t.Error(name, after.SelectorRequestID, resolved)
			}
			continue
		}
		if err != nil || !slices.Equal(p.got, []string{"Up", "Enter"}) {
			t.Error(name, err, p.got)
		}
		if len(resolved) != 1 || !strings.Contains(resolved[0], `"id":"p1"`) {
			t.Error(name, resolved)
		}
	}
}

// ask has a subagent's call wait on its dialog and returns the request recorded.
func (r *rig) ask(id string, input map[string]string) json.RawMessage {
	r.t.Helper()
	r.hook("PreToolUse", map[string]any{"tool_name": "Bash", "tool_input": input, "tool_use_id": id, "agent_id": "a"})
	r.hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": input, "agent_id": "a"})
	r.observe(permissionScreen(input["command"], 0, "Yes", "No"))
	all := r.of(runs.EventRequest)
	return json.RawMessage(all[len(all)-1])
}

// A refused subagent call keeps no result, so it still waits when the next one
// asks. A late click for it must not reach that one.
func TestStalePermissionBeforeFirstWrite(t *testing.T) {
	for name, next := range map[string]string{"longer": "make clean", "holds it on a line": "cd x\nmake", "identical": "make"} {
		for _, observed := range []bool{true, false} {
			r := newRig(t)
			first := r.ask("p1", map[string]string{"command": "make"})
			input := map[string]string{"command": next}
			r.hook("PreToolUse", map[string]any{"tool_name": "Bash", "tool_input": input, "tool_use_id": "p2", "agent_id": "b"})
			r.hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": input, "agent_id": "b"})
			dialog := permissionScreen(next, 0, "Yes", "No")
			if observed {
				want := "p2"
				if next == "make" {
					want = "" // nothing tells the two apart
				}
				if got := r.observe(dialog).SelectorRequestID; got != want {
					t.Error(name, "owner:", got)
				}
			}
			p := &pane{frame: dialog}
			err := r.a.Respond(context.Background(), r.run, p, first, launch.Answer{Outcome: "Yes"})
			if !errors.Is(err, launch.ErrStale) || !errors.Is(err, runs.ErrNotSent) || len(p.got) != 0 {
				t.Error(name, observed, err, p.got)
			}
		}
	}
}

func TestObservedHookOnlyReplacementIsStale(t *testing.T) {
	input := map[string]string{"command": "make"}
	// Another subagent's request, or the same one's again.
	for _, agent := range []string{"a", "b"} {
		r := newRig(t)
		first := r.ask("p1", input)
		dialog := permissionScreen("make", 0, "Yes", "No")
		r.hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": input, "agent_id": agent})
		for range 2 { // the second after the hook file is gone
			if got := r.observe(dialog).SelectorRequestID; got != "" {
				t.Error(agent, "owner:", got)
			}
		}
		p := &pane{frame: dialog}
		err := r.a.Respond(context.Background(), r.run, p, first, launch.Answer{Outcome: "Yes"})
		if !errors.Is(err, launch.ErrStale) || !errors.Is(err, runs.ErrNotSent) || len(p.got) != 0 {
			t.Error(agent, err, p.got)
		}
		var st state
		if err := json.Unmarshal([]byte(r.cursor), &st); err != nil || len(st.Calls) != 2 || !st.Calls[1].Temporary || !st.Calls[1].Asked {
			t.Error(agent, "the new request is not kept:", r.cursor, err)
		}
	}
}

func TestPermissionHookMatchesItsAgent(t *testing.T) {
	r := newRig(t)
	input := map[string]string{"command": "make"}
	for _, who := range [][2]string{{"p1", "a"}, {"p2", "b"}} {
		id, agent := who[0], who[1]
		r.hook("PreToolUse", map[string]any{"tool_name": "Bash", "tool_input": input, "tool_use_id": id, "agent_id": agent})
	}
	r.hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": input, "agent_id": "b"})
	dialog := permissionScreen("make", 0, "Yes", "No")
	if got := r.observe(dialog).SelectorRequestID; got != "p2" {
		t.Fatal("owner:", got)
	}
	p := &pane{frame: dialog}
	p.react = func(p *pane, _ string) {
		r.hook("PostToolUse", map[string]any{"tool_name": "Bash", "tool_input": input, "tool_use_id": "p2", "agent_id": "b"})
		p.frame = composer("", "")
	}
	request := mustJSON(map[string]any{"id": "p2", "type": "permission", "options": []map[string]string{{"label": "Yes"}, {"label": "No"}}})
	if err := r.a.Respond(context.Background(), r.run, p, request, launch.Answer{Outcome: "Yes"}); err != nil || !slices.Equal(p.got, []string{"Enter"}) {
		t.Fatal(err, p.got)
	}
}

// Dialogs as Claude Code 2.1.337 draws them.
func TestDialogShowsTheWholeInput(t *testing.T) {
	dashes := strings.Repeat("╌", 80)
	dialog := func(title, under, body string) screen {
		return parseScreen(rule + "\n " + title + "\n " + under + "\n\n" + dashes + "\n" + body + "\n" + dashes +
			"\n\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n")
	}
	fetch := dialog("Fetch", "Claude wants to fetch content from example.com", " url: https://example.com/a\n prompt: read")
	create := dialog("Create file", "../../etc/x.txt", "  1 hi")
	read := dialog("Read file", "", " Read(/etc/hosts)")
	lines := dialog("Bash command", "Several lines", " │ python3 -c 1\n │\n │   echo done")
	for i, tc := range []struct {
		s     screen
		input map[string]string
		want  bool
	}{
		{fetch, map[string]string{"url": "https://example.com/a"}, true},
		{fetch, map[string]string{"url": "https://example.com/"}, false},
		{create, map[string]string{"file_path": "/etc/x.txt"}, true},
		{create, map[string]string{"file_path": "/srv/etc/x.txt"}, false},
		{read, map[string]string{"file_path": "/etc/hosts"}, true},
		{read, map[string]string{"file_path": "/etc/host"}, false},
		{lines, map[string]string{"command": "python3 -c 1\n\n  echo done"}, true},
		{lines, map[string]string{"command": "echo done"}, false},
	} {
		if got := shows(tc.s, &call{Input: mustJSON(tc.input)}, "/srv/project"); got != tc.want {
			t.Error(i, got)
		}
	}
}

// A command that differs only in its spacing is another command.
func TestVisiblePermissionMustMatchMeaningfulWhitespace(t *testing.T) {
	for name, tc := range map[string][2]string{
		"inside quotes": {"printf '%s' 'a b'", "printf '%s' 'ab'"},
		"doubled":       {"printf '%s' 'a b'", "printf '%s' 'a  b'"},
		"a later line":  {"cd x\necho 'a b'", "cd x\necho 'ab'"},
		"indentation":   {"if x:\n    y()\nz()", "if x:\n    y()\n    z()"},
	} {
		r := newRig(t)
		first := r.ask("p1", map[string]string{"command": tc[0]})
		dialog := permissionScreen(tc[1], 0, "Yes", "No")
		if got := r.observe(dialog).SelectorRequestID; got != "" {
			t.Error(name, "owner:", got)
		}
		p := &pane{frame: dialog}
		err := r.a.Respond(context.Background(), r.run, p, first, launch.Answer{Outcome: "Yes"})
		if !errors.Is(err, launch.ErrStale) || !errors.Is(err, runs.ErrNotSent) || len(p.got) != 0 {
			t.Error(name, err, p.got)
		}
		// Nor is it the same dialog while a key is on its way.
		a, b := parseScreen(permissionScreen(tc[0], 0, "Yes", "No")), parseScreen(dialog)
		if sameAs(a, 0)(b) {
			t.Error(name, "taken for the same dialog")
		}
	}
}

func TestQuestionResultMustConfirmSubmittedAnswer(t *testing.T) {
	form := rule + "\n ☐ Pick\n\nWhich?\n\n❯ 1. A\n  2. B\n  3. Type something.\n" + rule +
		"\n  4. Chat about this\n\nEnter to select · ↑/↓ to navigate · Esc to cancel\n"
	for name, tc := range map[string]struct {
		result any
		failed bool
		ok     bool
	}{
		"matching":   {map[string]any{"answers": map[string]string{"Which?": "A"}}, false, true},
		"another":    {map[string]any{"answers": map[string]string{"Which?": "B"}}, false, false},
		"empty map":  {map[string]any{"answers": map[string]string{}}, false, false},
		"prose only": {"The user answered A", false, false},
		"tool error": {"Error: boom", true, false},
		"declined":   {rejection, true, false},
	} {
		r := newRig(t)
		r.use("q1", askTool, map[string]any{"questions": []question{{Question: "Which?", Options: []option{{Label: "A"}, {Label: "B"}}}}})
		r.observe(form)
		request := json.RawMessage(r.of(runs.EventRequest)[0])
		p := &pane{frame: form, react: func(p *pane, _ string) {
			r.result("q1", tc.result, tc.failed)
			p.frame = composer("", "x")
		}}
		err := r.a.Respond(context.Background(), r.run, p, request, launch.Answer{Answers: []launch.Reply{{Selected: []string{"A"}}}})
		if tc.ok != (err == nil) || !tc.ok && (!errors.Is(err, launch.ErrUnconfirmed) || errors.Is(err, runs.ErrNotSent)) ||
			!slices.Equal(p.got, []string{"Enter"}) {
			t.Error(name, err, p.got)
		}
		r.observe(p.frame)
		if got := r.of(runs.EventResolved); len(got) != 1 || tc.ok != strings.Contains(got[0], `"answers":`) {
			t.Error(name, got)
		}
	}
}

// The pane drops space ending a line, so these two commands are drawn the same.
func TestReplacementPermissionOwnership(t *testing.T) {
	input := map[string]string{"command": "printf 'a\nb'"}
	other := map[string]string{"command": "printf 'a \nb'"}
	yes := launch.Answer{Outcome: "Yes"}
	replace := func(r *rig) {
		r.hook("PreToolUse", map[string]any{"tool_name": "Bash", "tool_input": other, "tool_use_id": "p2"})
		r.hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": other})
	}
	dialog := permissionScreen(input["command"], 0, "Yes", "No")
	for _, observed := range []bool{false, true} {
		r := newRig(t)
		first := r.ask("p1", input)
		replace(r)
		if observed {
			if got := r.observe(dialog).SelectorRequestID; got != "" {
				t.Error("owner:", got)
			}
		}
		p := &pane{frame: dialog}
		err := r.a.Respond(context.Background(), r.run, p, first, yes)
		if !errors.Is(err, launch.ErrStale) || !errors.Is(err, runs.ErrNotSent) || len(p.got) != 0 {
			t.Error(observed, err, p.got)
		}
	}
	// It replaces the first as the cursor moves.
	for _, observed := range []bool{false, true} {
		r := newRig(t)
		first := r.ask("p1", input)
		p := &pane{frame: permissionScreen(input["command"], 1, "Yes", "No"), react: func(p *pane, _ string) {
			p.frame = dialog
			replace(r)
			if observed {
				r.observe(dialog)
			}
		}}
		err := r.a.Respond(context.Background(), r.run, p, first, yes)
		if !errors.Is(err, launch.ErrStale) || !errors.Is(err, runs.ErrNotSent) || !slices.Equal(p.got, []string{"Up"}) {
			t.Error("moving", observed, err, p.got)
		}
	}
}

// The replacement is recorded before its permission hook arrives, in the
// transcript or, for a subagent, by the hook ahead of the call.
func TestTranscriptFirstPermissionReplacement(t *testing.T) {
	input := map[string]string{"command": "printf 'a\nb'"}
	other := map[string]string{"command": "printf 'a \nb'"}
	dialog := permissionScreen(input["command"], 0, "Yes", "No")
	for _, c := range []struct{ subagent, observed, moving bool }{
		{false, false, false}, {false, false, true}, {false, true, false}, {false, true, true},
		{true, false, false}, {true, false, true}, {true, true, false}, {true, true, true},
	} {
		observed, moving := c.observed, c.moving
		r := newRig(t)
		first := r.ask("p1", input)
		replace := func() {
			if c.subagent {
				r.hook("PreToolUse", map[string]any{"tool_name": "Bash", "tool_input": other, "tool_use_id": "p2", "agent_id": "b"})
			} else {
				r.use("p2", "Bash", other)
			}
			if observed {
				if got := r.observe(dialog).SelectorRequestID; got != "" {
					t.Error("owner:", got)
				}
			}
		}
		p := &pane{frame: dialog}
		var want []string
		if moving {
			want = []string{"Up"}
			p.frame = permissionScreen(input["command"], 1, "Yes", "No")
			p.react = func(p *pane, _ string) {
				p.frame = dialog
				replace()
			}
		} else {
			replace()
		}
		err := r.a.Respond(context.Background(), r.run, p, first, launch.Answer{Outcome: "Yes"})
		if !errors.Is(err, launch.ErrStale) || !errors.Is(err, runs.ErrNotSent) || !slices.Equal(p.got, want) {
			t.Error(c, err, p.got)
		}
	}
}

func TestPlanResultMustConfirmDecision(t *testing.T) {
	for name, tc := range map[string]struct {
		outcome string
		result  any
		failed  bool
		ok      bool
	}{
		"approved":          {"approved", map[string]any{"plan": "p"}, false, true},
		"approval declined": {"approved", rejection, true, false},
		"late error":        {"approved", "Error: it failed late", true, false},
		"declined":          {"declined", rejection, true, true},
		"decline approved":  {"declined", map[string]any{"plan": "p"}, false, false},
		"decline error":     {"declined", "Error: boom", true, false},
	} {
		r := newRig(t)
		r.use("e1", planTool, map[string]string{"plan": "p"})
		r.observe(planDialog)
		p := &pane{frame: planDialog}
		p.react = func(p *pane, key string) {
			if key == "Down" {
				p.frame = strings.Replace(strings.Replace(planDialog, "❯ 1.", "  1.", 1), "  2. Yes", "❯ 2. Yes", 1)
				return
			}
			p.frame = composer("", "x")
			r.result("e1", tc.result, tc.failed)
		}
		err := r.a.Respond(context.Background(), r.run, p, json.RawMessage(`{"id":"e1","type":"plan"}`), launch.Answer{Outcome: tc.outcome})
		if tc.ok != (err == nil) || !tc.ok && (!errors.Is(err, launch.ErrUnconfirmed) || errors.Is(err, runs.ErrNotSent)) {
			t.Error(name, err, p.got)
		}
	}
}

func TestPermissionResultMustMatchTheChoice(t *testing.T) {
	for _, tc := range []struct {
		outcome, result string
		ok              bool
	}{{"Yes", "done", true}, {"Yes", rejection, false}, {"No", rejection, true}, {"No", "done", false}} {
		r := newRig(t)
		perm := r.ask("p1", map[string]string{"command": "make"})
		cursor := 0
		if tc.outcome == "No" {
			cursor = 1
		}
		p := &pane{frame: permissionScreen("make", cursor, "Yes", "No"), react: func(p *pane, _ string) {
			p.frame = composer("", "x")
			r.result("p1", tc.result, tc.result == rejection)
		}}
		err := r.a.Respond(context.Background(), r.run, p, perm, launch.Answer{Outcome: tc.outcome})
		if tc.ok != (err == nil) || !tc.ok && !errors.Is(err, launch.ErrUnconfirmed) {
			t.Error(tc, err, p.got)
		}
	}
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// A call closed without a result confirms nothing that was sent to it.
func TestClosedAfterAnAnswerIsUnconfirmed(t *testing.T) {
	a := &Adapter{}
	for _, outcome := range []string{"closed", "interrupted"} {
		got := string(a.Check(launch.Answer{}, json.RawMessage(`{"id":"q","outcome":"`+outcome+`"}`)))
		if !strings.Contains(got, `"error"`) || strings.Contains(got, `"outcome"`) {
			t.Fatal(got)
		}
	}
	const answered = `{"id":"q","outcome":"answered"}`
	if got := string(a.Check(launch.Answer{}, json.RawMessage(answered))); got != answered {
		t.Fatal(got)
	}
}

// A plan recorded the other way keeps what Claude Code did and says that what
// was sent is unconfirmed.
func TestPlanDecidedOtherwiseThanSent(t *testing.T) {
	a := &Adapter{}
	const declined = `{"id":"p","outcome":"declined"}`
	got := string(a.Check(launch.Answer{Outcome: "approved"}, json.RawMessage(declined)))
	for _, want := range []string{`"outcome":"declined"`, `"differs":true`, "Your approval was not confirmed"} {
		if !strings.Contains(got, want) {
			t.Error(got)
		}
	}
	if got := string(a.Check(launch.Answer{Outcome: "declined"}, json.RawMessage(declined))); got != declined {
		t.Error(got)
	}
}

func TestPlanActionsFollowTheDialog(t *testing.T) {
	for frame, want := range map[string]string{
		planDialog: `"actions":["approved","declined"]`,
		strings.Replace(planDialog, "manually approve edits", "auto-accept edits", 1): `"actions":["declined"]`,
	} {
		r := newRig(t)
		r.use("e1", planTool, map[string]string{"plan": "p"})
		r.observe("")
		if q := r.of(runs.EventRequest); len(q) != 1 || strings.Contains(q[0], "actions") {
			t.Fatalf("offered before the dialog is seen: %q", q)
		}
		r.observe(frame)
		r.observe(frame)
		if q := r.of(runs.EventRequest); len(q) == 0 || !strings.Contains(q[len(q)-1], want) {
			t.Errorf("%q", q)
		}
	}
}

// A failed turn writes no turn_duration, so an idle report has to follow the
// message in whichever order the hooks and the transcript are read.
func TestFailedTurnIsReportedOverAfterItsMessage(t *testing.T) {
	for name, hooksFirst := range map[string]bool{"hooks first": true, "transcript first": false} {
		r := newRig(t)
		lines := func() {
			r.said("m1", "user", "go")
			r.append(map[string]any{"type": "assistant", "uuid": "e1", "isApiErrorMessage": true,
				"message": map[string]any{"content": []any{map[string]any{"type": "text", "text": "API Error"}}}})
		}
		hooks := func() {
			r.hook("UserPromptSubmit", map[string]any{})
			r.hook("StopFailure", map[string]any{"error": "refused"})
		}
		first, second := lines, hooks
		if hooksFirst {
			first, second = hooks, lines
		}
		first()
		r.observe("")
		second()
		// The cursor carries what is still awaited across a restart.
		r.a = New(r.a.opts)
		r.observe("")
		message, idle := -1, -1
		for i, e := range r.events {
			switch {
			case e.SourceKey == "message:m1":
				message = i
			case e.Kind == runs.EventStatus && strings.Contains(string(e.Payload), `"idle"`):
				idle = i
			}
		}
		if message < 0 || idle < message {
			t.Errorf("%s: message at %d, idle at %d: %+v", name, message, idle, r.events)
		}
	}
}
