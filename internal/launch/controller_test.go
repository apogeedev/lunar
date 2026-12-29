package launch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/tmuxtest"
)

type fixture struct {
	t       *testing.T
	root    string
	sockets string
	tmux    string
	folder  board.Folder
	card    board.Card
	adapter *fakeAdapter
	store   *board.Store
	m       *runs.Manager
	c       *Controller
	ack     time.Duration
}

func newFixture(t *testing.T, scenario string) *fixture {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	// The temporary directories go after the tmux server stops, as their
	// panes may still write to them: testing removes them in a cleanup
	// registered when the first is made.
	root, adapter := t.TempDir(), t.TempDir()
	// Its teardown stops the fixture's tmux server after the runs have been
	// ended below, whatever they left in it.
	sockets := tmuxtest.Dir(t, "ll")
	f := &fixture{t: t, root: root, sockets: sockets, adapter: &fakeAdapter{dir: adapter}, ack: time.Minute}
	t.Cleanup(func() {
		if f.m != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			live, _ := f.m.Live(ctx)
			for _, run := range live {
				f.m.End(ctx, run.ID)
			}
			f.m.Close()
		}
		if f.store != nil {
			f.store.Close()
		}
	})
	f.write("scenario", scenario)
	f.restart()
	ctx := context.Background()
	var err error
	if f.folder, err = f.store.AddFolder(ctx, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if f.card, err = f.store.CreateCard(ctx, "", "Fix it", "details"); err != nil {
		t.Fatal(err)
	}
	return f
}

// restart opens everything again, as a restarted Lunar would. The pane lives on.
func (f *fixture) restart() {
	f.t.Helper()
	ctx := context.Background()
	if f.m != nil {
		f.m.Close()
		f.store.Close()
	}
	var err error
	if f.store, err = board.Open(ctx, f.root); err != nil {
		f.t.Fatal(err)
	}
	if f.m, err = runs.Open(ctx, f.root, runs.Options{SocketDir: f.sockets, Tmux: f.tmux}); err != nil {
		f.t.Fatal(err)
	}
	f.c = New(f.m, f.store, Options{Remote: noRemote{t: f.t}, Workspace: f.root, Adapters: map[string]Adapter{"fake": f.adapter}, AckTimeout: f.ack})
}

func (f *fixture) write(name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.adapter.dir, name), []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// inputs is what the agent received.
func (f *fixture) inputs() (out []string) {
	for line := range strings.Lines(read(filepath.Join(f.adapter.dir, "input"))) {
		var s string
		if err := json.Unmarshal([]byte(line), &s); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func (f *fixture) pastes() (out []string) {
	for _, in := range f.inputs() {
		if text, ok := strings.CutPrefix(in, "paste:"); ok {
			out = append(out, text)
		}
	}
	return out
}

func (f *fixture) request(key string) Request {
	return Request{Key: key, CardID: f.card.ID, FolderID: f.folder.ID, Runtime: "fake", Model: "m", Prompt: "please look"}
}

func (f *fixture) launch() runs.Run {
	f.t.Helper()
	run, err := f.c.Launch(context.Background(), f.request("k1"))
	if err != nil {
		f.t.Fatal(err)
	}
	return run
}

func (f *fixture) view(id string) View {
	f.t.Helper()
	v, err := f.c.View(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return v
}

// until ticks and reconciles until ok.
func (f *fixture) until(id, what string, ok func(View) bool) View {
	f.t.Helper()
	ctx := context.Background()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if err := errors.Join(f.m.Reconcile(ctx), f.c.Tick(ctx)); err != nil {
			f.t.Fatal(err)
		}
		f.c.Wait()
		v := f.view(id)
		if ok(v) {
			return v
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("never %s: %+v, kickoff %+v, queue %+v, inputs %q", what, v.Run, v.Kickoff, v.Queue, f.inputs())
		}
	}
}

// shows waits for the pane to show a screen, without ticking.
func (f *fixture) shows(id, screen string) {
	f.t.Helper()
	ctx := context.Background()
	term, err := f.m.Terminal(ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		frame, err := term.Frame(ctx)
		if err != nil || time.Now().After(deadline) {
			f.t.Fatalf("never showed %s: %q, %v", screen, frame, err)
		}
		if strings.HasPrefix(frame, screen) {
			return
		}
	}
}

// settle gives wrong deliveries a chance to happen.
func (f *fixture) settle() {
	f.t.Helper()
	for range 10 {
		if err := f.c.Tick(context.Background()); err != nil {
			f.t.Fatal(err)
		}
		f.c.Wait()
		time.Sleep(20 * time.Millisecond)
	}
}

func (f *fixture) activity(id string) string {
	f.t.Helper()
	a, err := f.m.Activity(context.Background(), f.view(id).Run)
	if err != nil {
		f.t.Fatal(err)
	}
	return a.State
}

func (f *fixture) idle(id string) {
	f.t.Helper()
	record(f.adapter.dir, runs.EventStatus, map[string]string{"state": "idle"}, "")
}

func delivered(v View) bool { return v.Kickoff.State == runs.Delivered }

func TestIdleTicksOnlyPeek(t *testing.T) {
	dir := t.TempDir()
	f := newFixture(t, "")
	run := f.launch()
	f.until(run.ID, "delivered", delivered)
	f.idle(run.ID)
	f.until(run.ID, "idle", func(v View) bool { return v.Activity == runs.ActivityIdle })

	bin, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "commands")
	f.tmux = filepath.Join(dir, "tmux")
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'" }
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> " + quote(log) +
		"\ntee -a " + quote(log) + " | " + quote(bin) + " \"$@\"\n"
	if err := os.WriteFile(f.tmux, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	f.restart()
	// Scope the log to Tick, excluding any tmux calls made on open.
	if err := os.WriteFile(log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := f.c.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
		f.c.Wait()
	}
	logged, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	commands := string(logged)
	if strings.Count(commands, "capture-pane\n") != 3 {
		t.Fatalf("want one capture per tick, got:\n%s", commands)
	}
	for _, guarded := range []string{"if-shell", "copy-mode", "set-option"} {
		if strings.Contains(commands, guarded) {
			t.Errorf("idle ticks ran %s:\n%s", guarded, commands)
		}
	}
}

func (f *fixture) unchanged() {
	f.t.Helper()
	card, err := f.store.Card(context.Background(), f.card.ID)
	if err != nil || card.Card != f.card {
		f.t.Fatalf("card changed: %+v, %v", card.Card, err)
	}
}

func TestLaunchToEndAcrossRestarts(t *testing.T) {
	f := newFixture(t, "trust-no")
	ctx := context.Background()
	run := f.launch()
	f.restart() // after spawn, before ready
	v := f.until(run.ID, "asked for trust", func(v View) bool { return v.Trust != nil })
	if v.Trust.Dir != f.folder.Path || v.Trust.Runtime != "fake" || v.Run.State != runs.Starting {
		t.Fatalf("trust = %+v, run %+v", v.Trust, v.Run)
	}
	f.settle()
	if got := f.inputs(); len(got) != 0 {
		t.Fatalf("wrote to a trust dialog: %q", got)
	}
	if err := f.c.Send(ctx, run.ID, Input{ID: "q0", Text: "early"}); err != nil {
		t.Fatal(err)
	}
	f.restart() // waiting at trust
	v = f.until(run.ID, "asked for trust again", func(v View) bool { return v.Trust != nil })
	if err := f.c.Trust(ctx, run.ID, v.Trust.ID); err != nil {
		t.Fatal(err)
	}
	f.until(run.ID, "delivered the kickoff", delivered)
	f.settle()
	pastes := f.pastes()
	if len(pastes) != 1 || !strings.HasSuffix(pastes[0], "\n\nplease look") || !strings.Contains(pastes[0], "bdd show "+f.card.ID) {
		t.Fatalf("pastes = %q", pastes)
	}
	if got := f.inputs(); !slices.Equal(got[:2], []string{"Down", "Enter"}) {
		t.Fatalf("trust keys = %q", got)
	}
	if got := f.activity(run.ID); got != runs.ActivityWorking {
		t.Fatalf("activity = %s", got)
	}
	f.restart() // working

	record(f.adapter.dir, runs.EventRequest, map[string]string{"id": "r1", "type": "permission"}, "")
	f.write("screen", "selector")
	v = f.until(run.ID, "pending", func(v View) bool { return v.Request != nil })
	f.restart() // pending
	f.settle()
	// The view carries the request itself, for a page that has not loaded it.
	if got := string(f.view(run.ID).Request.Payload); !strings.Contains(got, `"type":"permission"`) {
		t.Fatalf("payload = %s", got)
	}
	if got := f.activity(run.ID); got != runs.ActivityAttention || len(f.pastes()) != 1 {
		t.Fatalf("activity = %s, pastes %q", got, f.pastes())
	}
	if err := f.c.Respond(ctx, run.ID, "old", Answer{}); !errors.Is(err, ErrStale) {
		t.Fatalf("stale answer: %v", err)
	}
	if err := f.c.Send(ctx, run.ID, Input{ID: "q1", Replaces: "q0", Text: "x"}); !errors.Is(err, ErrStale) {
		t.Fatalf("send unaware of the request: %v", err)
	}
	if err := f.c.Respond(ctx, run.ID, "r1", Answer{Outcome: "once"}); err != nil {
		t.Fatal(err)
	}
	f.restart()
	if err := f.c.Respond(ctx, run.ID, "r1", Answer{Outcome: "once"}); !errors.Is(err, ErrUnconfirmed) || f.adapter.responses != 1 {
		t.Fatalf("second answer: %v, %d deliveries", err, f.adapter.responses)
	}
	record(f.adapter.dir, runs.EventResolved, map[string]string{"id": "r1"}, "")
	f.write("screen", "composer")
	f.until(run.ID, "resolved", func(v View) bool { return v.Request == nil })

	f.idle(run.ID)
	f.until(run.ID, "delivered the follow-up", func(v View) bool { return v.Queue.State == runs.Delivered })
	f.idle(run.ID)
	f.settle()
	f.restart() // idle
	f.settle()
	if got := f.pastes(); len(got) != 2 || got[1] != "early" || f.activity(run.ID) != runs.ActivityIdle {
		t.Fatalf("pastes = %q", got)
	}
	if v := f.view(run.ID); v.Run.ID != run.ID || v.Run.State != runs.Ready {
		t.Fatalf("run = %+v", v.Run)
	}

	record(f.adapter.dir, "notice", map[string]string{"text": "last words"}, "")
	ended, err := f.c.End(ctx, run.ID)
	if err != nil || ended.State != runs.Ended {
		t.Fatalf("end = %+v, %v", ended, err)
	}
	f.restart()
	f.settle()
	events, err := f.m.Events(ctx, run.ID, runs.Page{})
	if err != nil || !strings.Contains(string(events[len(events)-1].Payload), "last words") || f.adapter.ended != 1 {
		t.Fatalf("final record = %v, %v, ended %d", events, err, f.adapter.ended)
	}
	if err := f.c.Send(ctx, run.ID, Input{ID: "late", Replaces: "q0", Text: "x"}); !errors.Is(err, runs.ErrConflict) {
		t.Fatalf("send to an ended run: %v", err)
	}
	f.unchanged()
}

func TestTrust(t *testing.T) {
	ctx := context.Background()
	for _, scenario := range []string{"trust-yes", "none"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t, scenario)
			if err := f.store.SetPermissionMode(ctx, board.ModeYOLO); err != nil {
				t.Fatal(err)
			}
			run := f.launch()
			want := []string(nil)
			if scenario == "trust-yes" {
				v := f.until(run.ID, "asked for trust", func(v View) bool { return v.Trust != nil })
				if err := f.c.Trust(ctx, run.ID, v.Trust.ID); err != nil {
					t.Fatal(err)
				}
				want = []string{"Enter"}
			}
			f.until(run.ID, "delivered", delivered)
			if got := f.inputs(); !slices.Equal(got[:len(want)], want) || !strings.HasPrefix(got[len(want)], "paste:") {
				t.Fatalf("inputs = %q", got)
			}
			// A later dialog still waits for the user, in YOLO too.
			before := len(f.inputs())
			f.write("screen", "trust")
			f.until(run.ID, "asked later", func(v View) bool { return v.Trust != nil })
			f.settle()
			if len(f.inputs()) != before {
				t.Fatalf("answered by itself: %q", f.inputs())
			}
		})
	}
	t.Run("replaced frame", func(t *testing.T) {
		f := newFixture(t, "trust-yes")
		run := f.launch()
		v := f.until(run.ID, "asked for trust", func(v View) bool { return v.Trust != nil })
		for _, screen := range []string{"trust:" + t.TempDir(), "selector"} {
			f.write("screen", screen)
			f.until(run.ID, "changed", func(v View) bool { return v.Trust == nil })
			if err := f.c.Trust(ctx, run.ID, v.Trust.ID); !errors.Is(err, ErrStale) {
				t.Fatalf("%s: %v", screen, err)
			}
		}
		if got := f.inputs(); len(got) != 0 {
			t.Fatalf("keys sent: %q", got)
		}
	})
	t.Run("later dialog", func(t *testing.T) {
		f := newFixture(t, "trust-yes")
		run := f.launch()
		first := f.until(run.ID, "asked for trust", func(v View) bool { return v.Trust != nil }).Trust.ID
		if err := f.c.Trust(ctx, run.ID, first); err != nil {
			t.Fatal(err)
		}
		f.until(run.ID, "delivered", delivered)
		before := len(f.inputs())
		f.write("screen", "trust")
		v := f.until(run.ID, "asked later", func(v View) bool { return v.Trust != nil })
		if err := f.c.Trust(ctx, run.ID, first); !errors.Is(err, ErrStale) || v.Trust.ID == first {
			t.Fatalf("old consent: %v, id %s", err, v.Trust.ID)
		}
		f.settle()
		if len(f.inputs()) != before {
			t.Fatalf("keys sent: %q", f.inputs())
		}
	})
	t.Run("stale cancel", func(t *testing.T) {
		f := newFixture(t, "trust-no")
		run := f.launch()
		first := f.until(run.ID, "asked for trust", func(v View) bool { return v.Trust != nil }).Trust.ID
		// Replaced since the last tick, so only reading again can tell.
		f.write("screen", "selector")
		f.shows(run.ID, "SELECTOR")
		if _, err := f.c.CancelLaunch(ctx, run.ID, first); !errors.Is(err, ErrStale) {
			t.Fatalf("cancel at another screen: %v", err)
		}
		f.write("screen", "trust")
		f.until(run.ID, "asked again", func(v View) bool { return v.Trust != nil })
		if _, err := f.c.CancelLaunch(ctx, run.ID, first); !errors.Is(err, ErrStale) {
			t.Fatalf("cancel of an earlier dialog: %v", err)
		}
		if v := f.view(run.ID); !v.Run.Live() {
			t.Fatalf("run = %+v", v.Run)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		f := newFixture(t, "trust-no")
		run := f.launch()
		v := f.until(run.ID, "asked for trust", func(v View) bool { return v.Trust != nil })
		if _, err := f.c.CancelLaunch(ctx, run.ID, v.Trust.ID); err != nil {
			t.Fatal(err)
		}
		v = f.until(run.ID, "settled", func(v View) bool { return v.Kickoff.State == runs.Failed })
		if v.Run.State != runs.Ended || v.Kickoff.Text != "please look" || len(f.inputs()) != 0 {
			t.Fatalf("run %+v, inputs %q", v.Run, f.inputs())
		}
		f.unchanged()
	})
}

