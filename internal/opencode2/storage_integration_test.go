//go:build integration

package opencode2

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

func (w *world) finishAfterServerExit(run runs.Run) {
	w.t.Helper()
	if _, err := w.agents.End(w.ctx, run.ID); err != nil {
		w.t.Fatal(err)
	}
	w.restart()
	if err := w.control.Tick(w.ctx); err != nil {
		w.t.Fatal(err)
	}
	w.control.Wait()
	state, err := w.agents.Interaction(w.ctx, run.ID)
	if err != nil || !state.Closed {
		w.t.Fatalf("final interaction: %+v, %v", state, err)
	}
}

func (w *world) waitForStored(run runs.Run, predicate func([]message) bool) []message {
	w.t.Helper()
	st, srv, err := w.adapter.open(run.ID)
	if err != nil {
		w.t.Fatal(err)
	}
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		messages, err := srv.messages(w.ctx, st.Session, "")
		if err == nil && predicate(messages) {
			return messages
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("waiting for stored messages: %d messages, %v", len(messages), err)
		}
	}
}

func TestIntegrationOpenCode2FinalMessages(t *testing.T) {
	for _, fixture := range []struct{ name, key, value, prompt string }{
		{"unpolled completed reply", "XDG_DATA_HOME", "moved-data", "LONG"},
		{"killed mid-reply", "OPENCODE_DB", "moved.db", "DURABLE-PAUSE"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			w := newWorld(t, func(home string) {
				t.Setenv(fixture.key, filepath.Join(home, fixture.value))
			})
			run := w.launch("First turn")
			run = w.until(run.ID, "the first reply", has("Hello world", idle)).Run
			if err := w.adapter.Submit(w.ctx, run, nil, fixture.prompt); err != nil {
				t.Fatal(err)
			}
			w.waitForStored(run, func(messages []message) bool {
				for i := len(messages) - 1; i > 0; i-- {
					m := messages[i]
					if m.Type != "assistant" || messages[i-1].Text != fixture.prompt {
						continue
					}
					if fixture.prompt == "LONG" {
						return m.Time.Completed != 0
					}
					for _, p := range m.Content {
						if p.Type == "text" && p.Text == "Stored before the kill." && m.Time.Completed == 0 {
							return true
						}
					}
				}
				return false
			})
			if fixture.prompt == "DURABLE-PAUSE" {
				_, srv, err := w.adapter.open(run.ID)
				if err != nil {
					t.Fatal(err)
				}
				var exported struct{ Messages []message }
				if err := dataCall(w.ctx, srv, http.MethodGet, "/experimental"+sessionPath(run.RuntimeSession)+"/export", nil, &exported); err != nil {
					t.Fatal(err)
				}
				for _, m := range exported.Messages {
					for _, p := range m.Content {
						if p.Text == "Stored before the kill." {
							t.Fatal("the export unexpectedly includes the unsettled assistant")
						}
					}
				}
			}
			// The private reader must use the pane's recorded paths.
			t.Setenv(fixture.key, filepath.Join(t.TempDir(), "wrong-storage"))
			if strings.Contains(w.events(run.ID), fixture.prompt) {
				t.Fatal("the last turn was polled before exit")
			}

			if fixture.prompt == "DURABLE-PAUSE" {
				if run.Pane.PanePID <= 0 {
					t.Fatal("the run has no pane process")
				}
				process, err := os.FindProcess(run.Pane.PanePID)
				if err != nil {
					t.Fatal(err)
				}
				if err := process.Kill(); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := w.agents.End(w.ctx, run.ID); err != nil {
				t.Fatal(err)
			}
			w.restart()
			path, err := exec.LookPath("opencode")
			if err != nil {
				t.Fatal(err)
			}
			temp := t.TempDir()
			observed := filepath.Join(temp, "reader")
			w.adapter.Path = filepath.Join(temp, "opencode")
			writeFixture(t, w.adapter.Path, fmt.Sprintf(`#!/bin/sh
[ "$1" = serve ] || exit 2
printf '%%s\n%%s\n' "$$" "$PWD" > %q
exec %q "$@"
`, observed, path), 0o700)

			// A private read has no reason to load project or user plugins.
			plugin := filepath.Join(temp, "plugin.ts")
			marker := filepath.Join(temp, "plugin-activated")
			writeFixture(t, plugin, fmt.Sprintf(`export default {
  id: "lunar-read-test",
  async setup() { await Bun.write(%q, "activated") },
}`, marker), 0o600)
			writeFixture(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode", "opencode.json"),
				fmt.Sprintf(`{"plugins":[%q]}`, plugin), 0o600)
			writeFixture(t, filepath.Join(run.Cwd, "opencode.json"), fmt.Sprintf(`{"plugins":[%q]}`, plugin), 0o600)

			modelBefore := w.model.seen()
			if err := w.control.Tick(w.ctx); err != nil {
				t.Fatal(err)
			}
			w.control.Wait()
			assertChildCleanedUp(t, observed)
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("read loaded a user or project plugin: %v", err)
			}
			events := w.events(run.ID)
			if w.model.seen() != modelBefore || strings.Count(events, `"role":"user","text":"`+fixture.prompt+`"`) != 1 ||
				strings.Count(events, `"partial":false,"role":"assistant","text":"Hello world"`) != 1 ||
				strings.Contains(events, "Lunar could not read") {
				t.Fatalf("unexpected final transcript: %.2200s", events)
			}
			if fixture.prompt == "LONG" && strings.Count(events, "end of it") != 1 {
				t.Fatalf("completed reply missing: %.2200s", events)
			}
			if fixture.prompt == "DURABLE-PAUSE" && (strings.Count(events, "Stored before the kill.") != 1 ||
				strings.Contains(events, "tool_result")) {
				t.Fatalf("interrupted reply: %s", events)
			}
		})
	}
}

