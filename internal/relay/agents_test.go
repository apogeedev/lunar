package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/relay/journal"
	"github.com/apogeedev/lunar/internal/relayfixture"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/tmuxtest"
)

// agentRelay starts a supervisor that runs the scripted runtime. It returns a
// function that stops it, which the test's end does too, before the tmux server.
func agentRelay(t *testing.T, l Layout, opts Options) (*Supervisor, func()) {
	t.Helper()
	opts.Layout, opts.Logf, opts.Adapters = l, t.Logf, relayfixture.Adapters(l.Runs)
	s, err := Start(opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	return s, stop
}

func agentLayout(t *testing.T) (Layout, string) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	h := home(t)
	l := layout(t, idA, h)
	t.Cleanup(func() {
		if err := tmuxtest.StopSocket(l.TmuxSocket); err != nil {
			t.Error(err)
		}
	})
	work, err := filepath.EvalSymlinks(h)
	if err != nil {
		t.Fatal(err)
	}
	return l, work
}

func launchCall(t *testing.T, op, run, cwd, prompt string) remote.Call {
	t.Helper()
	args, err := json.Marshal(remote.LaunchArgs{Cwd: cwd, Runtime: "fixture", Mode: "auto", Prompt: prompt})
	if err != nil {
		t.Fatal(err)
	}
	return remote.Call{Op: remote.OpLaunch, Operation: op, Run: &remote.RunRef{Run: run, Generation: 1}, Args: args}
}

func stopCall(op, run string) remote.Call {
	return remote.Call{Op: remote.OpStop, Operation: op, Run: &remote.RunRef{Run: run, Generation: 1}}
}

func ok(t *testing.T, r remote.Reply, err error) remote.RunStatus {
	t.Helper()
	var st remote.RunStatus
	if err != nil || r.Pending || json.Unmarshal(r.Result, &st) != nil {
		t.Fatalf("reply %+v, %v", r, err)
	}
	return st
}

