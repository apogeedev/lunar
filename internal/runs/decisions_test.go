package runs

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/apogeedev/lunar/internal/remote"
)

// A decision needs a run that is started, live and in sight, an answer is claimed
// once, and what is not settled survives a restart until the run ends.
func TestDecisionsAreClaimed(t *testing.T) {
	f := newRemoteFixture(t)
	ctx := context.Background()
	run := f.reserve("c1", "k1")
	answer := Decision{Op: remote.OpRespond, Request: "r1", Args: json.RawMessage(`{"request":"r1","answer":{"outcome":"once"}}`)}
	claim := func(d Decision, claimed bool, want error) string {
		t.Helper()
		op, got, err := f.m.ClaimDecision(ctx, run.ID, d)
		if got != claimed || !errors.Is(err, want) {
			t.Fatalf("claimed %v, %v; want %v, %v", got, err, claimed, want)
		}
		return op
	}
	state := func(want Delivery) {
		t.Helper()
		if got, _, err := f.m.Answer(ctx, run.ID, "r1"); err != nil || got != want {
			t.Fatalf("answer %q, %v, want %q", got, err, want)
		}
	}
	report := func(p remote.Prompts) {
		t.Helper()
		st := status(run, remote.RunReady)
		st.Prompts = p
		now, err := f.m.ObserveRemote(ctx, run.ID, "relay1", st)
		if err != nil || now.Remote.Prompts != p || now.Disconnected {
			t.Fatalf("observed %+v, %v", now.Remote, err)
		}
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	claim(answer, false, ErrConflict) // not started
	report(remote.Prompts{Trust: remote.TrustPrompt{ID: "t1", Dir: "/work"}, Request: "r1"})
	_, err := f.m.RemoteDisconnected(ctx, run.ID)
	check(err)
	claim(answer, false, ErrDisconnected)
	state("")
	report(remote.Prompts{Request: "r1"})

	first := claim(answer, true, nil)
	claim(answer, false, nil)
	if sent, err := f.m.SentAnswer(ctx, run.ID, "r1"); err != nil || string(sent) != `{"outcome":"once"}` {
		t.Fatalf("kept %s, %v", sent, err)
	}
	// An older report of the relay says nothing about an answer on its way.
	report(remote.Prompts{Answered: "r1", Answer: "unknown"})
	state(Sending)
	check(f.m.LoseDecision(ctx, first))
	f.open()
	if left, err := f.m.Decisions(ctx, run.ID); err != nil || len(left) != 1 || !left[0].Lost || left[0].Operation != first {
		t.Fatalf("after a restart: %+v, %v", left, err)
	}
	check(f.m.SettleDecision(ctx, first, Failed, "not_sent"))
	state(Failed)

	// Certainly not delivered, so another is allowed, and the first one's outcome
	// does not come into it any more.
	second := claim(answer, true, nil)
	check(f.m.SettleDecision(ctx, first, Unknown, "late"))
	state(Sending)
	check(f.m.SettleDecision(ctx, second, "", ""))
	state(Sending)
	report(remote.Prompts{Answered: "r1", Answer: "unknown"})
	state(Unknown)
	claim(answer, false, nil)

	claim(Decision{Op: remote.OpInterrupt}, true, nil)
	st := status(run, remote.RunEnded)
	_, err = f.m.ObserveRemote(ctx, run.ID, "relay1", st)
	check(err)
	if left, err := f.m.Decisions(ctx, run.ID); err != nil || len(left) != 0 {
		t.Fatalf("after the end: %+v, %v", left, err)
	}
	claim(Decision{Op: remote.OpInterrupt}, false, ErrConflict)
}