// Reading the end of one run, however long it takes, holds up no other run,
// whether Tick found the run ended or a user is ending it.
func TestUnsupportedTextIsRefusedAtOnce(t *testing.T) {
	f := newFixture(t, "none")
	ctx := context.Background()
	req := f.request("k1")
	req.Prompt = "a TABS b"
	if run, err := f.c.Launch(ctx, req); !errors.Is(err, ErrUnsupportedTabs) || run.ID != "" {
		t.Fatalf("run %+v, err %v", run, err)
	}
	// Nothing was reserved: the same key and card can start.
	run := f.launch()
	f.until(run.ID, "delivered", delivered)
	f.idle(run.ID)
	err := f.c.Send(ctx, run.ID, Input{ID: "i1", Text: "a TABS b"})
	if !errors.Is(err, ErrUnsupportedInput) || UnsupportedCode(err) != "unsupported_tabs" || f.view(run.ID).Queue != nil {
		t.Fatalf("err %v, queue %+v", err, f.view(run.ID).Queue)
	}
}

func TestSlowEndHoldsUpNoOtherRun(t *testing.T) {
	for _, byUser := range []bool{false, true} {
		t.Run(fmt.Sprint("byUser=", byUser), func(t *testing.T) {
			f := newFixture(t, "none")
			ctx := context.Background()
			slow := &fakeAdapter{dir: t.TempDir()}
			f.c.opts.Adapters["slow"] = slow
			card, err := f.store.CreateCard(ctx, "", "Slow", "")
			if err != nil {
				t.Fatal(err)
			}
			req := f.request("slow")
			req.CardID, req.Runtime = card.ID, "slow"
			ending, err := f.c.Launch(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			run := f.launch()
			f.until(ending.ID, "delivered", delivered)
			f.until(run.ID, "delivered", delivered)
			f.idle(run.ID)
			f.settle()

			reading, release := make(chan struct{}), make(chan struct{})
			slow.gateAt, slow.gate = "observe", func() { close(reading); <-release }
			done := make(chan error, 1)
			if byUser {
				// The first reading comes before the pane is closed.
				slow.gateSkip = 1
				go func() { _, err := f.c.End(ctx, ending.ID); done <- err }()
			} else {
				if _, err := f.m.End(ctx, ending.ID); err != nil {
					t.Fatal(err)
				}
				done <- f.c.Tick(ctx)
			}
			select {
			case <-reading:
			case <-time.After(10 * time.Second):
				t.Fatal("the ended run was not read")
			}

			if err := f.m.PutQueued(ctx, run.ID, "q1", "", "meanwhile"); err != nil {
				t.Fatal(err)
			}
			ticked := make(chan error, 1)
			go func() {
				for range 20 {
					if err := f.c.Tick(ctx); err != nil {
						ticked <- err
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
				ticked <- nil
			}()
			select {
			case err = <-ticked:
			case <-time.After(10 * time.Second):
				err = errors.New("Tick waited for the ended run")
			}
			v := f.view(run.ID)
			early := slow.ended
			close(release)
			if err := errors.Join(err, <-done); err != nil {
				t.Fatal(err)
			}
			if v.Queue == nil || v.Queue.State != runs.Delivered || early != 0 {
				t.Fatalf("queue = %+v, ended %d", v.Queue, early)
			}
			f.settle()
			if got := f.pastes(); len(got) != 2 || got[1] != "meanwhile" || slow.ended != 1 {
				t.Fatalf("pastes = %q, ended %d", got, slow.ended)
			}
		})
	}
}

func TestFailedStartKeepsCardAndPrompt(t *testing.T) {
	f := newFixture(t, "none")
	f.adapter.fail = errors.New("no binary")
	run, err := f.c.Launch(context.Background(), f.request("k1"))
	if err == nil || run.State != runs.Ended || run.EndReason != runs.SpawnFailed {
		t.Fatalf("launch = %+v, %v", run, err)
	}
	f.settle()
	if v := f.view(run.ID); v.Kickoff.Text != "please look" || v.Kickoff.State != runs.Failed {
		t.Fatalf("kickoff = %+v", v.Kickoff)
	}
	f.unchanged()
}

func TestOneWorkerOneKickoff(t *testing.T) {
	f := newFixture(t, "none")
	ctx := context.Background()
	var wg sync.WaitGroup
	var mu sync.Mutex
	started := map[string]bool{}
	for i := range 6 {
		wg.Go(func() {
			// Two tabs, each retrying its own request.
			run, err := f.c.Launch(ctx, f.request(fmt.Sprint("tab", i%2)))
			if err != nil && !errors.Is(err, runs.ErrCardBusy) {
				t.Error(err)
			}
			mu.Lock()
			started[run.ID] = true
			mu.Unlock()
		})
	}
	wg.Wait()
	live, err := f.m.Live(ctx)
	if err != nil || len(live) != 1 || len(started) != 1 {
		t.Fatalf("live %v, started %v, %v", live, started, err)
	}
	id := live[0].ID
	for range 4 {
		wg.Go(func() {
			if err := f.c.Step(ctx, id); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	f.until(id, "delivered", delivered)
	f.settle()
	if got := f.pastes(); len(got) != 1 {
		t.Fatalf("pastes = %q", got)
	}
}

func TestRetryIsAnsweredFromTheFirstAttempt(t *testing.T) {
	f := newFixture(t, "none")
	ctx := context.Background()
	run := f.launch()
	if err := f.store.SetPermissionMode(ctx, board.ModeYOLO); err != nil {
		t.Fatal(err)
	}
	if err := f.store.RemoveFolder(ctx, f.folder.ID); err != nil {
		t.Fatal(err)
	}
	again, err := f.c.Launch(ctx, f.request("k1"))
	if err != nil || again.ID != run.ID || again.Mode != "auto" {
		t.Fatalf("retry = %+v, %v", again, err)
	}
	other := f.request("k1")
	other.Prompt = "something else"
	if _, err := f.c.Launch(ctx, other); !errors.Is(err, runs.ErrConflict) {
		t.Fatalf("changed retry: %v", err)
	}
}

func TestLaunchRefusesAModeThatWasNotShown(t *testing.T) {
	f := newFixture(t, "none")
	ctx := context.Background()
	if err := f.store.SetPermissionMode(ctx, board.ModeYOLO); err != nil {
		t.Fatal(err)
	}
	req := f.request("k1")
	req.Mode = board.ModeAuto
	if run, err := f.c.Launch(ctx, req); !errors.Is(err, ErrModeChanged) || run.ID != "" {
		t.Fatalf("launch = %+v, %v", run, err)
	}
	if _, err := f.m.ByKey(ctx, req.CardID, req.Key); !errors.Is(err, runs.ErrNotFound) {
		t.Fatalf("a run was reserved: %v", err)
	}
	req.Mode = board.ModeYOLO
	run, err := f.c.Launch(ctx, req)
	if err != nil || run.Mode != "yolo" {
		t.Fatalf("confirmed launch = %+v, %v", run, err)
	}
	// The key still resolves to its run, whatever mode a retry was shown.
	req.Mode = board.ModeAuto
	if again, err := f.c.Launch(ctx, req); err != nil || again.ID != run.ID {
		t.Fatalf("retry = %+v, %v", again, err)
	}
}

func TestMessagesArriveAsTyped(t *testing.T) {
	f := newFixture(t, "none")
	ctx := context.Background()
	run := f.launch()
	f.until(run.ID, "delivered", delivered)
	want := []string{
		"- first line\n\tindented  twice\nünïcode 🌙\n$(rm -rf /) `x` ; | && 'q' \"q\" \\;",
		strings.Repeat("a long folded paste line\n", 4000) + "end;",
		"--help",
		"keep the ending \\\n",
	}
	for i, text := range want {
		f.idle(run.ID)
		id := fmt.Sprint("m", i)
		if err := f.c.Send(ctx, run.ID, Input{ID: id, Text: text}); err != nil {
			t.Fatal(err)
		}
		f.until(run.ID, "delivered "+id, func(v View) bool { return v.Queue.ID == id && v.Queue.State == runs.Delivered })
	}
	if got := f.pastes()[1:]; !slices.Equal(got, want) {
		t.Fatalf("pastes differ: %d of %d", len(got), len(want))
	}
	if err := f.c.Send(ctx, run.ID, Input{ID: "esc", Text: "a\x1b[201~b"}); !errors.Is(err, runs.ErrInvalid) {
		t.Fatalf("control characters: %v", err)
	}
}

func TestTrimEndOnLaunchAndSend(t *testing.T) {
	f := newFixture(t, "none")
	f.adapter.trimEnding = true
	ctx := context.Background()
	req := f.request("k1")
	const ending = " \\\n"
	req.Prompt += ending
	if prompt, err := f.c.Prompt(req.Runtime, req.Prompt); err != nil || prompt != "please look" {
		t.Fatalf("prepared prompt: %q, %v", prompt, err)
	}
	run, err := f.c.Launch(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	v := f.until(run.ID, "kickoff delivered", delivered)
	wire := f.adapter.starts[0].System + "\n\nplease look"
	if v.Kickoff.Text != req.Prompt || v.Kickoff.Wire != wire {
		t.Fatalf("kickoff: %+v", v.Kickoff)
	}
	if again, err := f.c.Launch(ctx, req); err != nil || again.ID != run.ID || len(f.adapter.starts) != 1 {
		t.Fatalf("launch retry: %s, %v, %d starts", again.ID, err, len(f.adapter.starts))
	}

	want := []string{wire}
	for _, message := range []string{"while busy", "while idle"} {
		text := "  " + message + "\n    indented"
		in := Input{ID: message, Text: text + ending}
		f.send(run.ID, in.ID, in.Text)
		if message == "while busy" {
			if q := f.view(run.ID).Queue; q.State != runs.Queued || q.Text != in.Text {
				t.Fatalf("queued while busy: %+v", q)
			}
			f.idle(run.ID)
		}
		f.delivered(run.ID)
		if q := f.view(run.ID).Queue; q.Text != in.Text || q.Wire != text {
			t.Fatalf("delivered input: %+v", q)
		}
		f.idle(run.ID)
		f.send(run.ID, in.ID, in.Text)
		want = append(want, text)
	}
	f.settle()
	if got := f.pastes(); !slices.Equal(got, want) {
		t.Fatalf("pasted %q, want %q", got, want)
	}
}

func TestQueue(t *testing.T) {
	f := newFixture(t, "none")
	ctx := context.Background()
	run := f.launch()
	f.until(run.ID, "delivered", delivered)
	f.settle() // working

	send := func(id, replaces string) error {
		return f.c.Send(ctx, run.ID, Input{ID: id, Replaces: replaces, Text: "text " + id})
	}
	if err := errors.Join(send("a", ""), send("a", "")); err != nil {
		t.Fatal(err)
	}
	// Another tab that has not seen "a" cannot take its place.
	if err := send("b", ""); !errors.Is(err, runs.ErrConflict) {
		t.Fatalf("blind replace: %v", err)
	}
	if err := send("b", "a"); err != nil {
		t.Fatal(err)
	}
	if in, err := f.c.Cancel(ctx, run.ID, "b", "op"); err != nil || in.Text != "text b" {
		t.Fatalf("cancel = %+v, %v", in, err)
	}
	if _, err := f.c.Cancel(ctx, run.ID, "a", "op"); !errors.Is(err, runs.ErrConflict) {
		t.Fatalf("cancel of a replaced item: %v", err)
	}
	// A second withdrawal cannot take the same text, while the first can ask
	// again, even once the slot holds something else.
	if _, err := f.c.Cancel(ctx, run.ID, "b", "other"); !errors.Is(err, runs.ErrConflict) {
		t.Fatalf("second withdrawal: %v", err)
	}
	if err := send("x", ""); err != nil {
		t.Fatal(err)
	}
	if in, err := f.c.Cancel(ctx, run.ID, "b", "op"); err != nil || in.Text != "text b" {
		t.Fatalf("repeated cancel = %+v, %v", in, err)
	}
	// Queued after the caller last looked: the turn goes on, and the item stays.
	if err := f.c.InterruptUnlessQueued(ctx, run.ID, ""); !errors.Is(err, ErrQueued) {
		t.Fatalf("interrupt over a queued item: %v", err)
	}
	if got := f.view(run.ID).Queue.State; got != runs.Queued || f.activity(run.ID) == runs.ActivityIdle {
		t.Fatalf("after a refused interrupt: %s, %s", got, f.activity(run.ID))
	}
	if _, err := f.c.Cancel(ctx, run.ID, "x", "op"); err != nil {
		t.Fatal(err)
	}
	if err := f.c.InterruptUnlessQueued(ctx, run.ID, ""); err != nil {
		t.Fatal(err)
	}
	f.until(run.ID, "idle", func(View) bool { return f.activity(run.ID) == runs.ActivityIdle })
	if err := f.c.Interrupt(ctx, run.ID, ""); !errors.Is(err, ErrStale) {
		t.Fatalf("interrupt when idle: %v", err)
	}
	f.settle()
	if got := f.pastes(); len(got) != 1 {
		t.Fatalf("cancelled item sent: %q", got)
	}

	// Idle: sent at once, and a following one waits for the turn to end.
	if err := send("c", ""); err != nil {
		t.Fatal(err)
	}
	f.until(run.ID, "delivered c", func(v View) bool { return v.Queue.State == runs.Delivered })
	if err := send("d", ""); err != nil {
		t.Fatal(err)
	}
	f.settle()
	if got := f.view(run.ID).Queue.State; got != runs.Queued {
		t.Fatalf("d = %s while working", got)
	}
	f.restart()
	f.idle(run.ID)
	f.until(run.ID, "delivered d", func(v View) bool { return v.Queue.ID == "d" && v.Queue.State == runs.Delivered })
	f.settle()
	if got := f.pastes(); len(got) != 3 || got[2] != "text d" {
		t.Fatalf("pastes = %q", got)
	}

	// A queued item stays with its run.
	if err := send("e", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.End(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	next, err := f.c.Launch(ctx, f.request("k2"))
	if err != nil {
		t.Fatal(err)
	}
	f.until(next.ID, "delivered", delivered)
	f.idle(next.ID)
	f.settle()
	if v := f.view(next.ID); v.Queue != nil {
		t.Fatalf("new run has %+v", v.Queue)
	}
	if v := f.view(run.ID); v.Queue.State != runs.Failed || v.Queue.Text != "text e" {
		t.Fatalf("old queue = %+v", v.Queue)
	}
}

// The page decides from these whether a message waits, and which event is its round.
func TestViewReportsActivityAndSends(t *testing.T) {
	f := newFixture(t, "none")
	ctx := context.Background()
	run := f.launch()
	if v := f.view(run.ID); v.Activity != runs.ActivityStarting || v.LastSeq != 0 {
		t.Fatalf("activity = %q, last event %d", v.Activity, v.LastSeq)
	}
	f.until(run.ID, "delivered", delivered)
	f.settle()
	if err := f.c.Send(ctx, run.ID, Input{ID: "a", Text: "text a"}); err != nil {
		t.Fatal(err)
	}
	v := f.view(run.ID)
	if v.LastSeq < *v.Kickoff.AckSeq {
		t.Fatalf("last event %d, before the kickoff's %d", v.LastSeq, *v.Kickoff.AckSeq)
	}
	if v.Activity != runs.ActivityWorking || v.Queue.State != runs.Queued || v.Queue.AfterSeq != nil || v.Queue.AckSeq != nil {
		t.Fatalf("while working: %q, %+v", v.Activity, v.Queue)
	}
	f.idle(run.ID)
	v = f.until(run.ID, "delivered a", func(v View) bool { return v.Queue.State == runs.Delivered })
	for _, in := range []*runs.Input{v.Kickoff, v.Queue} {
		if in.AfterSeq == nil || in.AckSeq == nil || *in.AckSeq <= *in.AfterSeq {
			t.Fatalf("%s: after %v, acknowledged %v", in.ID, in.AfterSeq, in.AckSeq)
		}
	}
	if *v.Queue.AfterSeq < *v.Kickoff.AckSeq {
		t.Fatalf("the follow-up was sent after %d, before the kickoff's %d", *v.Queue.AfterSeq, *v.Kickoff.AckSeq)
	}
	f.idle(run.ID)
	if v = f.until(run.ID, "idle", func(v View) bool { return v.Activity == runs.ActivityIdle }); v.Queue.AckSeq == nil {
		t.Fatalf("queue = %+v", v.Queue)
	}
	if _, err := f.c.End(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if v := f.view(run.ID); v.Activity != "" {
		t.Fatalf("activity of an ended run = %q", v.Activity)
	}
}

// An adapter decides for the user only while a run is driven, not while it is
// read for ending.
func TestEndDoesNotDrive(t *testing.T) {
	f := newFixture(t, "none")
	run := f.launch()
	f.until(run.ID, "delivered", delivered)
	before := f.adapter.driven
	if before == 0 {
		t.Fatal("ticks did not drive the run")
	}
	if _, err := f.c.End(context.Background(), run.ID); err != nil {
		t.Fatal(err)
	}
	if f.adapter.driven != before {
		t.Fatal("ending drove the run")
	}
}

func TestEndSendsNothing(t *testing.T) {
	ctx := context.Background()
	t.Run("queued follow-up", func(t *testing.T) {
		f := newFixture(t, "none")
		run := f.launch()
		f.until(run.ID, "delivered", delivered)
		f.settle() // working
		if err := f.c.Send(ctx, run.ID, Input{ID: "a", Text: "next"}); err != nil {
			t.Fatal(err)
		}
		before := f.inputs()
		f.idle(run.ID) // not yet seen by a tick
		if _, err := f.c.End(ctx, run.ID); err != nil {
			t.Fatal(err)
		}
		if v := f.view(run.ID); v.Queue.State != runs.Failed || v.Queue.Text != "next" || !slices.Equal(f.inputs(), before) {
			t.Fatalf("queue %+v, inputs %q", v.Queue, f.inputs())
		}
	})
	t.Run("queued kickoff", func(t *testing.T) {
		f := newFixture(t, "none")
		run := f.launch()
		// The composer is up, but no tick has seen it.
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if _, err := f.m.Terminal(ctx, run.ID); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("no pane")
			}
		}
		f.shows(run.ID, "COMPOSER")
		if _, err := f.c.End(ctx, run.ID); err != nil {
			t.Fatal(err)
		}
		if v := f.view(run.ID); v.Kickoff.State != runs.Failed || len(f.inputs()) != 0 {
			t.Fatalf("kickoff %+v, inputs %q", v.Kickoff, f.inputs())
		}
	})
}

func TestDelayedRetryIsNotSentAgain(t *testing.T) {
	f := newFixture(t, "none")
	ctx := context.Background()
	run := f.launch()
	f.until(run.ID, "delivered", delivered)
	for _, id := range []string{"a", "b"} {
		f.idle(run.ID)
		if err := f.c.Send(ctx, run.ID, Input{ID: id, Text: "text " + id}); err != nil {
			t.Fatal(err)
		}
		f.until(run.ID, "delivered "+id, func(v View) bool { return v.Queue.ID == id && v.Queue.State == runs.Delivered })
	}
	f.idle(run.ID)
	for range 2 {
		if err := f.c.Send(ctx, run.ID, Input{ID: "a", Text: "text a"}); err != nil {
			t.Fatal(err)
		}
		if err := f.c.Send(ctx, run.ID, Input{ID: "a", Text: "other"}); !errors.Is(err, runs.ErrConflict) {
			t.Fatalf("reused id: %v", err)
		}
		f.settle()
		if v := f.view(run.ID); v.Queue.ID != "b" || len(f.pastes()) != 3 {
			t.Fatalf("queue %+v, pastes %q", v.Queue, f.pastes())
		}
		f.restart()
	}
}

func TestUnacknowledgedInputIsNeverResent(t *testing.T) {
	for _, scenario := range []string{"noack", "exit-on-submit"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t, scenario)
			if scenario == "noack" {
				f.ack = 300 * time.Millisecond
				f.restart()
			}
			run := f.launch()
			f.until(run.ID, "sent", func(v View) bool { return v.Kickoff.State != runs.Queued })
			f.restart()
			v := f.until(run.ID, "unknown", func(v View) bool { return v.Kickoff.State == runs.Unknown })
			f.settle()
			if got := f.pastes(); len(got) > 1 || v.Kickoff.Text != "please look" {
				t.Fatalf("pastes = %q, kickoff %+v", got, v.Kickoff)
			}
		})
	}
}

func TestNothingReachesAReplacedPane(t *testing.T) {
	f := newFixture(t, "trust-no")
	ctx := context.Background()
	run := f.launch()
	f.until(run.ID, "asked for trust", func(v View) bool { return v.Trust != nil })
	term, err := f.m.Terminal(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	socket := f.view(run.ID).Run.Socket
	out, err := exec.Command("tmux", "-S", socket, "respawn-pane", "-k", "-t", f.view(run.ID).Run.Pane.PaneID, "/bin/cat").CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for name, err := range map[string]error{"keys": term.Keys(ctx, "Enter"), "paste": term.Paste(ctx, "secret")} {
		if !errors.Is(err, runs.ErrNotSent) {
			t.Errorf("%s: %v", name, err)
		}
	}
	screen, _ := exec.Command("tmux", "-S", socket, "capture-pane", "-p", "-t", f.view(run.ID).Run.Pane.PaneID).Output()
	buffers, _ := exec.Command("tmux", "-S", socket, "list-buffers").Output()
	if strings.Contains(string(screen), "secret") || len(buffers) != 0 {
		t.Fatalf("screen %q, buffers %q", screen, buffers)
	}
}

func TestWorkerAddressesTheProductTracker(t *testing.T) {
	if _, err := exec.LookPath("bdd"); err != nil {
		t.Skip("bdd is not installed")
	}
	for _, column := range board.Columns {
		t.Run(string(column), func(t *testing.T) {
			f := newFixture(t, "none bdd")
			ctx := context.Background()
			// The selected folder has a tracker of its own.
			if out, err := exec.Command("bdd", "init", "--prefix", "other", f.folder.Path).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if column != board.Draft {
				if err := f.store.Move(ctx, f.card.ID, "", column); err != nil {
					t.Fatal(err)
				}
				f.card.Column = column
			}
			run := f.launch()
			f.until(run.ID, "delivered", delivered)
			if got := read(filepath.Join(f.adapter.dir, "bdd")); !strings.Contains(got, "Fix it") || !strings.Contains(got, "err=<nil>") {
				t.Fatalf("bdd in the worker: %s", got)
			}
			draft := strings.Contains(f.pastes()[0], "investigate and refine")
			if draft != (column == board.Draft) {
				t.Fatalf("kickoff for %s: %s", column, f.pastes()[0])
			}
			if err := f.c.Interrupt(ctx, run.ID, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := f.c.End(ctx, run.ID); err != nil {
				t.Fatal(err)
			}
			f.unchanged()
		})
	}
}

// A dialog swapped for another about the same folder, with no tick in between,
// takes no consent or cancel meant for the first.
func TestReplacedTrustDialog(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"symlinked path", "other wording"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "trust-yes")
			run := f.launch()
			first := f.until(run.ID, "asked for trust", func(v View) bool { return v.Trust != nil }).Trust.ID
			screen, shown := "trust:"+f.folder.Path+"\r\nagain", "TRUST "+f.folder.Path+"\nagain"
			if name == "symlinked path" {
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(f.folder.Path, link); err != nil {
					t.Fatal(err)
				}
				screen, shown = "trust:"+link, "TRUST "+link
			}
			f.write("screen", screen)
			f.shows(run.ID, shown)
			if err := f.c.Trust(ctx, run.ID, first); !errors.Is(err, ErrStale) {
				t.Fatalf("trust: %v", err)
			}
			if _, err := f.c.CancelLaunch(ctx, run.ID, first); !errors.Is(err, ErrStale) {
				t.Fatalf("cancel: %v", err)
			}
			if v := f.view(run.ID); !v.Run.Live() || len(f.inputs()) != 0 || v.Trust == nil || v.Trust.ID == first {
				t.Fatalf("run %+v, trust %+v, inputs %q", v.Run, v.Trust, f.inputs())
			}
		})
	}
}

// The launch key is the caller's own, and may name a follow-up as well.
func TestFollowUpSharingTheLaunchKey(t *testing.T) {
	f := newFixture(t, "trust-yes")
	ctx := context.Background()
	run := f.launch() // key k1
	v := f.until(run.ID, "asked for trust", func(v View) bool { return v.Trust != nil })
	if err := f.c.Send(ctx, run.ID, Input{ID: "k1", Text: "follow up"}); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Send(ctx, run.ID, Input{ID: v.Kickoff.ID, Replaces: "k1", Text: "x"}); !errors.Is(err, runs.ErrConflict) {
		t.Fatalf("follow-up taking the kickoff's id: %v", err)
	}
	if err := f.c.Trust(ctx, run.ID, v.Trust.ID); err != nil {
		t.Fatal(err)
	}
	v = f.until(run.ID, "delivered", delivered)
	if v.Queue.State != runs.Queued {
		t.Fatalf("queue = %+v", v.Queue)
	}
	f.idle(run.ID)
	f.until(run.ID, "delivered the follow-up", func(v View) bool { return v.Queue.State == runs.Delivered })
	if got := f.pastes(); len(got) != 2 || got[1] != "follow up" {
		t.Fatalf("pastes = %q", got)
	}
}

// Actions are checked against what the runtime has recorded by now, not by the
// last tick.
func TestRequestReplacedBetweenTicks(t *testing.T) {
	f := newFixture(t, "none")
	ctx := context.Background()
	run := f.launch()
	f.until(run.ID, "delivered", delivered)
	record(f.adapter.dir, runs.EventRequest, map[string]string{"id": "old", "type": "permission"}, "")
	f.until(run.ID, "pending", func(v View) bool { return v.Request != nil })
	if err := f.c.Send(ctx, run.ID, Input{ID: "a", Request: "old", Text: "first"}); err != nil {
		t.Fatal(err)
	}
	before := f.inputs()
	// Each acts on the request it saw, replaced since anything last looked.
	last := "old"
	for _, action := range []struct {
		name string
		do   func(request string) error
	}{
		{"interrupt", func(r string) error { return f.c.Interrupt(ctx, run.ID, r) }},
		{"respond", func(r string) error { return f.c.Respond(ctx, run.ID, r, Answer{}) }},
		{"send", func(r string) error {
			return f.c.Send(ctx, run.ID, Input{ID: "b", Replaces: "a", Request: r, Text: "second"})
		}},
	} {
		record(f.adapter.dir, runs.EventRequest, map[string]string{"id": action.name, "replaces": last, "type": "permission"}, "")
		if err := action.do(last); !errors.Is(err, ErrStale) {
			t.Errorf("%s: %v", action.name, err)
		}
		last = action.name
		f.until(run.ID, "pending "+last, func(v View) bool { return v.Request.ID == last })
	}
	// A retry of what was accepted still succeeds.
	if err := f.c.Send(ctx, run.ID, Input{ID: "a", Request: "old", Text: "first"}); err != nil {
		t.Fatal(err)
	}
	if v := f.view(run.ID); v.Queue.ID != "a" || v.Request.ID != last || f.adapter.responses != 0 || !slices.Equal(f.inputs(), before) {
		t.Fatalf("queue %+v, request %+v, inputs %q", v.Queue, v.Request, f.inputs())
	}
}

// A request stays answered however often the runtime renames it, unless the
// answer certainly was not sent.
func TestRenamedRequestIsAnsweredOnce(t *testing.T) {
	for name, failure := range map[string]error{"unconfirmed": nil, "not sent": runs.ErrNotSent} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "none")
			ctx := context.Background()
			run := f.launch()
			f.until(run.ID, "delivered", delivered)
			ask := func(id, replaces string) {
				request := map[string]string{"id": id, "type": "permission"}
				if replaces != "" {
					request["replaces"] = replaces
				}
				record(f.adapter.dir, runs.EventRequest, request, "")
				f.until(run.ID, "pending "+id, func(v View) bool { return v.Request != nil && v.Request.ID == id })
			}
			ask("a", "")
			f.adapter.respond = failure
			if err := f.c.Respond(ctx, run.ID, "a", Answer{}); !errors.Is(err, failure) {
				t.Fatal(err)
			}
			ask("b", "a")
			if failure == nil {
				if err := f.c.Respond(ctx, run.ID, "b", Answer{}); !errors.Is(err, ErrUnconfirmed) {
					t.Fatalf("reply to b: %v", err)
				}
			}
			ask("c", "b")
			f.restart()
			f.adapter.respond = nil
			want, answer, responses := ErrUnconfirmed, runs.Sending, 1
			if failure != nil {
				want, answer, responses = nil, runs.Failed, 2
			}
			f.until(run.ID, "seen after the restart", func(v View) bool { return v.Request != nil })
			if v := f.view(run.ID); v.Request.Answer != answer {
				t.Errorf("shown as %+v", v.Request)
			}
			if err := f.c.Respond(ctx, run.ID, "c", Answer{}); !errors.Is(err, want) || f.adapter.responses != responses {
				t.Fatalf("reply to c: %v, %d responses", err, f.adapter.responses)
			}
			if v := f.view(run.ID); v.Request.Answer != runs.Sending {
				t.Fatalf("after replying: %+v", v.Request)
			}
		})
	}
}

