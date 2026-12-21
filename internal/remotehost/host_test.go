package remotehost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/connmgr"
	"github.com/apogeedev/lunar/internal/remote/deploy"
	"github.com/apogeedev/lunar/internal/runs"
)

// scripted is a relay that answers as a test tells it. The whole flow against the
// real one is tested in cmd/lunar.
type scripted struct {
	mu     sync.Mutex
	answer func(call remote.Call) (any, error)
	calls  []string
	conn   *remote.Conn // the relay's end
	old    bool         // it gives agents no board
	silent bool         // it takes no decisions
}

func (r *scripted) capabilities() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.old {
		return nil
	}
	if r.silent {
		return []string{remote.CapabilityBoard, remote.CapabilityInput}
	}
	return []string{remote.CapabilityBoard, remote.CapabilityInput, remote.CapabilityInteraction}
}

func (r *scripted) connect(ctx context.Context, t deploy.Target, _ deploy.Grant, _ func(deploy.Stage)) (connmgr.Link, error) {
	here, there := net.Pipe()
	go func() {
		conn, err := remote.Accept(context.Background(), there, remote.Config{Identity: t.Identity, Instance: "relay1", Capabilities: r.capabilities(),
			Handler: remote.HandlerFunc(func(_ context.Context, call remote.Call) (remote.Reply, error) {
				r.mu.Lock()
				defer r.mu.Unlock()
				r.calls = append(r.calls, call.Op)
				v, err := r.answer(call)
				if v == nil || err != nil {
					return remote.Reply{Pending: v == nil}, err
				}
				raw, _ := json.Marshal(v)
				return remote.Reply{Result: raw}, nil
			})})
		if err == nil {
			r.mu.Lock()
			r.conn = conn
			r.mu.Unlock()
		}
	}()
	conn, err := remote.Dial(ctx, here, remote.Config{Identity: t.Identity})
	if err != nil {
		return nil, err
	}
	return testLink{conn}, nil
}

func (r *scripted) count(op string) (n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.calls {
		if c == op {
			n++
		}
	}
	return n
}

type testLink struct{ *remote.Conn }

func (l testLink) Relay() *remote.Conn { return l.Conn }

type oneMachine struct{}

func (oneMachine) RemoteMachines(context.Context) ([]board.RemoteMachine, error) {
	return []board.RemoteMachine{{ID: "m1", Destination: "lab"}}, nil
}

func (oneMachine) RemoteTarget(context.Context, board.TargetID) (board.RemoteTarget, board.RemoteMachine, error) {
	return board.RemoteTarget{ID: "t1", Machine: "m1", Path: "/work"}, board.RemoteMachine{ID: "m1", Destination: "lab"}, nil
}

// open is an Access that allows all but what a test refuses.
type open struct {
	conns  *connmgr.Manager
	refuse func() error
	leads  atomic.Value // the deploy.Remote agreed to now, if not firstLab
	trust  atomic.Value // the trust in it, if not trust1
}

// Two machines that the destination can lead to.
var (
	firstLab  = deploy.Remote{Digest: "first"}
	secondLab = deploy.Remote{Digest: "second"}
)

func (a *open) remote() deploy.Remote {
	if r, ok := a.leads.Load().(deploy.Remote); ok {
		return r
	}
	return firstLab
}

func (a *open) PrepareLaunch(context.Context, board.TargetID) (board.RemoteLaunch, error) {
	if a.refuse != nil {
		if err := a.refuse(); err != nil {
			return board.RemoteLaunch{}, err
		}
	}
	trust, ok := a.trust.Load().(string)
	if !ok {
		trust = "trust1"
	}
	return board.RemoteLaunch{Installation: "i1", Machine: "m1", Destination: "lab", Identity: a.remote().ID(), BoardTrust: trust, Target: "t1", Dir: "/work"}, nil
}

