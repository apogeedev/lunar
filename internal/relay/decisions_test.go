package relay

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/apogeedev/lunar/internal/relay/journal"
	"github.com/apogeedev/lunar/internal/remote"
)

func decisionCall(t *testing.T, op, operation, run string, args any) remote.Call {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return remote.Call{Op: op, Operation: operation, Run: &remote.RunRef{Run: run, Generation: 1}, Args: raw}
}

// TestDecisionLeftByADeadRelay begins an answer as a relay that then died would.
// The next relay cannot tell whether it was written, so it neither repeats it nor
// calls it without effect, and the request stays for the user.
func TestDecisionLeftByADeadRelay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l, work := agentLayout(t)
	s, stop := agentRelay(t, l, Options{})
	r, err := s.agents.launch(ctx, launchCall(t, "op1", "run1", work, "hi fixture:ask=permission"))
	ok(t, r, err)
	prompts := func(s *Supervisor) (p remote.Prompts) {
		eventually(t, "a request", func() bool {
			list, err := s.agents.statuses(ctx)
			if err != nil || len(list) != 1 {
				return false
			}
			p = list[0].Prompts
			return p.Request != ""
		})
		return p
	}
	asked := prompts(s)
	stop()

	answer := decisionCall(t, remote.OpRespond, "answer1", "run1",
		remote.RespondArgs{Request: asked.Request, Answer: json.RawMessage(`{"outcome":"once"}`)})
	func() {
		j, err := journal.Open(ctx, l.Journal, journal.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer j.Close()
		if _, begun, err := j.Begin(ctx, answer); err != nil || !begun {
			t.Fatalf("begin: %v, %v", begun, err)
		}
	}()

	s, _ = agentRelay(t, l, Options{})
	j, err := s.Journal()
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the answer to be settled", func() bool {
		left, err := j.Pending(ctx)
		return err == nil && len(left) == 0
	})
	_, err = s.agents.decide(ctx, answer) // the same call again
	refused(t, err, remote.CodeUnconfirmed, remote.Failed)
	if now := prompts(s); now != asked {
		t.Fatalf("waits for %+v, want %+v", now, asked)
	}
	r, err = s.agents.stopRun(ctx, stopCall("end", "run1"))
	ok(t, r, err)
}

// TestDecisionRefusals are those of the relay itself, before anything is begun or
// without a run to do it to.
func TestDecisionRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l, _ := agentLayout(t)
	s, _ := agentRelay(t, l, Options{})
	gone, cancel := context.WithCancel(ctx)
	cancel()
	trust := remote.TrustArgs{Request: "trust-1", Decision: remote.DecisionTrust}
	later := decisionCall(t, remote.OpTrust, "op-generation", "run1", trust)
	later.Run.Generation = 2
	for name, test := range map[string]struct {
		ctx  context.Context
		call remote.Call
		code string
	}{
		"another generation": {ctx, later, remote.CodeInvalidArgs},
		"no such run":        {ctx, decisionCall(t, remote.OpTrust, "op-run", "run1", trust), remote.CodeNotFound},
		"connection gone":    {gone, decisionCall(t, remote.OpTrust, "op-gone", "run1", trust), remote.CodeCancelled},
		"unknown decision":   {ctx, decisionCall(t, remote.OpTrust, "op-what", "run1", remote.TrustArgs{Request: "trust-1", Decision: "yes"}), remote.CodeInvalidArgs},
		"no dialog":          {ctx, decisionCall(t, remote.OpTrust, "op-dialog", "run1", remote.TrustArgs{Decision: remote.DecisionTrust}), remote.CodeInvalidArgs},
		"no answer":          {ctx, decisionCall(t, remote.OpRespond, "op-answer", "run1", object{"request": "ask1"}), remote.CodeInvalidArgs},
		"no request":         {ctx, decisionCall(t, remote.OpRespond, "op-request", "run1", object{"answer": object{}}), remote.CodeInvalidArgs},
	} {
		_, err := s.agents.decide(test.ctx, test.call)
		t.Log(name)
		refused(t, err, test.code, remote.NotApplied)
	}
}

type object = map[string]any

func TestTurnKeys(t *testing.T) {
	for key, want := range map[string]int64{"": 0, "e1": 1, "e907": 907, "e0": -1, "e-3": -1, "e01": -1, "7": -1, "x": -1} {
		if got := turnOf(key); got != want {
			t.Errorf("%q is turn %d, want %d", key, got, want)
		}
	}
}