// An acknowledgment that is only half stored must not release the queue on an
// idle report from before it.
func TestFailedAcknowledgmentWriteHoldsTheQueue(t *testing.T) {
	f := newFixture(t, "noack")
	ctx := context.Background()
	run := f.launch()
	f.until(run.ID, "sent", func(v View) bool { return v.Kickoff.State == runs.Sending })
	if err := f.c.Send(ctx, run.ID, Input{ID: "a", Text: "next"}); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(f.root, "runs", "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TRIGGER broken BEFORE UPDATE OF accepted_seq ON interactions BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	f.idle(run.ID)
	record(f.adapter.dir, "message", map[string]string{"id": "k", "role": "user"}, f.view(run.ID).Kickoff.Wire)
	if err := f.c.Step(ctx, run.ID); err == nil {
		t.Fatal("the write did not fail")
	}
	exec(`DROP TRIGGER broken`)
	f.restart()
	f.until(run.ID, "delivered", delivered)
	f.settle()
	if got := f.pastes(); len(got) != 1 {
		t.Fatalf("pastes = %q", got)
	}
	f.idle(run.ID)
	f.until(run.ID, "sent the follow-up", func(v View) bool { return v.Queue.State == runs.Sending })
}

// A runtime that acknowledges by text alone cannot say which of two equal sends
// it means, so the newer one stays unconfirmed.
func TestLateAcknowledgmentDoesNotDeliverAnotherSend(t *testing.T) {
	f := newFixture(t, "noack")
	ctx := context.Background()
	f.ack = 300 * time.Millisecond
	f.restart()
	run := f.launch()
	acknowledge := func(key, text string) {
		appendLine(filepath.Join(f.adapter.dir, "record"), fakeRecord{Key: key, Kind: "message",
			Payload: json.RawMessage(`{"id":"` + key + `","role":"user"}`), Accepts: text})
	}
	f.until(run.ID, "sent", func(v View) bool { return v.Kickoff.State != runs.Queued })
	acknowledge("kickoff", f.view(run.ID).Kickoff.Wire)
	f.idle(run.ID)
	f.until(run.ID, "delivered", delivered)
	queued := func(state runs.Delivery) func(View) bool {
		return func(v View) bool { return v.Queue != nil && v.Queue.State == state }
	}
	send := func(id, replaces string) {
		t.Helper()
		if err := f.c.Send(ctx, run.ID, Input{ID: id, Replaces: replaces, Text: "again"}); err != nil {
			t.Fatal(err)
		}
	}
	send("a", "")
	f.until(run.ID, "gave up on a", queued(runs.Unknown))
	if _, err := f.c.Cancel(ctx, run.ID, "a", "op"); err != nil {
		t.Fatal(err)
	}
	f.ack = time.Minute
	f.restart()
	f.idle(run.ID)
	send("b", "")
	f.until(run.ID, "sent b", queued(runs.Sending))
	acknowledge("late", "again")
	f.settle()
	f.restart()
	f.settle()
	if v := f.view(run.ID); v.Queue.ID != "b" || v.Queue.State != runs.Sending {
		t.Fatalf("after a's acknowledgment: %+v", v.Queue)
	}
	acknowledge("own", "again")
	f.until(run.ID, "delivered b", queued(runs.Delivered))
}

// A replacement that arrives after its original has left the queue is refused,
// so that an edit never sends the same follow-up a second time.
func TestLateReplacementIsNotSent(t *testing.T) {
	for _, outcome := range []runs.Delivery{runs.Unknown, runs.Delivered} {
		t.Run(string(outcome), func(t *testing.T) {
			f := newFixture(t, "noack")
			ctx := context.Background()
			f.ack = 300 * time.Millisecond
			if outcome == runs.Delivered {
				f.ack = time.Minute
			}
			f.restart()
			run := f.launch()
			acknowledge := func(key, text string) {
				appendLine(filepath.Join(f.adapter.dir, "record"), fakeRecord{Key: key, Kind: "message",
					Payload: json.RawMessage(`{"id":"` + key + `","role":"user"}`), Accepts: text})
			}
			f.until(run.ID, "sent", func(v View) bool { return v.Kickoff.State != runs.Queued })
			acknowledge("kickoff", f.view(run.ID).Kickoff.Wire)
			f.until(run.ID, "delivered", delivered)

			original := Input{ID: "a", Text: "again"}
			if err := f.c.Send(ctx, run.ID, original); err != nil {
				t.Fatal(err)
			}
			f.idle(run.ID)
			queued := func(state runs.Delivery) func(View) bool {
				return func(v View) bool { return v.Queue != nil && v.Queue.State == state }
			}
			if outcome == runs.Delivered {
				f.until(run.ID, "sent a", queued(runs.Sending))
				acknowledge("a", "again")
			}
			f.until(run.ID, string(outcome), queued(outcome))
			sent := len(f.pastes())

			err := f.c.Send(ctx, run.ID, Input{ID: "b", Replaces: "a", Text: "again"})
			if !errors.Is(err, runs.ErrConflict) {
				t.Fatalf("late replacement = %v, want conflict", err)
			}
			// The original's own request is still safe to repeat.
			if err := f.c.Send(ctx, run.ID, original); err != nil {
				t.Fatal(err)
			}
			f.idle(run.ID)
			f.settle()
			if v := f.view(run.ID); v.Queue.ID != "a" || v.Queue.State != outcome {
				t.Fatalf("queue = %+v", v.Queue)
			}
			if got := f.pastes(); len(got) != sent {
				t.Fatalf("sent again: %q", got)
			}
		})
	}
}

// Requests that race past the first look for their key are still compared with
// what the winner stored.
func TestConcurrentRetries(t *testing.T) {
	for name, change := range map[string]func(*fixture, *Request){
		"same":         func(*fixture, *Request) {},
		"other prompt": func(_ *fixture, r *Request) { r.Prompt = "something else" },
		"mode changed": func(f *fixture, _ *Request) {
			if err := f.store.SetPermissionMode(context.Background(), board.ModeYOLO); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "none")
			lock, err := os.OpenFile(filepath.Join(f.root, "runs", "lock"), os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
				t.Fatal(err)
			}
			var got [2]runs.Run
			var errs [2]error
			var wg sync.WaitGroup
			requests := [2]Request{f.request("k1"), f.request("k1")}
			for i := range requests {
				if i == 1 {
					change(f, &requests[i])
				}
				wg.Go(func() { got[i], errs[i] = f.c.Launch(context.Background(), requests[i]) })
				// Long enough to reach the lock.
				time.Sleep(300 * time.Millisecond)
			}
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
				t.Fatal(err)
			}
			wg.Wait()
			if name == "other prompt" {
				// Either may win; the other conflicts.
				if (errs[0] == nil) == (errs[1] == nil) || !errors.Is(errors.Join(errs[:]...), runs.ErrConflict) {
					t.Fatalf("errors = %v", errs)
				}
				return
			}
			if errs[0] != nil || errs[1] != nil || got[0].ID != got[1].ID {
				t.Fatalf("runs %q and %q, errors %v", got[0].ID, got[1].ID, errs)
			}
		})
	}
}

