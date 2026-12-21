package relay

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

func inputCall(op, run, text string) remote.Call {
	args, _ := json.Marshal(remote.InputArgs{Text: text})
	return remote.Call{Op: remote.OpInput, Operation: op, Run: &remote.RunRef{Run: run, Generation: 1}, Args: args}
}

func voidCall(op, run string) remote.Call {
	return remote.Call{Op: remote.OpInputVoid, Operation: op, Run: &remote.RunRef{Run: run, Generation: 1}}
}

func taken(t *testing.T, r remote.Reply, err error) remote.InputStatus {
	t.Helper()
	var st remote.InputStatus
	if err != nil || r.Pending || json.Unmarshal(r.Result, &st) != nil {
		t.Fatalf("reply %+v, %v", r, err)
	}
	return st
}

// Whatever order the copies of a call and the questions about it arrive in, also
// across a restart of the relay, a message is written once or never.
func TestInputIsWrittenOnceOrNever(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l, work := agentLayout(t)
	s, stop := agentRelay(t, l, Options{})
	// said are the messages the agent got.
	said := func() (out []string) {
		t.Helper()
		events, err := s.agents.runs.Events(ctx, "run1", runs.Page{Limit: 200})
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range events {
			var p struct{ Role, Text string }
			if json.Unmarshal(ev.Payload, &p); p.Role == "user" {
				out = append(out, p.Text)
			}
		}
		return out
	}
	status := func() remote.RunStatus {
		t.Helper()
		all, err := s.agents.statuses(ctx)
		if err != nil || len(all) != 1 {
			t.Fatalf("%+v, %v", all, err)
		}
		return all[0]
	}
	accepting := func() bool { return status().AcceptsInput }

	r, err := s.agents.launch(ctx, launchCall(t, "op-1", "run1", work, "hi fixture:count=40 fixture:every=50ms"))
	ok(t, r, err)
	// Refused while the agent works, and for good: this very call, late, as well.
	early := inputCall("in-early", "run1", "early")
	_, err = s.agents.input(ctx, early)
	refused(t, err, remote.CodeNotReady, remote.Failed)
	eventually(t, "the turn to end", accepting)
	_, err = s.agents.input(ctx, early)
	refused(t, err, remote.CodeNotReady, remote.Failed)

	// Voided before it arrives.
	for range 2 {
		_, err = s.agents.voidInput(ctx, voidCall("in-late", "run1"))
		refused(t, err, remote.CodeCancelled, remote.Failed)
	}
	_, err = s.agents.input(ctx, inputCall("in-late", "run1", "late"))
	refused(t, err, remote.CodeOperationReused, remote.Unknown)

	// Another generation, and a run of no relay.
	stale := inputCall("in-stale", "run1", "stale")
	stale.Run.Generation = 2
	_, err = s.agents.input(ctx, stale)
	refused(t, err, remote.CodeInvalidArgs, remote.NotApplied)
	_, err = s.agents.input(ctx, inputCall("in-none", "run9", "none"))
	refused(t, err, remote.CodeNotFound, remote.Failed)
	r, err = s.agents.input(ctx, inputCall("in-bad", "run1", "<pasted_content"))
	if st := taken(t, r, err); st.State != "failed" || st.Error != "unsupported_input" {
		t.Fatalf("a text the runtime would change: %+v", st)
	}

	if got := said(); len(got) != 1 {
		t.Fatalf("the agent got %q", got)
	}
	call := inputCall("in-1", "run1", "go on")
	r, err = s.agents.input(ctx, call)
	taken(t, r, err)
	r, err = s.agents.input(ctx, call)
	taken(t, r, err)
	r, err = s.agents.voidInput(ctx, voidCall("in-1", "run1"))
	if st := taken(t, r, err); st.Operation != "in-1" {
		t.Fatalf("voided after it was taken: %+v", st)
	}
	eventually(t, "the message to be acknowledged", func() bool {
		in := status().Input
		return in != nil && in.Operation == "in-1" && in.State == "delivered" && in.Ack != ""
	})

	// The next relay finds a message that was begun and not taken: it is not written.
	eventually(t, "the second turn to end", accepting)
	j, err := s.Journal()
	if err != nil {
		t.Fatal(err)
	}
	if _, begun, err := j.Begin(ctx, inputCall("in-begun", "run1", "begun")); err != nil || !begun {
		t.Fatal(begun, err)
	}
	stop()
	s, _ = agentRelay(t, l, Options{})
	if err := s.agents.ready(); err != nil {
		t.Fatal(err)
	}
	outcome := func(op string) (r remote.Reply, err error) {
		t.Helper()
		j, jerr := s.Journal()
		if jerr != nil {
			t.Fatal(jerr)
		}
		eventually(t, op+" to be settled", func() bool {
			r, err = j.Operation(ctx, op)
			return !r.Pending
		})
		return r, err
	}
	_, err = outcome("in-begun")
	refused(t, err, remote.CodeNotReady, remote.Failed)
	eventually(t, "the agent to be seen waiting", accepting)
	if got := said(); len(got) != 2 || got[1] != "go on" {
		t.Fatalf("the agent got %q", got)
	}
	r, err = s.agents.stopRun(ctx, stopCall("op-2", "run1"))
	ok(t, r, err)
	_, err = s.agents.input(ctx, inputCall("in-over", "run1", "over"))
	refused(t, err, remote.CodeNotReady, remote.Failed)
}
