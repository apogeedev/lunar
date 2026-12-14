package runs

import (
	"context"
	"errors"
	"testing"
)

func TestEndedRunOnlyAnswersEarlierWithdrawals(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	run := f.start("card")
	if err := f.m.PutQueued(ctx, run.ID, "a", "", "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.CancelInput(ctx, run.ID, "a", "op-a"); err != nil {
		t.Fatal(err)
	}
	if err := f.m.PutQueued(ctx, run.ID, "b", "", "second"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.End(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.CancelInput(ctx, run.ID, "b", "op-b"); !errors.Is(err, ErrConflict) {
		t.Fatalf("new withdrawal = %v, want conflict", err)
	}
	if in, err := f.m.Input(ctx, run.ID, Queue); err != nil || in.State == Cancelled {
		t.Fatalf("queue = %+v, %v", in, err)
	}
	if in, err := f.m.CancelInput(ctx, run.ID, "a", "op-a"); err != nil || in.Text != "first" {
		t.Fatalf("earlier withdrawal = %+v, %v", in, err)
	}
}

// A sent input names the events around it, for as long as the send counts.
func TestInputReportsItsSend(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	run := f.start("card")
	event := func(key string) int64 {
		t.Helper()
		ev, _, err := f.m.Append(ctx, run.ID, key, "message", []byte(`{"role":"user","text":"x"}`))
		if err != nil {
			t.Fatal(err)
		}
		return ev.Seq
	}
	check := func(what string, after, ack int64) {
		t.Helper()
		in, err := f.m.Input(ctx, run.ID, Queue)
		if err != nil {
			t.Fatal(err)
		}
		for _, seq := range []struct {
			got  *int64
			want int64
		}{{in.AfterSeq, after}, {in.AckSeq, ack}} {
			if seq.want < 0 && seq.got != nil || seq.want >= 0 && (seq.got == nil || *seq.got != seq.want) {
				t.Fatalf("%s: after %v, acknowledged %v; want %d, %d", what, in.AfterSeq, in.AckSeq, after, ack)
			}
		}
	}
	claim := func() {
		t.Helper()
		if ok, err := f.m.ClaimInput(ctx, run.ID, "a"); err != nil || !ok {
			t.Fatalf("claim = %v, %v", ok, err)
		}
	}
	if err := f.m.PutQueued(ctx, run.ID, "a", "", "x"); err != nil {
		t.Fatal(err)
	}
	check("queued", -1, -1)
	claim()
	check("sent before any event", 0, -1)
	if err := f.m.SettleInput(ctx, run.ID, "a", Queued, "not_sent"); err != nil {
		t.Fatal(err)
	}
	check("not sent after all", -1, -1)
	before := event("before")
	claim()
	ack := event("ack")
	check("sent", before, -1)
	if err := f.m.Accept(ctx, run.ID, "x", ack, false); err != nil {
		t.Fatal(err)
	}
	check("acknowledged", before, ack)
}