func (a *open) Follow(id board.MachineID, destination string) error {
	a.conns.Register(deploy.Target{Identity: remote.Identity{Installation: "i1", Machine: string(id)}, Destination: destination}, deploy.Grant{Remote: a.remote()})
	return nil
}

func (a *open) Lease(ctx context.Context, id board.MachineID) (*connmgr.Lease, error) {
	return a.conns.Acquire(ctx, connmgr.Key{Installation: "i1", Machine: string(id)})
}

type fixture struct {
	access *open
	t      *testing.T
	m      *runs.Manager
	h      *Host
	r      *scripted
	run    runs.Run
	errs   []string
}

func start(t *testing.T, answer func(f *fixture, call remote.Call) (any, error)) *fixture {
	t.Helper()
	root := t.TempDir()
	m, err := runs.Open(t.Context(), root, runs.Options{SocketDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	f := &fixture{t: t, m: m, r: &scripted{}}
	f.r.answer = func(call remote.Call) (any, error) {
		if call.Op == remote.OpPathInspect {
			return remote.PathInfo{State: remote.PathOK, Canonical: "/work"}, nil
		}
		return answer(f, call)
	}
	f.run, err = m.ReserveRemote(t.Context(), runs.Spec{CardID: "c1", Runtime: "fake", Mode: "auto"},
		runs.RemoteTarget{Installation: "i1", Machine: "m1", Identity: firstLab.ID(), Target: "t1", Label: "lab", Cwd: "/work", Trust: "trust1"}, "k1",
		&runs.Kickstart{Input: runs.Input{Text: "hello", Wire: `{"prompt":"hello"}`}})
	if err != nil {
		t.Fatal(err)
	}
	conns := connmgr.New(connmgr.Config{RetryInterval: 50 * time.Millisecond,
		Connectors: func(string) connmgr.Connector { return connmgr.ConnectorFunc(f.r.connect) },
		Inventory:  connmgr.InventoryFunc(func(k connmgr.Key) connmgr.Demand { return f.h.Demand(k) })})
	t.Cleanup(conns.Close)
	f.access = &open{conns: conns}
	f.h = New(Config{Runs: m, Board: oneMachine{}, Installation: "i1", Lock: filepath.Join(root, "runs", "remote.lock"),
		Access: f.access, Conns: conns, Poll: 10 * time.Millisecond, ConfirmWithin: 100 * time.Millisecond, NotesWithin: time.Second, CallTimeout: 2 * time.Second})
	t.Cleanup(f.h.Close)
	return f
}

// until ticks until ok.
func (f *fixture) until(what string, ok func(run runs.Run) bool) runs.Run {
	f.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if err := f.h.Tick(context.Background()); err != nil {
			f.errs = append(f.errs, err.Error())
		}
		run, err := f.m.Run(context.Background(), f.run.ID)
		if err != nil {
			f.t.Fatal(err)
		}
		if ok(run) {
			return run
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("timed out waiting for %s: %+v, errors %q", what, run, f.errs)
		}
	}
}

func (f *fixture) status(state string) remote.RunStatus {
	return remote.RunStatus{Run: f.run.Remote.Ref(f.run.ID), Operation: f.run.Remote.Operation, State: state}
}

var neverArrived = remote.Errorf(remote.CodeNotFound, remote.NotApplied, "that operation never arrived")

// Only a definite answer ends a reserved run. Until there is one its operation is
// asked about, and its launch sent again only if it never arrived or was put off.
func TestLaunchOutcomes(t *testing.T) {
	for name, test := range map[string]struct {
		operation, launch error // nil is pending
		ended             bool
		resent            bool
	}{
		"refused":             {neverArrived, remote.Errorf(remote.CodeInvalidDirectory, remote.NotApplied, "/work is absent"), true, false},
		"failed":              {neverArrived, remote.Errorf(remote.CodeLaunchFailed, remote.Failed, "no process"), true, false},
		"failed earlier":      {remote.Errorf(remote.CodeLaunchFailed, remote.Failed, "no process"), nil, true, false},
		"pending":             {nil, nil, false, false},
		"unknown":             {remote.Errorf(remote.CodeStorage, remote.Unknown, "cannot read"), nil, false, false},
		"operation ID reused": {neverArrived, remote.Errorf(remote.CodeOperationReused, remote.Unknown, "reused"), false, true},
		"busy":                {neverArrived, remote.Errorf(remote.CodeBusy, remote.NotApplied, "handing over"), false, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := start(t, func(f *fixture, call remote.Call) (any, error) {
				switch call.Op {
				case remote.OpStatus:
					return remote.Status{Instance: "relay1", Runs: []remote.RunStatus{}}, nil
				case remote.OpOperation:
					return nil, test.operation
				case remote.OpLaunch:
					if string(call.Args) != `{"prompt":"hello"}` || call.Operation != f.run.Remote.Operation || *call.Run != f.run.Remote.Ref(f.run.ID) {
						t.Errorf("launch %+v with %s", call, call.Args)
					}
					return nil, test.launch
				}
				return nil, errors.New("unexpected " + call.Op)
			})
			if test.ended {
				run := f.until("the end", func(run runs.Run) bool { return !run.Live() })
				events, err := f.m.Events(t.Context(), run.ID, runs.Page{})
				if err != nil || run.EndReason != runs.SpawnFailed || len(events) != 1 || !strings.Contains(string(events[0].Payload), "The machine answered: ") {
					t.Fatalf("%+v, %v, record %+v", run, err, events)
				}
				return
			}
			run := f.until("several questions", func(runs.Run) bool { return f.r.count(remote.OpOperation) >= 3 })
			if run.State != runs.Reserved {
				t.Fatalf("run %+v", run)
			}
			if sent := f.r.count(remote.OpLaunch); test.resent != (sent > 1) || !test.resent && sent != 0 {
				t.Fatalf("launch sent %d times", sent)
			}
		})
	}
}

