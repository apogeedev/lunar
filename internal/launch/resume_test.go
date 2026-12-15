package launch

import (
	"context"
	"errors"
	"testing"

	"github.com/apogeedev/lunar/internal/runs"
)

func TestResumable(t *testing.T) {
	f := newFixture(t, "")
	ctx := context.Background()
	source := f.ended()

	got, err := f.c.Resumable(ctx, f.card.ID, source.ID)
	if err != nil || got.Native || got.NativeReason != "no_fork" || got.Live != nil {
		t.Fatalf("a runtime without forks: %+v, %v", got, err)
	}

	gone := f.forking()
	got, err = f.c.Resumable(ctx, f.card.ID, source.ID)
	if err != nil || !got.Native || got.NativeReason != "" {
		t.Fatalf("a session that can be forked: %+v, %v", got, err)
	}
	*gone = true
	got, err = f.c.Resumable(ctx, f.card.ID, source.ID)
	if err != nil || got.Native || got.NativeReason != "no_session" {
		t.Fatalf("a session that is gone: %+v, %v", got, err)
	}
	*gone = false

	if _, err := f.c.Resumable(ctx, "another-card", source.ID); !errors.Is(err, runs.ErrNotFound) {
		t.Fatalf("another card's run: %v", err)
	}
	if _, err := f.c.Resumable(ctx, f.card.ID, "run-unknown"); !errors.Is(err, runs.ErrNotFound) {
		t.Fatalf("an unknown run: %v", err)
	}

	// While another run holds the card it is named, and reading starts nothing.
	starts := len(f.adapter.starts)
	live, err := f.c.Launch(ctx, f.request("k-live"))
	if err != nil {
		t.Fatal(err)
	}
	got, err = f.c.Resumable(ctx, f.card.ID, source.ID)
	if err != nil || got.Live == nil || got.Live.ID != live.ID {
		t.Fatalf("with a live run: %+v, %v", got, err)
	}
	if len(f.adapter.starts) != starts+1 {
		t.Fatalf("reading started a run: %d starts", len(f.adapter.starts))
	}
	got, err = f.c.Resumable(ctx, f.card.ID, live.ID)
	if err != nil || got.Native || got.NativeReason != "live" {
		t.Fatalf("the live run itself: %+v, %v", got, err)
	}
}

func TestContinueNamesTheRunThatHoldsTheCard(t *testing.T) {
	f := newFixture(t, "")
	ctx := context.Background()
	source := f.ended()
	live, err := f.c.Launch(ctx, f.request("k-live"))
	if err != nil {
		t.Fatal(err)
	}
	starts := len(f.adapter.starts)
	got, err := f.c.Continue(ctx, f.continuation("k-resume", source, runs.StartHandoff))
	if !errors.Is(err, runs.ErrCardBusy) || got.ID != live.ID {
		t.Fatalf("run %q, %v", got.ID, err)
	}
	if len(f.adapter.starts) != starts {
		t.Fatal("a refused continuation started a session")
	}
	if _, err := f.c.runs.ByKey(ctx, f.card.ID, "k-resume"); !errors.Is(err, runs.ErrNotFound) {
		t.Fatalf("a refused continuation reserved a run: %v", err)
	}
}