// A retry arriving while the first launch is still being prepared, before or
// after its reservation, cannot succeed with a prompt that is then discarded.
func TestRetryDuringLaunch(t *testing.T) {
	for _, at := range []string{"first turn", "command"} {
		t.Run(at, func(t *testing.T) {
			f := newFixture(t, "none")
			ctx := context.Background()
			reached, release := make(chan struct{}), make(chan struct{})
			f.adapter.gateAt, f.adapter.gate = at, func() {
				close(reached)
				<-release
			}
			var first, other runs.Run
			var firstErr, otherErr error
			var wg, retry sync.WaitGroup
			wg.Go(func() { first, firstErr = f.c.Launch(ctx, f.request("k1")) })
			<-reached
			changed := f.request("k1")
			changed.Prompt = "something else"
			retry.Go(func() { other, otherErr = f.c.Launch(ctx, changed) })
			// Before the reservation the retry waits for nothing and wins.
			if at == "first turn" {
				retry.Wait()
			}
			time.Sleep(100 * time.Millisecond)
			close(release)
			wg.Wait()
			retry.Wait()
			won, lost, prompt := first, otherErr, "please look"
			if at == "first turn" {
				won, lost, prompt = other, firstErr, changed.Prompt
			}
			if !errors.Is(lost, runs.ErrConflict) || errors.Join(firstErr, otherErr).Error() != lost.Error() {
				t.Fatalf("errors = %v and %v", firstErr, otherErr)
			}
			if v := f.view(won.ID); v.Kickoff.Text != prompt {
				t.Fatalf("kickoff = %q", v.Kickoff.Text)
			}
		})
	}
}

