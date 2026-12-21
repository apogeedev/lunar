package remotehost

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

// inputRelay runs an agent that waits for messages, which test answers.
func inputRelay(t *testing.T, status func(f *fixture, st *remote.RunStatus), answer func(call remote.Call) (any, error)) *fixture {
	t.Helper()
	f := start(t, func(f *fixture, call remote.Call) (any, error) {
		st := f.status(remote.RunReady)
		st.Kickoff, st.AcceptsInput = "delivered", true
		switch call.Op {
		case remote.OpStatus:
			if status != nil {
				status(f, &st)
			}
			return remote.Status{Instance: "relay1", Runs: []remote.RunStatus{st}}, nil
		case remote.OpOperation:
			return st, nil
		case remote.OpSubscribe:
			return struct{}{}, nil
		}
		return answer(call)
	})
	f.until("a ready run", func(run runs.Run) bool { return run.State == runs.Ready && !run.Disconnected })
	return f
}

func (f *fixture) put(id string) {
	f.t.Helper()
	if err := f.m.PutQueued(f.t.Context(), f.run.ID, id, "", "text of "+id); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) queue() runs.Input {
	f.t.Helper()
	in, err := f.m.Input(f.t.Context(), f.run.ID, runs.Queue)
	if err != nil || in == nil {
		f.t.Fatalf("queue %+v, %v", in, err)
	}
	return *in
}

// Without a definite answer a message is asked about and not sent again. Only once
// its relay has ruled it out does it go under another operation.
func TestInputWithoutADefiniteAnswer(t *testing.T) {
	for name, first := range map[string]error{
		"pending": nil,
		"unknown": remote.Errorf(remote.CodeStorage, remote.Unknown, "cannot read"),
		"busy":    remote.Errorf(remote.CodeBusy, remote.NotApplied, "handing over"),
	} {
		t.Run(name, func(t *testing.T) {
			var sent, asked []string // under the relay's lock
			f := inputRelay(t, nil, func(call remote.Call) (any, error) {
				switch call.Op {
				case remote.OpInput:
					var args remote.InputArgs
					if err := json.Unmarshal(call.Args, &args); err != nil || args.Text != "text of q1" {
						t.Errorf("sent %s, %v", call.Args, err)
					}
					sent = append(sent, call.Operation)
					if len(sent) == 1 {
						return nil, first
					}
					return remote.InputStatus{Operation: call.Operation, State: "delivered", Ack: "gone"}, nil
				case remote.OpInputVoid:
					asked = append(asked, call.Operation)
					if len(asked) < 4 {
						return nil, remote.Errorf(remote.CodeStorage, remote.Unknown, "cannot read")
					}
					return nil, remote.Errorf(remote.CodeCancelled, remote.Failed, "never arrived")
				}
				return nil, errors.New("unexpected " + call.Op)
			})
			f.put("q1")
			f.until("another attempt", func(runs.Run) bool { return f.r.count(remote.OpInput) == 2 })
			f.r.mu.Lock()
			defer f.r.mu.Unlock()
			if len(asked) != 4 || sent[0] == sent[1] {
				t.Fatalf("sent %q, asked about %q", sent, asked)
			}
			for _, op := range asked {
				if op != sent[0] {
					t.Fatalf("sent %q, asked about %q", sent, asked)
				}
			}
		})
	}
}

// A message that the user has given up on stays put aside when it turns out not to
// have arrived, and the next one is sent only then.
func TestInputGivenUpInDoubt(t *testing.T) {
	var texts []string
	var known bool // both under the relay's lock
	f := inputRelay(t, nil, func(call remote.Call) (any, error) {
		switch call.Op {
		case remote.OpInput:
			var args remote.InputArgs
			json.Unmarshal(call.Args, &args)
			texts = append(texts, args.Text)
			if len(texts) == 1 {
				return nil, nil
			}
			return remote.InputStatus{Operation: call.Operation, State: "sending"}, nil
		case remote.OpInputVoid:
			if !known {
				return nil, nil
			}
			return nil, remote.Errorf(remote.CodeCancelled, remote.Failed, "never arrived")
		}
		return nil, errors.New("unexpected " + call.Op)
	})
	f.h.cfg.InDoubtAfter = time.Millisecond
	f.put("q1")
	f.until("a message in doubt", func(runs.Run) bool { return f.queue().State == runs.Unknown })
	if _, err := f.m.CancelInput(t.Context(), f.run.ID, "q1", "x1"); err != nil {
		t.Fatal(err)
	}
	f.put("q2")
	asked := f.r.count(remote.OpInputVoid)
	f.until("more questions", func(runs.Run) bool { return f.r.count(remote.OpInputVoid) > asked+2 })
	if n := f.r.count(remote.OpInput); n != 1 {
		t.Fatalf("%d messages sent", n)
	}
	f.r.mu.Lock()
	known = true
	f.r.mu.Unlock()
	f.until("the next message", func(runs.Run) bool { return f.r.count(remote.OpInput) == 2 })
	f.r.mu.Lock()
	defer f.r.mu.Unlock()
	if texts[1] != "text of q2" {
		t.Fatalf("sent %q", texts)
	}
}

