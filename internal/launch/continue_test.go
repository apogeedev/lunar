package launch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/runs"
)

// forkingAdapter is a fakeAdapter with native continuation.
type forkingAdapter struct {
	*fakeAdapter
	gone *bool
}

func (a forkingAdapter) CheckFork(context.Context, runs.Run, string) error {
	if *a.gone {
		return ErrNativeUnavailable
	}
	return nil
}

// forking gives the fixture's runtime native continuation, until its next
// restart. The returned flag takes the source session away.
func (f *fixture) forking() *bool {
	gone := new(bool)
	f.c.opts.Adapters["fake"] = forkingAdapter{f.adapter, gone}
	return gone
}

// ended is a run that had its kickoff delivered in session "parent" and ended.
func (f *fixture) ended() runs.Run {
	f.t.Helper()
	f.write("session", "parent")
	run := f.launch()
	f.until(run.ID, "the kickoff", func(v View) bool { return v.Kickoff.State == runs.Delivered })
	if _, err := f.c.End(context.Background(), run.ID); err != nil {
		f.t.Fatal(err)
	}
	run, err := f.m.Run(context.Background(), run.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	// The next run starts with a record and an input log of its own.
	for _, name := range []string{"record", "input", "session"} {
		os.Remove(filepath.Join(f.adapter.dir, name))
	}
	return run
}

func (f *fixture) continuation(key string, source runs.Run, mode runs.StartMode) Continuation {
	c := Continuation{Key: key, CardID: f.card.ID, SourceID: source.ID, Mode: mode}
	if mode == runs.StartHandoff {
		c.Runtime, c.Model, c.Effort, c.Context = "fake", "other", "high", "Earlier: the user asked to look."
	}
	return c
}

func (f *fixture) ready(id string) View {
	f.t.Helper()
	v := f.until(id, "readiness", func(v View) bool { return v.Run.State == runs.Ready })
	// A ready composer is left alone.
	for range 3 {
		if err := f.c.Step(context.Background(), id); err != nil {
			f.t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := f.inputs(); len(got) != 0 && !strings.HasPrefix(f.read("scenario"), "trust") {
		f.t.Fatalf("something was written before the user spoke: %q", got)
	}
	return v
}

func (f *fixture) read(name string) string { return read(filepath.Join(f.adapter.dir, name)) }

func (f *fixture) send(id, input, text string) {
	f.t.Helper()
	if err := f.c.Send(context.Background(), id, Input{ID: input, Text: text}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) delivered(id string) {
	f.t.Helper()
	f.until(id, "delivery", func(v View) bool { return v.Queue != nil && v.Queue.State == runs.Delivered })
}

func TestHandoffWaitsForTheUser(t *testing.T) {
	f := newFixture(t, "")
	source := f.ended()
	ctx := context.Background()
	run, err := f.c.Continue(ctx, f.continuation("k2", source, runs.StartHandoff))
	if err != nil {
		t.Fatal(err)
	}
	if run.ID == source.ID || run.Cwd != source.Cwd || run.Model != "other" || run.Effort != "high" {
		t.Fatalf("run %+v", run)
	}
	start := f.adapter.starts[len(f.adapter.starts)-1]
	if start.Mode != runs.StartHandoff || start.Source != nil || !strings.Contains(start.System, "Earlier: the user asked") ||
		!strings.HasSuffix(start.System, "\n"+RunMark(run.ID)) {
		t.Fatalf("start %+v", start)
	}
	f.ready(run.ID)

	// The empty composer and the context still to be sent survive a restart.
	f.restart()
	v := f.ready(run.ID)
	if v.Kickoff != nil || v.Queue != nil || v.Opening == nil || !v.Opening.ContextPending ||
		v.Opening.Mode != runs.StartHandoff || v.Opening.SourceID != source.ID {
		t.Fatalf("view %+v opening %+v", v, v.Opening)
	}

	// A retry is the same context, however its lines end; other context is not.
	req := f.continuation("k2", source, runs.StartHandoff)
	if again, err := f.c.Continue(ctx, req); err != nil || again.ID != run.ID {
		t.Fatalf("retry: %v %v", again.ID, err)
	}
	for _, other := range []string{"Earlier: something else.", " "} {
		req.Context = other
		if _, err := f.c.Continue(ctx, req); !errors.Is(err, runs.ErrConflict) {
			t.Fatalf("reused key with context %q: %v", other, err)
		}
	}

	f.adapter.trimEnding = true
	text := "where were we? \\\n"
	f.send(run.ID, "m1", text)
	f.delivered(run.ID)
	f.send(run.ID, "m1", text)
	want := start.System + "\n\nwhere were we?"
	if got := f.pastes(); len(got) != 1 || got[0] != want {
		t.Fatalf("pasted %q", got)
	}
	if v := f.view(run.ID); v.Queue.Text != text || v.Queue.Wire != want || v.Opening.ContextPending {
		t.Fatalf("after the first send: %+v %+v", v.Queue, v.Opening)
	}
	f.restart()
	f.write("record", f.read("record")+`{"key":"idle","kind":"status","payload":{"state":"idle"}}`+"\n")
	f.send(run.ID, "m2", "go on")
	f.delivered(run.ID)
	if got := f.pastes(); len(got) != 2 || got[1] != "go on" {
		t.Fatalf("pasted %q", got)
	}
}

func TestHandoffKeepsContextUntilAcknowledged(t *testing.T) {
	f := newFixture(t, "")
	source := f.ended()
	f.write("scenario", "noack")
	f.ack = time.Millisecond
	f.restart()
	ctx := context.Background()
	run, err := f.c.Continue(ctx, f.continuation("k2", source, runs.StartHandoff))
	if err != nil {
		t.Fatal(err)
	}
	f.ready(run.ID)
	f.send(run.ID, "m1", "hello")
	f.until(run.ID, "an unknown delivery", func(v View) bool { return v.Queue.State == runs.Unknown })
	f.restart()
	if err := f.c.Step(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if v := f.view(run.ID); !v.Opening.ContextPending || v.Queue.State != runs.Unknown || len(f.pastes()) != 1 {
		t.Fatalf("view %+v, pasted %q", v, f.pastes())
	}
}

func TestContinuationEndedBeforeAnySend(t *testing.T) {
	f := newFixture(t, "")
	source := f.ended()
	ctx := context.Background()
	f.write("scenario", "trust")
	run, err := f.c.Continue(ctx, f.continuation("k2", source, runs.StartHandoff))
	if err != nil {
		t.Fatal(err)
	}
	v := f.until(run.ID, "trust", func(v View) bool { return v.Trust != nil })
	if _, err := f.c.CancelLaunch(ctx, run.ID, v.Trust.ID); err != nil {
		t.Fatal(err)
	}
	f.c.Wait()
	if got := f.inputs(); len(got) != 0 {
		t.Fatalf("written to the pane: %q", got)
	}
	// Its session never had the context, so forking it would start empty.
	f.forking()
	child, err := f.m.Run(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	child.RuntimeSession = "empty"
	if err := f.c.forkable(ctx, f.c.opts.Adapters["fake"], child); !errors.Is(err, ErrNativeUnavailable) {
		t.Fatalf("forkable: %v", err)
	}
}

func TestNativeContinuation(t *testing.T) {
	f := newFixture(t, "")
	source := f.ended()
	f.forking()
	ctx := context.Background()
	if err := f.store.SetPermissionMode(ctx, board.ModeYOLO); err != nil {
		t.Fatal(err)
	}
	req := f.continuation("k2", source, runs.StartNative)
	run, err := f.c.Continue(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if run.ID == source.ID || run.Cwd != source.Cwd || run.Runtime != source.Runtime || run.Model != source.Model ||
		run.Effort != source.Effort || run.Mode != string(board.ModeYOLO) {
		t.Fatalf("run %+v, source %+v", run, source)
	}
	start := f.adapter.starts[len(f.adapter.starts)-1]
	if start.Mode != runs.StartNative || start.Source == nil || start.Source.RuntimeSession != "parent" {
		t.Fatalf("start %+v", start)
	}
	f.write("session", "child")
	f.ready(run.ID)
	if again, err := f.c.Continue(ctx, req); err != nil || again.ID != run.ID {
		t.Fatalf("retry: %v %v", again.ID, err)
	}
	other := req
	other.Mode, other.Runtime, other.Context = runs.StartHandoff, "fake", "x"
	if _, err := f.c.Continue(ctx, other); !errors.Is(err, runs.ErrConflict) {
		t.Fatalf("reused key: %v", err)
	}
	if _, err := f.c.Launch(ctx, f.request("k2")); !errors.Is(err, runs.ErrConflict) {
		t.Fatalf("a launch reusing the key: %v", err)
	}
	if held, err := f.c.Continue(ctx, f.continuation("k3", source, runs.StartNative)); !errors.Is(err, runs.ErrCardBusy) || held.ID != run.ID {
		t.Fatalf("second live run: %v %v", held.ID, err)
	}
	f.send(run.ID, "m1", "go on")
	f.delivered(run.ID)
	if got := f.pastes(); len(got) != 1 || got[0] != "go on" {
		t.Fatalf("pasted %q", got)
	}
	if got, err := f.m.Run(ctx, run.ID); err != nil || got.RuntimeSession != "child" {
		t.Fatalf("session %q %v", got.RuntimeSession, err)
	}
}

func TestNativeForkWaitsForItsSession(t *testing.T) {
	f := newFixture(t, "")
	source := f.ended()
	f.forking()
	ctx := context.Background()
	run, err := f.c.Continue(ctx, f.continuation("k2", source, runs.StartNative))
	if err != nil {
		t.Fatal(err)
	}
	f.send(run.ID, "m1", "go on")
	held := func() {
		t.Helper()
		// The composer is up, but nothing says whose it is.
		f.until(run.ID, "the composer", func(View) bool {
			term, err := f.m.Terminal(ctx, run.ID)
			if err != nil {
				return false
			}
			frame, err := term.Frame(ctx)
			return err == nil && strings.HasPrefix(frame, "COMPOSER")
		})
		if err := f.c.Step(ctx, run.ID); err != nil {
			t.Fatal(err)
		}
		if v := f.view(run.ID); v.Run.State != runs.Starting || v.Queue.State != runs.Queued || len(f.inputs()) != 0 {
			t.Fatalf("unbound: %+v %+v, written %q", v.Run, v.Queue, f.inputs())
		}
	}
	held()
	f.restart()
	f.forking()
	held()
	f.write("session", "child")
	f.delivered(run.ID)
	if got, err := f.m.Run(ctx, run.ID); err != nil || got.RuntimeSession != "child" || len(f.pastes()) != 1 {
		t.Fatalf("session %q %v, pasted %q", got.RuntimeSession, err, f.pastes())
	}
	// After the source run's own send, the fork's first, made on the very tick
	// that learned its ID, already has it.
	if got := f.adapter.submitted; len(got) != 2 || got[1] != "child" {
		t.Fatalf("submitted to sessions %q", got)
	}
}

func TestNativeForkNeverTakesTheSourceSession(t *testing.T) {
	f := newFixture(t, "")
	source := f.ended()
	f.forking()
	ctx := context.Background()
	run, err := f.c.Continue(ctx, f.continuation("k2", source, runs.StartNative))
	if err != nil {
		t.Fatal(err)
	}
	f.write("session", "parent")
	if err := f.c.Send(ctx, run.ID, Input{ID: "m1", Text: "go on"}); err == nil {
		t.Fatal("sent to the source's session")
	}
	if err := f.c.Step(ctx, run.ID); err == nil || len(f.inputs()) != 0 {
		t.Fatalf("step: %v, written %q", err, f.inputs())
	}
}

func TestContinuationRecordsLineage(t *testing.T) {
	for _, mode := range []runs.StartMode{runs.StartNative, runs.StartHandoff} {
		t.Run(string(mode), func(t *testing.T) {
			f := newFixture(t, "")
			f.forking()
			source := f.ended()
			ctx := context.Background()
			add := func(key string) int64 {
				t.Helper()
				e, _, err := f.m.Append(ctx, source.ID, key, "notice", json.RawMessage(`{"text":"late"}`))
				if err != nil {
					t.Fatal(err)
				}
				return e.Seq
			}
			cutoff := add("final")
			run, err := f.c.Continue(ctx, f.continuation("k2", source, mode))
			if err != nil {
				t.Fatal(err)
			}
			add("after")

			want := runs.Lineage{ParentID: source.ID, Kind: runs.ResumeKind(mode), SourceSeq: cutoff}
			if run.Lineage == nil || *run.Lineage != want {
				t.Fatalf("lineage %+v, want %+v", run.Lineage, want)
			}
			segments, err := f.m.Ancestry(ctx, f.card.ID, run.ID)
			if err != nil || len(segments) != 1 || segments[0].Run.ID != source.ID || segments[0].Through != cutoff {
				t.Fatalf("ancestry %+v: %v", segments, err)
			}
			history, err := f.m.History(ctx, f.card.ID, "", 0)
			if err != nil || len(history.Runs) != 2 || history.Runs[0].ID != run.ID ||
				history.Runs[0].Lineage == nil || *history.Runs[0].Lineage != want || history.Runs[0].ParentRuntime != "fake" {
				t.Fatalf("history %+v: %v", history, err)
			}
		})
	}
}

func TestContinuationRefusals(t *testing.T) {
	f := newFixture(t, "")
	source := f.ended()
	ctx := context.Background()
	refused := func(what string, req Continuation, want error) {
		t.Helper()
		before := len(f.adapter.starts)
		run, err := f.c.Continue(ctx, req)
		if !errors.Is(err, want) || run.ID != "" || len(f.adapter.starts) != before {
			t.Fatalf("%s: run %q, %v", what, run.ID, err)
		}
	}
	native := f.continuation("k2", source, runs.StartNative)
	refused("a runtime without forks", native, ErrNativeUnavailable)
	*f.forking() = true
	refused("a session that is gone", native, ErrNativeUnavailable)
	empty := f.continuation("k2", source, runs.StartHandoff)
	empty.Context = " "
	refused("a handoff without context", empty, runs.ErrInvalid)
	elsewhere := f.continuation("k2", source, runs.StartHandoff)
	elsewhere.CardID = "other"
	refused("another card's run", elsewhere, runs.ErrNotFound)
	shown := f.continuation("k2", source, runs.StartHandoff)
	shown.Permission = board.ModeYOLO
	refused("a mode that was not shown", shown, ErrModeChanged)
	if err := os.RemoveAll(source.Cwd); err != nil {
		t.Fatal(err)
	}
	if run, err := f.c.Continue(ctx, f.continuation("k2", source, runs.StartHandoff)); err == nil || run.ID != "" {
		t.Fatalf("missing folder: %q %v", run.ID, err)
	}
}

// briefedAdapter is a fakeAdapter that takes context beside the turn.
type briefedAdapter struct {
	*fakeAdapter
	briefings *[]string
}

func (a briefedAdapter) FirstTurn(_, prompt string) string { return prompt }

func (a briefedAdapter) SubmitBriefing(ctx context.Context, run runs.Run, term Terminal, system, text string) error {
	*a.briefings = append(*a.briefings, system)
	return a.Submit(ctx, run, term, text)
}

func TestHandoffBriefsOnlyTheFirstTurn(t *testing.T) {
	f := newFixture(t, "")
	source := f.ended()
	var briefings []string
	brief := func() { f.c.opts.Adapters["fake"] = briefedAdapter{f.adapter, &briefings} }
	brief()
	run, err := f.c.Continue(context.Background(), f.continuation("k2", source, runs.StartHandoff))
	if err != nil {
		t.Fatal(err)
	}
	start := f.adapter.starts[len(f.adapter.starts)-1]
	if strings.Contains(start.Standing, "Earlier:") || !strings.HasSuffix(start.Standing, "\n"+RunMark(run.ID)) {
		t.Fatalf("standing %q", start.Standing)
	}
	f.ready(run.ID)
	f.restart()
	brief()
	f.send(run.ID, "m1", "first")
	f.delivered(run.ID)
	f.restart()
	brief()
	f.write("record", f.read("record")+`{"key":"idle","kind":"status","payload":{"state":"idle"}}`+"\n")
	f.send(run.ID, "m2", "second")
	f.delivered(run.ID)
	if len(briefings) != 1 || briefings[0] != start.System || len(f.pastes()) != 2 {
		t.Fatalf("briefed %q, pasted %q", briefings, f.pastes())
	}
}

func TestContinuationFolderReplacedWhileBuilding(t *testing.T) {
	f := newFixture(t, "")
	source := f.ended()
	replacement := t.TempDir()
	f.adapter.gateAt, f.adapter.gate = "command", func() {
		if err := os.Rename(source.Cwd, source.Cwd+".moved"); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(replacement, source.Cwd); err != nil {
			t.Error(err)
		}
	}
	run, err := f.c.Continue(context.Background(), f.continuation("k2", source, runs.StartHandoff))
	if !errors.Is(err, runs.ErrNoDirectory) || run.State != runs.Ended {
		t.Fatalf("run %+v, %v", run, err)
	}
	if _, err := f.m.Terminal(context.Background(), run.ID); err == nil {
		t.Fatal("a runtime was started")
	}
}

// The provider exits while the continuation's folder-trust dialog is up: the
// run ends without a model turn, its context stays undelivered, the source is
// unchanged, and the card is free for another continuation.
func TestContinuationProviderExitsDuringTrust(t *testing.T) {
	f := newFixture(t, "")
	source := f.ended()
	before := f.eventCount(source.ID)
	ctx := context.Background()
	f.write("scenario", "trust")
	run, err := f.c.Continue(ctx, f.continuation("k2", source, runs.StartHandoff))
	if err != nil {
		t.Fatal(err)
	}
	v := f.until(run.ID, "trust", func(v View) bool { return v.Trust != nil })
	if v.Run.Pane.PanePID == 0 {
		t.Fatalf("no pane process: %+v", v.Run.Pane)
	}
	if err := syscall.Kill(v.Run.Pane.PanePID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	v = f.until(run.ID, "the end", func(v View) bool { return v.Run.State == runs.Ended })
	if got := f.inputs(); len(got) != 0 {
		t.Fatalf("written to the pane: %q", got)
	}
	if v.Queue != nil || v.Opening == nil || !v.Opening.ContextPending {
		t.Fatalf("queue %+v, opening %+v", v.Queue, v.Opening)
	}
	events, err := f.m.Events(ctx, run.ID, runs.Page{})
	if err != nil {
		t.Fatal(err)
	}
	// Only a notice that says why it stopped: no message from either side.
	if len(events) != 1 || events[0].Kind != "notice" || !strings.Contains(string(events[0].Payload), "stopped before it was ready") {
		t.Fatalf("events of the ended continuation: %+v", events)
	}
	if f.eventCount(source.ID) != before {
		t.Fatal("the source transcript changed")
	}
	f.write("scenario", "")
	again, err := f.c.Continue(ctx, f.continuation("k3", source, runs.StartHandoff))
	if err != nil || again.ID == run.ID {
		t.Fatalf("the card was not freed: %q, %v", again.ID, err)
	}
	f.ready(again.ID)
	if live, err := f.m.Live(ctx); err != nil || len(live) != 1 || live[0].ID != again.ID {
		t.Fatalf("live runs %+v, %v", live, err)
	}
}

// A run in the data folder is continued there, though no folder is registered
// for it.
func TestRunInDataFolderContinuesThere(t *testing.T) {
	f := newFixture(t, "")
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(f.root)
	if err != nil {
		t.Fatal(err)
	}
	req := f.request("k1")
	req.FolderID = board.DataFolder
	first, err := f.c.Launch(ctx, req)
	if err != nil || first.Cwd != root {
		t.Fatalf("launch: %+v, %v", first, err)
	}
	if again, err := f.c.Launch(ctx, req); err != nil || again.ID != first.ID {
		t.Fatalf("retry: %+v, %v", again, err)
	}
	f.until(first.ID, "delivery", delivered)
	if _, err := f.m.End(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	next, err := f.c.Continue(ctx, Continuation{Key: "k2", CardID: f.card.ID, SourceID: first.ID,
		Mode: runs.StartHandoff, Runtime: "fake", Model: "m", Context: "earlier"})
	if err != nil || next.ID == first.ID || next.Cwd != root {
		t.Fatalf("continue: %+v, %v", next, err)
	}
}

func TestArchivedCardRefusesLaunchAndContinue(t *testing.T) {
	f := newFixture(t, "")
	ctx := context.Background()
	source := f.ended()
	if err := f.store.Move(ctx, f.card.ID, "", board.Done); err != nil {
		t.Fatal(err)
	}
	if err := f.store.Archive(ctx, f.card.ID); err != nil {
		t.Fatal(err)
	}
	starts := len(f.adapter.starts)
	if _, err := f.c.Launch(ctx, f.request("k-archived")); !errors.Is(err, board.ErrCardNotFound) {
		t.Fatalf("launch archived = %v, want ErrCardNotFound", err)
	}
	if _, err := f.c.Continue(ctx, f.continuation("k-resumed", source, runs.StartHandoff)); !errors.Is(err, board.ErrCardNotFound) {
		t.Fatalf("continue archived = %v, want ErrCardNotFound", err)
	}
	if len(f.adapter.starts) != starts {
		t.Fatal("an archived card started a session")
	}
	for _, key := range []string{"k-archived", "k-resumed"} {
		if _, err := f.c.runs.ByKey(ctx, f.card.ID, key); !errors.Is(err, runs.ErrNotFound) {
			t.Fatalf("archived card reserved %s: %v", key, err)
		}
	}
}

type recoveryForker struct {
	*fakeAdapter
	probeErr, commandErr, observeErr error
}

func (a recoveryForker) CheckFork(context.Context, runs.Run, string) error { return a.probeErr }

func (a recoveryForker) Command(ctx context.Context, s Start) (runs.Command, error) {
	if s.Mode == runs.StartNative && a.commandErr != nil {
		return runs.Command{}, a.commandErr
	}
	return a.fakeAdapter.Command(ctx, s)
}

func (a recoveryForker) Observe(ctx context.Context, run runs.Run, frame, cursor string) (Observation, error) {
	if run.Recovery && run.Lineage.Kind == runs.Native && a.observeErr != nil {
		return Observation{}, a.observeErr
	}
	return a.fakeAdapter.Observe(ctx, run, frame, cursor)
}

func (f *fixture) interruptRun(id string) runs.Run {
	f.t.Helper()
	ctx := context.Background()
	pid, err := f.m.WorkerPID(ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		f.t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := f.m.Reconcile(ctx); err != nil {
			f.t.Fatal(err)
		}
		run, err := f.m.Run(ctx, id)
		if err != nil {
			f.t.Fatal(err)
		}
		if !run.Live() {
			return run
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("run remained live: %+v", run)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (f *fixture) interruptedSource(history bool) runs.Run {
	f.t.Helper()
	f.write("session", "parent")
	req := f.request("recover-source")
	req.Model, req.Effort = "saved-model", "high"
	run, err := f.c.Launch(context.Background(), req)
	if err != nil {
		f.t.Fatal(err)
	}
	if history {
		f.until(run.ID, "the opening message", func(v View) bool { return v.Kickoff.State == runs.Delivered })
	} else {
		f.shows(run.ID, "COMPOSER")
		if err := f.m.SetRuntimeSession(context.Background(), run.ID, "parent"); err != nil {
			f.t.Fatal(err)
		}
	}
	run = f.interruptRun(run.ID)
	if !run.Interrupted {
		f.t.Fatalf("source has no interruption: %+v", run)
	}
	if err := f.c.Step(context.Background(), run.ID); err != nil {
		f.t.Fatal(err)
	}
	for _, name := range []string{"record", "input", "session"} {
		os.Remove(filepath.Join(f.adapter.dir, name))
	}
	return run
}

func TestRecoverInterrupted(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		probe, launch, observe error
		fallback               bool
	}{
		{name: "native"},
		{name: "probe refusal", probe: ErrNativeUnavailable, fallback: true},
		{name: "pre-spawn refusal", launch: ErrNativeUnavailable, fallback: true},
		{name: "refusal after spawn", observe: ErrNativeUnavailable, fallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newFixture(t, "")
			source := f.interruptedSource(true)
			if err := f.store.SetPermissionMode(ctx, board.ModeYOLO); err != nil {
				t.Fatal(err)
			}
			f.c.opts.Adapters["fake"] = recoveryForker{f.adapter, tc.probe, tc.launch, tc.observe}
			f.c.opts.ValidateTarget = func(_ context.Context, runtime, model, effort string) error {
				if runtime != source.Runtime || model != source.Model || effort != source.Effort {
					t.Fatalf("validating %q %q %q, source %+v", runtime, model, effort, source.Spec)
				}
				return nil
			}
			run, err := f.c.RecoverInterrupted(ctx, source.CardID, source.ID, "click")
			if err != nil {
				t.Fatal(err)
			}
			if tc.observe != nil {
				f.until(run.ID, "the refused launch to end", func(v View) bool { return !v.Run.Live() })
				f.restart() // refusal is durable before the second path is reserved
				run, err = f.c.RecoverInterrupted(ctx, source.CardID, source.ID, "click")
				if err != nil {
					t.Fatal(err)
				}
			}
			if run.ID == source.ID || run.Cwd != source.Cwd || run.Runtime != source.Runtime ||
				run.Model != source.Model || run.Effort != source.Effort || run.Mode != string(board.ModeYOLO) {
				t.Fatalf("saved settings not applied: %+v", run)
			}
			kind := runs.Native
			if tc.fallback {
				kind = runs.Handoff
			} else {
				f.write("session", "child")
			}
			if l := run.Lineage; l == nil || l.ParentID != source.ID || l.Kind != kind || l.AutomaticFallback != tc.fallback {
				t.Fatalf("lineage = %+v", l)
			}
			f.ready(run.ID)
			f.restart()
			if again, err := f.c.RecoverInterrupted(ctx, source.CardID, source.ID, "click"); err != nil || again.ID != run.ID {
				t.Fatalf("retry after readiness and restart = %+v, %v", again, err)
			}
			if _, err := f.c.RecoverInterrupted(ctx, source.CardID, source.ID, "another click"); !errors.Is(err, runs.ErrNotInterrupted) {
				t.Fatalf("stale source = %v", err)
			}
			if !tc.fallback {
				return
			}
			v := f.ready(run.ID)
			if v.Queue != nil || v.Kickoff != nil || v.Opening == nil || !v.Opening.ContextPending {
				t.Fatalf("first turn after restart = %+v", v)
			}
			f.send(run.ID, "first", "continue here")
			f.delivered(run.ID)
			if got := f.pastes(); len(got) != 1 || !strings.Contains(got[0], "please look") ||
				!strings.HasSuffix(got[0], "continue here") || strings.Contains(got[0], "couldn’t be resumed natively") {
				t.Fatalf("first send = %q", got)
			}
		})
	}
}

func TestRecoverInterruptedOnlyFallsBackOnDefinitiveRefusal(t *testing.T) {
	for _, tc := range []struct {
		name                string
		history             bool
		probe, launch, want error
		count               int
	}{
		{"no readable history", false, ErrNativeUnavailable, nil, ErrNoContext, 1},
		{"probe timeout", true, context.DeadlineExceeded, nil, context.DeadlineExceeded, 1},
		{"export command failed", true, errors.Join(ErrNativeUnavailable, context.DeadlineExceeded), nil, context.DeadlineExceeded, 1},
		{"runtime disappeared", true, nil, runs.ErrNoRuntime, runs.ErrNoRuntime, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "")
			source := f.interruptedSource(tc.history)
			f.c.opts.Adapters["fake"] = recoveryForker{fakeAdapter: f.adapter, probeErr: tc.probe, commandErr: tc.launch}
			if _, err := f.c.RecoverInterrupted(t.Context(), source.CardID, source.ID, "click"); !errors.Is(err, tc.want) {
				t.Fatalf("recovery = %v, want %v", err, tc.want)
			}
			all, err := f.m.All(t.Context())
			if err != nil || len(all) != tc.count || !all[0].Interrupted {
				t.Fatalf("runs after failure = %+v, %v", all, err)
			}
		})
	}
}

func TestRecoverInterruptedWithPendingContext(t *testing.T) {
	f := newFixture(t, "")
	ctx := t.Context()
	source := f.interruptedSource(true)
	first, err := f.c.Continue(ctx, f.continuation("manual", source, runs.StartHandoff))
	if err != nil {
		t.Fatal(err)
	}
	f.write("session", "pending")
	f.ready(first.ID)
	first = f.interruptRun(first.ID)
	f.forking()
	next, err := f.c.RecoverInterrupted(ctx, first.CardID, first.ID, "click")
	if err != nil || next.Lineage == nil || !next.Lineage.AutomaticFallback || next.Lineage.ParentID != first.ID {
		t.Fatalf("recover pending context = %+v, %v", next, err)
	}
	opening, err := f.m.Opening(ctx, next.ID)
	if err != nil || opening == nil || !strings.Contains(opening.System, "please look") {
		t.Fatalf("inherited context = %+v, %v", opening, err)
	}
}
