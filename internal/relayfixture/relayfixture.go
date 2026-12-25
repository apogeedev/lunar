// Package relayfixture is a scripted runtime for testing the relay: a real
// program in a real pane that never talks to a provider. It is modeled on the
// fixture runtimes of cmd/lunar. Only tests and the relay's fixture build
// (-tags fixture) import it.
//
// The model of a run chooses how it starts: "slow" shows nothing for two
// seconds, "blocked" never gets to a composer, "noack" never records what it is
// sent, "fail" cannot be started, "trust" first asks whether to trust its folder,
// with No highlighted, and anything else is ready at once.
//
// Words in a message script the turn it starts:
//
//	fixture:count=N   stream N deltas (3 by default)
//	fixture:every=D   one every D, a Go duration (20ms by default)
//	fixture:exit=C    exit with status C after the turn
//	fixture:exit-file=PATH  when exiting, wait for this file at the end of the turn
//	fixture:stay      from then on ignore a hangup, so that the process
//	                  outlives its pane until the turn is over
//	fixture:ask=KIND  before the deltas ask a question, or for a permission, a
//	                  selection or a plan (a key of Requests), and wait
//	fixture:sh=PATH   start the shell script PATH beside the turn, as a command
//	                  of the agent
//
// A turn records the message, the status "working", each delta "tick <i>\n" as
// it is made, the whole reply, and the status "idle". Escape ends it early.
//
// Two signals change what an agent that waits for a decision shows. SIGUSR1 puts
// another dialog of the same kind in its place, and SIGUSR2 a screen that the
// adapter does not know, until the next one. A key pressed on that screen is
// recorded as the notice "stray input".
package relayfixture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

const (
	recordEnv = "LUNAR_RELAY_FIXTURE_RECORD"
	modelEnv  = "LUNAR_RELAY_FIXTURE_MODEL"
	// AgentArg is an argument of every scripted agent, to find them by. The next
	// one is the path of its record.
	AgentArg = "lunar-relay-fixture-agent"
)

// Adapters gives the scripted runtime under its own name and under those of the
// runtimes it stands in for. It keeps its records in dir.
func Adapters(dir string) map[string]launch.Adapter {
	a := adapter{filepath.Join(dir, "fixture")}
	return map[string]launch.Adapter{"fixture": a, "claude": a, "codex": a, "opencode": a}
}

// CheckRoot checks that root can hold a disposable relay: a directory directly in
// /tmp that belongs to the user uid and is open to nobody else. It is created
// when absent.
func CheckRoot(root string, uid int) error {
	if filepath.Dir(root) != "/tmp" || filepath.Clean(root) != root {
		return errors.New("a fixture relay needs a test root directly in /tmp")
	}
	if err := os.Mkdir(root, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	fi, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 || int(st.Uid) != uid {
		return errors.New("is not a directory private to this user")
	}
	return nil
}

type adapter struct{ dir string }

func (a adapter) record(run runs.Run) string { return filepath.Join(a.dir, run.ID+".jsonl") }

func (a adapter) Command(_ context.Context, s launch.Start) (runs.Command, error) {
	if s.Run.Model == "fail" {
		return runs.Command{}, errors.New("fixture: told to fail")
	}
	if err := os.MkdirAll(a.dir, 0o700); err != nil {
		return runs.Command{}, err
	}
	self, err := os.Executable()
	return runs.Command{Argv: []string{self, AgentArg, a.record(s.Run), s.Run.Mode},
		Env: []string{recordEnv + "=" + a.record(s.Run), modelEnv + "=" + s.Run.Model}}, err
}

func (adapter) FirstTurn(_, prompt string) string { return prompt }

// CheckText refuses what cmd/lunar's fixture does.
func (adapter) CheckText(text string) error {
	if strings.Contains(text, "<pasted_content") {
		return fmt.Errorf("fixture: %w", launch.ErrUnsupportedInput)
	}
	return nil
}

// entry is a line of the agent's own record.
type entry struct {
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
	Accepts string          `json:"accepts,omitempty"`
}

func (a adapter) Observe(_ context.Context, run runs.Run, frame, cursor string) (launch.Observation, error) {
	seen := launch.Observation{Phase: launch.Booting, Cursor: cursor}
	switch first, _, _ := strings.Cut(frame, "\n"); {
	case strings.HasPrefix(first, "BLOCKED"):
		seen.Blocked = "The fixture waits for a choice in its terminal."
	case strings.HasPrefix(first, "COMPOSER"):
		seen.Phase, seen.RuntimeSession = launch.Composer, "fixture-"+run.ID
	case strings.HasPrefix(first, "SELECTOR "):
		seen.Phase, seen.SelectorRequestID = launch.Selector, strings.Fields(first)[1]
	case strings.HasPrefix(first, "TRUST "):
		var marked string
		for row := range strings.SplitSeq(frame, "\n") {
			if strings.HasPrefix(row, "> ") {
				marked = row
			}
		}
		seen.Phase = launch.Trust
		seen.Trust = &launch.TrustPrompt{Dir: strings.TrimRight(strings.TrimPrefix(first, "TRUST "), " \r"), Highlighted: marked,
			Text: strings.Replace(frame, "> ", "  ", 1), Selected: strings.HasPrefix(marked, "> Yes"),
			Move: []string{"Down"}, Confirm: []string{"Enter"}}
	}
	data, err := os.ReadFile(a.record(run))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return seen, err
	}
	done, _ := strconv.Atoi(cursor)
	lines := strings.SplitAfter(string(data), "\n")
	for ; done < len(lines)-1; done++ {
		var e entry
		if err := json.Unmarshal([]byte(lines[done]), &e); err != nil {
			return seen, err
		}
		seen.Records = append(seen.Records,
			launch.Record{SourceKey: "line" + strconv.Itoa(done), Kind: e.Kind, Payload: e.Payload, Accepts: e.Accepts})
	}
	seen.Cursor = strconv.Itoa(done)
	return seen, nil
}