func refused(t *testing.T, err error, code string, outcome remote.Outcome) {
	t.Helper()
	var e *remote.Error
	if !errors.As(err, &e) || e.Code != code || e.Outcome != outcome {
		t.Fatalf("%v; want %s (%s)", err, code, outcome)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// TestCommandsLeftByADeadRelayAreSettled leaves commands as a relay that died in
// the middle of them would. The next one finds out what each did: a launch that
// had not begun had no effect, one whose process runs is that run, and a stop is
// carried out.
func TestCommandsLeftByADeadRelayAreSettled(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l, work := agentLayout(t)
	if err := l.Prepare(); err != nil {
		t.Fatal(err)
	}
	never := launchCall(t, "op-never", "never", work, "hi")
	started := launchCall(t, "op-started", "started", work, "hi")
	stopped := launchCall(t, "op-stopped", "stopped", work, "hi")
	func() {
		j, err := journal.Open(ctx, l.Journal, journal.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer j.Close()
		m, err := runs.Open(ctx, l.Dir, runs.Options{Socket: l.TmuxSocket})
		if err != nil {
			t.Fatal(err)
		}
		defer m.Close()
		control := launch.New(m, nil, launch.Options{Adapters: relayfixture.Adapters(l.Runs)})
		for _, call := range []remote.Call{never, started, stopped, stopCall("op-stop", "stopped")} {
			if _, begun, err := j.Begin(ctx, call); err != nil || !begun {
				t.Fatalf("begin %s: %v", call.Operation, err)
			}
			if call.Op != remote.OpLaunch || call.Operation == "op-never" {
				continue
			}
			if _, err := control.LaunchPrepared(ctx, launch.Prepared{RunID: call.Run.Run, Key: call.Operation, Dir: work,
				Runtime: "fixture", Mode: "auto", Prompt: "hi"}); err != nil {
				t.Fatal(err)
			}
		}
	}()

	s, _ := agentRelay(t, l, Options{})
	j, err := s.Journal()
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the commands to be settled", func() bool {
		left, err := j.Pending(ctx)
		return err == nil && len(left) == 0
	})
	_, err = j.Operation(ctx, "op-never")
	refused(t, err, remote.CodeFailed, remote.NotApplied)
	r, err := s.agents.launch(ctx, started)
	if st := ok(t, r, err); st.Operation != "op-started" || st.State == remote.RunEnded {
		t.Fatalf("the started run: %+v", st)
	}
	r, err = j.Operation(ctx, "op-stop")
	if st := ok(t, r, err); st.State != remote.RunEnded || st.EndReason != string(runs.Stopped) {
		t.Fatalf("the stopped run: %+v", st)
	}
	// Without effect, so the same launch may be made after all.
	r, err = s.agents.launch(ctx, never)
	ok(t, r, err)
	for _, run := range []string{"never", "started"} {
		r, err := s.agents.stopRun(ctx, stopCall("end-"+run, run))
		ok(t, r, err)
	}
	if s.agents.busy() {
		t.Error("busy with every run ended and recorded")
	}
}

// TestLowDiskDelaysTheRecord runs out of disk space for the journal while an
// agent works. Its events wait, a repeated launch still gets its outcome, a new
// one is refused without effect, and nothing is missing once there is space.
func TestLowDiskDelaysTheRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l, work := agentLayout(t)
	var full atomic.Bool
	s, _ := agentRelay(t, l, Options{Journal: journal.Options{FreeSpace: func(string) (uint64, error) {
		if full.Load() {
			return 0, nil
		}
		return 1 << 40, nil
	}}})
	call := launchCall(t, "op-1", "run1", work, "fixture:count=80 fixture:every=50ms")
	r, err := s.agents.launch(ctx, call)
	ok(t, r, err)
	j, err := s.Journal()
	if err != nil {
		t.Fatal(err)
	}
	last := func() uint64 {
		st, err := j.Stream(ctx, refOf("run1"))
		if err != nil {
			t.Fatal(err)
		}
		return st.LastSeq
	}
	eventually(t, "some events", func() bool { return last() > 5 })
	full.Store(true)
	eventually(t, "the failure to show", func() bool { return s.storage(ctx).State == remote.StorageLowDisk })
	held := last()
	eventually(t, "the run store to go on", func() bool {
		seq, err := s.agents.runs.LastSeq(ctx, "run1")
		return err == nil && uint64(seq) > held+5
	})
	if now := last(); now != held {
		t.Fatalf("recorded up to %d on a full disk, had %d", now, held)
	}
	r, err = s.agents.launch(ctx, call)
	ok(t, r, err)
	_, err = s.agents.launch(ctx, launchCall(t, "op-2", "run2", work, "hi"))
	refused(t, err, remote.CodeStorage, remote.NotApplied)
	// Another request under the first one's ID does not get its reply, nor is it
	// said to have had no effect.
	_, err = s.agents.launch(ctx, launchCall(t, "op-1", "run1", work, "other"))
	refused(t, err, remote.CodeOperationReused, remote.Unknown)
	if _, err := s.agents.runs.Run(ctx, "run2"); !errors.Is(err, runs.ErrNotFound) {
		t.Fatalf("a refused launch left a run: %v", err)
	}
	full.Store(false)
	eventually(t, "the whole turn", func() bool { return last() == 84 })
	if st := s.storage(ctx); st.State != remote.StorageOK {
		t.Errorf("storage %+v", st)
	}
	var got []string
	for cursor := ""; ; {
		b, err := j.Read(ctx, refOf("run1"), cursor, remote.Limits{MaxFrame: remote.MaxFrameLimit, MaxBatch: 256})
		if err != nil {
			t.Fatal(err)
		}
		if len(b.Events) == 0 {
			break
		}
		cursor = b.Cursor
		for _, ev := range b.Events {
			var p struct{ Delta string }
			json.Unmarshal(ev.Payload, &p)
			if p.Delta != "" {
				got = append(got, p.Delta)
			}
		}
	}
	for i, d := range got {
		if d != fmt.Sprintf("tick %d\n", i+1) {
			t.Fatalf("delta %d is %q", i+1, d)
		}
	}
	if len(got) != 80 {
		t.Fatalf("%d deltas", len(got))
	}
	r, err = s.agents.stopRun(ctx, stopCall("op-3", "run1"))
	ok(t, r, err)
}

