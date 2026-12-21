package launch

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/runs"
)

// A prepared launch needs no board, and a run ID is started once.
func TestLaunchPreparedWithoutABoard(t *testing.T) {
	f := newFixture(t, "")
	ctx := context.Background()
	c := New(f.m, nil, Options{Adapters: map[string]Adapter{"fake": f.adapter}})
	p := Prepared{RunID: "run1", Key: "op1", Dir: f.folder.Path, Runtime: "fake", Model: "m", Mode: board.ModeYOLO,
		System: "context", Prompt: "please look"}
	for _, bad := range []func(*Prepared){
		func(p *Prepared) { p.RunID = "" }, func(p *Prepared) { p.Key = "" }, func(p *Prepared) { p.Mode = "" },
		func(p *Prepared) { p.Prompt = " " }, func(p *Prepared) { p.System = "a\x1bb" },
	} {
		q := p
		bad(&q)
		if run, err := c.LaunchPrepared(ctx, q); !errors.Is(err, runs.ErrInvalid) || run.ID != "" {
			t.Errorf("%+v: %+v, %v", q, run, err)
		}
	}
	run, err := c.LaunchPrepared(ctx, p)
	if err != nil || run.ID != "run1" || run.Mode != "yolo" || run.Cwd != f.folder.Path {
		t.Fatalf("run %+v, %v", run, err)
	}
	if again, err := c.LaunchPrepared(ctx, p); err != nil || again.ID != run.ID || len(f.adapter.starts) != 1 {
		t.Fatalf("again %+v, %v, %d starts", again, err, len(f.adapter.starts))
	}
	p.Key = "op2"
	if _, err := c.LaunchPrepared(ctx, p); !errors.Is(err, runs.ErrCardBusy) {
		t.Fatalf("another request for a live run: %v", err)
	}
	if s := f.adapter.starts[0]; s.System != "context\n"+RunMark("run1") || s.Mode != runs.StartFresh {
		t.Fatalf("started with %+v", s)
	}
	for deadline := time.Now().Add(20 * time.Second); len(f.pastes()) == 0; time.Sleep(20 * time.Millisecond) {
		if err := c.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the first message was not sent")
		}
	}
	if got := f.pastes()[0]; !strings.HasSuffix(got, "\n\nplease look") {
		t.Fatalf("sent %q", got)
	}
}