func (adapter) Submit(ctx context.Context, _ runs.Run, term launch.Terminal, text string) error {
	if err := term.Paste(ctx, text); err != nil {
		return err
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		frame, err := term.Frame(ctx)
		if err != nil {
			return fmt.Errorf("fixture: read composer: %v", err)
		}
		if strings.HasPrefix(frame, "COMPOSER holding") {
			return term.Keys(ctx, "Enter")
		}
	}
	return errors.New("fixture: composer never held the text")
}

func (adapter) Interrupt(ctx context.Context, _ runs.Run, term launch.Terminal) error {
	return term.Keys(ctx, "Escape")
}

// Requests are what fixture:ask can ask, without their IDs.
var Requests = map[string]map[string]any{
	"question": {"type": "question", "questions": []any{
		map[string]any{"header": "Color", "question": "Which color?", "options": []any{
			map[string]any{"label": "Red", "description": "Like a rose"}, map[string]any{"label": "Blue"}}},
		map[string]any{"header": "Sizes", "question": "Which sizes?", "multiSelect": true, "options": []any{
			map[string]any{"label": "Small"}, map[string]any{"label": "Large"}}}}},
	"permission": {"type": "permission", "title": "Run a command?", "command": "make test",
		"options": []any{map[string]any{"id": "once", "label": "Allow once"}, map[string]any{"id": "reject", "label": "Reject"}}},
	"selection": {"type": "selection", "title": "Pick a branch",
		"options": []any{map[string]any{"id": "main", "label": "main"}, map[string]any{"id": "next", "label": "next"}}},
	"plan": {"type": "plan", "title": "Ready to go?", "plan": "1. Read\n2. Write",
		"options": []any{map[string]any{"id": "approved", "label": "Approve"}, map[string]any{"id": "declined", "label": "Decline"}}},
}

// Respond pastes the answer, as JSON, into the dialog of its request.
func (adapter) Respond(ctx context.Context, _ runs.Run, term launch.Terminal, request json.RawMessage, a launch.Answer) error {
	var asked struct {
		ID        string
		Questions []struct{ Options []struct{ Label string } }
		Options   []struct{ ID string }
	}
	if err := json.Unmarshal(request, &asked); err != nil {
		return errors.Join(err, runs.ErrNotSent)
	}
	frame, err := term.Frame(ctx)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(frame, "SELECTOR "+asked.ID+" ") {
		return errors.Join(launch.ErrStale, runs.ErrNotSent)
	}
	valid := len(a.Answers) == len(asked.Questions)
	for i := 0; valid && i < len(a.Answers); i++ {
		for _, label := range a.Answers[i].Selected {
			valid = valid && slices.ContainsFunc(asked.Questions[i].Options, func(o struct{ Label string }) bool { return o.Label == label })
		}
		valid = valid && (len(a.Answers[i].Selected) > 0 || a.Answers[i].Text != "")
	}
	if len(asked.Questions) == 0 {
		valid = slices.ContainsFunc(asked.Options, func(o struct{ ID string }) bool { return o.ID == a.Outcome })
	}
	if !valid {
		return fmt.Errorf("fixture: %w", errors.Join(runs.ErrInvalid, runs.ErrNotSent))
	}
	text, err := json.Marshal(a)
	if err != nil {
		return errors.Join(err, runs.ErrNotSent)
	}
	if err := term.Paste(ctx, string(text)); err != nil {
		return err
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		frame, err := term.Frame(ctx)
		if err == nil && strings.HasPrefix(frame, "SELECTOR "+asked.ID+" holding") {
			err = term.Keys(ctx, "Enter")
			if err == nil {
				return nil
			}
		}
		if err != nil {
			return fmt.Errorf("fixture: answer: %v", err)
		}
	}
	return errors.New("fixture: the dialog never held the answer")
}