// TestRelayStaysForItsRuns checks that a supervisor nobody is attached to does
// not exit while an agent runs, even one that lost its pane, and does once the
// agent has exited and its record is complete.
func TestRelayStaysForItsRuns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l, work := agentLayout(t)
	opts := Options{Layout: l, Idle: 200 * time.Millisecond, Logf: t.Logf, Adapters: relayfixture.Adapters(l.Runs)}
	s, err := Start(opts)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.agents.launch(ctx, launchCall(t, "op-1", "run1", work, "fixture:stay fixture:count=60 fixture:every=50ms"))
	ok(t, r, err)
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	j, err := s.Journal()
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "some events", func() bool {
		st, err := j.Stream(ctx, refOf("run1"))
		return err == nil && st.LastSeq > 3
	})
	if err := exec.Command("tmux", "-S", l.TmuxSocket, "kill-server").Run(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		t.Fatal("exited while the agent ran without its pane")
	case <-time.After(time.Second):
	}
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("did not exit after the agent")
	}
	if j, err = journal.Open(ctx, l.Journal, journal.Options{}); err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if st, err := j.Stream(ctx, refOf("run1")); err != nil || !st.Sealed || st.LastSeq != 64 {
		t.Fatalf("stream %+v, %v", st, err)
	}
}

// TestLaunchBeforeTheRunStoreOpens finds something in the way of the run store.
// The relay cannot say which runs it has, and says that, not that it has none.
func TestLaunchBeforeTheRunStoreOpens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l, work := agentLayout(t)
	if err := l.Prepare(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Runs, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s, _ := agentRelay(t, l, Options{})
	if list, err := s.agents.statuses(ctx); err == nil {
		t.Fatalf("status %v", list)
	}
	call := launchCall(t, "op-1", "run1", work, "hi")
	_, err := s.agents.launch(ctx, call)
	refused(t, err, remote.CodeStorage, remote.NotApplied)
	bad := call
	bad.Args = json.RawMessage(`{}`)
	_, err = s.agents.launch(ctx, bad)
	refused(t, err, remote.CodeInvalidArgs, remote.NotApplied)
	if err := os.Remove(l.Runs); err != nil {
		t.Fatal(err)
	}
	r, err := s.agents.launch(ctx, call)
	ok(t, r, err)
	r, err = s.agents.stopRun(ctx, stopCall("op-2", "run1"))
	ok(t, r, err)
}

