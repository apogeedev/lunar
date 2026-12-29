package launch

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/apogeedev/lunar/internal/runs"
)

func (f *fixture) sent(runID, id string) runs.Input {
	f.t.Helper()
	in, err := f.c.SentNow(context.Background(), runID, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return in
}

func (f *fixture) accepts(runID string) bool {
	f.t.Helper()
	ok, err := f.c.Accepts(context.Background(), f.view(runID).Run)
	if err != nil {
		f.t.Fatal(err)
	}
	return ok
}

// A message is written only to the composer of an idle run. Anything else refuses
// it, and it is not kept for later.
func TestSendNowOnlyToAWaitingComposer(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "")
	f.adapter.trimEnding = true
	ctx := context.Background()
	run := f.launch()
	refuse := func(id, when string) {
		t.Helper()
		if err := f.c.SendNow(ctx, run.ID, id, "too early"); !errors.Is(err, ErrNotReady) {
			t.Fatalf("%s: %v", when, err)
		}
		f.settle()
		if got := f.pastes(); len(got) > 1 {
			t.Fatalf("%s: wrote %q", when, got)
		}
		if f.accepts(run.ID) {
			t.Errorf("%s: accepts a message", when)
		}
	}
	refuse("a1", "before the first message")
	f.until(run.ID, "delivered", delivered)
	refuse("a2", "in the first turn")
	record(f.adapter.dir, runs.EventRequest, map[string]string{"id": "r1", "type": "permission"}, "")
	refuse("a3", "with a permission asked for")
	record(f.adapter.dir, runs.EventResolved, map[string]string{"id": "r1"}, "")
	f.idle(run.ID)
	// The screens that a key could answer, though the runtime has reported idle.
	for _, screen := range []string{"trust", "selector:q1", "raw:Sign in to go on"} {
		f.write("screen", screen)
		f.until(run.ID, "off the composer", func(View) bool { return !f.accepts(run.ID) })
		refuse("b"+screen, screen)
	}
	f.write("screen", "composer")
	f.shows(run.ID, "COMPOSER")
	f.until(run.ID, "waiting", func(View) bool { return f.accepts(run.ID) })

	if err := f.c.SendNow(ctx, run.ID, "c1", "TABS"); !errors.Is(err, ErrUnsupportedTabs) {
		t.Fatalf("a text the runtime would change: %v", err)
	}
	text := "go on \\\n"
	if err := f.c.SendNow(ctx, run.ID, "c2", text); err != nil {
		t.Fatal(err)
	}
	if err := f.c.SendNow(ctx, run.ID, "c2", text); err != nil {
		t.Fatalf("again: %v", err)
	}
	f.until(run.ID, "acknowledged", func(View) bool { return f.sent(run.ID, "c2").State == runs.Delivered })
	if in := f.sent(run.ID, "c2"); in.Text != text || in.Wire != "go on" {
		t.Fatalf("delivered input: %+v", in)
	}
	f.idle(run.ID)
	f.until(run.ID, "waiting again", func(View) bool { return f.accepts(run.ID) })
	if err := f.c.SendNow(ctx, run.ID, "c2", text); err != nil {
		t.Fatalf("once more: %v", err)
	}
	f.settle()
	if got := f.pastes(); len(got) != 2 || got[1] != "go on" {
		t.Fatalf("wrote %q", got)
	}
	if _, err := f.c.SentNow(ctx, run.ID, "a1"); !errors.Is(err, runs.ErrNotFound) {
		t.Fatalf("a refused message: %v", err)
	}
}

// A process that stops around the write leaves a message that was claimed, which
// is never written again, or one that was not, which is withdrawn.
func TestSentNowAfterARestart(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "")
	ctx := context.Background()
	run := f.launch()
	f.until(run.ID, "delivered", delivered)
	if err := f.m.PutQueued(ctx, run.ID, "a1", "", "never written"); err != nil {
		t.Fatal(err)
	}
	f.restart()
	if in := f.sent(run.ID, "a1"); in.State != runs.Cancelled {
		t.Fatalf("not claimed: %+v", in)
	}
	f.idle(run.ID)
	f.until(run.ID, "waiting", func(View) bool { return f.accepts(run.ID) })
	if err := f.m.PutQueued(ctx, run.ID, "a2", "", "maybe written"); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.m.ClaimInput(ctx, run.ID, "a2"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	f.restart()
	f.settle()
	if in := f.sent(run.ID, "a2"); in.State != runs.Sending {
		t.Fatalf("claimed: %+v", in)
	}
	if err := f.c.SendNow(ctx, run.ID, "a2", "maybe written"); err != nil {
		t.Fatal(err)
	}
	if err := f.c.SendNow(ctx, run.ID, "a3", "another"); !errors.Is(err, ErrNotReady) {
		t.Fatalf("beside one in doubt: %v", err)
	}
	f.settle()
	if got := f.pastes(); len(got) != 1 || slices.Contains(got, "maybe written") {
		t.Fatalf("wrote %q", got)
	}
}