func TestIntegrationOpenCode2FinalDecisions(t *testing.T) {
	w := newWorld(t)
	for _, fixture := range []struct {
		prompt, outcome string
		answer          launch.Answer
	}{
		{"BASH", `"outcome":"reject"`, launch.Answer{Outcome: "reject"}},
		{"ASK", `"outcome":"rejected"`, launch.Answer{Outcome: "reject"}},
		{"ASK", `"outcome":"answered","answers":[{"selected":["B","A"]},{"selected":["Two"]},{"selected":[],"text":"x, né"}]`,
			launch.Answer{Answers: []launch.Reply{{Selected: []string{"B", "A"}}, {Selected: []string{"Two"}}, {Text: "x, né"}}}},
	} {
		run := w.launch(fixture.prompt)
		view := w.until(run.ID, "a request", asking)
		if err := w.control.Respond(w.ctx, run.ID, view.Request.ID, fixture.answer); err != nil {
			t.Fatal(err)
		}
		w.finishAfterServerExit(view.Run)
		if events := w.events(run.ID); strings.Count(events, fixture.outcome) != 1 {
			t.Fatalf("missing or repeated decision %s: %s", fixture.outcome, events)
		}
	}

	// An external form reply has no local acknowledgment after a restart.
	// Recover it from the stored tool result on the private read server.
	run := w.launch("ASK externally")
	run = w.until(run.ID, "an external request", asking).Run
	st, srv, err := w.adapter.open(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := srv.pending(w.ctx, st.Session)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending: %+v, %v", pending, err)
	}
	req := pending[0].source
	wire, _, err := encodeAnswers(req.Fields, []launch.Reply{{Selected: []string{"A"}}, {Selected: []string{"Two"}}, {Text: "external answer"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.call(w.ctx, http.MethodPost, req.path()+"/reply", map[string]formAnswer{"answer": wire}, nil); err != nil {
		t.Fatal(err)
	}
	w.waitForStored(run, func(messages []message) bool {
		for _, m := range messages {
			for _, p := range m.Content {
				if p.ID == req.ToolID && p.State.Status == "completed" {
					return true
				}
			}
		}
		return false
	})
	w.finishAfterServerExit(run)
	if events := w.events(run.ID); !strings.Contains(events, `"outcome":"answered","answers":[{"selected":["A"]},{"selected":["Two"]},{"selected":[],"text":"external answer"}]`) {
		t.Fatal(events)
	}

	run = w.launch("BASH externally")
	run = w.until(run.ID, "an external permission request", asking).Run
	st, srv, err = w.adapter.open(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	pending, err = srv.pending(w.ctx, st.Session)
	if err != nil || len(pending) != 1 || pending[0].source.ToolID == "" {
		t.Fatalf("pending permission: %+v, %v", pending, err)
	}
	req = pending[0].source
	if err := srv.call(w.ctx, http.MethodPost, req.path()+"/reply", map[string]string{"decision": "reject"}, nil); err != nil {
		t.Fatal(err)
	}
	w.waitForStored(run, func(messages []message) bool {
		for _, m := range messages {
			for _, p := range m.Content {
				if p.ID == req.ToolID && p.State.Error.text() == "The user declined this tool call" {
					return true
				}
			}
		}
		return false
	})
	w.finishAfterServerExit(run)
	if events := w.events(run.ID); !strings.Contains(events, `"outcome":"reject"`) {
		t.Fatal(events)
	}
}

func TestIntegrationOpenCode2SlowFinalRead(t *testing.T) {
	w := newWorld(t)
	ended, other := w.launch("First"), w.launch("Second")
	w.until(ended.ID, "the first reply", has("Hello world", idle))
	w.until(other.ID, "the second reply", has("Hello world", idle))
	dir := t.TempDir()
	observation := filepath.Join(dir, "reader")
	w.adapter.Path = filepath.Join(dir, "opencode")
	writeFixture(t, w.adapter.Path, fmt.Sprintf(`#!/bin/sh
printf '%%s\n%%s\n' "$$" "$PWD" > %q
exec /bin/sleep 60
`, observation), 0o700)
	if _, err := w.agents.End(w.ctx, ended.ID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(w.ctx)
	defer func() {
		cancel()
		w.control.Wait()
	}()
	if err := w.control.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(storageBound / 2); ; time.Sleep(20 * time.Millisecond) {
		if data, err := os.ReadFile(observation); err == nil && strings.Count(string(data), "\n") == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the storage reader did not start")
		}
	}
	if err := w.agents.PutQueued(ctx, other.ID, "next", "", "Meanwhile"); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(storageBound / 2); ; time.Sleep(50 * time.Millisecond) {
		if err := w.control.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		view, err := w.control.View(ctx, other.ID)
		if err != nil {
			t.Fatal(err)
		}
		if view.Queue != nil && view.Queue.State == runs.Delivered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("active run's queue: %+v", view.Queue)
		}
	}
	cancel()
	w.control.Wait()
	assertChildCleanedUp(t, observation)
	if strings.Contains(w.events(ended.ID), "Lunar could not read") {
		t.Fatal("cancellation produced an unreadable session notice")
	}
}

func TestIntegrationOpenCode2YOLOEnd(t *testing.T) {
	w := newWorld(t)
	if err := w.store.SetPermissionMode(w.ctx, board.ModeYOLO); err != nil {
		t.Fatal(err)
	}
	run := w.launch("First turn")
	run = w.until(run.ID, "the first reply", has("Hello world", idle)).Run
	if err := w.adapter.Submit(w.ctx, run, nil, "BASH"); err != nil {
		t.Fatal(err)
	}
	st, srv, err := w.adapter.open(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		pending, err := srv.pending(w.ctx, st.Session)
		if err == nil && len(pending) == 1 && pending[0].source.Type == "permission" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiting for the tool permission: %+v, %v", pending, err)
		}
	}
	modelBefore := w.model.seen()
	if _, err := w.control.End(w.ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	w.control.Wait()
	if events := w.events(run.ID); !strings.Contains(events, `"name":"shell"`) ||
		strings.Contains(events, `"outcome":"once"`) || strings.Contains(events, `"output":"from-the-tool`) || w.model.seen() != modelBefore {
		t.Fatalf("ending the run should leave the shell request unanswered: %s", events)
	}
}
