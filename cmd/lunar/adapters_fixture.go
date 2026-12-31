//go:build fixture

// Fixture runtimes for the browser checks of the launcher (qa/smoke/launcher.mjs).
// Built only with -tags fixture. The executable doubles as a scripted agent in a
// real pane, which never talks to a provider.
//
// Files under the data root: "fixture.<runtime>" chooses how that runtime
// starts: "trust", "fail", "noack", "blocked", or anything else for a ready composer. A prompt
// containing "<pasted_content" is refused as one that cannot be sent unchanged.
// "fixture.title" holds the title made for the next bug reports, once it exists.
// "fixture-runs/<run>.jsonl" logs each turn the run received.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

const fixtureEnv = "LUNAR_FIXTURE_RECORD"

func init() {
	if record := os.Getenv(fixtureEnv); record != "" {
		fixtureAgent(record, os.Getenv("LUNAR_FIXTURE_SCENARIO"))
		os.Exit(0)
	}
}

func runtimeAdapters(root string) map[string]launch.Adapter {
	a := fixtureAdapter{root}
	return map[string]launch.Adapter{"claude": a, "codex": a, "opencode": a}
}

// titleMaker waits for the scripted title.
func titleMaker(root string, _ backendFactory) makeTitle {
	return func(ctx context.Context, _ board.SummaryTarget, _ string) (string, error) {
		for {
			if title, err := os.ReadFile(filepath.Join(root, "fixture.title")); err == nil {
				return string(title), nil
			}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
}

type fixtureAdapter struct{ root string }

func (a fixtureAdapter) record(run runs.Run) string {
	return filepath.Join(a.root, "fixture-runs", run.ID+".jsonl")
}

func (a fixtureAdapter) Command(_ context.Context, s launch.Start) (runs.Command, error) {
	scenario, _ := os.ReadFile(filepath.Join(a.root, "fixture."+s.Run.Runtime))
	if strings.TrimSpace(string(scenario)) == "fail" {
		return runs.Command{}, errors.New("fixture: told to fail")
	}
	if err := os.MkdirAll(filepath.Dir(a.record(s.Run)), 0o700); err != nil {
		return runs.Command{}, err
	}
	self, err := os.Executable()
	return runs.Command{Argv: []string{self}, Env: []string{
		fixtureEnv + "=" + a.record(s.Run), "LUNAR_FIXTURE_SCENARIO=" + strings.TrimSpace(string(scenario))}}, err
}

func (fixtureAdapter) FirstTurn(_, prompt string) string { return prompt }

func (a fixtureAdapter) Observe(_ context.Context, run runs.Run, frame, cursor string) (launch.Observation, error) {
	seen := launch.Observation{Phase: launch.Booting, Cursor: cursor}
	first, _, _ := strings.Cut(frame, "\n")
	first = strings.TrimRight(first, " \r")
	switch {
	case first == "BLOCKED":
		seen.Blocked = "The fixture waits for a choice in its terminal."
	case strings.HasPrefix(first, "COMPOSER"):
		seen.Phase = launch.Composer
	case strings.HasPrefix(first, "TRUST "):
		seen.Phase = launch.Trust
		var marked string
		for _, row := range strings.Split(frame, "\n") {
			if strings.HasPrefix(row, "> ") {
				marked = row
			}
		}
		seen.Trust = &launch.TrustPrompt{Dir: strings.TrimPrefix(first, "TRUST "), Highlighted: marked,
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
		var text string
		if err := json.Unmarshal([]byte(lines[done]), &text); err != nil {
			return seen, err
		}
		key := strconv.Itoa(done)
		message, _ := json.Marshal(map[string]string{"id": "turn" + key, "role": "user", "text": text})
		seen.Records = append(seen.Records,
			launch.Record{SourceKey: "turn" + key, Kind: "message", Payload: message, Accepts: text},
			launch.Record{SourceKey: "idle" + key, Kind: runs.EventStatus, Payload: json.RawMessage(`{"state":"idle"}`)})
	}
	seen.Cursor = strconv.Itoa(done)
	return seen, nil
}

func (fixtureAdapter) Submit(ctx context.Context, _ runs.Run, term launch.Terminal, text string) error {
	if strings.Contains(text, "<pasted_content") {
		return fmt.Errorf("fixture: %w", launch.ErrUnsupportedInput)
	}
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

func (fixtureAdapter) Interrupt(ctx context.Context, _ runs.Run, term launch.Terminal) error {
	return term.Keys(ctx, "Escape")
}

func (fixtureAdapter) Respond(context.Context, runs.Run, launch.Terminal, json.RawMessage, launch.Answer) error {
	return fmt.Errorf("fixture takes no decisions: %w", runs.ErrNotSent)
}

func (fixtureAdapter) End(context.Context, runs.Run) error { return nil }

func fixtureAgent(record, scenario string) {
	stty := exec.Command("stty", "-icanon", "-echo", "-icrnl", "-isig", "-ixon", "min", "1")
	stty.Stdin = os.Stdin
	if err := stty.Run(); err != nil {
		panic(err)
	}
	fmt.Print("\x1b[?2004h")
	cwd, _ := os.Getwd()
	trusting, selected := scenario == "trust", 0
	pending, draft, shown := "", "", ""
	buf := make([]byte, 1<<16)
	for {
		frame := "COMPOSER"
		if trusting {
			mark := []string{"  ", "  "}
			mark[selected] = "> "
			frame = "TRUST " + cwd + "\r\n" + mark[0] + "No\r\n" + mark[1] + "Yes"
		} else if scenario == "blocked" {
			frame = "BLOCKED"
		} else if draft != "" {
			frame = "COMPOSER holding"
		}
		if frame != shown {
			fmt.Print("\x1b[2J\x1b[H" + frame)
			shown = frame
		}
		n, err := os.Stdin.Read(buf)
		if err != nil {
			return
		}
		pending += string(buf[:n])
	keys:
		for pending != "" {
			switch {
			case strings.HasPrefix(pending, "\x1b[200~"):
				text, rest, ok := strings.Cut(pending[6:], "\x1b[201~")
				if !ok {
					break keys // the rest of the paste is still coming
				}
				draft, pending = strings.ReplaceAll(draft+text, "\r", "\n"), rest
			case strings.HasPrefix(pending, "\x1b[B"):
				pending, selected = pending[3:], 1
			case pending[0] == '\r':
				pending = pending[1:]
				if trusting {
					if selected != 1 {
						return
					}
					trusting = false
				} else if draft != "" {
					if scenario != "noack" {
						line, _ := json.Marshal(draft)
						f, err := os.OpenFile(record, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
						if err != nil {
							panic(err)
						}
						f.Write(append(line, '\n'))
						f.Close()
					}
					draft = ""
				}
			default:
				pending = pending[1:]
			}
		}
	}
}