// The relay lists a run before its process exists. Whatever it lists, the run stays
// reserved until its launch operation has an outcome, and the launch is not sent
// again.
func TestListedRunIsNotYetLaunched(t *testing.T) {
	failed := remote.Errorf(remote.CodeLaunchFailed, remote.Failed, "no process")
	for name, test := range map[string]struct {
		listed   string
		meantime error // of the operation, nil is pending
		outcome  error // nil is started
	}{
		"fails":               {remote.RunStarting, nil, failed},
		"starts":              {remote.RunStarting, nil, nil},
		"starts and is ready": {remote.RunReady, nil, nil},
		"operation unknown":   {remote.RunStarting, neverArrived, nil},
	} {
		t.Run(name, func(t *testing.T) {
			var settled atomic.Bool
			f := start(t, func(f *fixture, call remote.Call) (any, error) {
				switch call.Op {
				case remote.OpStatus:
					st := f.status(test.listed)
					if settled.Load() && test.outcome != nil {
						st.State, st.EndReason = remote.RunEnded, string(runs.SpawnFailed)
					}
					return remote.Status{Instance: "relay1", Runs: []remote.RunStatus{st}}, nil
				case remote.OpOperation:
					if !settled.Load() {
						return nil, test.meantime
					}
					if test.outcome != nil {
						return nil, test.outcome
					}
					return f.status(remote.RunStarting), nil
				case remote.OpSubscribe:
					return struct{}{}, nil
				}
				return nil, errors.New("unexpected " + call.Op)
			})
			f.until("several status polls and questions", func(run runs.Run) bool {
				if run.State != runs.Reserved {
					t.Fatalf("run %+v before its launch had an outcome", run)
				}
				return f.r.count(remote.OpStatus) >= 5 && f.r.count(remote.OpOperation) >= 3
			})
			if run, err := f.h.Confirm(t.Context(), f.run.ID); err != nil || run.State != runs.Reserved {
				t.Fatalf("confirmed %+v, %v", run, err)
			}
			settled.Store(true)
			f.until("the outcome", func(run runs.Run) bool { return run.State != runs.Reserved })
			run, err := f.h.Confirm(t.Context(), f.run.ID)
			if test.outcome != nil {
				if !errors.Is(err, launch.ErrRemoteLaunch) || run.EndReason != runs.SpawnFailed {
					t.Fatalf("confirmed %+v, %v", run, err)
				}
			} else if err != nil || !run.Live() {
				t.Fatalf("confirmed %+v, %v", run, err)
			}
			if n := f.r.count(remote.OpLaunch); n != 0 {
				t.Fatalf("launch sent %d times", n)
			}
		})
	}
}

