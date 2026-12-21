package remotehost

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

// asking is a started run whose relay reports the request ask1, and answers
// decisions and questions about them as a test says; a nil reply is pending.
func asking(t *testing.T, decide, settle func() (any, error)) *fixture {
	f := start(t, func(f *fixture, call remote.Call) (any, error) {
		st := f.status(remote.RunReady)
		st.Prompts = remote.Prompts{Request: "ask1"}
		switch call.Op {
		case remote.OpStatus:
			return remote.Status{Instance: "relay1", Runs: []remote.RunStatus{st}}, nil
		case remote.OpSubscribe:
			return struct{}{}, nil
		case remote.OpOperation:
			var args remote.OperationArgs
			if json.Unmarshal(call.Args, &args) == nil && args.Operation == f.run.Remote.Operation {
				return st, nil
			}
			return settle()
		case remote.OpWithdraw:
			return settle()
		case remote.OpRespond:
			v, err := decide()
			if v == true {
				return st, err
			}
			return v, err
		}
		return nil, errors.New("unexpected " + call.Op)
	})
	f.h.cfg.ActWithin = 500 * time.Millisecond
	f.until("a started run", func(run runs.Run) bool { return run.State == runs.Ready && run.Remote.Prompts.Request == "ask1" })
	return f
}

func (f *fixture) respond() error {
	f.t.Helper()
	run, err := f.m.Run(f.t.Context(), f.run.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	_, err = f.h.Act(f.t.Context(), run, runs.Decision{Op: remote.OpRespond, Request: "ask1",
		Args: json.RawMessage(`{"request":"ask1","answer":{"outcome":"once"}}`)})
	return err
}

// What the relay says of an answer decides what the user is told, and whether
// another may be given. Whatever that is, the answer is sent once.
func TestDecisionOutcomes(t *testing.T) {
	yes := func() (any, error) { return true, nil }
	pending := func() (any, error) { return nil, nil }
	fail := func(code string, outcome remote.Outcome) func() (any, error) {
		return func() (any, error) { return nil, remote.Errorf(code, outcome, "because") }
	}
	for name, test := range map[string]struct {
		decide, settle func() (any, error)
		want           error
		answer         runs.Delivery // in the end
	}{
		"written":               {yes, pending, nil, runs.Sending},
		"stale":                 {fail(remote.CodeStale, remote.NotApplied), pending, launch.ErrStale, runs.Failed},
		"not sent":              {fail(remote.CodeNotSent, remote.NotApplied), pending, runs.ErrNotSent, runs.Failed},
		"does not fit":          {fail(remote.CodeInvalidArgs, remote.NotApplied), pending, runs.ErrInvalid, runs.Failed},
		"busy":                  {fail(remote.CodeBusy, remote.NotApplied), pending, runs.ErrNotSent, runs.Failed},
		"perhaps written":       {fail(remote.CodeUnconfirmed, remote.Failed), pending, launch.ErrUnconfirmed, runs.Unknown},
		"slow, then written":    {pending, func() (any, error) { return remote.RunStatus{}, nil }, nil, runs.Sending},
		"slow, then stale":      {pending, fail(remote.CodeStale, remote.NotApplied), launch.ErrStale, runs.Failed},
		"unknown, then written": {fail(remote.CodeStorage, remote.Unknown), func() (any, error) { return remote.RunStatus{}, nil }, launch.ErrUnconfirmed, runs.Sending},
		"unknown, then no":      {fail(remote.CodeStorage, remote.Unknown), fail(remote.CodeWithdrawn, remote.Failed), launch.ErrUnconfirmed, runs.Failed},
		"unknown, then perhaps": {fail(remote.CodeStorage, remote.Unknown), fail(remote.CodeUnconfirmed, remote.Failed), launch.ErrUnconfirmed, runs.Unknown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := asking(t, test.decide, test.settle)
			if err := f.respond(); !errors.Is(err, test.want) {
				t.Fatalf("answered: %v, want %v", err, test.want)
			}
			f.until("the outcome", func(runs.Run) bool {
				left, err := f.m.Decisions(t.Context(), f.run.ID)
				return err == nil && len(left) == 0
			})
			if got, _, err := f.m.Answer(t.Context(), f.run.ID, "ask1"); err != nil || got != test.answer {
				t.Fatalf("answer %q, %v, want %q", got, err, test.answer)
			}
			if n := f.r.count(remote.OpRespond); n != 1 {
				t.Fatalf("sent %d times", n)
			}
			if test.answer != runs.Failed {
				if err := f.respond(); !errors.Is(err, launch.ErrUnconfirmed) || f.r.count(remote.OpRespond) != 1 {
					t.Fatalf("a second answer: %v", err)
				}
			}
		})
	}
}

// A relay that takes no decisions is sent none, and nothing is claimed.
func TestRelayWithoutDecisions(t *testing.T) {
	f := asking(t, func() (any, error) { return true, nil }, func() (any, error) { return nil, nil })
	f.r.mu.Lock()
	f.r.silent = true
	conn := f.r.conn
	f.r.mu.Unlock()
	conn.Close()
	f.until("another connection", func(run runs.Run) bool {
		f.r.mu.Lock()
		defer f.r.mu.Unlock()
		return f.r.conn != conn && !run.Disconnected
	})
	err := f.respond()
	if answer, _, _ := f.m.Answer(t.Context(), f.run.ID, "ask1"); !errors.Is(err, launch.ErrRemoteRelay) || answer != "" || slices.Contains(f.r.calls, remote.OpRespond) {
		t.Fatalf("answered: %v, answer %q", err, answer)
	}
	if !strings.Contains(err.Error(), "takes no decisions") {
		t.Fatal(err)
	}
}