// A send that may have arrived may have started a turn, so dismissing it does
// not make an earlier idle report good again.
func TestDismissedSendNeedsAFreshIdle(t *testing.T) {
	f := newFixture(t, "noack")
	ctx := context.Background()
	f.ack = 300 * time.Millisecond
	f.restart()
	run := f.launch()
	f.until(run.ID, "sent", func(v View) bool { return v.Kickoff.State != runs.Queued })
	appendLine(filepath.Join(f.adapter.dir, "record"), fakeRecord{Key: "ack", Kind: "message",
		Payload: json.RawMessage(`{"id":"ack","role":"user"}`), Accepts: f.view(run.ID).Kickoff.Wire})
	f.idle(run.ID)
	f.until(run.ID, "delivered", delivered)
	if err := f.c.Send(ctx, run.ID, Input{ID: "a", Text: "first"}); err != nil {
		t.Fatal(err)
	}
	f.until(run.ID, "gave up on a", func(v View) bool { return v.Queue.State == runs.Unknown })
	if _, err := f.c.Cancel(ctx, run.ID, "a", "op"); err != nil {
		t.Fatal(err)
	}
	f.restart()
	if err := f.c.Send(ctx, run.ID, Input{ID: "b", Text: "second"}); err != nil {
		t.Fatal(err)
	}
	f.settle()
	if v := f.view(run.ID); v.Queue.State != runs.Queued || len(f.pastes()) != 2 {
		t.Fatalf("before a fresh idle: %+v, pastes %q", v.Queue, f.pastes())
	}
	f.idle(run.ID)
	f.until(run.ID, "sent b", func(v View) bool { return v.Queue.State != runs.Queued })
	f.restart()
	f.idle(run.ID)
	f.settle()
	if got := f.pastes(); len(got) != 3 || got[2] != "second" {
		t.Fatalf("pastes = %q", got)
	}
}