// The user's consent is asked for at each sending. Only a refusal ends the run: a
// consent that cannot be read says nothing.
func TestLaunchAsksBeforeSending(t *testing.T) {
	f := start(t, func(f *fixture, call remote.Call) (any, error) {
		switch call.Op {
		case remote.OpStatus:
			return remote.Status{Instance: "relay1", Runs: []remote.RunStatus{}}, nil
		case remote.OpOperation:
			return nil, neverArrived
		}
		return nil, errors.New("unexpected " + call.Op)
	})
	var asked atomic.Int32
	f.access.refuse = func() error {
		if asked.Add(1) <= 3 {
			return errors.New("cannot read the consent")
		}
		return fmt.Errorf("no trust: %w", launch.ErrRemoteNotAllowed)
	}
	if run := f.until("a few questions", func(runs.Run) bool { return asked.Load() >= 2 }); run.State != runs.Reserved {
		t.Fatalf("run %+v", run)
	}
	run := f.until("the end", func(run runs.Run) bool { return !run.Live() })
	if run.EndReason != runs.SpawnFailed || f.r.count(remote.OpLaunch) != 0 {
		t.Fatalf("%+v after %d launches", run, f.r.count(remote.OpLaunch))
	}
}

// A machine that the destination has come to lead to is asked nothing about a run
// of the one before, whatever became of that run's launch, and never given it.
func TestAnotherMachineIsNotAsked(t *testing.T) {
	for _, state := range []runs.State{runs.Reserved, runs.Ready} {
		var first atomic.Bool
		f := start(t, func(f *fixture, call remote.Call) (any, error) {
			if first.Load() && call.Op == remote.OpStatus {
				return remote.Status{Instance: "relay1", Runs: []remote.RunStatus{f.status(remote.RunReady)}}, nil
			}
			if first.Load() && call.Op == remote.OpOperation {
				return f.status(remote.RunStarting), nil
			}
			if first.Load() && call.Op == remote.OpStop {
				return nil, remote.Errorf(remote.CodeNotFound, remote.NotApplied, "original session is gone")
			}
			if first.Load() && call.Op == remote.OpSubscribe {
				return struct{}{}, nil
			}
			return nil, neverArrived
		})
		if state == runs.Ready {
			if _, err := f.m.ObserveRemote(t.Context(), f.run.ID, "relay1", f.status(remote.RunReady)); err != nil {
				t.Fatal(err)
			}
		}
		f.access.leads.Store(secondLab)
		run := f.until("a displaced run", func(run runs.Run) bool { return run.Disconnected })
		for range 20 {
			f.until("a tick", func(runs.Run) bool { return true })
			time.Sleep(10 * time.Millisecond)
		}
		if run.State != state || len(f.errs) != 1 || !strings.Contains(f.errs[0], launch.ErrRemoteChanged.Error()) {
			t.Fatalf("run %+v, errors %q", run, f.errs)
		}
		if state == runs.Ready {
			if _, err := f.h.End(t.Context(), run); !errors.Is(err, launch.ErrRemoteChanged) {
				t.Fatalf("end: %v", err)
			}
		}
		if _, err := f.h.CheckLaunch(t.Context(), board.RemoteLaunch{Machine: "m1", Target: "t1", Identity: firstLab.ID(), Dir: "/work"}, "fixture", "", ""); !errors.Is(err, launch.ErrRemoteChanged) {
			t.Fatalf("directory: %v", err)
		}
		f.r.mu.Lock()
		calls := slices.Clone(f.r.calls)
		f.r.mu.Unlock()
		if len(calls) != 0 {
			t.Fatalf("the other machine was asked %q", calls)
		}
		events, err := f.m.Events(t.Context(), run.ID, runs.Page{})
		if err != nil || len(events) != 1 || !strings.Contains(string(events[0].Payload), "another machine") {
			t.Fatalf("record %+v, %v", events, err)
		}

		first.Store(true)
		f.access.leads.Store(firstLab)
		if state == runs.Ready {
			f.until("the original stop reconciled", func(run runs.Run) bool {
				return run.EndReason == runs.Stopped && run.Remote.Stop == nil
			})
		} else {
			f.until("the run on its own machine", func(run runs.Run) bool {
				return run.State == runs.Ready && !run.Disconnected
			})
		}
	}
}

