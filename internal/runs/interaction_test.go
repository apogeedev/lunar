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
	if err := f.m.PutQueued(ctx, run.ID, "b", "a", "second"); err != nil {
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