func (adapter) End(context.Context, runs.Run) error { return nil }

// RunIfAgent is the agent, and does not return, in a process an adapter's
// Command describes. Elsewhere it does nothing. Call it first in main.
func RunIfAgent() {
	record := os.Getenv(recordEnv)
	if record == "" || len(os.Args) < 2 || os.Args[1] != AgentArg {
		return
	}
	a := &agent{path: record, model: os.Getenv(modelEnv)}
	os.Exit(a.run())
}

type agent struct {
	path, model string
	pending     string // input not yet understood
	draft       string
	shown       string
	turns       int
	turn        *turn

	cwd      string
	trusting bool // at the folder trust dialog
	yes      bool // which has Yes highlighted
	dialogs  int  // counts dialogs, so that each has a text of its own
	asking   string
	hidden   bool // behind an unknown screen
	left     bool // the user did not trust the folder
}

// turn is a reply being generated.
type turn struct {
	id          string
	left, made  int
	every       time.Duration
	text        strings.Builder
	exit, stays bool
	status      int
	ask         string // the kind of request to make first
	exitFile    string
}

func (a *agent) run() int {
	stty := exec.Command("stty", "-icanon", "-echo", "-icrnl", "-isig", "-ixon", "min", "1")
	stty.Stdin = os.Stdin
	if err := stty.Run(); err != nil {
		fmt.Println("fixture: no terminal:", err)
		return 1
	}
	fmt.Print("\x1b[?2004h")
	if a.model == "slow" {
		time.Sleep(2 * time.Second)
	}
	a.cwd, _ = os.Getwd()
	a.trusting = a.model == "trust"
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGUSR1, syscall.SIGUSR2)
	input := make(chan string)
	go func() {
		defer close(input)
		buf := make([]byte, 1<<16)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				input <- string(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	for {
		a.show()
		var next <-chan time.Time
		if a.turn != nil && a.asking == "" {
			next = time.After(a.turn.every)
		}
		select {
		case text, ok := <-input:
			if !ok {
				if a.turn == nil || !a.turn.stays {
					return 0
				}
				input = nil // the pane is gone; finish the turn without it
				continue
			}
			if a.read(text); a.left {
				return 0
			}
		case sig := <-signals:
			if !a.trusting && a.asking == "" {
				continue
			}
			if a.hidden = sig == syscall.SIGUSR2; a.hidden {
				continue
			}
			a.dialogs++
			if a.asking != "" {
				a.write(runs.EventResolved, map[string]any{"id": a.asking, "error": "withdrawn"}, "")
				a.request()
			}
		case <-next:
			if t := a.turn; t.exit && t.left == 0 && t.exitFile != "" {
				if _, err := os.Stat(t.exitFile); errors.Is(err, os.ErrNotExist) {
					continue
				}
			}
			if a.step() {
				continue
			}
			t := a.turn
			a.turn = nil
			if t.exit {
				return t.status
			}
			if input == nil {
				return 0
			}
		}
	}
}

func (a *agent) show() {
	frame := "COMPOSER"
	switch {
	case a.model == "blocked":
		frame = "BLOCKED"
	case a.hidden:
		frame = "SOMETHING ELSE"
	case a.trusting:
		mark := []string{"> ", "  "}
		if a.yes {
			mark = []string{"  ", "> "}
		}
		frame = fmt.Sprintf("TRUST %s\r\nDialog %d\r\n%sNo\r\n%sYes", a.cwd, a.dialogs, mark[0], mark[1])
	case a.asking != "" && a.draft != "":
		frame = "SELECTOR " + a.asking + " holding"
	case a.asking != "":
		frame = "SELECTOR " + a.asking + " waiting"
	case a.draft != "":
		frame = "COMPOSER holding"
	}
	if frame != a.shown {
		fmt.Print("\x1b[2J\x1b[H" + frame)
		a.shown = frame
	}
}

func (a *agent) read(text string) {
	a.pending += text
	for a.pending != "" {
		switch {
		case a.hidden:
			a.pending = ""
			a.write("notice", map[string]any{"text": "stray input"}, "")
		case strings.HasPrefix(a.pending, "\x1b[200~"):
			text, rest, ok := strings.Cut(a.pending[6:], "\x1b[201~")
			if !ok {
				return // the rest of the paste is still coming
			}
			a.draft, a.pending = strings.ReplaceAll(a.draft+text, "\r", "\n"), rest
		case strings.HasPrefix(a.pending, "\x1b[B"):
			a.pending, a.yes = a.pending[3:], true
		case a.pending[0] == '\r' && a.trusting:
			a.pending, a.trusting, a.left = a.pending[1:], false, !a.yes
		case a.pending[0] == '\r' && a.asking != "":
			a.pending = a.pending[1:]
			var answer launch.Answer
			if err := json.Unmarshal([]byte(a.draft), &answer); err != nil {
				continue
			}
			a.write(runs.EventResolved, map[string]any{"id": a.asking, "outcome": answer.Outcome, "answers": answer.Answers}, "")
			a.asking, a.draft = "", ""
		case a.pending[0] == '\r':
			a.pending = a.pending[1:]
			if a.draft != "" && a.model != "noack" {
				a.start(a.draft)
			}
			a.draft = ""
		case a.pending == "\x1b":
			a.pending = ""
			if a.asking != "" {
				a.write(runs.EventResolved, map[string]any{"id": a.asking, "error": "interrupted"}, "")
				a.asking = ""
			}
			if a.turn != nil {
				a.turn = nil
				a.write(runs.EventStatus, map[string]any{"state": "idle"}, "")
			}
		default:
			a.pending = a.pending[1:]
		}
	}
}

func (a *agent) start(text string) {
	a.turns++
	t := &turn{id: "reply" + strconv.Itoa(a.turns), left: 3, every: 20 * time.Millisecond}
	for _, word := range strings.Fields(text) {
		name, value, _ := strings.Cut(strings.TrimPrefix(word, "fixture:"), "=")
		switch {
		case !strings.HasPrefix(word, "fixture:"):
		case name == "count":
			t.left, _ = strconv.Atoi(value)
		case name == "every":
			t.every, _ = time.ParseDuration(value)
		case name == "exit":
			t.exit = true
			t.status, _ = strconv.Atoi(value)
		case name == "exit-file":
			t.exitFile = value
		case name == "ask":
			t.ask = value
		case name == "sh":
			cmd := exec.Command("/bin/sh", value)
			if err := cmd.Start(); err != nil {
				panic(err)
			}
			go cmd.Wait()
		case name == "stay":
			t.stays = true
			signal.Ignore(syscall.SIGHUP)
		}
	}
	a.write("message", map[string]any{"id": "turn" + strconv.Itoa(a.turns), "role": "user", "text": text}, text)
	a.write(runs.EventStatus, map[string]any{"state": "working"}, "")
	a.turn = t
	if t.ask != "" {
		a.request()
	}
}

// request asks what the turn was told to, under an ID of its own.
func (a *agent) request() {
	a.dialogs++
	a.asking = "ask" + strconv.Itoa(a.dialogs)
	payload := maps.Clone(Requests[a.turn.ask])
	payload["id"] = a.asking
	a.write(runs.EventRequest, payload, "")
}

// step makes the next piece of the reply, or ends it and reports false.
func (a *agent) step() bool {
	t := a.turn
	if t.left > 0 {
		t.left--
		t.made++
		delta := fmt.Sprintf("tick %d\n", t.made)
		t.text.WriteString(delta)
		a.write("message", map[string]any{"id": t.id, "role": "assistant", "delta": delta}, "")
		return true
	}
	a.write("message", map[string]any{"id": t.id, "role": "assistant", "text": t.text.String()}, "")
	a.write(runs.EventStatus, map[string]any{"state": "idle"}, "")
	return false
}

func (a *agent) write(kind string, payload any, accepts string) {
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	line, err := json.Marshal(entry{Kind: kind, Payload: raw, Accepts: accepts})
	if err != nil {
		panic(err)
	}
	f, err := os.OpenFile(a.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		panic(err)
	}
}
