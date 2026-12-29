package launch

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/apogeedev/lunar/internal/runs"
)

// The test binary doubles as a scripted agent CLI: a real program in a real
// pane, with a trust dialog, a composer and its own structured record. It never
// talks to a provider.
//
// Files in its directory: "scenario" chooses the start, "screen" lets a test
// replace what is shown, "record" is the structured record and "input" logs
// every key and paste received.

const fakeEnv = "LUNAR_FAKE_AGENT"

func TestMain(m *testing.M) {
	if dir := os.Getenv(fakeEnv); dir != "" {
		fakeAgent(dir)
		return
	}
	os.Exit(m.Run())
}

func read(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

func appendLine(path string, v any) {
	b, _ := json.Marshal(v)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	f.Write(append(b, '\n'))
}

type fakeRecord struct {
	Key     string          `json:"key"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
	Accepts string          `json:"accepts,omitempty"`
	Trimmed bool            `json:"trimmed,omitempty"`
}

func record(dir, kind string, payload any, accepts string) {
	b, _ := json.Marshal(payload)
	appendLine(filepath.Join(dir, "record"),
		fakeRecord{Key: strconv.FormatInt(time.Now().UnixNano(), 36), Kind: kind, Payload: b, Accepts: accepts})
}

func fakeAgent(dir string) {
	stty := exec.Command("stty", "-icanon", "-echo", "-icrnl", "-isig", "-ixon", "min", "1")
	stty.Stdin = os.Stdin
	if err := stty.Run(); err != nil {
		panic(err)
	}
	scenario := read(filepath.Join(dir, "scenario"))
	if strings.Contains(scenario, "bdd") {
		out, err := exec.Command("/bin/sh", "-c", `bdd prime && bdd show "$LUNAR_CARD"`).CombinedOutput()
		os.WriteFile(filepath.Join(dir, "bdd"), fmt.Appendf(out, "\nerr=%v\n", err), 0o600)
	}
	cwd, _ := os.Getwd()
	screen, selected := "composer", 0
	if strings.HasPrefix(scenario, "trust") {
		screen = "trust"
		if strings.HasPrefix(scenario, "trust-yes") {
			selected = 1
		}
	}
	input := make(chan []byte)
	go func() {
		buf := make([]byte, 1<<16)
		for {
			n, err := os.Stdin.Read(buf)
			if err != nil {
				os.Exit(0)
			}
			input <- append([]byte(nil), buf[:n]...)
		}
	}()
	fmt.Print("\x1b[?2004h")
	shown, pending, draft := "", "", ""
	for {
		if v := read(filepath.Join(dir, "screen")); v != "" {
			screen = v
			os.Remove(filepath.Join(dir, "screen"))
		}
		var frame string
		switch {
		case screen == "composer":
			frame = "COMPOSER"
		case screen == "trust" || strings.HasPrefix(screen, "trust:"):
			asked := cwd
			if _, other, ok := strings.Cut(screen, ":"); ok {
				asked = other
			}
			mark := []string{"  ", "  "}
			mark[selected] = "> "
			frame = "TRUST " + asked + "\r\n" + mark[0] + "No\r\n" + mark[1] + "Yes"
		case strings.HasPrefix(screen, "raw:"):
			frame = strings.TrimPrefix(screen, "raw:")
		case strings.HasPrefix(screen, "selector:"):
			frame = "SELECTOR\r\n" + strings.TrimPrefix(screen, "selector:")
		default:
			frame = strings.ToUpper(screen)
		}
		if frame != shown {
			fmt.Print("\x1b[2J\x1b[H" + frame)
			shown = frame
		}
		select {
		case b := <-input:
			pending += string(b)
		case <-time.After(10 * time.Millisecond):
			continue
		}
		for pending != "" {
			var event string
			switch {
			case strings.HasPrefix(pending, "\x1b[200~"):
				text, rest, ok := strings.Cut(pending[6:], "\x1b[201~")
				if !ok {
					goto more
				}
				draft, pending = draft+text, rest
				appendLine(filepath.Join(dir, "input"), "paste:"+text)
				continue
			case strings.HasPrefix(pending, "\x1b[A"):
				event, pending, selected = "Up", pending[3:], 0
			case strings.HasPrefix(pending, "\x1b[B"):
				event, pending, selected = "Down", pending[3:], 1
			case pending[0] == '\x1b':
				event, pending = "Escape", pending[1:]
				record(dir, runs.EventStatus, map[string]string{"state": "idle"}, "")
			case pending[0] == '\r':
				event, pending = "Enter", pending[1:]
				if screen == "trust" && selected == 1 {
					screen = "composer"
				} else if screen == "trust" {
					os.Exit(1)
				} else if screen == "composer" && draft != "" {
					switch {
					case strings.Contains(scenario, "exit-on-submit"):
						os.Exit(1)
					case !strings.Contains(scenario, "noack"):
						record(dir, "message", map[string]string{"id": strconv.FormatInt(time.Now().UnixNano(), 36), "role": "user", "text": draft}, draft)
						record(dir, runs.EventStatus, map[string]string{"state": "working"}, "")
					}
					draft = ""
				}
			default:
				event, pending = "other:"+pending, ""
			}
			appendLine(filepath.Join(dir, "input"), event)
		}
	more:
	}
}

// fakeAdapter drives fakeAgent.
type fakeAdapter struct {
	dir        string
	trimEnding bool
	// fail makes Command fail; respond is what Respond returns.
	fail, respond error
	// gate, if set, runs once, in the first call of the method gateAt names.
	gateAt    string
	gateSkip  int
	gate      func()
	ended     int
	responses int
	driven    int
	starts    []Start
	// submitted is the runtime session each Submit was given.
	submitted []string
}

func (a *fakeAdapter) Command(_ context.Context, s Start) (runs.Command, error) {
	a.pause("command")
	a.starts = append(a.starts, s)
	self, err := os.Executable()
	if a.fail != nil {
		err = a.fail
	}
	return runs.Command{Argv: []string{self}, Env: []string{fakeEnv + "=" + a.dir, "LUNAR_CARD=" + s.Run.CardID}}, err
}

func (a *fakeAdapter) pause(at string) {
	if gate := a.gate; gate != nil && a.gateAt == at {
		if a.gateSkip > 0 {
			a.gateSkip--
			return
		}
		a.gate = nil
		gate()
	}
}

func (a *fakeAdapter) Drive(context.Context, runs.Run) error {
	a.driven++
	return nil
}

func (a *fakeAdapter) FirstTurn(system, prompt string) string {
	a.pause("first turn")
	return system + "\n\n" + prompt
}

func (a *fakeAdapter) Observe(_ context.Context, _ runs.Run, frame, cursor string) (Observation, error) {
	a.pause("observe")
	seen := Observation{Phase: Booting, Cursor: cursor, RuntimeSession: read(filepath.Join(a.dir, "session"))}
	switch first, _, _ := strings.Cut(frame, "\n"); {
	case strings.Contains(frame, "Trust this folder?"):
		seen.Phase = Selector
	case first == "COMPOSER":
		seen.Phase = Composer
	case first == "OFF":
		seen.Phase = Composer
		_, seen.OffScreen, _ = strings.Cut(frame, "\n")
		seen.OffScreen = strings.TrimSpace(seen.OffScreen)
	case first == "SELECTOR":
		seen.Phase = Selector
		_, body, _ := strings.Cut(frame, "\n")
		seen.SelectorRequestID, _, _ = strings.Cut(body, "\n")
	case strings.HasPrefix(first, "TRUST "):
		seen.Phase = Trust
		var marked string
		for _, row := range strings.Split(frame, "\n") {
			if strings.HasPrefix(row, "> ") {
				marked = row
			}
		}
		// A dialog highlighted by styling alone is read from the scenario's
		// own knowledge, as a careless adapter might.
		styled := read(filepath.Join(a.dir, "styled"))
		if styled != "" {
			marked = "  " + styled
		}
		seen.Trust = &TrustPrompt{Highlighted: marked, Dir: strings.TrimPrefix(first, "TRUST "), Selected: strings.Contains(frame, "> Yes") || styled == "Yes",
			Text: strings.Replace(frame, "> ", "  ", 1),
			Move: []string{"Down"}, Confirm: []string{"Enter"}}
	}
	all := read(filepath.Join(a.dir, "record"))
	from, _ := strconv.Atoi(cursor)
	for line := range strings.Lines(all[from:]) {
		var r fakeRecord
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			return seen, err
		}
		seen.Records = append(seen.Records, Record{SourceKey: r.Key, Kind: r.Kind, Payload: r.Payload, Accepts: r.Accepts, Trimmed: r.Trimmed})
	}
	seen.Cursor = strconv.Itoa(len(all))
	return seen, nil
}

func (a *fakeAdapter) TrimEnd(text string) string {
	if !a.trimEnding {
		return text
	}
	return strings.TrimRightFunc(text, func(r rune) bool {
		return r == '\\' || unicode.IsSpace(r)
	})
}

func (a *fakeAdapter) CheckText(text string) error {
	if strings.Contains(text, "TABS") {
		return ErrUnsupportedTabs
	}
	if a.TrimEnd(text) != text {
		return ErrUnsupportedEnd
	}
	return nil
}

func (a *fakeAdapter) Submit(ctx context.Context, run runs.Run, term Terminal, text string) error {
	a.submitted = append(a.submitted, run.RuntimeSession)
	if err := term.Paste(ctx, text); err != nil {
		return err
	}
	frame, err := term.Frame(ctx)
	if err != nil || !strings.HasPrefix(frame, "COMPOSER") {
		return fmt.Errorf("pasted into %q: %v", frame, err)
	}
	if err := term.Keys(ctx, "Enter"); err != nil {
		return fmt.Errorf("pasted but not submitted: %v", err)
	}
	return nil
}

func (a *fakeAdapter) Interrupt(ctx context.Context, _ runs.Run, term Terminal) error {
	return term.Keys(ctx, "Escape")
}

func (a *fakeAdapter) Respond(context.Context, runs.Run, Terminal, json.RawMessage, Answer) error {
	a.responses++
	return a.respond
}

func (a *fakeAdapter) End(context.Context, runs.Run) error { a.ended++; return nil }
