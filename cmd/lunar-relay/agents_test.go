package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/relay"
	"github.com/apogeedev/lunar/internal/relayfixture"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/runsync"
)

// machine is a disposable home directory with a relay that runs the scripted
// runtime, and a controller's local run store.
type machine struct {
	t     *testing.T
	home  string
	work  string // a working directory in it, by its canonical path
	id    remote.Identity
	l     relay.Layout
	local *runs.Manager
	env   []string // of its relay
	// trusted is the trust that runs are reserved under.
	trusted string
}

func newMachine(t *testing.T) *machine {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	home := tempHome(t)
	// Runs after the supervisors and tmux servers have been stopped.
	t.Cleanup(func() {
		deadline := time.Now().Add(5 * time.Second)
		for len(workers(t, home)) > 0 && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		for _, pid := range workers(t, home) {
			t.Errorf("agent %d was left running", pid)
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	real, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, home: home, work: filepath.Join(real, "work"), id: profileP, l: relayOf(t, profileP, home),
		env: []string{"LUNAR_RELAY_TEST_AGENTS=1"}}
	if err := os.Mkdir(m.work, 0o755); err != nil {
		t.Fatal(err)
	}
	m.local = localStore(t)
	t.Cleanup(func() { logOnFailure(t, m.l) })
	return m
}

// logOnFailure shows what the relay of l logged, if the test failed.
func logOnFailure(t *testing.T, l relay.Layout) {
	if data, err := os.ReadFile(l.Log); err == nil && t.Failed() {
		t.Logf("relay log:\n%s", data)
	}
}

// profile is the same machine as another profile sees it.
func (m *machine) profile(id remote.Identity) *machine {
	other := *m
	other.id, other.l, other.local = id, relayOf(m.t, id, m.home), localStore(m.t)
	return &other
}

func localStore(t *testing.T) *runs.Manager {
	t.Helper()
	local, err := runs.Open(context.Background(), t.TempDir(), runs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { local.Close() })
	return local
}

// workers are the scripted agents whose record is under dir.
func workers(t *testing.T, dir string) []int {
	t.Helper()
	out, err := exec.Command("ps", "-axww", "-o", "pid=,stat=,args=").Output()
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		// The agent itself, not the tmux client or server that names it.
		if len(f) < 5 || f[1][0] == 'Z' || f[3] != relayfixture.AgentArg || !strings.HasPrefix(f[4], dir+"/") {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil {
			t.Fatal(err)
		}
		pids = append(pids, pid)
	}
	return pids
}

// link is a controller's connection through an attach process.
type link struct {
	*remote.Conn
	m  *machine
	at *attached
}

func (m *machine) connect() *link {
	m.t.Helper()
	at := attach1(m.t, m.home, m.id, "", longIdle, m.env...)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := remote.Dial(ctx, at, remote.Config{Identity: m.id, Limits: runsync.Limits})
	if err != nil {
		m.t.Fatalf("dial: %v (attach: %s)", err, at.stderr)
	}
	return &link{c, m, at}
}

// cut ends the attach process at once, as a lost SSH connection does.
func (l *link) cut() {
	l.at.cmd.Process.Kill()
	l.at.cmd.Wait()
	<-l.Done()
}

func (l *link) call(op, operation string, ref *remote.RunRef, args any) (remote.Reply, error) {
	l.m.t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		l.m.t.Fatal(err)
	}
	if args == nil {
		raw = nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return l.Call(ctx, remote.Call{Op: op, Operation: operation, Run: ref, Args: raw})
}

func decode(t *testing.T, r remote.Reply, err error) remote.RunStatus {
	t.Helper()
	var st remote.RunStatus
	if err != nil || r.Pending {
		t.Fatalf("reply %+v, %v", r, err)
	}
	if err := json.Unmarshal(r.Result, &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// of returns the relay's status of a run, or nil.
func (l *link) of(run string) *remote.RunStatus {
	l.m.t.Helper()
	for _, st := range status(l.m.t, l.Conn).Runs {
		if st.Run.Run == run {
			return &st
		}
	}
	return nil
}

func (l *link) waitRun(run, what string, ok func(remote.RunStatus) bool) remote.RunStatus {
	l.m.t.Helper()
	var st *remote.RunStatus
	deadline := time.Now().Add(30 * time.Second)
	for {
		if st = l.of(run); st != nil && ok(*st) {
			return *st
		}
		if time.Now().After(deadline) {
			l.m.t.Fatalf("timed out waiting for %s; status %+v", what, st)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// isEnded waits for the last events too.
func isEnded(st remote.RunStatus) bool { return st.State == remote.RunEnded && st.Complete }

// reserve holds a card for a run in the local store.
func (m *machine) reserve(card string) runs.Run {
	m.t.Helper()
	run, err := m.local.ReserveRemote(context.Background(), runs.Spec{CardID: card, Runtime: "fixture", Mode: "auto"},
		runs.RemoteTarget{Installation: m.id.Installation, Machine: m.id.Machine, Identity: "lab", Target: "t1", Label: "lab", Cwd: m.work, Trust: m.trusted}, "k", nil)
	if err != nil {
		m.t.Fatal(err)
	}
	return run
}

func argsOf(run runs.Run, prompt string) remote.LaunchArgs {
	args := run.LaunchArgs()
	args.System, args.Prompt = "You were started from Lunar.", prompt
	return args
}

func (l *link) launch(run runs.Run, args remote.LaunchArgs) (remote.Reply, error) {
	l.m.t.Helper()
	ref := run.Remote.Ref(run.ID)
	return l.call(remote.OpLaunch, run.Remote.Operation, &ref, args)
}

func (l *link) stop(run runs.Run, operation string) (remote.Reply, error) {
	l.m.t.Helper()
	ref := run.Remote.Ref(run.ID)
	return l.call(remote.OpStop, operation, &ref, nil)
}

// fork checks and starts a native continuation against the production relay.
func (l *link) fork(parent runs.Run, ended remote.RunStatus) runs.Run {
	t := l.m.t
	t.Helper()
	ctx := t.Context()
	if _, err := l.m.local.ObserveRemote(ctx, parent.ID, l.Peer().Instance, ended); err != nil {
		t.Fatal(err)
	}
	source := remote.ContinuationSource{Run: ended.Run, Session: ended.RuntimeSession, Operation: ended.Operation}
	check := remote.ContinuationArgs{Source: source, Cwd: parent.Remote.Cwd, Runtime: parent.Runtime, Start: string(runs.StartNative)}
	wrong := check
	wrong.Source.Session = "other-session"
	if _, err := l.call(remote.OpCheckContinuation, "", nil, wrong); err == nil {
		t.Fatal("accepted a different session")
	}
	if _, err := l.call(remote.OpCheckContinuation, "", nil, check); err != nil {
		t.Fatalf("original session is not forkable: %v", err)
	}
	args := parent.LaunchArgs()
	args.Start, args.Source = check.Start, &source
	args.System, args.Standing = "You were started from Lunar.", "You were started from Lunar."
	wire, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	child, err := l.m.local.ReserveRemote(ctx, parent.Spec, parent.Remote.RemoteTarget, "native-"+parent.ID,
		&runs.Kickstart{Opening: &runs.Opening{Mode: runs.StartNative, SourceID: parent.ID, SourceSession: source.Session},
			Input: runs.Input{Wire: string(wire)}})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		reply, err := l.launch(child, args)
		if err != nil || !reply.Pending && decode(t, reply, err).Run.Run != child.ID {
			t.Fatalf("fork launch: %+v, %v", reply, err)
		}
	}
	if child.Lineage == nil || child.Lineage.ParentID != parent.ID {
		t.Fatalf("fork ancestry: %+v", child)
	}
	if trust := l.waitRun(child.ID, "fork to reach trust or ready", func(st remote.RunStatus) bool {
		return st.Prompts.Trust.ID != "" || st.State == remote.RunReady
	}); trust.Prompts.Trust.ID != "" {
		ref := child.Remote.Ref(child.ID)
		reply, err := l.call(remote.OpTrust, "trust-"+child.ID, &ref, remote.TrustArgs{Request: trust.Prompts.Trust.ID, Decision: remote.DecisionTrust})
		decode(t, reply, err)
	}
	ready := l.waitRun(child.ID, "fork to bind its own session", func(st remote.RunStatus) bool { return st.State == remote.RunReady })
	if ready.RuntimeSession == "" || ready.RuntimeSession == source.Session || ready.Kickoff != "" || ready.LastSeq != 0 {
		t.Fatalf("fork should open an empty composer and a distinct session: %+v", ready)
	}
	if _, err := l.stop(child, remote.BoundStopOperation(child.Remote.Operation)); err != nil {
		t.Fatal(err)
	}
	sealed := l.waitRun(child.ID, "fork to end", isEnded)
	if _, err := l.m.local.ObserveRemote(ctx, child.ID, l.Peer().Instance, sealed); err != nil {
		t.Fatal(err)
	}
	return child
}

// sync stores the run's events locally from now on, until the connection ends.
func (l *link) sync(run runs.Run) {
	l.m.t.Helper()
	c := runsync.New(l.Conn, "lab", l.m.local)
	done := make(chan struct{})
	go func() { defer close(done); c.Run(context.Background()) }()
	// The store must outlive the syncing.
	l.m.t.Cleanup(func() { l.Close(); <-done })
	if err := c.Subscribe(context.Background(), run.ID); err != nil {
		l.m.t.Fatal(err)
	}
}

// transcript is a run's local history: its message texts and statuses in order,
// with the number of deltas.
func (m *machine) transcript(run string) (lines []string, deltas int) {
	m.t.Helper()
	var after int64
	for {
		events, err := m.local.Events(context.Background(), run, runs.Page{After: &after})
		if err != nil {
			m.t.Fatal(err)
		}
		if len(events) == 0 {
			return lines, deltas
		}
		for _, ev := range events {
			after = ev.Seq
			var p struct{ Role, Text, Delta, State string }
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				m.t.Fatal(err)
			}
			switch {
			case p.Delta != "":
				deltas++
				lines = append(lines, "delta "+strings.TrimSpace(p.Delta))
			case p.State != "":
				lines = append(lines, p.State)
			default:
				lines = append(lines, p.Role+" "+p.Text)
			}
		}
	}
}

// expected is the transcript of one uninterrupted turn of n deltas.
func expected(prompt string, n int) []string {
	lines := []string{"user " + prompt, "working"}
	var text strings.Builder
	for i := 1; i <= n; i++ {
		lines = append(lines, fmt.Sprintf("delta tick %d", i))
		fmt.Fprintf(&text, "tick %d\n", i)
	}
	return append(lines, "assistant "+text.String(), "idle")
}

func (m *machine) waitTranscript(run string, want []string) {
	m.t.Helper()
	var got []string
	deadline := time.Now().Add(30 * time.Second)
	for !slices.Equal(got, want) {
		if got, _ = m.transcript(run); time.Now().After(deadline) {
			m.t.Fatalf("transcript %q, want %q", got, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (m *machine) waitDeltas(run string, n int) {
	m.t.Helper()
	waitFor(m.t, fmt.Sprintf("%d deltas", n), 30*time.Second, func() bool { _, got := m.transcript(run); return got >= n })
}

func wantFailure(t *testing.T, r remote.Reply, err error, code string, outcome remote.Outcome) {
	t.Helper()
	var e *remote.Error
	if !errors.As(err, &e) || e.Code != code || e.Outcome != outcome {
		t.Fatalf("reply %+v, %v; want %s (%s)", r, err, code, outcome)
	}
}

// TestRunOutlivesItsConnection starts an agent, loses the connection while it
// generates, reconnects and ends it. Every command is also repeated: nothing is
// started or ended twice, and each repeat gets the first outcome.
func TestRunOutlivesItsConnection(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	const n = 60
	prompt := fmt.Sprintf("hello\nfixture:count=%d fixture:every=50ms", n)
	run := m.reserve("card1")
	args := argsOf(run, prompt)

	first := m.connect()
	if !first.Peer().Has(remote.CapabilityRuns) {
		t.Fatal("the relay does not announce that it runs agents")
	}
	reply, err := first.launch(run, args)
	st := decode(t, reply, err)
	if st.Run != run.Remote.Ref(run.ID) || st.Operation != run.Remote.Operation || st.State != remote.RunStarting {
		t.Fatalf("launched %+v", st)
	}
	if _, err := m.local.ObserveRemote(context.Background(), run.ID, first.Peer().Instance, st); err != nil {
		t.Fatal(err)
	}
	first.sync(run)
	m.waitDeltas(run.ID, 5)
	pids := workers(t, m.home)
	if len(pids) != 1 {
		t.Fatalf("workers %v", pids)
	}
	if out, err := exec.Command("tmux", "-S", m.l.TmuxSocket, "list-panes", "-a", "-F", "#{pane_current_path}").Output(); err != nil ||
		strings.TrimSpace(string(out)) != m.work {
		t.Fatalf("panes run in %q, %v; want %s", out, err, m.work)
	}
	first.cut()
	_, before := m.transcript(run.ID)
	if before >= n {
		t.Fatal("the turn was over before the connection was cut")
	}
	// The whole turn ends while nobody is connected.
	time.Sleep(4 * time.Second)
	if _, now := m.transcript(run.ID); now >= n {
		t.Fatalf("%d deltas arrived without a connection", now)
	}

	second := m.connect()
	if second.Peer().Instance != first.Peer().Instance {
		t.Fatal("the supervisor was replaced")
	}
	st = second.waitRun(run.ID, "a ready run", func(st remote.RunStatus) bool { return st.State == remote.RunReady })
	if st.LastSeq != uint64(n+4) || st.Kickoff != string(runs.Delivered) || st.RuntimeSession != "fixture-"+run.ID || st.Disconnected || st.Complete {
		t.Fatalf("status %+v", st)
	}
	second.sync(run)
	m.waitTranscript(run.ID, expected(prompt, n))

	// The launch again, as after a lost reply.
	reply, err = second.launch(run, args)
	if again := decode(t, reply, err); again.State != remote.RunStarting || again.Operation != run.Remote.Operation {
		t.Fatalf("repeated launch: %+v", again)
	}
	reply, err = second.call(remote.OpOperation, "", nil, remote.OperationArgs{Operation: run.Remote.Operation})
	decode(t, reply, err)
	// The same operation with another permission mode, and another operation for
	// the same run. Arguments that are not valid are no exception: a refusal as
	// not applied would say that nothing runs.
	ref := run.Remote.Ref(run.ID)
	unchanged := func(operation string, want json.RawMessage) {
		t.Helper()
		r, err := second.call(remote.OpOperation, "", nil, remote.OperationArgs{Operation: operation})
		if decode(t, r, err); string(r.Result) != string(want) {
			t.Fatalf("operation %s answers %s, want %s", operation, r.Result, want)
		}
	}
	launched := reply.Result
	for _, change := range []func(*remote.LaunchArgs){
		func(a *remote.LaunchArgs) { a.Mode = "yolo" },
		func(a *remote.LaunchArgs) { a.Mode = "" },
		func(a *remote.LaunchArgs) { a.Start = "native" },
		func(a *remote.LaunchArgs) { a.Options = json.RawMessage(`{"x":1}`) },
		func(a *remote.LaunchArgs) { a.Model = "a\nb" },
	} {
		changed := args
		change(&changed)
		reply, err = second.launch(run, changed)
		wantFailure(t, reply, err, remote.CodeOperationReused, remote.Unknown)
		unchanged(run.Remote.Operation, launched)
	}
	next := remote.RunRef{Run: ref.Run, Generation: 2}
	reply, err = second.call(remote.OpLaunch, run.Remote.Operation, &next, args)
	wantFailure(t, reply, err, remote.CodeOperationReused, remote.Unknown)
	unchanged(run.Remote.Operation, launched)
	reply, err = second.call(remote.OpLaunch, "launch-other", &ref, args)
	wantFailure(t, reply, err, remote.CodeRunExists, remote.Failed)
	if now := workers(t, m.home); !slices.Equal(now, pids) {
		t.Fatalf("workers %v, want %v", now, pids)
	}

	// End it, twice, with a session of somebody else's in the same tmux server.
	if err := tmuxCmd(t, m.l.TmuxSocket, "new-session", "-d", "-s", "other", "sleep 300"); err != nil {
		t.Fatal(err)
	}
	for _, operation := range []string{"stop-1", "stop-1", "stop-2"} {
		reply, err = second.stop(run, operation)
		if st = decode(t, reply, err); st.State != remote.RunEnded || st.EndReason != string(runs.Stopped) || !st.Complete {
			t.Fatalf("%s: %+v", operation, st)
		}
	}
	// A stop of another generation, under a used ID and under a new one.
	stopped := reply.Result
	reply, err = second.call(remote.OpStop, "stop-2", &next, nil)
	wantFailure(t, reply, err, remote.CodeOperationReused, remote.Unknown)
	unchanged("stop-2", stopped)
	reply, err = second.call(remote.OpStop, "stop-g2", &next, nil)
	wantFailure(t, reply, err, remote.CodeInvalidArgs, remote.NotApplied)
	if left := workers(t, m.home); len(left) != 0 {
		t.Fatalf("workers %v after the end", left)
	}
	if err := tmuxCmd(t, m.l.TmuxSocket, "has-session", "-t", "=other"); err != nil {
		t.Fatalf("another session was ended: %v", err)
	}
	if ended, err := m.local.ObserveRemote(context.Background(), run.ID, second.Peer().Instance, st); err != nil ||
		ended.State != runs.Ended || ended.EndReason != runs.Stopped {
		t.Fatalf("local run %+v, %v", ended, err)
	}
	m.waitTranscript(run.ID, expected(prompt, n))
	reply, err = second.call(remote.OpStop, "stop-3", &remote.RunRef{Run: "nosuchrun", Generation: 1}, nil)
	wantFailure(t, reply, err, remote.CodeNotFound, remote.NotApplied)
	// No copy of the board is kept on the machine: the one file by its name is the
	// run's, which is there to be no database.
	decoy := filepath.Join(m.l.Bdd, run.ID, "none", ".bdd")
	if data, err := os.ReadFile(filepath.Join(decoy, "bdd.sqlite")); err != nil || !strings.HasPrefix(string(data), "The board of this session is on another computer.") {
		t.Errorf("decoy %q, %v", data, err)
	}
	filepath.WalkDir(m.home, func(path string, _ os.DirEntry, _ error) error {
		if path == decoy {
			return filepath.SkipDir
		}
		if strings.Contains(filepath.Base(path), ".bdd") || filepath.Base(path) == "board" {
			t.Errorf("found %s", path)
		}
		return nil
	})
}

// TestSupervisorRestartKeepsTheRun kills the supervisor while the agent
// generates. The next one goes on with the same process and its record, and
// tells that the agent exits by itself.
func TestSupervisorRestartKeepsTheRun(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	const n = 100
	prompt := fmt.Sprintf("fixture:count=%d fixture:every=50ms fixture:exit=7", n)
	run := m.reserve("card1")
	c := m.connect()
	reply, err := c.launch(run, argsOf(run, prompt))
	decode(t, reply, err)
	c.sync(run)
	m.waitDeltas(run.ID, 5)
	pids := workers(t, m.home)
	syscall.Kill(supervisorPID(t, m.l), syscall.SIGKILL)
	waitFor(t, "lock released", 10*time.Second, func() bool { return !lockHeld(t, m.l) })
	<-c.Done()

	next := m.connect()
	if next.Peer().Instance == c.Peer().Instance {
		t.Fatal("the same instance")
	}
	st := next.of(run.ID)
	if st == nil || st.State != remote.RunReady || st.Disconnected {
		t.Fatalf("status after a restart: %+v", st)
	}
	if now := workers(t, m.home); len(pids) != 1 || !slices.Equal(now, pids) {
		t.Fatalf("workers %v, want %v", now, pids)
	}
	next.sync(run)
	last := next.waitRun(run.ID, "the exit", isEnded)
	if last.EndReason != string(runs.Exited) {
		t.Fatalf("status %+v", last)
	}
	m.waitTranscript(run.ID, expected(prompt, n))
}

func TestBoundStopOnlyEndsItsLaunch(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	run := m.reserve("card")
	c := m.connect()
	reply, err := c.launch(run, argsOf(run, "fixture:stay fixture:count=100000 fixture:every=20ms"))
	decode(t, reply, err)
	c.waitRun(run.ID, "live process", func(st remote.RunStatus) bool { return st.LastSeq > 5 })

	// The run ID and generation are right, but belong to a different launch.
	stop := remote.BoundStopOperation("launch-superseded")
	reply, err = c.stop(run, stop)
	if err != nil || !reply.Pending {
		t.Fatalf("stop acknowledgement: %+v, %v", reply, err)
	}
	waitFor(t, "refusal of the old stop", 5*time.Second, func() bool {
		reply, err := c.call(remote.OpOperation, "", nil, remote.OperationArgs{Operation: stop})
		if err == nil && reply.Pending {
			return false
		}
		wantFailure(t, reply, err, remote.CodeNotFound, remote.NotApplied)
		return true
	})
	if len(workers(t, m.home)) != 1 {
		t.Fatal("the wrong launch was stopped")
	}

	reply, err = c.stop(run, remote.BoundStopOperation(run.Remote.Operation))
	if err != nil || !reply.Pending {
		t.Fatalf("bound stop acknowledgement: %+v, %v", reply, err)
	}
	c.waitRun(run.ID, "graceful end", isEnded)
}

// TestRebootEndsTheRun takes away the supervisor, the tmux server and the agent
// at once. The next supervisor says that the run ended, keeps what it had
// recorded, and starts nothing.
func TestRebootEndsTheRun(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	run := m.reserve("card1")
	args := argsOf(run, "fixture:count=100000 fixture:every=20ms")
	c := m.connect()
	reply, err := c.launch(run, args)
	decode(t, reply, err)
	recorded := c.waitRun(run.ID, "some events", func(st remote.RunStatus) bool { return st.LastSeq > 10 })
	out, err := exec.Command("tmux", "-S", m.l.TmuxSocket, "display-message", "-p", "#{pid}").Output()
	if err != nil {
		t.Fatal(err)
	}
	server, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	for _, pid := range append(workers(t, m.home), server, supervisorPID(t, m.l)) {
		syscall.Kill(pid, syscall.SIGKILL)
	}
	waitFor(t, "lock released", 10*time.Second, func() bool { return !lockHeld(t, m.l) })
	waitFor(t, "the agent's end", 10*time.Second, func() bool { return len(workers(t, m.home)) == 0 })

	next := m.connect()
	st := next.waitRun(run.ID, "the end", isEnded)
	if st.EndReason != string(runs.Exited) || st.LastSeq < recorded.LastSeq {
		t.Fatalf("status %+v, had %+v", st, recorded)
	}
	stop := remote.BoundStopOperation(run.Remote.Operation)
	if reply, err := next.stop(run, stop); err != nil || !reply.Pending {
		t.Fatalf("stop after reboot: %+v, %v", reply, err)
	}
	waitFor(t, "stop reconciled after reboot", 5*time.Second, func() bool {
		reply, err := next.call(remote.OpOperation, "", nil, remote.OperationArgs{Operation: stop})
		if err == nil && reply.Pending {
			return false
		}
		return isEnded(decode(t, reply, err))
	})

	// The controller asks again for the launch it never heard about.
	reply, err = next.launch(run, args)
	decode(t, reply, err)
	next.sync(run)
	waitFor(t, "the recorded events", 10*time.Second, func() bool {
		seq, err := m.local.LastSeq(context.Background(), run.ID)
		return err == nil && uint64(seq) >= st.LastSeq
	})
	if left := workers(t, m.home); len(left) != 0 {
		t.Fatalf("workers %v after a reboot", left)
	}
	if err := tmuxCmd(t, m.l.TmuxSocket, "list-sessions"); err == nil {
		t.Fatal("a tmux server was started after the reboot")
	}
}

// TestPaneLossIsNotExit closes the pane of an agent that goes on without it. The
// run is disconnected, not ended, and its events still count, until its process
// is gone: by itself, or by a stop.
func TestPaneLossIsNotExit(t *testing.T) {
	t.Parallel()
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop=%v", stop), func(t *testing.T) {
			t.Parallel()
			m := newMachine(t)
			run := m.reserve("card1")
			c := m.connect()
			reply, err := c.launch(run, argsOf(run, "fixture:stay fixture:count=150 fixture:every=50ms"))
			decode(t, reply, err)
			c.waitRun(run.ID, "some events", func(st remote.RunStatus) bool { return st.LastSeq > 5 })
			if err := tmuxCmd(t, m.l.TmuxSocket, "kill-server"); err != nil {
				t.Fatal(err)
			}
			lost := c.waitRun(run.ID, "the lost pane", func(st remote.RunStatus) bool { return st.Disconnected })
			if lost.State != remote.RunReady || len(workers(t, m.home)) != 1 {
				t.Fatalf("status %+v, workers %v", lost, workers(t, m.home))
			}
			c.waitRun(run.ID, "events without a pane", func(st remote.RunStatus) bool { return st.LastSeq > lost.LastSeq })
			want := runs.Exited
			if stop {
				reply, err := c.stop(run, "stop-1")
				decode(t, reply, err)
				want = runs.Stopped
			}
			st := c.waitRun(run.ID, "the end", isEnded)
			if st.EndReason != string(want) || st.Disconnected || !stop && st.LastSeq != 154 {
				t.Fatalf("status %+v", st)
			}
			if left := workers(t, m.home); len(left) != 0 {
				t.Fatalf("workers %v", left)
			}
		})
	}
}

// TestLaunchRefusals asks for launches that cannot be, each of which starts
// nothing, neither there nor in the home directory.
func TestLaunchRefusals(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	c := m.connect()
	missing := filepath.Join(m.work, "missing")
	file := filepath.Join(m.work, "file")
	link := filepath.Join(m.work, "link")
	locked := filepath.Join(m.work, "locked")
	if err := errors.Join(os.WriteFile(file, nil, 0o600), os.Symlink(m.work, link), os.Mkdir(locked, 0o300)); err != nil {
		t.Fatal(err)
	}
	args := func(change func(*remote.LaunchArgs)) remote.LaunchArgs {
		a := remote.LaunchArgs{Cwd: m.work, Runtime: "fixture", Mode: "auto", Prompt: "hi"}
		change(&a)
		return a
	}
	cwd := func(dir string) remote.LaunchArgs { return args(func(a *remote.LaunchArgs) { a.Cwd = dir }) }
	cases := map[string]struct {
		args    remote.LaunchArgs
		code    string
		outcome remote.Outcome
	}{
		"missing directory":  {cwd(missing), remote.CodeInvalidDirectory, remote.NotApplied},
		"no directory":       {cwd(""), remote.CodeInvalidDirectory, remote.NotApplied},
		"relative directory": {cwd("."), remote.CodeInvalidDirectory, remote.NotApplied},
		"home":               {cwd("~"), remote.CodeInvalidDirectory, remote.NotApplied},
		"file":               {cwd(file), remote.CodeInvalidDirectory, remote.NotApplied},
		"symbolic link":      {cwd(link), remote.CodeInvalidDirectory, remote.NotApplied},
		"unknown runtime":    {args(func(a *remote.LaunchArgs) { a.Runtime = "vim" }), remote.CodeUnsupportedRuntime, remote.NotApplied},
		"no mode":            {args(func(a *remote.LaunchArgs) { a.Mode = "" }), remote.CodeInvalidArgs, remote.NotApplied},
		"other mode":         {args(func(a *remote.LaunchArgs) { a.Mode = "root" }), remote.CodeInvalidArgs, remote.NotApplied},
		"native start":       {args(func(a *remote.LaunchArgs) { a.Start = "native" }), remote.CodeInvalidArgs, remote.NotApplied},
		"options":            {args(func(a *remote.LaunchArgs) { a.Options = json.RawMessage(`{"x":1}`) }), remote.CodeInvalidArgs, remote.NotApplied},
		"blank prompt":       {args(func(a *remote.LaunchArgs) { a.Prompt = " " }), remote.CodeInvalidArgs, remote.NotApplied},
		"unsupported prompt": {args(func(a *remote.LaunchArgs) { a.Prompt = "<pasted_content" }), remote.CodeUnsupportedInput, remote.NotApplied},
		"failing start":      {args(func(a *remote.LaunchArgs) { a.Model = "fail" }), remote.CodeLaunchFailed, remote.Failed},
	}
	if os.Getuid() != 0 {
		cases["unreadable directory"] = struct {
			args    remote.LaunchArgs
			code    string
			outcome remote.Outcome
		}{cwd(locked), remote.CodeInvalidDirectory, remote.NotApplied}
	}
	i := 0
	for name, tc := range cases {
		i++
		run := fmt.Sprintf("run%d", i)
		reply, err := c.call(remote.OpLaunch, "op-"+run, &remote.RunRef{Run: run, Generation: 1}, tc.args)
		var e *remote.Error
		if !errors.As(err, &e) || e.Code != tc.code || e.Outcome != tc.outcome {
			t.Errorf("%s: %+v, %v; want %s (%s)", name, reply, err, tc.code, tc.outcome)
		}
		if st := c.of(run); (st != nil) != (tc.outcome == remote.Failed) || st != nil && st.EndReason != string(runs.SpawnFailed) {
			t.Errorf("%s: status %+v", name, st)
		}
	}
	reply, err := c.call(remote.OpLaunch, "op-g2", &remote.RunRef{Run: "g2", Generation: 2}, cwd(m.work))
	wantFailure(t, reply, err, remote.CodeInvalidArgs, remote.NotApplied)
	if left := workers(t, m.home); len(left) != 0 {
		t.Fatalf("workers %v", left)
	}

	// Refused without effect, the same launch works once the directory is there.
	run := m.reserve("card1")
	a := argsOf(run, "hi")
	a.Cwd = missing
	reply, err = c.launch(run, a)
	wantFailure(t, reply, err, remote.CodeInvalidDirectory, remote.NotApplied)
	if err := os.Mkdir(missing, 0o755); err != nil {
		t.Fatal(err)
	}
	reply, err = c.launch(run, a)
	decode(t, reply, err)
	reply, err = c.stop(run, "stop-1")
	decode(t, reply, err)
}

// TestProfilesRunApart runs the same run and operation IDs in two profiles'
// relays on one machine. Ending one leaves the other alone.
func TestProfilesRunApart(t *testing.T) {
	t.Parallel()
	p := newMachine(t)
	q := p.profile(profileQ)
	if p.l.TmuxSocket == q.l.TmuxSocket || p.l.Runs == q.l.Runs {
		t.Fatal("the profiles share a tmux server or a run store")
	}
	ref := remote.RunRef{Run: "samerun", Generation: 1}
	args := remote.LaunchArgs{Cwd: p.work, Runtime: "fixture", Mode: "yolo", Prompt: "fixture:count=100000"}
	cp, cq := p.connect(), q.connect()
	for _, c := range []*link{cp, cq} {
		reply, err := c.call(remote.OpLaunch, "same-op", &ref, args)
		decode(t, reply, err)
		c.waitRun(ref.Run, "events", func(st remote.RunStatus) bool { return st.LastSeq > 3 })
	}
	reply, err := cp.call(remote.OpStop, "same-stop", &ref, nil)
	decode(t, reply, err)
	if n := len(workers(t, p.l.Dir)); n != 0 {
		t.Fatalf("%d workers of P after its stop", n)
	}
	if n := len(workers(t, q.l.Dir)); n != 1 {
		t.Fatalf("%d workers of Q", n)
	}
	before := cq.of(ref.Run)
	if before.State != remote.RunReady {
		t.Fatalf("Q's run: %+v", before)
	}
	cq.waitRun(ref.Run, "more events", func(st remote.RunStatus) bool { return st.LastSeq > before.LastSeq })
	reply, err = cq.call(remote.OpStop, "same-stop", &ref, nil)
	decode(t, reply, err)
}

// TestProductionRelayRejectsFixture checks the ordinary relay never serves
// the scripted runtime.
func TestProductionRelayRejectsFixture(t *testing.T) {
	t.Parallel()
	m := &machine{t: t, home: tempHome(t), id: profileP}
	m.l = relayOf(t, profileP, m.home)
	c := m.connect()
	ref := remote.RunRef{Run: "run1", Generation: 1}
	reply, err := c.call(remote.OpLaunch, "op-1", &ref, remote.LaunchArgs{Cwd: m.home, Runtime: "fixture", Mode: "auto", Prompt: "hi"})
	wantFailure(t, reply, err, remote.CodeUnsupportedRuntime, remote.NotApplied)
	if out, err := exec.Command("go", "list", "-deps", ".").Output(); err != nil {
		t.Logf("dependencies not checked: %v", err)
	} else if strings.Contains(string(out), "relayfixture") {
		t.Error("the ordinary build links the scripted runtime")
	}
}

// TestFixtureBuild builds the disposable integration relay and runs an agent
// with it. Everything it writes is in its test root, and without a root of the
// right kind it does nothing.
func TestFixtureBuild(t *testing.T) {
	t.Parallel()
	m := newMachine(t) // the home that must stay as it is
	// A machine without Go is given the build.
	bin := os.Getenv("LUNAR_RELAY_FIXTURE_BIN")
	if bin == "" {
		if _, err := exec.LookPath("go"); err != nil {
			t.Skip("no Go toolchain")
		}
		bin = filepath.Join(t.TempDir(), "lunar-relay-fixture")
		if out, err := exec.Command("go", "build", "-tags", "fixture", "-o", bin, ".").CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	attach := func(root string) *exec.Cmd {
		cmd := exec.Command(bin, "attach", "--installation", profileP.Installation, "--machine", profileP.Machine)
		cmd.Env = append(os.Environ(), "HOME="+m.home, "LUNAR_RELAY_TEST_ROOT="+root)
		return cmd
	}
	for _, root := range []string{"", "/tmp", m.home + "/deeper", "/var/tmp/x", "/tmp/../etc"} {
		cmd := attach(root)
		if err := cmd.Run(); cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != exitRefused {
			t.Errorf("root %q: %v", root, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(m.home, ".local")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused relay wrote to the home directory: %v", err)
	}

	root := tempHome(t)
	l := relayOf(t, profileP, filepath.Join(root, "home"))
	t.Cleanup(func() { logOnFailure(t, l) })
	cmd := attach(root)
	at := &attached{cmd: cmd}
	var err error
	if at.stdin, err = cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if at.stdout, err = cmd.StdoutPipe(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	conn, err := dial(t, at, profileP)
	if err != nil {
		t.Fatal(err)
	}
	c := &link{conn, m, at}
	ref := remote.RunRef{Run: "run1", Generation: 1}
	reply, err := c.call(remote.OpLaunch, "op-1", &ref, remote.LaunchArgs{Cwd: m.work, Runtime: "claude", Mode: "auto", Prompt: "hi"})
	decode(t, reply, err)
	c.waitRun("run1", "the turn", func(st remote.RunStatus) bool { return st.LastSeq == 7 })
	if !lockHeld(t, l) || len(workers(t, root)) != 1 {
		t.Fatal("the relay does not run in its test root")
	}
	reply, err = c.call(remote.OpStop, "op-2", &ref, nil)
	decode(t, reply, err)
	if _, err := os.Lstat(filepath.Join(m.home, ".local")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the fixture relay wrote to the home directory: %v", err)
	}
	if left := workers(t, root); len(left) != 0 {
		t.Fatalf("workers %v", left)
	}
}