// Events that the machine which the destination has come to lead to sends for a run
// of the one before are neither stored nor acknowledged: the run's own relay goes
// on from where it was, with nothing of the other's in between.
func TestAnotherMachineCannotAddEvents(t *testing.T) {
	var mu sync.Mutex
	var after []string // cursors asked for
	f := start(t, func(f *fixture, call remote.Call) (any, error) {
		switch call.Op {
		case remote.OpStatus:
			return remote.Status{Instance: "relay1", Runs: []remote.RunStatus{f.status(remote.RunReady)}}, nil
		case remote.OpOperation:
			return f.status(remote.RunStarting), nil
		case remote.OpSubscribe:
			var args remote.SubscribeArgs
			if err := json.Unmarshal(call.Args, &args); err != nil {
				return nil, err
			}
			mu.Lock()
			after = append(after, args.After)
			mu.Unlock()
			return struct{}{}, nil
		}
		return nil, errors.New("unexpected " + call.Op)
	})
	asked := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(after)
	}
	relay := func() *remote.Conn {
		f.r.mu.Lock()
		defer f.r.mu.Unlock()
		return f.r.conn
	}
	send := func(conn *remote.Conn, seq uint64, text string) {
		t.Helper()
		if err := conn.SendEvents(t.Context(), remote.Batch{Run: f.run.Remote.Ref(f.run.ID), Cursor: fmt.Sprint(text, seq),
			Events: []remote.Event{{Seq: seq, SourceKey: fmt.Sprint(text, seq), Kind: "notice", Payload: json.RawMessage(`{"text":"` + text + `"}`)}}}); err != nil {
			t.Fatal(err)
		}
	}
	f.until("a subscription", func(runs.Run) bool { return len(asked()) == 1 })
	send(relay(), 1, "own")
	f.until("the first event", func(run runs.Run) bool { return run.Remote.SyncedSeq == 1 })

	own := relay()
	f.access.leads.Store(secondLab)
	f.until("a displaced run", func(run runs.Run) bool { return run.Disconnected && relay() != own })
	other := relay()
	send(other, 2, "other") // continues the stored events, under the same IDs
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if ack, err := other.NextAck(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("the other machine got %+v, %v; want a closed connection", ack, err)
	}
	run := f.until("the refusal", func(runs.Run) bool {
		return slices.ContainsFunc(f.errs, func(e string) bool { return strings.Contains(e, remote.ErrWrongProfile.Error()) })
	})
	if run.State != runs.Ready || run.Remote.SyncedSeq != 1 || run.Remote.Cursor != "own1" {
		t.Fatalf("run %+v at %q/%d", run, run.Remote.Cursor, run.Remote.SyncedSeq)
	}

	f.access.leads.Store(firstLab)
	f.until("a new subscription", func(runs.Run) bool { return len(asked()) == 2 })
	if got := asked(); got[1] != "own1" {
		t.Fatalf("resumed after %q", got[1])
	}
	send(relay(), 2, "own")
	f.until("the second event", func(run runs.Run) bool { return run.Remote.SyncedSeq == 2 && run.Remote.Cursor == "own2" })
	events, err := f.m.Events(t.Context(), f.run.ID, runs.Page{})
	if err != nil || len(events) != 3 { // with the notice of the change
		t.Fatalf("record %+v, %v", events, err)
	}
	for _, ev := range events {
		if strings.Contains(string(ev.Payload), `"other"`) {
			t.Fatalf("the other machine's event was stored: %s", ev.Payload)
		}
	}
}

