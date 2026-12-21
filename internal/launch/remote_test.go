package launch

import (
	"context"
	"testing"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

// Local adapters read local panes and transcripts, so they are never given a
// remote run: not to observe, drive or send to while it is live, nor to settle
// once it has ended.
func TestRemoteRunsAreNotDrivenLocally(t *testing.T) {
	f := newFixture(t, "")
	ctx := context.Background()
	f.adapter.gateAt = "observe"
	f.adapter.gate = func() { t.Error("a local adapter observed a remote run") }
	where := runs.RemoteTarget{Installation: "i1", Machine: "m1", Target: "t1", Label: "lab", Cwd: f.folder.Path}
	run, err := f.m.ReserveRemote(ctx, runs.Spec{CardID: f.card.ID, Runtime: "fake"}, where, "k",
		&runs.Kickstart{Input: runs.Input{Text: "hello", Wire: "hello"}})
	if err != nil {
		t.Fatal(err)
	}
	st := remote.RunStatus{Run: run.Remote.Ref(run.ID), State: remote.RunReady, Operation: run.Remote.Operation}
	if _, err := f.m.ObserveRemote(ctx, run.ID, "relay1", st); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := f.c.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if err := f.c.Step(ctx, run.ID); err != nil {
			t.Fatal(err)
		}
	}
	f.c.Wait()
	if in, err := f.m.Input(ctx, run.ID, runs.Kickoff); err != nil || in.State != runs.Queued {
		t.Errorf("kickoff %+v, %v", in, err)
	}
	if _, err := f.m.OrphanRemote(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.c.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	f.c.Wait()
	if f.adapter.driven != 0 || f.adapter.ended != 0 || len(f.adapter.starts) != 0 || len(f.inputs()) != 0 {
		t.Errorf("adapter driven %d, ended %d, started %d, sent %q", f.adapter.driven, f.adapter.ended, len(f.adapter.starts), f.inputs())
	}
	if f.c.Blocked(run); f.c.PendingTrust(run.ID) != nil {
		t.Error("a remote run asks for local folder trust")
	}
}

// noRemote is a RemoteHost that nothing may be asked of.
type noRemote struct {
	RemoteHost
	t *testing.T
}

func (h noRemote) Act(context.Context, runs.Run, runs.Decision) (runs.Run, error) {
	h.t.Error("a decision on a local run was sent to a machine")
	return runs.Run{}, nil
}