// replaceDuringObserve swaps the screen after the next frame has been captured
// and before the adapter has finished with it.
func (f *fixture) replaceDuringObserve(id, screen, shows string) {
	f.adapter.gateAt, f.adapter.gate = "observe", func() {
		f.write("screen", screen)
		f.shows(id, shows)
	}
}

func TestTrustNeverConfirmsAScreenThatChanged(t *testing.T) {
	for _, scenario := range []string{"trust-yes", "trust-no"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFixture(t, scenario)
			ctx := context.Background()
			run := f.launch()
			shown := f.until(run.ID, "asked for trust", func(v View) bool { return v.Trust != nil })
			other := t.TempDir()
			f.replaceDuringObserve(run.ID, "trust:"+other, "TRUST "+other)
			if err := f.c.Trust(ctx, run.ID, shown.Trust.ID); !errors.Is(err, ErrStale) {
				t.Fatalf("trust: %v", err)
			}
			f.settle()
			if got := f.inputs(); len(got) != 0 {
				t.Fatalf("the replacement dialog received %q", got)
			}
		})
	}
}

func TestKickoffNeverReachesAScreenThatChanged(t *testing.T) {
	for name, next := range map[string]struct{ screen, shows string }{
		"replaced": {"trust", "TRUST "},
		// Every earlier row stays where it was; the selector fills blank ones.
		"inline": {"raw:COMPOSER\r\n\r\nTrust this folder?\r\n> No\r\n  Yes", "COMPOSER\n\nTrust"},
	} {
		t.Run(name, func(t *testing.T) {
			kickoffMeetsAChangedScreen(t, next.screen, next.shows)
		})
	}
}