// Nothing is sent on the word of a status that is not this run's, or that does not
// say that the run waits.
func TestInputWaitsForItsOwnRun(t *testing.T) {
	for name, status := range map[string]func(f *fixture, st *remote.RunStatus){
		"stale generation": func(f *fixture, st *remote.RunStatus) { st.Run.Generation = 2 },
		"another launch":   func(f *fixture, st *remote.RunStatus) { st.Operation = "launch-other" },
		"busy":             func(f *fixture, st *remote.RunStatus) { st.AcceptsInput = false },
		"out of sight":     func(f *fixture, st *remote.RunStatus) { st.Disconnected = true },
		"starting":         func(f *fixture, st *remote.RunStatus) { st.State = remote.RunStarting },
	} {
		t.Run(name, func(t *testing.T) {
			wrong := false // under the relay's lock
			f := inputRelay(t, func(f *fixture, st *remote.RunStatus) {
				if wrong {
					status(f, st)
				}
			}, func(call remote.Call) (any, error) {
				return nil, errors.New("unexpected " + call.Op)
			})
			f.r.mu.Lock()
			wrong = true
			f.r.mu.Unlock()
			polls := f.r.count(remote.OpStatus)
			f.until("the change", func(runs.Run) bool { return f.r.count(remote.OpStatus) > polls+2 })
			f.put("q1")
			polls = f.r.count(remote.OpStatus)
			f.until("several polls", func(runs.Run) bool { return f.r.count(remote.OpStatus) > polls+5 })
			if n := f.r.count(remote.OpInput); n != 0 || f.queue().State != runs.Queued {
				t.Fatalf("sent %d times, queue %+v", n, f.queue())
			}
		})
	}
}

// A run that ends with a message unaccounted for is not recorded as ended before
// the relay has said what became of it.
func TestEndWaitsForTheOpenInput(t *testing.T) {
	var over, known bool // under the relay's lock
	f := inputRelay(t, func(f *fixture, st *remote.RunStatus) {
		if over {
			st.State, st.EndReason, st.Complete, st.AcceptsInput = remote.RunEnded, "exited", true, false
		}
	}, func(call remote.Call) (any, error) {
		switch {
		case call.Op == remote.OpInput:
			over = true
			return nil, nil
		case call.Op == remote.OpInputVoid && !known:
			return nil, nil
		case call.Op == remote.OpInputVoid:
			return nil, remote.Errorf(remote.CodeNotReady, remote.Failed, "it has ended")
		}
		return nil, errors.New("unexpected " + call.Op)
	})
	f.put("q1")
	run := f.until("several questions", func(runs.Run) bool { return f.r.count(remote.OpInputVoid) > 3 })
	if !run.Live() {
		t.Fatalf("ended as %+v", run)
	}
	f.r.mu.Lock()
	known = true
	f.r.mu.Unlock()
	f.until("the end", func(run runs.Run) bool { return !run.Live() })
	if in := f.queue(); in.State != runs.Failed || in.Error != "run_ended" {
		t.Fatalf("queue %+v", in)
	}
}

// Ending a run gives up its queue at once, though the relay refuses the stop.
func TestEndSupersedesTheQueue(t *testing.T) {
	busy := true // under the relay's lock
	f := inputRelay(t, func(f *fixture, st *remote.RunStatus) { st.AcceptsInput = !busy }, func(call remote.Call) (any, error) {
		return nil, remote.Errorf(remote.CodeStorage, remote.Unknown, "cannot write")
	})
	f.until("a working agent", func(runs.Run) bool { return f.r.count(remote.OpStatus) > 3 })
	f.put("q1")
	run, err := f.m.Run(t.Context(), f.run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run, err = f.h.End(t.Context(), run); err == nil || errors.Is(err, launch.ErrRemoteChanged) || !run.Live() {
		t.Fatalf("ended %+v, %v", run, err)
	}
	f.r.mu.Lock()
	busy = false
	f.r.mu.Unlock()
	polls := f.r.count(remote.OpStatus)
	f.until("several polls", func(runs.Run) bool { return f.r.count(remote.OpStatus) > polls+5 })
	if in := f.queue(); in.State != runs.Failed || in.Text != "text of q1" || f.r.count(remote.OpInput) != 0 {
		t.Fatalf("queue %+v", in)
	}
}