// A consent given for another machine meanwhile, which this connection does not
// follow yet, stops the sending and leaves the run to be found out.
func TestLaunchIsNotSentUnderAnotherConsent(t *testing.T) {
	f := start(t, func(f *fixture, call remote.Call) (any, error) {
		if call.Op == remote.OpStatus {
			return remote.Status{Instance: "relay1", Runs: []remote.RunStatus{}}, nil
		}
		return nil, neverArrived
	})
	f.access.refuse = func() error { f.access.leads.Store(secondLab); return nil }
	run := f.until("a displaced run", func(run runs.Run) bool { return run.Disconnected })
	if run.State != runs.Reserved || f.r.count(remote.OpLaunch) != 0 || f.r.count(remote.OpOperation) == 0 {
		t.Fatalf("run %+v, calls %q", run, f.r.calls)
	}
}

// Trust that was taken back and given again is another: the agent would have no board,
// so a launch that never arrived is not sent under it.
func TestLaunchIsNotSentUnderNewTrust(t *testing.T) {
	f := start(t, func(f *fixture, call remote.Call) (any, error) {
		if call.Op == remote.OpStatus {
			return remote.Status{Instance: "relay1", Runs: []remote.RunStatus{}}, nil
		}
		return nil, neverArrived
	})
	f.access.trust.Store("trust2")
	run := f.until("the end", func(run runs.Run) bool { return !run.Live() })
	events, err := f.m.Events(t.Context(), run.ID, runs.Page{})
	if err != nil || run.EndReason != runs.SpawnFailed || f.r.count(remote.OpLaunch) != 0 ||
		len(events) != 1 || !strings.Contains(string(events[0].Payload), "given again") {
		t.Fatalf("%+v, %v, record %+v, calls %q", run, err, events, f.r.calls)
	}
}

// The board refuses the notes of a run that has ended here, so the end waits for
// those that its relay still has, for a time.
func TestEndWaitsForTheLastNotes(t *testing.T) {
	for _, stuck := range []bool{false, true} {
		var waiting atomic.Int32
		waiting.Store(1)
		f := start(t, func(f *fixture, call remote.Call) (any, error) {
			switch call.Op {
			case remote.OpStatus:
				st := f.status(remote.RunEnded)
				st.EndReason, st.Complete, st.PendingNotes = "exited", true, int(waiting.Load())
				return remote.Status{Instance: "relay1", Runs: []remote.RunStatus{st}}, nil
			case remote.OpOperation:
				return f.status(remote.RunStarting), nil
			case remote.OpSubscribe:
				return struct{}{}, nil
			}
			return nil, errors.New("unexpected " + call.Op)
		})
		f.until("a start", func(run runs.Run) bool { return run.State != runs.Reserved })
		if !stuck {
			before := f.r.count(remote.OpStatus)
			if run := f.until("a few polls", func(runs.Run) bool { return f.r.count(remote.OpStatus) > before+3 }); !run.Live() {
				t.Fatalf("ended with a note on its way: %+v", run)
			}
			waiting.Store(0)
		}
		if run := f.until("the end", func(run runs.Run) bool { return !run.Live() }); run.EndReason != runs.Exited {
			t.Fatalf("%+v", run)
		}
	}
}

