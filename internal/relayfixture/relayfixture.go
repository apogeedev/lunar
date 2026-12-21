// Package relayfixture is a scripted runtime for testing the relay: a real
// program in a real pane that never talks to a provider. It is modeled on the
// fixture runtimes of cmd/lunar. Only tests and the relay's fixture build
// (-tags fixture) import it.
//
// The model of a run chooses how it starts: "slow" shows nothing for two
// seconds, "blocked" never gets to a composer, "noack" never records what it is
// sent, "fail" cannot be started, and anything else is ready at once.
//
// Words in a message script the turn it starts:
//
//	fixture:count=N   stream N deltas (3 by default)
//	fixture:every=D   one every D, a Go duration (20ms by default)
//	fixture:exit=C    exit with status C after the turn
//	fixture:stay      from then on ignore a hangup, so that the process
//	                  outlives its pane until the turn is over
//	fixture:sh=PATH   start the shell script PATH beside the turn, as a command
//	                  of the agent
//
// A turn records the message, the status "working", each delta "tick <i>\n" as
// it is made, the whole reply, and the status "idle".
package relayfixture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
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

func (adapter) Respond(context.Context, runs.Run, launch.Terminal, json.RawMessage, launch.Answer) error {
	return fmt.Errorf("fixture takes no decisions: %w", runs.ErrNotSent)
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
}

// turn is a reply being generated.
type turn struct {
	id          string
	left, made  int
	every       time.Duration
	text        strings.Builder
	exit, stays bool
	status      int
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
		if a.turn != nil {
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
			a.read(text)
		case <-next:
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
		case strings.HasPrefix(a.pending, "\x1b[200~"):
			text, rest, ok := strings.Cut(a.pending[6:], "\x1b[201~")
			if !ok {
				return // the rest of the paste is still coming
			}
			a.draft, a.pending = strings.ReplaceAll(a.draft+text, "\r", "\n"), rest
		case a.pending[0] == '\r':
			a.pending = a.pending[1:]
			if a.draft != "" && a.model != "noack" {
				a.start(a.draft)
			}
			a.draft = ""
		case a.pending == "\x1b":
			a.pending = ""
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