// TestOversizedEventIsReplaced checks that an event no frame can carry does not
// hold up the ones after it, and is not left out silently.
func TestOversizedEventIsReplaced(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	j, err := journal.Open(ctx, filepath.Join(t.TempDir(), "journal.db"), journal.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	ref := refOf("run1")
	if err := j.Create(ctx, ref); err != nil {
		t.Fatal(err)
	}
	big := `{"text":"` + strings.Repeat("x", remote.MaxFrameLimit) + `"}`
	events := []runs.Event{{Seq: 1, Kind: "notice", Payload: json.RawMessage(`{"text":"a"}`)},
		{Seq: 2, Kind: "message", Payload: json.RawMessage(big)}, {Seq: 3, Kind: "notice", Payload: json.RawMessage(`{"text":"b"}`)}}
	if err := record(ctx, j, ref, events); err != nil {
		t.Fatal(err)
	}
	b, err := j.Read(ctx, ref, "", remote.Limits{MaxFrame: remote.MaxFrameLimit, MaxBatch: 10})
	if err != nil || len(b.Events) != 3 || b.Events[1].Kind != "notice" || !strings.Contains(string(b.Events[1].Payload), "could not carry over") ||
		string(b.Events[2].Payload) != `{"text":"b"}` {
		t.Fatalf("%d events, %v", len(b.Events), err)
	}
}

// gated is the scripted runtime with launches that wait before their process is
// started, once armed.
type gated struct {
	launch.Adapter
	armed       atomic.Bool
	begun, goOn chan struct{}
}

func (g *gated) Command(ctx context.Context, s launch.Start) (runs.Command, error) {
	if g.armed.CompareAndSwap(true, false) {
		g.begun <- struct{}{}
		<-g.goOn
	}
	return g.Adapter.Command(ctx, s)
}

// TestHandoverAndLaunches has launches overlap a handover in every order. Either
// the launch is performed and the relay stays, or the relay leaves and the
// launch had no effect.
func TestHandoverAndLaunches(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	l, work := agentLayout(t)
	g := &gated{Adapter: relayfixture.Adapters(l.Runs)["fixture"], begun: make(chan struct{}), goOn: make(chan struct{})}
	var hook atomic.Pointer[func()]
	s, done := running(t, Options{Layout: l, Logf: t.Logf, Adapters: map[string]launch.Adapter{"fixture": g},
		LiveWork: func() bool {
			live := TmuxLive(l.TmuxSocket)
			if f := hook.Swap(nil); f != nil {
				(*f)()
			}
			return live
		}})
	t.Cleanup(func() { close(g.goOn) }) // or a failed test would wait for the launch
	conn := controller(t, l)
	for _, c := range []string{remote.CapabilityRuns, remote.CapabilityHandover} {
		if !conn.Peer().Has(c) {
			t.Fatalf("%s is not advertised", c)
		}
	}
	type answer struct {
		remote.Reply
		err error
	}
	start := func(call remote.Call) <-chan answer {
		ch := make(chan answer, 1)
		go func() { r, err := conn.Call(ctx, call); ch <- answer{r, err} }()
		return ch
	}
	handover := func() error {
		_, err := conn.Call(ctx, remote.Call{Op: remote.OpHandover})
		return err
	}
	end := func(run string) {
		t.Helper()
		r, err := conn.Call(ctx, stopCall("stop-"+run, run))
		ok(t, r, err)
		eventually(t, "the tmux server to end", func() bool { return !TmuxLive(l.TmuxSocket) && !s.agents.busy() })
	}

	// The launch is being performed when the handover is asked for.
	g.armed.Store(true)
	first := launchCall(t, "op-1", "run1", work, "hi")
	launched := start(first)
	<-g.begun
	refused(t, handover(), remote.CodeBusy, remote.NotApplied)
	g.goOn <- struct{}{}
	a := <-launched
	ok(t, a.Reply, a.err)
	refused(t, handover(), remote.CodeBusy, remote.NotApplied) // it runs now
	end("run1")

	// The launch begins after the relay has looked for work and found none.
	g.armed.Store(true)
	hook.Store(new(func() {
		launched = start(launchCall(t, "op-2", "run2", work, "hi"))
		<-g.begun
	}))
	refused(t, handover(), remote.CodeBusy, remote.NotApplied)
	g.goOn <- struct{}{}
	a = <-launched
	ok(t, a.Reply, a.err)
	end("run2")

	// The launch comes after the handover was granted.
	if err := handover(); err != nil {
		t.Fatal(err)
	}
	late := launchCall(t, "op-3", "run3", work, "hi")
	a = <-start(late)
	refused(t, a.err, remote.CodeBusy, remote.NotApplied)
	a = <-start(stopCall("op-4", "run2"))
	refused(t, a.err, remote.CodeBusy, remote.NotApplied)
	// One repeated is not said to have had no effect.
	a = <-start(first)
	if st := ok(t, a.Reply, a.err); st.Operation != "op-1" {
		t.Fatalf("the repeated launch: %+v", st)
	}
	conn.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("did not exit")
	}

	// The successor has the runs and the record, and takes the late launch.
	next, _ := agentRelay(t, l, Options{})
	list, err := next.agents.statuses(ctx)
	if err != nil || len(list) != 2 || list[0].State != remote.RunEnded || list[1].State != remote.RunEnded {
		t.Fatalf("runs %+v, %v", list, err)
	}
	r, err := next.agents.launch(ctx, late)
	ok(t, r, err)
	r, err = next.agents.stopRun(ctx, stopCall("op-5", "run3"))
	ok(t, r, err)
}

// TestNoHandoverWithoutTheRunStore has a relay that cannot tell which runs it
// has. It does not take that for none.
func TestNoHandoverWithoutTheRunStore(t *testing.T) {
	t.Parallel()
	l, _ := agentLayout(t)
	if err := l.Prepare(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Runs, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	agentRelay(t, l, Options{})
	conn := controller(t, l)
	_, err := conn.Call(context.Background(), remote.Call{Op: remote.OpHandover})
	refused(t, err, remote.CodeBusy, remote.NotApplied)
}