func kickoffMeetsAChangedScreen(t *testing.T, screen, shows string) {
	f := newFixture(t, "")
	ctx := context.Background()
	run := f.launch()
	f.shows(run.ID, "COMPOSER")
	f.replaceDuringObserve(run.ID, screen, shows)
	if err := f.c.Step(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if len(f.adapter.submitted) != 0 {
		t.Fatal("submission attempted after the composer changed to a dialog")
	}
	f.settle()
	if got := f.inputs(); len(got) != 0 {
		t.Fatalf("the selector received %q", got)
	}
	if v := f.view(run.ID); v.Kickoff.State != runs.Queued {
		t.Fatalf("kickoff %+v", v.Kickoff)
	}
	f.write("screen", "composer")
	f.until(run.ID, "delivered", delivered)
	if got := f.pastes(); len(got) != 1 {
		t.Fatalf("pastes %q", got)
	}
}

func TestKickoffReachesAChangedComposer(t *testing.T) {
	f := newFixture(t, "")
	f.write("screen", "raw:COMPOSER\r\nTransient text")
	run := f.launch()
	f.shows(run.ID, "COMPOSER\nTransient text")
	f.replaceDuringObserve(run.ID, "composer", "COMPOSER\n\n")
	if err := f.c.Step(context.Background(), run.ID); err != nil {
		t.Fatal(err)
	}
	if v := f.view(run.ID); v.Kickoff.State != runs.Sending {
		t.Fatalf("kickoff after composer changed: %+v", v.Kickoff)
	}
	v := f.until(run.ID, "delivered", delivered)
	if got := f.pastes(); !slices.Equal(got, []string{v.Kickoff.Wire}) {
		t.Fatalf("pastes = %q", got)
	}
}

// Output cannot pose as the boundary between the parts of a capture.
func TestFrameHoldsWhateverTheWorkerPrints(t *testing.T) {
	f := newFixture(t, "")
	ctx := context.Background()
	run := f.launch()
	const shown = "COMPOSER\nlunar-rows\nlunar-done\nend of frame"
	f.write("screen", "raw:"+strings.ReplaceAll(shown, "\n", "\r\n"))
	f.shows(run.ID, shown)
	term, err := f.m.Terminal(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := term.Frame(ctx)
	if err != nil || strings.TrimRight(frame, "\n") != shown {
		t.Fatalf("frame %q, %v", frame, err)
	}
	if err := term.Keys(ctx, "Up"); err != nil {
		t.Fatal(err)
	}

	// A scrolled back pane shows something else than the program does.
	tmux := func(args ...string) {
		t.Helper()
		out, err := exec.Command("tmux", append([]string{"-S", run.Socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
	}
	tmux("copy-mode", "-t", run.Pane.PaneID)
	if err := term.Keys(ctx, "Down"); !errors.Is(err, runs.ErrNotSent) {
		t.Fatalf("keys in copy mode: %v", err)
	}
	if _, err := term.Frame(ctx); !errors.Is(err, runs.ErrNotSent) {
		t.Fatalf("frame in copy mode: %v", err)
	}
	tmux("send-keys", "-t", run.Pane.PaneID, "-X", "cancel")
	if err := term.Keys(ctx, "Down"); err != nil {
		t.Fatal(err)
	}
}

// What is on screen is compared as text, whatever it holds.
func TestWritesFollowTheLastFrame(t *testing.T) {
	f := newFixture(t, "")
	ctx := context.Background()
	run, err := f.c.Launch(ctx, f.request("k1"))
	if err != nil {
		t.Fatal(err)
	}
	f.shows(run.ID, "COMPOSER")
	busy := "odd %H %% #{pane_id} #[x] a,b} ; \\ ^$.*+?()|[] {2} é漢 ─│╭╮ \"'`~;"
	var rows []string
	for i := range 45 {
		rows = append(rows, fmt.Sprintf("%d %s", i, strings.Repeat("─", 190)))
	}
	for _, screen := range []string{busy + "\r\n\r\nrepeat\r\nrepeat\r\n" + strings.Repeat("wrapped ", 60) + ";", strings.Join(rows, "\r\n")} {
		term, err := f.m.Terminal(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		f.write("screen", screen)
		f.shows(run.ID, strings.ToUpper(string([]rune(screen)[:2])))
		time.Sleep(100 * time.Millisecond)
		if _, err := term.Frame(ctx); err != nil {
			t.Fatal(err)
		}
		if err := term.Keys(ctx, "Up"); err != nil {
			t.Fatalf("unchanged screen: %v", err)
		}
		f.write("screen", screen+"!")
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			other, err := f.m.Terminal(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			frame, err := other.Frame(ctx)
			if err != nil || time.Now().After(deadline) {
				t.Fatalf("never changed: %q, %v", frame, err)
			}
			if strings.Contains(frame, "!") {
				break
			}
		}
		if err := term.Keys(ctx, "Down"); !errors.Is(err, runs.ErrNotSent) {
			t.Fatalf("keys on a changed screen: %v", err)
		}
		if err := term.Paste(ctx, "late"); !errors.Is(err, runs.ErrNotSent) {
			t.Fatalf("paste on a changed screen: %v", err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if got := f.inputs(); !slices.Equal(got, []string{"Up", "Up"}) {
		t.Fatalf("inputs %q", got)
	}
}

// A highlight shown by styling alone cannot be checked when keys are written, so
// nothing is pressed, whether it stays or moves while the frame is read.
func TestStyleOnlyHighlightIsNeverConfirmed(t *testing.T) {
	for _, moves := range []bool{false, true} {
		t.Run(fmt.Sprint(moves), func(t *testing.T) {
			f := newFixture(t, "trust")
			run := f.launch()
			cwd := f.view(run.ID).Run.Cwd
			dialog := func(yes, no string) string {
				return "raw:TRUST " + cwd + "\r\n  " + yes + "Yes\x1b[0m\r\n  " + no + "No\x1b[0m"
			}
			f.write("styled", "Yes")
			f.write("screen", dialog("\x1b[7m", ""))
			f.shows(run.ID, "TRUST "+cwd+"\n  Yes")
			v := f.until(run.ID, "asking", func(v View) bool { return v.Trust != nil })
			if moves {
				f.adapter.gateAt, f.adapter.gate = "observe", func() {
					f.write("screen", dialog("", "\x1b[7m"))
					time.Sleep(200 * time.Millisecond)
				}
			}
			if err := f.c.Trust(context.Background(), run.ID, v.Trust.ID); !errors.Is(err, ErrStale) {
				t.Fatalf("trust: %v", err)
			}
			f.settle()
			if got := f.inputs(); len(got) != 0 {
				t.Fatalf("inputs %q", got)
			}
		})
	}
}

// Scrolling a pane back stops reads of its screen, not of what the runtime
// records, nor the wait for an acknowledgment.
func TestScrolledBackPaneStillSettlesSends(t *testing.T) {
	for _, tc := range []struct {
		name string
		ack  bool
		want runs.Delivery
	}{{"acknowledged", true, runs.Delivered}, {"timed out", false, runs.Unknown}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "noack")
			f.ack = 2 * time.Second
			f.restart()
			run := f.launch()
			f.until(run.ID, "sending", func(v View) bool { return v.Kickoff.State == runs.Sending })
			f.until(run.ID, "submitted", func(View) bool { return slices.Contains(f.inputs(), "Enter") })
			pane := f.view(run.ID).Run
			if out, err := exec.Command("tmux", "-S", pane.Socket, "copy-mode", "-t", pane.Pane.PaneID).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if tc.ack {
				record(f.adapter.dir, "message", map[string]string{"id": "m", "role": "user", "text": f.pastes()[0]}, f.pastes()[0])
			}
			f.until(run.ID, string(tc.want), func(v View) bool { return v.Kickoff.State == tc.want })
			if got := f.pastes(); len(got) != 1 {
				t.Fatalf("pastes %q", got)
			}
		})
	}
}

// The screen may be replaced during either reading that an interrupt makes.
func TestInterruptNeverReachesAReplacedScreen(t *testing.T) {
	for name, skip := range map[string]int{"first reading": 0, "last reading": 1} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "composer")
			run := f.launch()
			f.until(run.ID, "delivered", delivered)
			before := len(f.inputs())
			f.adapter.gateSkip = skip
			f.replaceDuringObserve(run.ID, "trust", "TRUST ")
			if err := f.c.Interrupt(context.Background(), run.ID, ""); !errors.Is(err, ErrStale) {
				t.Fatalf("interrupt: %v", err)
			}
			f.settle()
			if got := f.inputs()[before:]; len(got) != 0 {
				t.Fatalf("the trust dialog received %q", got)
			}
		})
	}
}

// A working turn redraws; the interrupt still gets through, once.
func TestInterruptFollowsAWorkingScreen(t *testing.T) {
	f := newFixture(t, "composer")
	run := f.launch()
	f.until(run.ID, "delivered", delivered)
	before := len(f.inputs())
	f.adapter.gateSkip = 1
	f.replaceDuringObserve(run.ID, "raw:COMPOSER\r\nstill working", "COMPOSER\nstill")
	if err := f.c.Interrupt(context.Background(), run.ID, ""); err != nil {
		t.Fatal(err)
	}
	f.settle()
	if got := f.inputs()[before:]; !slices.Equal(got, []string{"Escape"}) {
		t.Fatalf("inputs %q", got)
	}
}

func TestDecisionNeverReachesATrustDialog(t *testing.T) {
	f := newFixture(t, "composer")
	run := f.launch()
	f.until(run.ID, "delivered", delivered)
	record(f.adapter.dir, runs.EventRequest, map[string]string{"id": "r1"}, "")
	f.settle()
	f.replaceDuringObserve(run.ID, "trust", "TRUST ")
	if err := f.c.Respond(context.Background(), run.ID, "r1", Answer{}); !errors.Is(err, ErrStale) || f.adapter.responses != 0 {
		t.Fatalf("respond: %v, %d responses", err, f.adapter.responses)
	}
}

func TestCancelKeepsARunWhoseDialogChanged(t *testing.T) {
	for _, change := range []string{"other folder", "scrolled back"} {
		for name, skip := range map[string]int{"first reading": 0, "last reading": 1} {
			t.Run(change+", "+name, func(t *testing.T) {
				f := newFixture(t, "trust-yes")
				ctx := context.Background()
				run := f.launch()
				shown := f.until(run.ID, "asked for trust", func(v View) bool { return v.Trust != nil })
				f.adapter.gateSkip = skip
				if change == "other folder" {
					other := t.TempDir()
					f.replaceDuringObserve(run.ID, "trust:"+other, "TRUST "+other)
				} else {
					live := f.view(run.ID).Run
					f.adapter.gateAt, f.adapter.gate = "observe", func() {
						if out, err := exec.Command("tmux", "-S", live.Socket, "copy-mode", "-t", live.Pane.PaneID).CombinedOutput(); err != nil {
							t.Fatalf("copy mode: %v: %s", err, out)
						}
					}
				}
				if _, err := f.c.CancelLaunch(ctx, run.ID, shown.Trust.ID); !errors.Is(err, ErrStale) {
					t.Fatalf("cancel: %v", err)
				}
				if v := f.view(run.ID); !v.Run.Live() || len(f.inputs()) != 0 {
					t.Fatalf("run %+v, inputs %q", v.Run, f.inputs())
				}
			})
		}
	}
}

// A retried interrupt stays with the turn first found, and never moves on to a
// selector.
func TestInterruptKeepsItsTarget(t *testing.T) {
	for name, next := range map[string]struct {
		screen, shows string
		reports       []string
		skip          int
	}{
		"unrecorded selector":   {screen: "selector", shows: "SELECTOR", skip: 1},
		"later turn at refresh": {"raw:COMPOSER\r\nanother turn", "COMPOSER\nanother", []string{"idle", "working"}, 0},
		"later turn before key": {"raw:COMPOSER\r\nanother turn", "COMPOSER\nanother", []string{"idle", "working"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, "composer")
			run := f.launch()
			f.until(run.ID, "delivered", delivered)
			f.settle()
			before := len(f.inputs())
			f.adapter.gateAt, f.adapter.gateSkip = "observe", next.skip
			f.adapter.gate = func() {
				f.write("screen", next.screen)
				f.shows(run.ID, next.shows)
				for _, state := range next.reports {
					record(f.adapter.dir, runs.EventStatus, map[string]string{"state": state}, "")
				}
			}
			if err := f.c.Interrupt(context.Background(), run.ID, ""); !errors.Is(err, ErrStale) {
				t.Fatalf("interrupt: %v", err)
			}
			f.settle()
			if got := f.inputs()[before:]; len(got) != 0 {
				t.Fatalf("inputs %q", got)
			}
		})
	}
}

func TestInterruptOfASelectorNeedsItsRequest(t *testing.T) {
	f := newFixture(t, "composer")
	ctx := context.Background()
	run := f.launch()
	f.until(run.ID, "delivered", delivered)
	f.write("screen", "selector")
	f.shows(run.ID, "SELECTOR")
	before := len(f.inputs())
	if err := f.c.Interrupt(ctx, run.ID, ""); !errors.Is(err, ErrStale) {
		t.Fatalf("unrecorded: %v", err)
	}
	record(f.adapter.dir, runs.EventRequest, map[string]string{"id": "r1"}, "")
	if err := f.c.Interrupt(ctx, run.ID, ""); !errors.Is(err, ErrStale) {
		t.Fatalf("unnamed: %v", err)
	}
	if err := f.c.Interrupt(ctx, run.ID, "r1"); !errors.Is(err, ErrStale) {
		t.Fatalf("unidentified frame: %v", err)
	}
	f.write("screen", "selector:r1")
	f.shows(run.ID, "SELECTOR\nr1")
	// A selector that changes under the write is not tried again.
	f.adapter.gateSkip = 1
	f.replaceDuringObserve(run.ID, "raw:SELECTOR\r\nr1\r\nanother", "SELECTOR\nr1\nanother")
	if err := f.c.Interrupt(ctx, run.ID, "r1"); !errors.Is(err, ErrStale) {
		t.Fatalf("changed: %v", err)
	}
	f.settle()
	if got := f.inputs()[before:]; len(got) != 0 {
		t.Fatalf("inputs %q", got)
	}
	if err := f.c.Interrupt(ctx, run.ID, "r1"); err != nil {
		t.Fatal(err)
	}
	f.settle()
	if got := f.inputs()[before:]; !slices.Equal(got, []string{"Escape"}) {
		t.Fatalf("inputs %q", got)
	}
}

func TestInterruptRejectsRequestBeforeItsSelectorRedraw(t *testing.T) {
	f := newFixture(t, "composer")
	ctx := context.Background()
	run := f.launch()
	f.until(run.ID, "delivered", delivered)
	f.write("screen", "selector:r1")
	f.shows(run.ID, "SELECTOR\nr1")
	record(f.adapter.dir, runs.EventRequest, map[string]string{"id": "r1"}, "")
	f.until(run.ID, "first request", func(v View) bool { return v.Request != nil && v.Request.ID == "r1" })

	record(f.adapter.dir, runs.EventResolved, map[string]string{"id": "r1"}, "")
	record(f.adapter.dir, runs.EventRequest, map[string]string{"id": "r2"}, "")
	shown := f.until(run.ID, "second request", func(v View) bool { return v.Request != nil && v.Request.ID == "r2" })
	before := len(f.inputs())
	if err := f.c.Interrupt(ctx, run.ID, shown.Request.ID); !errors.Is(err, ErrStale) {
		t.Fatalf("interrupt before redraw: %v", err)
	}
	f.settle()
	if got := f.inputs()[before:]; len(got) != 0 {
		t.Fatalf("previous selector received %q", got)
	}

	f.write("screen", "composer")
	f.shows(run.ID, "COMPOSER")
	if err := f.c.Interrupt(ctx, run.ID, shown.Request.ID); !errors.Is(err, ErrStale) {
		t.Fatalf("interrupt without a selector: %v", err)
	}
	f.write("screen", "selector:r2")
	f.shows(run.ID, "SELECTOR\nr2")
	if err := f.c.Interrupt(ctx, run.ID, shown.Request.ID); err != nil {
		t.Fatalf("interrupt after redraw: %v", err)
	}
	f.settle()
	if got := f.inputs()[before:]; !slices.Equal(got, []string{"Escape"}) {
		t.Fatalf("inputs %q", got)
	}
}

// unnoticed fails the test if the run's transcript has a notice.
func (f *fixture) unnoticed(run string) {
	f.t.Helper()
	events, err := f.m.Events(context.Background(), run, runs.Page{})
	if err != nil {
		f.t.Fatal(err)
	}
	for _, e := range events {
		if e.Kind == "notice" {
			f.t.Fatalf("unexpected notice %s", e.Payload)
		}
	}
}

// A runtime that trims what it records acknowledges the outstanding sends in
// order, whatever their spelling, also after a restart.
func TestTrimmedReceipts(t *testing.T) {
	f := newFixture(t, "noack")
	run := f.launch()
	f.until(run.ID, "sent", func(v View) bool { return v.Kickoff.State != runs.Queued })
	acknowledge := func(key, text string) {
		appendLine(filepath.Join(f.adapter.dir, "record"), fakeRecord{Key: key, Kind: "message",
			Payload: json.RawMessage(`{"id":"` + key + `","role":"user"}`), Accepts: text, Trimmed: true})
	}
	kickoff := f.view(run.ID).Kickoff.Wire
	if !strings.Contains(kickoff, "\n"+RunMark(run.ID)+"\n") {
		t.Fatalf("kickoff does not name its run: %q", kickoff)
	}
	acknowledge("kickoff", strings.TrimSpace(kickoff))
	f.idle(run.ID)
	f.until(run.ID, "delivered", delivered)
	for i, text := range []string{" repeat ", "repeat\n", "repeat"} {
		id := strconv.Itoa(i)
		if err := f.c.Send(context.Background(), run.ID, Input{ID: id, Text: text}); err != nil {
			t.Fatal(err)
		}
		f.until(run.ID, "sending "+id, func(v View) bool { return v.Queue.ID == id && v.Queue.State == runs.Sending })
		f.restart()
		acknowledge(id, "repeat")
		f.idle(run.ID)
		f.until(run.ID, "delivered "+id, func(v View) bool { return v.Queue.State == runs.Delivered })
	}
	// Lines inside a message keep their indentation in what is compared.
	indented := "  one\n    two\n"
	if err := f.c.Send(context.Background(), run.ID, Input{ID: "indented", Text: indented}); err != nil {
		t.Fatal(err)
	}
	f.until(run.ID, "sending indented", func(v View) bool { return v.Queue.ID == "indented" && v.Queue.State == runs.Sending })
	acknowledge("indented", strings.TrimSpace(indented))
	f.until(run.ID, "delivered indented", func(v View) bool { return v.Queue.ID == "indented" && v.Queue.State == runs.Delivered })
	f.settle()
	f.settle()
	f.unnoticed(run.ID)
}

// A kickoff that lost white space is delivered like any other message.
func TestTrimmedKickoff(t *testing.T) {
	f := newFixture(t, "noack")
	request := f.request("k1")
	request.Prompt = "finish  \n\n"
	run, err := f.c.Launch(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	f.until(run.ID, "sent", func(v View) bool { return v.Kickoff.State != runs.Queued })
	wire := f.view(run.ID).Kickoff.Wire
	appendLine(filepath.Join(f.adapter.dir, "record"), fakeRecord{Key: "k", Kind: "message",
		Payload: json.RawMessage(`{"id":"k","role":"user"}`), Accepts: strings.TrimSpace(wire), Trimmed: true})
	f.until(run.ID, "delivered", delivered)
	f.settle()
	f.unnoticed(run.ID)
}

// A request whose form has left the screen is neither shown nor answerable, yet
// stays outstanding until its result is recorded.
func TestRequestOffScreenIsNotOffered(t *testing.T) {
	f := newFixture(t, "none")
	ctx := context.Background()
	run := f.launch()
	f.until(run.ID, "delivered", delivered)
	record(f.adapter.dir, runs.EventRequest, map[string]string{"id": "q", "type": "question"}, "")
	f.write("screen", "selector:q")
	f.shows(run.ID, "SELECTOR")
	f.until(run.ID, "asking", func(v View) bool { return v.Request != nil && v.Request.ID == "q" })

	f.write("screen", "raw:OFF\r\nq")
	f.shows(run.ID, "OFF")
	f.until(run.ID, "withdrawn", func(v View) bool { return v.Request == nil })
	if err := f.c.Respond(ctx, run.ID, "q", Answer{}); !errors.Is(err, ErrStale) || f.adapter.responses != 0 {
		t.Fatal(err, f.adapter.responses)
	}
	// A tab that sees no request can still queue a message.
	if err := f.c.Send(ctx, run.ID, Input{ID: "a", Text: "next"}); err != nil {
		t.Fatal(err)
	}
	if pending, err := f.m.Pending(ctx, run.ID); err != nil || pending == nil {
		t.Fatal("no longer outstanding", err)
	}
	// A restarted Lunar offers nothing before it has seen the screen for itself.
	f.restart()
	if v := f.view(run.ID); v.Request != nil {
		t.Fatal("offered unseen after a restart:", v.Request)
	}
	f.settle()
	if v := f.view(run.ID); v.Request != nil {
		t.Fatal("offered off screen after a restart:", v.Request)
	}
	f.write("screen", "selector:q")
	f.shows(run.ID, "SELECTOR")
	f.until(run.ID, "asking again", func(v View) bool { return v.Request != nil && v.Request.ID == "q" })
	f.restart()
	if v := f.view(run.ID); v.Request != nil {
		t.Fatal("offered unseen after a restart:", v.Request)
	}
	f.until(run.ID, "seen again", func(v View) bool { return v.Request != nil && v.Request.ID == "q" })
	record(f.adapter.dir, runs.EventResolved, map[string]string{"id": "q", "outcome": "answered"}, "")
	f.settle()
	if pending, err := f.m.Pending(ctx, run.ID); err != nil || pending != nil {
		t.Fatal(pending, err)
	}
}

// An answered request that can no longer be decided on keeps its delivery in
// view, and one never confirmed is given up on.
func TestUnconfirmedAnswerStaysInView(t *testing.T) {
	f := newFixture(t, "none")
	f.ack = 200 * time.Millisecond
	f.restart()
	ctx := context.Background()
	run := f.launch()
	f.until(run.ID, "delivered", delivered)
	record(f.adapter.dir, runs.EventRequest, map[string]string{"id": "a", "type": "permission"}, "")
	f.until(run.ID, "pending", func(v View) bool { return v.Request != nil })
	if err := f.c.Respond(ctx, run.ID, "a", Answer{}); err != nil {
		t.Fatal(err)
	}
	f.restart()
	// Not yet observed since the restart, so there is nothing to decide on.
	if v := f.view(run.ID); v.Request != nil || v.Awaiting == nil || v.Awaiting.Answer != runs.Sending {
		t.Fatalf("after a restart: %+v %+v", v.Request, v.Awaiting)
	}
	f.until(run.ID, "given up on", func(v View) bool {
		return v.Request != nil && v.Request.Answer == runs.Unknown && v.Request.Error == "no_acknowledgment"
	})
}

// A runtime stuck at a screen Lunar does not know is reported, not ended, and
// gets its prompt once it is ready after all.
func TestUnrecognizedStartIsReported(t *testing.T) {
	for _, screen := range []string{"sign in first", "selector"} {
		t.Run(screen, func(t *testing.T) {
			checkUnrecognizedStart(t, screen)
		})
	}
}

func checkUnrecognizedStart(t *testing.T, screen string) {
	f := newFixture(t, "none")
	f.c.opts.StartTimeout = 200 * time.Millisecond
	f.write("screen", screen)
	run := f.launch()
	v := f.until(run.ID, "reported", func(v View) bool { return v.Blocked != "" })
	if !v.Slow || v.Run.State != runs.Starting || v.Kickoff.State != runs.Queued || !strings.Contains(v.Blocked, v.Run.Attach()) {
		t.Fatalf("view = %+v", v)
	}
	if got := f.inputs(); len(got) != 0 {
		t.Fatalf("typed %q", got)
	}
	f.write("screen", "composer")
	if v := f.until(run.ID, "delivered", delivered); v.Blocked != "" || v.Slow {
		t.Fatalf("still reported: %+v", v)
	}
	if got := f.pastes(); len(got) != 1 || !strings.HasSuffix(got[0], "\n\nplease look") {
		t.Fatalf("pasted %q", got)
	}
	f.unchanged()
}

func TestStartupSelectorWithRequestIsNotSlow(t *testing.T) {
	f := newFixture(t, "none")
	f.c.opts.StartTimeout = 200 * time.Millisecond
	f.write("screen", "sign in first")
	run := f.launch()
	f.until(run.ID, "slow startup", func(v View) bool { return v.Slow })

	record(f.adapter.dir, runs.EventRequest, map[string]string{"id": "r1"}, "")
	f.write("screen", "selector:r1")
	f.shows(run.ID, "SELECTOR\nr1")
	f.until(run.ID, "recorded request", func(v View) bool { return v.Request != nil && v.Request.ID == "r1" })
	deadline := time.Now().Add(2 * f.c.opts.StartTimeout)
	f.until(run.ID, "selector beyond startup timeout", func(v View) bool {
		if v.Slow || v.Blocked != "" || v.Run.State != runs.Starting || v.Kickoff.State != runs.Queued {
			t.Fatalf("view = %+v", v)
		}
		return time.Now().After(deadline)
	})
	if got := f.inputs(); len(got) != 0 {
		t.Fatalf("typed %q", got)
	}
}
