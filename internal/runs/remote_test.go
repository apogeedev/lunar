package runs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/apogeedev/lunar/internal/remote"
)

// remoteFixture is a data root whose tmux is a stand-in that only records
// being called: remote runs must never call it.
type remoteFixture struct {
	t    *testing.T
	root string
	log  string
	opts Options
	m    *Manager
}

func newRemoteFixture(t *testing.T) *remoteFixture {
	t.Helper()
	root, bin := t.TempDir(), t.TempDir()
	f := &remoteFixture{t: t, root: root, log: filepath.Join(bin, "calls")}
	tmux := filepath.Join(bin, "tmux")
	script := "#!/bin/sh\necho \"$@\" >>'" + f.log + "'\nexit 1\n"
	if err := os.WriteFile(tmux, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	sockets, err := os.MkdirTemp("/tmp", "lrr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockets) })
	f.opts = Options{Tmux: tmux, SocketDir: sockets}
	t.Cleanup(func() {
		if f.m != nil {
			f.m.Close()
		}
	})
	f.open()
	return f
}

func (f *remoteFixture) open() {
	f.t.Helper()
	if f.m != nil {
		f.m.Close()
	}
	m, err := Open(context.Background(), f.root, f.opts)
	if err != nil {
		f.t.Fatal(err)
	}
	f.m = m
}

// tmuxCalls is what the stand-in tmux was asked so far.
func (f *remoteFixture) tmuxCalls() string {
	raw, err := os.ReadFile(f.log)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return string(raw)
}

var labTarget = RemoteTarget{
	Installation: "i0123456789abcdef0123456789abcdef", Machine: "m0123456789abcdef0123456789abcdef", Identity: "lab-1",
	Target: "t0123456789abcdef0123456789abcdef", Label: "lab: work", Cwd: "/srv/work", Trust: "trust1",
}

func remoteSpec(card string) Spec {
	return Spec{CardID: card, Runtime: "claude", Model: "m", Effort: "high", Mode: "auto"}
}

func (f *remoteFixture) reserve(card, key string) Run {
	f.t.Helper()
	run, err := f.m.ReserveRemote(context.Background(), remoteSpec(card), labTarget, key, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return run
}

func (f *remoteFixture) run(id string) Run {
	f.t.Helper()
	run, err := f.m.Run(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return run
}

func status(run Run, state string) remote.RunStatus {
	return remote.RunStatus{Run: run.Remote.Ref(run.ID), State: state, Operation: run.Remote.Operation}
}

// labRelay is the relay of labTarget.
var labRelay = Source{remote.Identity{Installation: labTarget.Installation, Machine: labTarget.Machine}, labTarget.Identity}

func batch(run Run, from, to uint64, cursor string) remote.Batch {
	b := remote.Batch{Run: run.Remote.Ref(run.ID), Cursor: cursor}
	for seq := from; seq <= to; seq++ {
		b.Events = append(b.Events, remote.Event{Seq: seq, SourceKey: fmt.Sprint("r", seq), Kind: "message",
			Payload: json.RawMessage(fmt.Sprintf(`{"id":"m%d","role":"assistant","text":"part %d"}`, seq, seq))})
	}
	return b
}

func TestRemoteReservationHoldsTheCard(t *testing.T) {
	f := newRemoteFixture(t)
	ctx := context.Background()
	run := f.reserve("c", "k1")
	if run.State != Reserved || run.Cwd != "" || run.Socket != "" || run.Remote == nil {
		t.Fatalf("reserved %+v", run)
	}
	r := run.Remote
	if r.RemoteTarget != labTarget || r.Generation != 1 || r.Relay != "" || r.Cursor != "" || remote.ValidID(r.Operation) != nil {
		t.Errorf("remote part is %+v", r)
	}
	id, err := run.LaunchIdentity()
	if err != nil || id.Run != run.ID || id.Operation != r.Operation || id.Installation != labTarget.Installation ||
		id.Machine != labTarget.Machine || id.Generation != 1 {
		t.Errorf("launch identity %+v, %v", id, err)
	}
	if args := run.LaunchArgs(); args.Cwd != "/srv/work" || args.Runtime != "claude" || args.Model != "m" {
		t.Errorf("launch args %+v", args)
	}

	// A duplicate start is the first one, with the same operation, not a new launch.
	again := f.reserve("c", "k1")
	if again.ID != run.ID || again.Remote.Operation != r.Operation {
		t.Errorf("retry made %s/%s, want %s/%s", again.ID, again.Remote.Operation, run.ID, r.Operation)
	}
	// Another start of the card, remote or local, is refused while it holds it.
	if busy, err := f.m.ReserveRemote(ctx, remoteSpec("c"), labTarget, "k2", nil); !errors.Is(err, ErrCardBusy) || busy.ID != run.ID {
		t.Errorf("second remote start: %s, %v", busy.ID, err)
	}
	local := Spec{CardID: "c", Cwd: t.TempDir(), Runtime: "claude"}
	if busy, err := f.m.Start(ctx, local, "k3", func(Run) (Command, error) {
		t.Error("a local run was built for a held card")
		return Command{}, ErrNoRuntime
	}); !errors.Is(err, ErrCardBusy) || busy.ID != run.ID {
		t.Errorf("local start: %s, %v", busy.ID, err)
	}
	// The key names the target as well as the spec.
	elsewhere := labTarget
	elsewhere.Cwd = "/srv/other"
	if _, err := f.m.ReserveRemote(ctx, remoteSpec("c"), elsewhere, "k1", nil); !errors.Is(err, ErrConflict) {
		t.Errorf("key reused for another directory: %v", err)
	}
	if _, err := f.m.Start(ctx, Spec{CardID: "c", Cwd: t.TempDir(), Runtime: "claude", Model: "m", Effort: "high", Mode: "auto"}, "k1",
		sleeper); !errors.Is(err, ErrConflict) {
		t.Errorf("remote key reused for a local run: %v", err)
	}
	got, err := f.m.RemoteByOperation(ctx, r.Operation)
	if err != nil || got.ID != run.ID {
		t.Errorf("by operation: %s, %v", got.ID, err)
	}
	live, err := f.m.RemoteLive(ctx)
	if err != nil || len(live) != 1 || live[0].ID != run.ID {
		t.Errorf("remote live: %v, %v", live, err)
	}

	for name, tc := range map[string]struct {
		spec  Spec
		where RemoteTarget
	}{
		"local directory":    {Spec{CardID: "d", Runtime: "claude", Cwd: "/tmp"}, labTarget},
		"relative directory": {remoteSpec("d"), RemoteTarget{Installation: labTarget.Installation, Machine: labTarget.Machine, Target: labTarget.Target, Cwd: "srv"}},
		"unclean directory":  {remoteSpec("d"), RemoteTarget{Installation: labTarget.Installation, Machine: labTarget.Machine, Target: labTarget.Target, Cwd: "/srv/../etc"}},
		"no machine":         {remoteSpec("d"), RemoteTarget{Installation: labTarget.Installation, Machine: "", Target: labTarget.Target, Cwd: "/srv"}},
		"machine with colon": {remoteSpec("d"), RemoteTarget{Installation: labTarget.Installation, Machine: "m:1", Target: labTarget.Target, Cwd: "/srv"}},
	} {
		if _, err := f.m.ReserveRemote(ctx, tc.spec, tc.where, "", nil); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := f.m.ReserveRemote(ctx, remoteSpec("d"), labTarget, "", &Kickstart{Opening: &Opening{Mode: StartHandoff}}); !errors.Is(err, ErrInvalid) {
		t.Errorf("remote continuation: %v", err)
	}
	if calls := f.tmuxCalls(); calls != "" {
		t.Errorf("tmux was called: %q", calls)
	}
}

func TestRemoteKickoffIsStoredWithItsReservation(t *testing.T) {
	f := newRemoteFixture(t)
	ctx := context.Background()
	run, err := f.m.ReserveRemote(ctx, remoteSpec("c"), labTarget, "k",
		&Kickstart{Input: Input{Text: "hello", Wire: "hello"}})
	if err != nil {
		t.Fatal(err)
	}
	in, err := f.m.Input(ctx, run.ID, Kickoff)
	if err != nil || in == nil || in.Text != "hello" || in.State != Queued {
		t.Fatalf("kickoff %+v, %v", in, err)
	}
	// No local adapter settles a remote run: it is settled as it ends.
	if _, err := f.m.FailRemoteLaunch(ctx, run.ID, ""); err != nil {
		t.Fatal(err)
	}
	if in, _ = f.m.Input(ctx, run.ID, Kickoff); in.State != Failed {
		t.Errorf("kickoff of a failed launch is %s", in.State)
	}
	unclosed, err := f.m.Unclosed(ctx)
	if err != nil || len(unclosed) != 0 {
		t.Errorf("unclosed %v, %v", unclosed, err)
	}
	if i, err := f.m.Interaction(ctx, run.ID); err != nil || !i.Closed {
		t.Errorf("interaction %+v, %v", i, err)
	}
}

// A launch whose outcome is unknown keeps its card through a disconnect, a
// reconciliation and a restart, until the relay answers for its operation.
func TestUnknownLaunchOutcomeHoldsTheCard(t *testing.T) {
	f := newRemoteFixture(t)
	ctx := context.Background()
	run := f.reserve("c", "k")
	if _, err := f.m.RemoteDisconnected(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	f.open()
	if err := f.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	got := f.run(run.ID)
	if got.State != Reserved || !got.Disconnected {
		t.Fatalf("after restart %s disconnected=%v", got.State, got.Disconnected)
	}
	if a, err := f.m.Activity(ctx, got); err != nil || a.State != ActivityDisconnected {
		t.Errorf("activity %+v, %v", a, err)
	}
	if _, err := f.m.ReserveRemote(ctx, remoteSpec("c"), labTarget, "other", nil); !errors.Is(err, ErrCardBusy) {
		t.Errorf("start while unknown: %v", err)
	}
	// The relay knew it all along: it is bound, and no failure undoes that.
	bound, err := f.m.ObserveRemote(ctx, run.ID, "relay1", status(run, remote.RunStarting))
	if err != nil || bound.State != Starting || bound.Disconnected || bound.Remote.Relay != "relay1" {
		t.Fatalf("bound %+v, %v", bound, err)
	}
	if _, err := f.m.FailRemoteLaunch(ctx, run.ID, ""); !errors.Is(err, ErrConflict) {
		t.Errorf("failing a started launch: %v", err)
	}

	// A definite failure, on the other hand, frees the card with a notice.
	other := f.reserve("d", "")
	failed, err := f.m.FailRemoteLaunch(ctx, other.ID, "The directory does not exist.")
	if err != nil || failed.State != Ended || failed.EndReason != SpawnFailed {
		t.Fatalf("failed %+v, %v", failed, err)
	}
	events, err := f.m.Events(ctx, other.ID, Page{})
	if err != nil || len(events) != 1 || events[0].Kind != "notice" || !strings.Contains(string(events[0].Payload), "lab: work") {
		t.Errorf("notice %v, %v", events, err)
	}
	if again, err := f.m.FailRemoteLaunch(ctx, other.ID, ""); err != nil || again.EndedAt == nil || *again.EndedAt != *failed.EndedAt {
		t.Errorf("failing again: %+v, %v", again, err)
	}
	if next := f.reserve("d", ""); next.ID == other.ID {
		t.Error("the card was not freed")
	}
	if calls := f.tmuxCalls(); calls != "" {
		t.Errorf("tmux was called: %q", calls)
	}
}

func TestRemoteStatusOnlyMovesForward(t *testing.T) {
	f := newRemoteFixture(t)
	ctx := context.Background()
	run := f.reserve("c", "")
	wrong := status(run, remote.RunReady)
	wrong.Operation = "launch-other"
	if _, err := f.m.ObserveRemote(ctx, run.ID, "relay1", wrong); !errors.Is(err, ErrConflict) {
		t.Errorf("other operation: %v", err)
	}
	wrong = status(run, remote.RunReady)
	wrong.Run.Generation = 2
	if _, err := f.m.ObserveRemote(ctx, run.ID, "relay1", wrong); !errors.Is(err, ErrConflict) {
		t.Errorf("other generation: %v", err)
	}
	if _, err := f.m.ObserveRemote(ctx, run.ID, "relay:1", status(run, remote.RunReady)); !errors.Is(err, ErrInvalid) {
		t.Errorf("bad instance: %v", err)
	}
	if _, err := f.m.ObserveRemote(ctx, run.ID, "relay1", status(run, "lost")); !errors.Is(err, ErrInvalid) {
		t.Errorf("unknown state: %v", err)
	}
	if got := f.run(run.ID); got.State != Reserved || got.Remote.Relay != "" {
		t.Errorf("refused reports changed the run: %+v", got)
	}

	st := status(run, remote.RunReady)
	st.RuntimeSession = "session-1"
	ready, err := f.m.ObserveRemote(ctx, run.ID, "relay1", st)
	if err != nil || ready.State != Ready || ready.RuntimeSession != "session-1" {
		t.Fatalf("ready %+v, %v", ready, err)
	}
	// A disconnect is not an end, and a relay restarted since keeps the binding.
	if lost, err := f.m.RemoteDisconnected(ctx, run.ID); err != nil || !lost.Live() || !lost.Disconnected {
		t.Fatalf("disconnected %+v, %v", lost, err)
	}
	f.open()
	again, err := f.m.ObserveRemote(ctx, run.ID, "relay2", status(run, remote.RunStarting))
	if err != nil || again.State != Ready || again.Disconnected || again.Remote.Relay != "relay1" {
		t.Fatalf("reconnected %+v, %v", again, err)
	}
	end := status(run, remote.RunEnded)
	end.EndReason = "stopped"
	ended, err := f.m.ObserveRemote(ctx, run.ID, "relay2", end)
	if err != nil || ended.State != Ended || ended.EndReason != Stopped {
		t.Fatalf("ended %+v, %v", ended, err)
	}
	if after, err := f.m.ObserveRemote(ctx, run.ID, "relay2", status(run, remote.RunReady)); err != nil || after.State != Ended {
		t.Errorf("an ended run came back: %+v, %v", after, err)
	}
	if _, err := f.m.RemoteDisconnected(ctx, run.ID); err != nil || f.run(run.ID).Disconnected {
		t.Errorf("an ended run was marked disconnected: %v", err)
	}
	if _, err := f.m.ObserveRemote(ctx, "nope", "relay1", st); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown run: %v", err)
	}
}

func TestOrphanFreesTheCardAndKeepsTheIdentity(t *testing.T) {
	f := newRemoteFixture(t)
	ctx := context.Background()
	run := f.reserve("c", "")
	if _, err := f.m.ObserveRemote(ctx, run.ID, "relay1", status(run, remote.RunReady)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.RemoteDisconnected(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	orphan, err := f.m.OrphanRemote(ctx, run.ID)
	if err != nil || orphan.State != Ended || orphan.EndReason != Orphaned || orphan.Disconnected {
		t.Fatalf("orphaned %+v, %v", orphan, err)
	}
	id, err := orphan.LaunchIdentity()
	if err != nil || id.Operation != run.Remote.Operation || orphan.Remote.Relay != "relay1" || orphan.Remote.RemoteTarget != labTarget {
		t.Errorf("identity after orphaning: %+v %+v, %v", id, orphan.Remote, err)
	}
	if again, err := f.m.OrphanRemote(ctx, run.ID); err != nil || again.EndReason != Orphaned {
		t.Errorf("orphaning again: %+v, %v", again, err)
	}
	// What the session still says is history; its status changes nothing.
	if _, err := f.m.IngestRemote(ctx, labRelay, batch(run, 1, 2, "c2")); err != nil {
		t.Errorf("events after orphaning: %v", err)
	}
	if after, err := f.m.ObserveRemote(ctx, run.ID, "relay1", status(run, remote.RunReady)); err != nil || after.EndReason != Orphaned {
		t.Errorf("status after orphaning: %+v, %v", after, err)
	}
	if next := f.reserve("c", ""); next.ID == run.ID || next.State != Reserved {
		t.Errorf("the card was not freed: %+v", next)
	}
}

// Neither reconciliation, nor ending, nor reading or writing a pane touches
// tmux or the process table for a remote run.
func TestNoLocalTmuxOperationsOnRemoteRuns(t *testing.T) {
	f := newRemoteFixture(t)
	ctx := context.Background()
	run := f.reserve("c", "")
	ready, err := f.m.ObserveRemote(ctx, run.ID, "relay1", status(run, remote.RunReady))
	if err != nil {
		t.Fatal(err)
	}
	reserved := f.reserve("d", "")
	if err := f.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{run.ID, reserved.ID} {
		if _, err := f.m.End(ctx, id); !errors.Is(err, ErrRemote) {
			t.Errorf("End: %v", err)
		}
		if _, err := f.m.Terminal(ctx, id); !errors.Is(err, ErrRemote) {
			t.Errorf("Terminal: %v", err)
		}
		if _, err := f.m.EndShowing(ctx, id, &Terminal{runID: id, height: 1}); !errors.Is(err, ErrRemote) {
			t.Errorf("EndShowing: %v", err)
		}
		if got := f.run(id); !got.Live() || got.Disconnected {
			t.Errorf("run %s became %+v", id, got)
		}
	}
	if ready.Attach() != "" {
		t.Errorf("attach command %q", ready.Attach())
	}
	if calls := f.tmuxCalls(); calls != "" {
		t.Errorf("tmux was called: %q", calls)
	}

	// An ended remote run is not continued here, which would hand it off across machines.
	if _, err := f.m.OrphanRemote(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []ResumeKind{Handoff, Native} {
		_, err := f.m.StartContinuation(ctx, Spec{CardID: "c", Cwd: t.TempDir(), Runtime: "claude"}, "",
			Continuation{ParentID: run.ID, Kind: kind}, sleeper)
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s continuation of a remote run: %v", kind, err)
		}
	}
}

func TestRemoteEventsIngestOnceInOrder(t *testing.T) {
	f := newRemoteFixture(t)
	ctx := context.Background()
	run := f.reserve("c", "")
	count := func() int64 {
		n, err := f.m.LastSeq(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	ack, err := f.m.IngestRemote(ctx, labRelay, batch(run, 1, 3, "c3"))
	if err != nil || ack != (remote.Ack{Run: run.Remote.Ref(run.ID), Seq: 3, Cursor: "c3"}) {
		t.Fatalf("ack %+v, %v", ack, err)
	}
	// An identical replay, as after a reconnect, is acknowledged and adds nothing.
	again, err := f.m.IngestRemote(ctx, labRelay, batch(run, 1, 3, "c3"))
	if err != nil || again != ack || count() != 3 {
		t.Fatalf("replay: %+v, %v, %d events", again, err, count())
	}
	// A batch overlapping what is stored adds what follows it.
	if ack, err = f.m.IngestRemote(ctx, labRelay, batch(run, 2, 5, "c5")); err != nil || ack.Seq != 5 || count() != 5 {
		t.Fatalf("overlap: %+v, %v, %d events", ack, err, count())
	}
	// An older batch replayed never moves the cursor back.
	if _, err := f.m.IngestRemote(ctx, labRelay, batch(run, 1, 2, "c2")); err != nil {
		t.Fatal(err)
	}
	if got := f.run(run.ID).Remote; got.Cursor != "c5" || got.SyncedSeq != 5 {
		t.Errorf("cursor moved back to %q/%d", got.Cursor, got.SyncedSeq)
	}
	// A gap, another generation, a local or unknown run change nothing.
	other := batch(run, 6, 6, "c6")
	other.Run.Generation = 2
	// Nor does the next batch of the same run ID from another profile's or
	// machine's relay, or from one that the same SSH destination leads to now.
	for _, from := range []Source{
		{remote.Identity{Installation: "i2", Machine: labRelay.Relay.Machine}, labRelay.Identity},
		{remote.Identity{Installation: labRelay.Relay.Installation, Machine: "m2"}, labRelay.Identity},
		{labRelay.Relay, "lab-2"}, {labRelay.Relay, ""}, {}} {
		if _, err := f.m.IngestRemote(ctx, from, batch(run, 6, 6, "c6")); !errors.Is(err, remote.ErrWrongProfile) {
			t.Errorf("batch from relay %+v: %v", from, err)
		}
	}
	local := batch(run, 6, 6, "c6")
	local.Run.Run = "nope"
	for name, tc := range map[string]struct {
		b    remote.Batch
		want error
	}{
		"gap":              {batch(run, 7, 8, "c8"), ErrConflict},
		"other generation": {other, ErrConflict},
		"unknown run":      {local, ErrNotFound},
		"no cursor":        {batch(run, 6, 6, ""), ErrInvalid},
		"no events":        {remote.Batch{Run: run.Remote.Ref(run.ID), Cursor: "c6"}, ErrInvalid},
	} {
		if _, err := f.m.IngestRemote(ctx, labRelay, tc.b); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	bad := batch(run, 6, 7, "c7")
	bad.Events[1].Seq = 9
	if _, err := f.m.IngestRemote(ctx, labRelay, bad); !errors.Is(err, ErrInvalid) {
		t.Errorf("non-consecutive: %v", err)
	}
	bad = batch(run, 6, 7, "c7")
	bad.Events[1].Payload = json.RawMessage(`[1]`)
	if _, err := f.m.IngestRemote(ctx, labRelay, bad); !errors.Is(err, ErrInvalid) {
		t.Errorf("non-object payload: %v", err)
	}
	if got := f.run(run.ID).Remote; count() != 5 || got.Cursor != "c5" || got.SyncedSeq != 5 {
		t.Errorf("refused batches changed the record: %d events, %q/%d", count(), got.Cursor, got.SyncedSeq)
	}
	// A source key seen before under another seq is not stored twice.
	dup := batch(run, 6, 6, "c6")
	dup.Events[0].SourceKey = "r1"
	if _, err := f.m.IngestRemote(ctx, labRelay, dup); err != nil || count() != 5 || f.run(run.ID).Remote.SyncedSeq != 6 {
		t.Errorf("repeated source key: %v, %d events", err, count())
	}
	// A local run takes no remote events.
	localRun := Run{ID: "local"}
	if _, _, err := f.m.store.reserve(ctx, Spec{CardID: "l", Cwd: "/tmp", Runtime: "claude"}, "", "", &Kickstart{RunID: localRun.ID}, nil); err != nil {
		t.Fatal(err)
	}
	local.Run.Run = localRun.ID
	if _, err := f.m.IngestRemote(ctx, labRelay, local); !errors.Is(err, ErrInvalid) {
		t.Errorf("events of a local run: %v", err)
	}
}

func TestFailedIngestDoesNotAdvanceTheCursor(t *testing.T) {
	f := newRemoteFixture(t)
	ctx := context.Background()
	run := f.reserve("c", "")
	if _, err := f.m.IngestRemote(ctx, labRelay, batch(run, 1, 2, "c2")); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("disk full")
	ingestHook = func() error { return boom }
	_, err := f.m.IngestRemote(ctx, labRelay, batch(run, 3, 5, "c5"))
	ingestHook = nil
	if !errors.Is(err, boom) {
		t.Fatalf("ingest: %v", err)
	}
	if got, last := f.run(run.ID).Remote, mustLastSeq(t, f.m, run.ID); got.Cursor != "c2" || got.SyncedSeq != 2 || last != 2 {
		t.Fatalf("after rollback: cursor %q/%d, %d events", got.Cursor, got.SyncedSeq, last)
	}
	// The same batch, sent again from the cursor that stayed, is stored whole.
	ack, err := f.m.IngestRemote(ctx, labRelay, batch(run, 3, 5, "c5"))
	if err != nil || ack.Seq != 5 || mustLastSeq(t, f.m, run.ID) != 5 {
		t.Fatalf("retry: %+v, %v", ack, err)
	}
}

func mustLastSeq(t *testing.T, m *Manager, id string) int64 {
	t.Helper()
	n, err := m.LastSeq(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// An ended remote run's history and transcript are read from the local store,
// a page at a time, with no connection at all.
func TestOfflineRemoteHistoryPages(t *testing.T) {
	f := newRemoteFixture(t)
	ctx := context.Background()
	var ids []string
	for i := range 3 {
		run := f.reserve("c", fmt.Sprint("k", i))
		ids = append(ids, run.ID)
		if _, err := f.m.ObserveRemote(ctx, run.ID, "relay1", status(run, remote.RunReady)); err != nil {
			t.Fatal(err)
		}
		if _, err := f.m.IngestRemote(ctx, labRelay, batch(run, 1, 30, "c30")); err != nil {
			t.Fatal(err)
		}
		if i < 2 {
			if _, err := f.m.OrphanRemote(ctx, run.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := f.m.RemoteDisconnected(ctx, ids[2]); err != nil {
		t.Fatal(err)
	}
	f.open()
	h, err := f.m.History(ctx, "c", "", 1)
	if err != nil || h.Total != 3 || len(h.Runs) != 2 || h.Runs[0].ID != ids[2] || h.Runs[1].ID != ids[1] || h.Next == "" {
		t.Fatalf("first page %+v, %v", h, err)
	}
	if r := h.Runs[1].Remote; r == nil || r.Label != "lab: work" || r.Cwd != "/srv/work" || h.Runs[1].Cwd != "" {
		t.Errorf("history entry %+v", h.Runs[1])
	}
	h, err = f.m.History(ctx, "c", h.Next, 1)
	if err != nil || len(h.Runs) != 1 || h.Runs[0].ID != ids[0] || h.Next != "" {
		t.Fatalf("second page %+v, %v", h, err)
	}
	latest, err := f.m.Events(ctx, ids[0], Page{Limit: 10})
	if err != nil || len(latest) != 10 || latest[0].Seq != 21 || latest[9].Seq != 30 {
		t.Fatalf("latest events %v, %v", latest, err)
	}
	earlier, err := f.m.Events(ctx, ids[0], Page{Before: 21, Limit: 10})
	if err != nil || len(earlier) != 10 || earlier[0].Seq != 11 {
		t.Fatalf("earlier events %v, %v", earlier, err)
	}
	after := int64(25)
	following, err := f.m.Events(ctx, ids[2], Page{After: &after, Limit: 10})
	if err != nil || len(following) != 5 || following[0].Seq != 26 {
		t.Fatalf("following events %v, %v", following, err)
	}

	// What a page shows of a remote run names its target, never its control IDs.
	raw, err := json.Marshal(h.Runs[0])
	if err != nil {
		t.Fatal(err)
	}
	var shown map[string]any
	if err := json.Unmarshal(raw, &shown); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"machine": labTarget.Machine, "target": labTarget.Target, "label": "lab: work", "cwd": "/srv/work"}
	if fmt.Sprint(shown["remote"]) != fmt.Sprint(want) || shown["endReason"] != "orphaned" ||
		strings.Contains(string(raw), "launch-") || strings.Contains(string(raw), labTarget.Installation) {
		t.Errorf("shown as %s", raw)
	}
	if calls := f.tmuxCalls(); calls != "" {
		t.Errorf("tmux was called: %q", calls)
	}
}

// A store from before remote runs opens with every run in it local, and one
// with remote runs reopens with them as they were.
func TestOlderStoreMigratesAsLocal(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "runs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	dsn := url.URL{Scheme: "file", Path: filepath.Join(dir, "db.sqlite")}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	// The run store as it was before remote runs and summaries.
	for _, stmt := range []string{`CREATE TABLE runs(id TEXT PRIMARY KEY, card_id TEXT NOT NULL, request_key TEXT,
		cwd TEXT NOT NULL, runtime TEXT NOT NULL, model TEXT NOT NULL, effort TEXT NOT NULL, mode TEXT NOT NULL,
		state TEXT NOT NULL, end_reason TEXT NOT NULL DEFAULT '', disconnected INTEGER NOT NULL DEFAULT 0,
		socket TEXT NOT NULL, server_pid INTEGER NOT NULL DEFAULT 0, server_started TEXT NOT NULL DEFAULT '',
		session_id TEXT NOT NULL DEFAULT '', pane_id TEXT NOT NULL DEFAULT '', pane_pid INTEGER NOT NULL DEFAULT 0,
		runtime_session TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, ended_at INTEGER)`, `CREATE TABLE events(run_id TEXT NOT NULL REFERENCES runs(id), seq INTEGER NOT NULL,
		source_key TEXT NOT NULL, kind TEXT NOT NULL, payload TEXT NOT NULL, created_at INTEGER NOT NULL,
		PRIMARY KEY(run_id, seq), UNIQUE(run_id, source_key))`,
		`INSERT INTO runs (id, card_id, cwd, runtime, model, effort, mode, state, end_reason, socket, created_at, ended_at)
		VALUES ('old', 'c', '/old/dir', 'claude', '', '', '', 'ended', 'exited', '/tmp/s', 1, 2)`} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%v\n%s", err, stmt)
		}
	}
	db.Close()
	f := &remoteFixture{t: t, root: root, log: filepath.Join(t.TempDir(), "calls"), opts: Options{Tmux: "/nonexistent/tmux"}}
	t.Cleanup(func() { f.m.Close() })
	f.open()
	ctx := context.Background()
	got := f.run("old")
	if got.Remote != nil || got.Cwd != "/old/dir" || got.State != Ended {
		t.Fatalf("old run %+v", got)
	}
	run := f.reserve("c", "")
	f.open()
	again := f.run(run.ID)
	if again.Remote == nil || *again.Remote != *run.Remote {
		t.Fatalf("reopened %+v, want %+v", again.Remote, run.Remote)
	}
	// One from before the machine's identity was kept names none.
	if _, err := f.m.store.db.Exec(`ALTER TABLE remote_runs DROP COLUMN remote_identity`); err != nil {
		t.Fatal(err)
	}
	f.open()
	if again = f.run(run.ID); again.Remote == nil || again.Remote.Identity != "" || again.Remote.Operation != run.Remote.Operation {
		t.Fatalf("upgraded %+v", again.Remote)
	}
	h, err := f.m.History(ctx, "c", "", 10)
	if err != nil || len(h.Runs) != 2 || h.Runs[0].Remote == nil || h.Runs[1].Remote != nil {
		t.Fatalf("history %+v, %v", h, err)
	}
}

// A local and a remote start of one card racing, in this process and through
// separate Managers as separate processes would, reserve it once.
func TestLocalAndRemoteStartsReserveOnce(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	other, err := Open(ctx, f.root, f.opts)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var wg sync.WaitGroup
	var mu sync.Mutex
	won, busy := map[string]bool{}, 0
	for i := range 8 {
		wg.Go(func() {
			m := f.m
			if i%4 >= 2 {
				m = other
			}
			var run Run
			var err error
			if i%2 == 0 {
				run, err = m.Start(ctx, f.spec("c"), fmt.Sprint("local", i), sleeper)
			} else {
				run, err = m.ReserveRemote(ctx, remoteSpec("c"), labTarget, fmt.Sprint("remote", i), nil)
			}
			mu.Lock()
			defer mu.Unlock()
			switch {
			case errors.Is(err, ErrCardBusy):
				busy++
			case err != nil:
				t.Errorf("start %d: %v", i, err)
			default:
				won[run.ID] = true
			}
		})
	}
	wg.Wait()
	all, err := f.m.store.runs(ctx, `card_id = ?`, "c")
	if err != nil {
		t.Fatal(err)
	}
	if len(won) != 1 || busy != 7 || len(all) != 1 {
		t.Fatalf("won %v, busy %d, runs %d", won, busy, len(all))
	}
	// Whichever won, a reconciliation leaves it holding the card.
	if err := f.m.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	live, err := f.m.Live(ctx)
	if err != nil || len(live) != 1 || !won[live[0].ID] {
		t.Fatalf("live %v, %v", live, err)
	}
	if live[0].Remote == nil {
		if _, err := f.m.End(ctx, live[0].ID); err != nil {
			t.Fatal(err)
		}
	}
}

// Two processes on one data root ingesting the same stream, as the app and a
// command line might after both reconnect, store every event once.
func TestConcurrentIngestStoresEachEventOnce(t *testing.T) {
	f := newRemoteFixture(t)
	ctx := context.Background()
	run := f.reserve("c", "")
	other, err := Open(ctx, f.root, f.opts)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var wg sync.WaitGroup
	for _, m := range []*Manager{f.m, other, f.m, other} {
		wg.Go(func() {
			for from := uint64(1); from <= 40; from += 4 {
				if _, err := m.IngestRemote(ctx, labRelay, batch(run, from, from+3, fmt.Sprint("c", from+3))); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	events, err := f.m.Events(ctx, run.ID, Page{})
	if err != nil || len(events) != 40 {
		t.Fatalf("%d events, %v", len(events), err)
	}
	for i, ev := range events {
		if want := fmt.Sprintf(`"part %d"`, i+1); !strings.Contains(string(ev.Payload), want) {
			t.Fatalf("event %d is %s", ev.Seq, ev.Payload)
		}
	}
	if r := f.run(run.ID).Remote; r.Cursor != "c40" || r.SyncedSeq != 40 {
		t.Errorf("cursor %q/%d", r.Cursor, r.SyncedSeq)
	}
}

// A relay's report also says whether it still sees the run, and what became of
// the first message.
func TestRemoteStatusCarriesSightAndKickoff(t *testing.T) {
	ctx := context.Background()
	m, err := Open(ctx, t.TempDir(), Options{SocketDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	run, err := m.ReserveRemote(ctx, Spec{CardID: "c1", Runtime: "claude"},
		RemoteTarget{Installation: "i1", Machine: "m1", Target: "t1", Label: "lab", Cwd: "/work"}, "k", &Kickstart{Input: Input{Text: "hi", Wire: "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		state, kickoff string
		lost           bool
		want           Delivery
	}{
		{remote.RunStarting, "queued", false, Queued},
		{remote.RunReady, "sending", true, Sending},
		{remote.RunReady, "delivered", false, Delivered},
		{remote.RunReady, "sending", false, Delivered}, // an older report
		{remote.RunEnded, "", false, Delivered},
	} {
		st := remote.RunStatus{Run: run.Remote.Ref(run.ID), Operation: run.Remote.Operation, State: step.state, Kickoff: step.kickoff, Disconnected: step.lost}
		got, err := m.ObserveRemote(ctx, run.ID, "relay1", st)
		if err != nil || got.Disconnected != step.lost {
			t.Fatalf("%+v: %+v, %v", step, got, err)
		}
		if in, err := m.Input(ctx, run.ID, Kickoff); err != nil || in.State != step.want {
			t.Fatalf("%+v: kickoff %+v, %v", step, in, err)
		}
	}
}