// A relay that gives agents no board is not used for one: its agent would be told of
// a command that it does not have. Nothing is reserved for it, and what another
// relay had confirmed ends as never sent.
func TestRelayWithoutTheBoard(t *testing.T) {
	f := start(t, func(f *fixture, call remote.Call) (any, error) {
		if call.Op == remote.OpStatus {
			return remote.Status{Instance: "relay1", Runs: []remote.RunStatus{}}, nil
		}
		return nil, neverArrived
	})
	f.r.mu.Lock()
	f.r.old = true
	f.r.mu.Unlock()
	where, err := f.h.Prepare(t.Context(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.CheckLaunch(t.Context(), where, "fixture", "", ""); !errors.Is(err, launch.ErrRemoteRelay) {
		t.Fatal(err)
	}
	run := f.until("the end", func(run runs.Run) bool { return !run.Live() })
	if run.EndReason != runs.SpawnFailed || f.r.count(remote.OpLaunch) != 0 || f.r.count(remote.OpOperation) == 0 {
		t.Fatalf("run %+v, calls %q", run, f.r.calls)
	}
}

// A run the relay has lost its record of is out of sight, not ended.
func TestRelayWithoutARecordOfTheRun(t *testing.T) {
	f := start(t, func(*fixture, remote.Call) (any, error) {
		return remote.Status{Instance: "relay2", Runs: []remote.RunStatus{}}, nil
	})
	if _, err := f.m.ObserveRemote(t.Context(), f.run.ID, "relay1", f.status(remote.RunReady)); err != nil {
		t.Fatal(err)
	}
	if run := f.until("a disconnected run", func(run runs.Run) bool { return run.Disconnected }); !run.Live() {
		t.Fatalf("run %+v", run)
	}
	f.until("a report", func(runs.Run) bool { return len(f.errs) > 0 })
	f.until("more questions", func(runs.Run) bool { return f.r.count(remote.OpStatus) > 20 })
	if len(f.errs) != 1 || f.r.count(remote.OpLaunch) != 0 {
		t.Fatalf("errors %q, %d launches", f.errs, f.r.count(remote.OpLaunch))
	}
}

// An ended run keeps its card until its last events are stored, which is when the
// relay says that there are no more, unless they cannot be had.
func TestEndWaitsForTheTranscript(t *testing.T) {
	for _, gone := range []bool{false, true} {
		var last, complete = uint64(2), false
		f := start(t, func(f *fixture, call remote.Call) (any, error) {
			switch call.Op {
			case remote.OpStatus:
				st := f.status(remote.RunEnded)
				st.EndReason, st.Kickoff, st.LastSeq, st.Complete = "exited", "delivered", last, complete
				return remote.Status{Instance: "relay1", Runs: []remote.RunStatus{st}}, nil
			case remote.OpOperation:
				return f.status(remote.RunStarting), nil
			case remote.OpSubscribe:
				if gone {
					return nil, remote.Errorf(remote.CodeHistoryGone, remote.NotApplied, "gone")
				}
				return struct{}{}, nil
			}
			return nil, errors.New("unexpected " + call.Op)
		})
		if gone {
			run := f.until("the end", func(run runs.Run) bool { return !run.Live() })
			events, err := f.m.Events(t.Context(), run.ID, runs.Page{})
			if err != nil || run.EndReason != runs.Exited || len(events) != 1 || !strings.Contains(string(events[0].Payload), "missing") {
				t.Fatalf("%+v, %v, record %+v", run, err, events)
			}
			continue
		}
		send := func(seq uint64) {
			t.Helper()
			f.r.mu.Lock()
			conn := f.r.conn
			f.r.mu.Unlock()
			if err := conn.SendEvents(t.Context(), remote.Batch{Run: f.run.Remote.Ref(f.run.ID), Cursor: "c" + string(rune('0'+seq)),
				Events: []remote.Event{{Seq: seq, SourceKey: "e" + string(rune('0'+seq)), Kind: "notice", Payload: json.RawMessage(`{"text":"x"}`)}}}); err != nil {
				t.Fatal(err)
			}
		}
		live := func(what string) {
			t.Helper()
			before := f.r.count(remote.OpStatus)
			if run := f.until(what, func(runs.Run) bool { return f.r.count(remote.OpStatus) > before+3 }); run.State != runs.Starting {
				t.Fatalf("%s: %+v", what, run)
			}
		}
		f.until("a subscription", func(runs.Run) bool { return f.r.count(remote.OpSubscribe) == 1 })
		send(1)
		live("an event missing")
		send(2)
		live("a record that is not complete")
		f.r.mu.Lock()
		complete = true
		f.r.mu.Unlock()
		run := f.until("the end", func(run runs.Run) bool { return !run.Live() })
		if in, err := f.m.Input(t.Context(), run.ID, runs.Kickoff); err != nil || run.Remote.SyncedSeq != 2 || in.State != runs.Delivered {
			t.Fatalf("%+v, kickoff %+v, %v", run, in, err)
		}
	}
}

// Runs that belong to another installation are none of this host's business.
func TestAnotherInstallationIsLeftAlone(t *testing.T) {
	f := start(t, func(*fixture, remote.Call) (any, error) { return nil, errors.New("called") })
	f.h.cfg.Installation = "i2"
	for range 20 {
		if err := f.h.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if m := f.access.conns.Snapshots("i1"); len(m) != 0 || !slices.Equal(f.r.calls, nil) {
		t.Fatalf("machines %+v, calls %q", m, f.r.calls)
	}
}

// Whoever stops waiting for a launch still learns which run holds the card.
func TestConfirmNamesTheRunAfterTheDeadline(t *testing.T) {
	f := start(t, func(*fixture, remote.Call) (any, error) { return nil, errors.New("called") })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if run, err := f.h.Confirm(ctx, f.run.ID); !errors.Is(err, context.Canceled) || run.ID != f.run.ID {
		t.Fatalf("%+v, %v", run, err)
	}
}

func TestLaunchRechecksTheSelectionBeforeDispatch(t *testing.T) {
	for _, reason := range []string{"runtime changed", "model changed", "effort changed", "directory moved"} {
		t.Run(reason, func(t *testing.T) {
			f := start(t, func(_ *fixture, call remote.Call) (any, error) {
				if call.Op == remote.OpStatus {
					return remote.Status{Instance: "relay1"}, nil
				}
				return nil, neverArrived
			})
			f.h.cfg.CheckRuntime = func(_ context.Context, machine board.MachineID, lease *connmgr.Lease, runtime, model, effort string) error {
				if machine != "m1" || lease.Remote() != firstLab || runtime != "fake" || model != "" || effort != "" {
					t.Errorf("checked %s %s %s %s on %v", machine, runtime, model, effort, lease.Remote())
				}
				if reason == "directory moved" {
					return nil
				}
				return errors.New(reason)
			}
			if reason == "directory moved" {
				answer := f.r.answer
				f.r.answer = func(call remote.Call) (any, error) {
					if call.Op == remote.OpPathInspect {
						return remote.PathInfo{State: remote.PathOK, Canonical: "/elsewhere"}, nil
					}
					return answer(call)
				}
			}
			run := f.until("the refused launch", func(run runs.Run) bool { return run.State == runs.Ended })
			if run.EndReason != runs.SpawnFailed || f.r.count(remote.OpLaunch) != 0 {
				t.Fatalf("run %+v; launches %d", run, f.r.count(remote.OpLaunch))
			}
			events, err := f.m.Events(t.Context(), run.ID, runs.Page{})
			want := reason
			if reason == "directory moved" {
				want = "resolves to another path"
			}
			if err != nil || len(events) != 1 || !strings.Contains(string(events[0].Payload), want) {
				t.Fatalf("record %+v, %v", events, err)
			}
		})
	}
}
