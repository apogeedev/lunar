package runs

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
)

// readyRemote is a remote run whose first message was delivered.
func (f *remoteFixture) readyRemote(card string) Run {
	f.t.Helper()
	ctx := context.Background()
	run, err := f.m.ReserveRemote(ctx, remoteSpec(card), labTarget, "k-"+card, &Kickstart{Input: Input{Text: "hi", Wire: "{}"}})
	if err != nil {
		f.t.Fatal(err)
	}
	st := status(run, remote.RunReady)
	st.Kickoff = string(Delivered)
	if run, err = f.m.ObserveRemote(ctx, run.ID, "relay1", st); err != nil {
		f.t.Fatal(err)
	}
	return run
}

func (f *remoteFixture) put(run Run, id, replaces, text string) {
	f.t.Helper()
	if err := f.m.PutQueued(context.Background(), run.ID, id, replaces, text); err != nil {
		f.t.Fatal(err)
	}
}

func (f *remoteFixture) claim(run Run) *RemoteInput {
	f.t.Helper()
	in, err := f.m.ClaimRemoteInput(context.Background(), run.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return in
}

func (f *remoteFixture) wantQueue(run Run, id string, state Delivery, reason string) Input {
	f.t.Helper()
	in, err := f.m.Input(context.Background(), run.ID, Queue)
	if err != nil || in == nil || in.ID != id || in.State != state || in.Error != reason {
		f.t.Fatalf("queue %+v, %v; want %s %s %q", in, err, id, state, reason)
	}
	return *in
}

func TestRemoteInputIsClaimedOnce(t *testing.T) {
	f := newRemoteFixture(t)
	ctx := context.Background()
	run := f.readyRemote("c1")
	if in := f.claim(run); in != nil {
		t.Fatalf("claimed %+v of an empty queue", in)
	}
	// Edits while the machine is away.
	if _, err := f.m.RemoteDisconnected(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	f.put(run, "q1", "", "one")
	f.put(run, "q2", "q1", "two")
	if err := f.m.PutQueued(ctx, run.ID, "q3", "q1", "three"); !errors.Is(err, ErrConflict) {
		t.Fatalf("replacing what is gone: %v", err)
	}

	other, err := Open(ctx, f.root, f.opts) // another process
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var wg sync.WaitGroup
	claims := make(chan *RemoteInput, 8)
	for i := range cap(claims) {
		wg.Go(func() {
			in, err := []*Manager{f.m, other}[i%2].ClaimRemoteInput(ctx, run.ID)
			if err != nil {
				t.Error(err)
			}
			claims <- in
		})
	}
	wg.Wait()
	close(claims)
	var got *RemoteInput
	for in := range claims {
		if in != nil && got != nil {
			t.Fatal("claimed twice")
		}
		if in != nil {
			got = in
		}
	}
	if got == nil || got.InputID != "q2" || got.Text != "two" || remote.ValidID(got.Operation) != nil {
		t.Fatalf("claimed %+v", got)
	}
	if _, err := f.m.CancelInput(ctx, run.ID, "q2", "x1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("withdrawn on its way: %v", err)
	}

	f.open() // a restart
	open, err := f.m.OpenRemoteInput(ctx, run.ID)
	if err != nil || open == nil || open.Operation != got.Operation {
		t.Fatalf("after a restart %+v, %v", open, err)
	}
	// It never arrived: it waits again, can be changed, and goes under another ID.
	if err := f.m.ReturnRemoteInput(ctx, run.ID, got.Operation); err != nil {
		t.Fatal(err)
	}
	f.wantQueue(run, "q2", Queued, "not_sent")
	f.put(run, "q4", "q2", "four")
	next := f.claim(run)
	if next == nil || next.InputID != "q4" || next.Operation == got.Operation {
		t.Fatalf("claimed %+v", next)
	}
	// An answer for the first one again changes nothing.
	if err := f.m.ReturnRemoteInput(ctx, run.ID, got.Operation); err != nil {
		t.Fatal(err)
	}
	f.wantQueue(run, "q4", Sending, "")
}

// A message counts as delivered along with the event that shows it.
func TestRemoteInputDelivery(t *testing.T) {
	f := newRemoteFixture(t)
	ctx := context.Background()
	run := f.readyRemote("c1")
	f.put(run, "q1", "", "one")
	in := f.claim(run)
	b := batch(run, 1, 2, "cur2")
	st := remote.InputStatus{Operation: in.Operation, State: "delivered", Ack: b.Events[1].SourceKey}
	record := func(st remote.InputStatus, whole, want bool) {
		t.Helper()
		if done, err := f.m.RecordRemoteInput(ctx, run.ID, st, whole); err != nil || done != want {
			t.Fatalf("recorded %v, %v", done, err)
		}
	}
	record(st, false, false)
	f.wantQueue(run, "q1", Sending, "")
	// A notice of Lunar's own puts the numbers here ahead of the relay's.
	if _, _, err := f.m.Append(ctx, run.ID, "lunar:x", "notice", []byte(`{"text":"x"}`)); err != nil {
		t.Fatal(err)
	}
	from := Source{Relay: remote.Identity{Installation: labTarget.Installation, Machine: labTarget.Machine}, Identity: labTarget.Identity}
	if _, err := f.m.IngestRemote(ctx, from, b); err != nil {
		t.Fatal(err)
	}
	record(st, false, true)
	if got := f.wantQueue(run, "q1", Delivered, ""); got.AckSeq == nil || *got.AckSeq != 3 {
		t.Fatalf("acknowledged at %v", got.AckSeq)
	}
	// An older word on it does not take that back.
	record(remote.InputStatus{Operation: in.Operation, State: "sending"}, false, true)
	record(remote.InputStatus{Operation: in.Operation, State: "unknown"}, false, true)
	f.wantQueue(run, "q1", Delivered, "")
	record(remote.InputStatus{Operation: "input-of-nobody", State: "failed"}, false, true)

	f.put(run, "q2", "", "two")
	in = f.claim(run)
	record(remote.InputStatus{Operation: in.Operation, State: "failed", Error: "unsupported_tabs"}, false, true)
	f.wantQueue(run, "q2", Failed, "unsupported_tabs")
}

// Without word from the relay a message is in doubt. The user can put it aside
// and queue another, which waits until the first one's fate is known.
func TestRemoteInputInDoubt(t *testing.T) {
	f := newRemoteFixture(t)
	ctx := context.Background()
	run := f.readyRemote("c1")
	f.put(run, "q1", "", "one")
	in := f.claim(run)
	expire := func(age time.Duration) {
		t.Helper()
		if err := f.m.ExpireRemoteInputs(ctx, time.Now().Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	expire(time.Minute)
	f.wantQueue(run, "q1", Sending, "")
	time.Sleep(2 * time.Millisecond)
	expire(0)
	f.wantQueue(run, "q1", Unknown, "no_acknowledgment")
	if err := f.m.PutQueued(ctx, run.ID, "q2", "", "two"); !errors.Is(err, ErrConflict) {
		t.Fatalf("queued over one in doubt: %v", err)
	}
	if got, err := f.m.CancelInput(ctx, run.ID, "q1", "x1"); err != nil || got.Text != "one" {
		t.Fatalf("put aside %+v, %v", got, err)
	}
	f.put(run, "q2", "", "two")
	if next := f.claim(run); next != nil {
		t.Fatalf("claimed %+v beside an open operation", next)
	}
	if err := f.m.ReturnRemoteInput(ctx, run.ID, in.Operation); err != nil {
		t.Fatal(err)
	}
	f.wantQueue(run, "q2", Queued, "")
	if next := f.claim(run); next == nil || next.InputID != "q2" {
		t.Fatalf("claimed %+v", next)
	}
	// One the relay has taken is in doubt only while the relay is out of reach.
	next, _ := f.m.OpenRemoteInput(ctx, run.ID)
	if _, err := f.m.RecordRemoteInput(ctx, run.ID, remote.InputStatus{Operation: next.Operation, State: "sending"}, false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	expire(0)
	f.wantQueue(run, "q2", Sending, "")
	if _, err := f.m.RemoteDisconnected(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	expire(0)
	f.wantQueue(run, "q2", Unknown, "no_acknowledgment")
}

func TestEndingSupersedesRemoteInput(t *testing.T) {
	f := newRemoteFixture(t)
	ctx := context.Background()
	supersede := func(run Run) {
		t.Helper()
		if err := f.m.SupersedeRemoteInput(ctx, run.ID); err != nil {
			t.Fatal(err)
		}
	}
	run := f.readyRemote("c1")
	f.put(run, "q1", "", "one")
	supersede(run)
	if in := f.wantQueue(run, "q1", Failed, "run_ended"); in.Text != "one" {
		t.Fatalf("lost the text: %+v", in)
	}
	if in := f.claim(run); in != nil {
		t.Fatalf("claimed %+v", in)
	}
	// On its way as the user ends the run, and found not to have arrived.
	run = f.readyRemote("c2")
	f.put(run, "q1", "", "one")
	in := f.claim(run)
	supersede(run)
	f.wantQueue(run, "q1", Sending, "")
	if err := f.m.ReturnRemoteInput(ctx, run.ID, in.Operation); err != nil {
		t.Fatal(err)
	}
	f.wantQueue(run, "q1", Failed, "run_ended")
	// Orphaned, waiting or on its way.
	for card, claimed := range map[string]bool{"c3": false, "c4": true} {
		run := f.readyRemote(card)
		f.put(run, "q1", "", "one")
		want := Failed
		if claimed {
			in, want = f.claim(run), Unknown
		}
		if _, err := f.m.OrphanRemote(ctx, run.ID); err != nil {
			t.Fatal(err)
		}
		f.wantQueue(run, "q1", want, "run_ended")
		if again := f.claim(run); again != nil {
			t.Fatalf("claimed %+v of an orphan", again)
		}
		if claimed {
			if err := f.m.ReturnRemoteInput(ctx, run.ID, in.Operation); err != nil {
				t.Fatal(err)
			}
			f.wantQueue(run, "q1", Failed, "run_ended")
		}
	}
}

// The first message of a remote run is part of its launch: it can be put aside
// once in doubt, and stays so, but not withdrawn.
func TestRemoteKickoffCannotBeWithdrawn(t *testing.T) {
	f := newRemoteFixture(t)
	ctx := context.Background()
	run, err := f.m.ReserveRemote(ctx, remoteSpec("c1"), labTarget, "k1", &Kickstart{Input: Input{Text: "hi", Wire: "{}"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.CancelInput(ctx, run.ID, string(Kickoff), "x1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("withdrawn: %v", err)
	}
	st := status(run, remote.RunReady)
	st.Kickoff = string(Unknown)
	observe := func() {
		t.Helper()
		if _, err := f.m.ObserveRemote(ctx, run.ID, "relay1", st); err != nil {
			t.Fatal(err)
		}
	}
	observe()
	f.put(run, "q1", "", "one")
	if in := f.claim(run); in != nil {
		t.Fatalf("claimed %+v before the first message", in)
	}
	if _, err := f.m.CancelInput(ctx, run.ID, string(Kickoff), "x1"); err != nil {
		t.Fatal(err)
	}
	observe()
	if in, err := f.m.Input(ctx, run.ID, Kickoff); err != nil || in.State != Cancelled {
		t.Fatalf("kickoff %+v, %v", in, err)
	}
	if in := f.claim(run); in == nil {
		t.Fatal("nothing claimed")
	}
}
