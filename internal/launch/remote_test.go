package launch

import (
	"context"
	"errors"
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

type remoteAnswer struct {
	RemoteHost
	decisions []runs.Decision
}

func (h *remoteAnswer) Act(_ context.Context, run runs.Run, d runs.Decision) (runs.Run, error) {
	h.decisions = append(h.decisions, d)
	return run, nil
}

func TestRemoteAsyncQuestions(t *testing.T) {
	f := newFixture(t, "")
	ctx := context.Background()
	host := &remoteAnswer{}
	f.c.opts.Remote = host
	where := runs.RemoteTarget{Installation: "i1", Machine: "m1", Target: "t1", Label: "lab", Cwd: f.folder.Path}
	run, err := f.m.ReserveRemote(ctx, runs.Spec{CardID: f.card.ID, Runtime: "codex"}, where, "k", nil)
	if err != nil {
		t.Fatal(err)
	}
	st := remote.RunStatus{Run: run.Remote.Ref(run.ID), State: remote.RunReady, Operation: run.Remote.Operation}
	_, _, err = f.m.Append(ctx, run.ID, "request", runs.EventRequest,
		[]byte(`{"id":"q","type":"question","async":true,"questions":[{"question":"Format?"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	publish := func(questions string) {
		t.Helper()
		st.Prompts.Questions = questions
		if _, err := f.m.ObserveRemote(ctx, run.ID, "relay1", st); err != nil {
			t.Fatal(err)
		}
	}
	reply := Answer{Answers: []Reply{{Text: "HTML"}}}
	publish("")
	if v := f.view(run.ID); len(v.Questions) != 0 || v.Request != nil {
		t.Fatalf("relay without async support: %+v", v)
	}
	if err := f.c.Respond(ctx, run.ID, "q", reply); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	publish(`[{"id":"q"}]`)
	if v := f.view(run.ID); len(v.Questions) != 1 || v.Questions[0].ID != "q" || v.Request != nil {
		t.Fatalf("relay did not offer the question: %+v", v)
	}
	if err := f.c.Respond(ctx, run.ID, "q", reply); err != nil {
		t.Fatal(err)
	}
	if len(host.decisions) != 1 || host.decisions[0].Op != remote.OpRespond || host.decisions[0].Request != "q" {
		t.Fatal(host.decisions)
	}
	publish(`[{"id":"q","answer":"sending"}]`)
	if v := f.view(run.ID); len(v.Questions) != 1 || v.Questions[0].Answer != runs.Sending {
		t.Fatalf("relay delivery not reflected: %+v", v)
	}
	if err := f.c.Respond(ctx, run.ID, "q", reply); !errors.Is(err, ErrStale) || len(host.decisions) != 1 {
		t.Fatalf("duplicate remote answer: %v, %v", err, host.decisions)
	}
}
