package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/relay/journal"
	"github.com/apogeedev/lunar/internal/relayfixture"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

type replacementFixture struct {
	Layout Layout
	Key    remote.LiveHandoverKey
	Build  string
	Resume bool
	Fault  string
}

func runLiveReplacement(raw string) int {
	ready := os.NewFile(3, "ready")
	var fixture replacementFixture
	if err := json.Unmarshal([]byte(raw), &fixture); err != nil {
		ReportReady(ready, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	limit, cancel := context.WithTimeout(ctx, DefaultStartTimeout)
	defer cancel()
	opts := liveTestOptions(fixture.Layout)
	opts.Build = func() string { return fixture.Build }
	opts.Logf = func(message string, args ...any) { fmt.Fprintf(os.Stderr, message+"\n", args...) }
	opts.Adapters = relayfixture.Adapters(opts.Layout.Runs)
	if fixture.Build == fixture.Key.Target.Build {
		opts.Adapters["fixture"] = replacementAdapter{opts.Adapters["fixture"]}
	}
	if fixture.Fault == "reconcile" {
		opts.Adapters = map[string]launch.Adapter{"other": opts.Adapters["fixture"]}
	}
	opts.LiveHandover = &LiveHandoverOptions{
		VerifyRecovery: verifyFixtureRecovery,
		Verify: func(ctx context.Context, key remote.LiveHandoverKey) error {
			return verifyFixtureRecovery(ctx, key.Target, key.Format)
		},
	}
	var s *Supervisor
	var err error
	if fixture.Resume {
		s, err = ResumeLive(limit, opts, fixture.Key)
	} else {
		s, err = RecoverLive(limit, opts, fixture.Key, os.NewFile(4, "lock"))
	}
	if err == nil && fixture.Fault == "lost-ready" {
		ready.Close()
	} else {
		ReportReady(ready, err)
	}
	if err != nil || s.Run(ctx) != nil {
		return 1
	}
	return 0
}

// The replacement sets a model for new launches. Existing agents keep their
// original configuration and continue to use the same observation format.
type replacementAdapter struct{ launch.Adapter }

func (a replacementAdapter) Command(ctx context.Context, start launch.Start) (runs.Command, error) {
	start.Run.Model = "trust"
	return a.Adapter.Command(ctx, start)
}

func verifyFixtureRecovery(_ context.Context, artifact remote.RelayArtifact, format remote.LiveHandoverFormat) error {
	if artifact.Software != liveTestVersion || !artifact.Valid() || format != remote.LiveHandoverFormatV1 {
		return errors.New("unknown fixture artifact")
	}
	return nil
}

func TestLiveSupervisorReplacement(t *testing.T) {
	for _, fault := range []string{"success", "gap", "reconcile", "lost-ready"} {
		t.Run(fault, func(t *testing.T) { testLiveSupervisorReplacement(t, fault) })
	}
}

func testLiveSupervisorReplacement(t *testing.T, fault string) {
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	l, work := agentLayout(t)
	exe, err := os.Executable()
	must(t, err)
	childLog, err := os.CreateTemp(work, "replacement-log-")
	must(t, err)
	t.Cleanup(func() {
		childLog.Close()
		raw, _ := os.ReadFile(childLog.Name())
		if strings.Contains(string(raw), "WARNING: DATA RACE") {
			t.Errorf("replacement race detector output: %s", raw)
		} else if t.Failed() && len(raw) != 0 {
			t.Logf("replacement log: %s", raw)
		}
	})
	gap, proceed := make(chan struct{}), make(chan struct{})
	targetStarted := make(chan error, 1)
	opts := liveTestOptions(l)
	opts.Logf, opts.Adapters = t.Logf, relayfixture.Adapters(l.Runs)
	spawn := func(ctx context.Context, key remote.LiveHandoverKey, build, fault string, lock *os.File) error {
		raw, err := json.Marshal(replacementFixture{Layout: l, Key: key, Build: build, Resume: lock == nil, Fault: fault})
		if err != nil {
			return err
		}
		p := Process{Path: exe, Args: []string{exe}, Log: childLog,
			Env: append(os.Environ(), "LUNAR_RELAY_TEST_REPLACEMENT="+string(raw))}
		if lock != nil {
			p.Files = []*os.File{lock}
		}
		return SpawnProcess(p)(ctx)
	}
	opts.LiveHandover = &LiveHandoverOptions{
		Verify: func(_ context.Context, key remote.LiveHandoverKey) error {
			if key.Target.Build != strings.Repeat("b", 64) {
				return errors.New("unverified fixture build")
			}
			return nil
		},
		StartTarget: func(runCtx context.Context, key remote.LiveHandoverKey, lock *os.File) error {
			close(gap)
			select {
			case <-proceed:
			case <-runCtx.Done():
				return runCtx.Err()
			}
			if err := spawn(runCtx, key, strings.Repeat("c", 64), "", lock); err == nil || !strings.Contains(err.Error(), "prepared target") {
				return fmt.Errorf("wrong-build startup gave %v", err)
			}
			var err error
			if fault == "gap" {
				err = errors.New("launcher disappeared before target startup")
			} else {
				err = spawn(runCtx, key, key.Target.Build, fault, lock)
			}
			targetStarted <- err
			return err
		},
	}
	// Tear down only the child whose PID was recorded under this test layout.
	t.Cleanup(func() {
		raw, _ := os.ReadFile(l.Lock)
		pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		if pid > 1 && pid != os.Getpid() {
			_ = syscall.Kill(pid, syscall.SIGTERM)
			eventually(t, "replacement released its lock", func() bool {
				lock, err := acquireLock(l.Lock, l.UID)
				if err != nil {
					return false
				}
				lock.release()
				return true
			})
		}
	})
	source, done := running(t, opts)
	attach := func(endpoint string, cfg remote.Config) *remote.Conn {
		t.Helper()
		socket, err := ConnectAttach(ctx, l, func(context.Context) error { return ErrLocked }, endpoint)
		must(t, err)
		cfg.Identity = l.Identity
		conn, err := remote.Dial(ctx, socket, cfg)
		must(t, err)
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	old := attach(replacementAuthSocket(t, work, "old"), remote.Config{Capabilities: []string{remote.CapabilityLiveHandover}})
	trigger, answer := filepath.Join(work, "board-trigger"), filepath.Join(work, "board-answer")
	exitTrigger := filepath.Join(work, "exit-trigger")
	script := filepath.Join(work, "board.sh")
	must(t, os.WriteFile(script, []byte(fmt.Sprintf("while [ ! -f %s ]; do sleep 0.1; done\n\"$LUNAR_BDD\" list >%s 2>&1\n", quoted(trigger), quoted(answer))), 0o700))
	for _, run := range []struct{ id, prompt string }{
		{"idle", "first turn fixture:sh=" + script},
		{"writing", "fixture:count=10000 fixture:every=20ms"},
		{"asking", "fixture:ask=permission"},
		{"exiting", "fixture:exit=0 fixture:exit-file=" + exitTrigger},
	} {
		reply, err := old.Call(ctx, launchCall(t, "launch-"+run.id, run.id, work, run.prompt))
		ok(t, reply, err)
	}
	status := func(c *remote.Conn) remote.Status {
		reply, err := c.Call(ctx, remote.Call{Op: remote.OpStatus})
		must(t, err)
		var st remote.Status
		must(t, json.Unmarshal(reply.Result, &st))
		return st
	}
	runStatus := func(c *remote.Conn, id string) remote.RunStatus {
		for _, r := range status(c).Runs {
			if r.Run.Run == id {
				return r
			}
		}
		t.Fatalf("missing run %s", id)
		return remote.RunStatus{}
	}
	checkForwarding := func(want string) {
		t.Helper()
		c, err := dialSupervisor(l.AgentSocket, l.UID)
		must(t, err)
		defer c.Close()
		must(t, c.SetReadDeadline(time.Now().Add(3*time.Second)))
		raw, err := io.ReadAll(c)
		must(t, err)
		if string(raw) != want {
			t.Fatalf("forwarded endpoint returned %q, wanted %q", raw, want)
		}
	}
	var request string
	eventually(t, "initial input, output, and open permission", func() bool {
		request = runStatus(old, "asking").Prompts.Request
		return request != "" && runStatus(old, "idle").AcceptsInput && runStatus(old, "writing").LastSeq > 5 &&
			runStatus(old, "exiting").Kickoff == string(runs.Delivered)
	})
	pane := func(id string) string {
		t.Helper()
		raw, err := exec.CommandContext(ctx, "tmux", "-S", l.TmuxSocket, "display-message", "-p", "-t",
			"=lunar-"+id+":", "#{pid}:#{session_id}:#{pane_id}:#{pane_pid}:#{pane_dead}").Output()
		must(t, err)
		return strings.TrimSpace(string(raw))
	}
	acceptedInput := inputCall("accepted-before-transfer", "idle", "before transfer")
	reply, err := old.Call(ctx, acceptedInput)
	taken(t, reply, err)
	eventually(t, "input accepted by the source is recorded", func() bool {
		st := runStatus(old, "idle")
		return st.Input != nil && st.Input.State == string(runs.Delivered) && st.AcceptsInput
	})
	checkForwarding("old")
	identities := map[string]string{"idle": pane("idle"), "writing": pane("writing"), "asking": pane("asking")}
	tokenPath := filepath.Join(l.Bdd, "idle", sessionFile)
	token, err := os.ReadFile(tokenPath)
	must(t, err)

	j, err := source.Journal()
	must(t, err)
	ref := refOf("writing")
	page, err := j.Read(ctx, ref, "", remote.Limits{MaxFrame: remote.MaxFrameLimit, MaxBatch: 256})
	must(t, err)
	must(t, j.Ack(ctx, ref, page.Cursor))
	ack := page.Events[len(page.Events)-1].Seq
	// An accepted stop with an unfinished outcome must recover from the
	// durable binding, including when that run exits of its own accord.
	stopExiting := stopCall("end-launch-exiting", "exiting")
	_, begun, err := j.Begin(ctx, stopExiting)
	must(t, err)
	if !begun {
		t.Fatal("could not record the pending operation")
	}
	migrate := fault == "success" || fault == "reconcile"
	if migrate {
		db := liveTestStore(t, filepath.Join(l.Runs, "db.sqlite"))
		_, err := db.ExecContext(ctx, "DROP INDEX runs_history")
		must(t, err)
	}
	attempt := liveTestArgs(source, 99, 20*time.Second)
	call := func(c *remote.Conn, args remote.LiveHandoverArgs) (remote.Reply, error) {
		raw, err := json.Marshal(args)
		must(t, err)
		return c.Call(ctx, remote.Call{Op: remote.OpLiveHandover, Args: raw})
	}
	reply, err = call(old, attempt)
	liveTestPhase(t, attempt, reply, err, remote.LiveHandoverPrepared)
	prepared, err := j.Handover(ctx, attempt.Key.Attempt)
	must(t, err)
	cut, err := j.Stream(ctx, ref)
	must(t, err)
	if cut.AckedSeq != ack || !strings.HasSuffix(pane("exiting"), ":0") {
		t.Fatalf("unexpected drain boundary: %+v", cut)
	}
	wrong := liveTestAction(attempt, remote.LiveHandoverRelease)
	wrong.Key.Attempt = strings.Repeat("f", 32)
	_, err = call(old, wrong)
	refused(t, err, remote.CodeHandoverStale, remote.NotApplied)
	if fault == "gap" {
		released := make(chan struct{})
		go func() {
			defer close(released)
			// The disconnected controller will never use this receipt.
			call(old, liveTestAction(attempt, remote.LiveHandoverRelease))
		}()
		eventually(t, "release committed before the old controller disappears", func() bool {
			source.mu.Lock()
			defer source.mu.Unlock()
			return source.released != nil
		})
		old.Close()
		<-released
	} else {
		reply, err = call(old, liveTestAction(attempt, remote.LiveHandoverRelease))
		liveTestPhase(t, attempt, reply, err, remote.LiveHandoverReleased)
		old.Close()
	}
	select {
	case <-gap:
	case <-ctx.Done():
		t.Fatal("source did not release its listeners and stores")
	}
	if _, err := Start(Options{Layout: l}); !errors.Is(err, ErrLocked) {
		t.Fatalf("competing startup during transfer: %v", err)
	}
	if _, err := InspectLiveRecovery(ctx, l); !errors.Is(err, ErrLocked) {
		t.Fatalf("recovery inspection while the source holds the lock: %v", err)
	}
	if err := Uninstall(ctx, l); !errors.Is(err, ErrUninstallBusy) {
		t.Fatalf("uninstall during transfer: %v", err)
	}
	for _, path := range []string{l.Socket, l.AttachSocket, l.AgentSocket} {
		if _, err := dialSupervisor(path, l.UID); !errors.Is(err, errNoSupervisor) {
			t.Fatalf("source still accepts connections at %s: %v", filepath.Base(path), err)
		}
	}
	outputLines := func() int {
		raw, err := os.ReadFile(filepath.Join(l.Runs, "fixture", "writing.jsonl"))
		must(t, err)
		return strings.Count(string(raw), "\n")
	}
	before := outputLines()
	must(t, os.WriteFile(exitTrigger, nil, 0o600))
	eventually(t, "runtime output and natural exit during the controller gap", func() bool {
		return outputLines() > before+20 && strings.HasSuffix(pane("exiting"), ":1")
	})
	close(proceed)
	checkStart := func(err error) {
		t.Helper()
		switch fault {
		case "gap":
			if err == nil || !strings.Contains(err.Error(), "launcher disappeared") {
				t.Fatalf("ownership gap fault: %v", err)
			}
		case "reconcile":
			if err == nil || !strings.Contains(err.Error(), "unsupported namespace or runtime") {
				t.Fatalf("target reconciliation fault: %v", err)
			}
		case "lost-ready":
			if err == nil || !strings.Contains(err.Error(), "did not report") {
				t.Fatalf("lost target readiness: %v", err)
			}
		default:
			must(t, err)
		}
	}
	select {
	case err := <-targetStarted:
		checkStart(err)
	case <-ctx.Done():
		t.Fatal("target did not report startup")
	}
	select {
	case err := <-done:
		checkStart(err)
	case <-ctx.Done():
		raw, _ := os.ReadFile(l.Lock)
		t.Fatalf("source did not relinquish its lock (recorded holder %s)", raw)
	}
	if fault == "reconcile" || fault == "gap" {
		record, err := InspectLiveRecovery(ctx, l)
		must(t, err)
		wantPhase, wantArtifact := remote.LiveHandoverReleased, attempt.Key.Target
		if fault == "reconcile" {
			wantPhase, wantArtifact = remote.LiveHandoverStartingTarget, attempt.Key.Source.Artifact
		}
		if record.Key != attempt.Key || record.Phase != wantPhase {
			t.Fatalf("unexpected failed attempt: %+v", record)
		}
		if migrate {
			current, err := liveState(ctx, l, true)
			must(t, err)
			if record.State == prepared.State || record.State != current {
				t.Fatalf("failed target did not record migrated state: %q -> %q, current %q", prepared.State, record.State, current)
			}
		}
		artifact, err := RecoveryArtifact(record)
		must(t, err)
		if artifact != wantArtifact {
			t.Fatalf("expected artifact %+v, got %+v", wantArtifact, artifact)
		}
		must(t, spawn(ctx, record.Key, artifact.Build, "", nil))
	}

	raw, err := os.ReadFile(l.Lock)
	must(t, err)
	if strings.TrimSpace(string(raw)) == strconv.Itoa(os.Getpid()) {
		t.Fatal("source still holds supervisor duties")
	}
	next := attach(replacementAuthSocket(t, work, "new"), remote.Config{
		Capabilities: []string{remote.CapabilityLiveHandover, remote.CapabilityBoard},
		Handler: remote.HandlerFunc(func(_ context.Context, call remote.Call) (remote.Reply, error) {
			if call.Op == remote.OpBoard {
				return marshalReply(remote.BoardResult{Stdout: []byte("board from replacement")})
			}
			return remote.Reply{}, remote.Errorf(remote.CodeUnsupportedOp, remote.NotApplied, "unexpected board call")
		}),
	})
	st, peer := status(next), next.Peer()
	checkForwarding("new")
	reply, err = call(next, liveTestAction(attempt, remote.LiveHandoverStatus))
	phase := remote.LiveHandoverRecovered
	if fault == "reconcile" {
		phase = remote.LiveHandoverRolledBack
	}
	liveTestPhase(t, attempt, reply, err, phase)
	var recovered remote.LiveHandoverResult
	must(t, json.Unmarshal(reply.Result, &recovered))
	current, err := liveState(ctx, l, true)
	must(t, err)
	if recovered.State != current || (recovered.State != prepared.State) != migrate {
		t.Fatalf("unexpected recorded state after %s: %q -> %q, current %q", phase, prepared.State, recovered.State, current)
	}
	holder := remote.LiveHandoverSupervisor{Identity: peer.Identity, Instance: st.Instance,
		Artifact: remote.RelayArtifact{Software: peer.Software, Build: st.Build}}
	if !peer.Has(remote.CapabilityLiveHandover) || peer.Instance != st.Instance || st.HandoverFormat != attempt.Key.Format ||
		!(recovered.ConfirmsRecovery(attempt.Key, holder) || recovered.ConfirmsRollback(attempt.Key, holder)) {
		t.Fatalf("replacement readiness: %+v, %+v", holder, recovered)
	}
	if st.LiveHandover == nil || st.LiveHandover.Key != attempt.Key || st.LiveHandover.Phase != phase {
		t.Fatalf("fresh controller could not discover the durable reservation: %+v", st.LiveHandover)
	}
	if _, err := InspectLiveRecovery(ctx, l); !errors.Is(err, ErrLocked) {
		t.Fatalf("inspection could not exclude the live holder: %v", err)
	}
	for range 2 {
		reply, err = call(next, liveTestAction(attempt, remote.LiveHandoverConfirm))
		liveTestPhase(t, attempt, reply, err, phase)
		must(t, json.Unmarshal(reply.Result, &recovered))
		if !recovered.Acknowledged {
			t.Fatal("recovery acknowledgement was not durable")
		}
	}
	if st := status(next); st.LiveHandover != nil {
		t.Fatalf("confirmation did not retire the reservation: %+v", st.LiveHandover)
	}
	if fault == "reconcile" {
		retry := attempt
		retry.Key.Attempt = strings.Repeat("d", 32)
		retry.Key.Source = holder
		deadline := time.Now().Add(10 * time.Second)
		retry.Deadline = &deadline
		_, err := call(next, retry)
		refused(t, err, remote.CodeHandoverRetry, remote.NotApplied)
		retry.RetryFailed = true
		reply, err := call(next, retry)
		liveTestPhase(t, retry, reply, err, remote.LiveHandoverPrepared)
		retry.RetryFailed = false
		reply, err = call(next, liveTestAction(retry, remote.LiveHandoverCancel))
		liveTestPhase(t, retry, reply, err, remote.LiveHandoverCancelled)
	}

	if _, err := Start(Options{Layout: l}); !errors.Is(err, ErrLocked) {
		t.Fatalf("second writer after readiness: %v", err)
	}
	for id, want := range identities {
		if got := pane(id); got != want {
			t.Fatalf("%s changed tmux identity: %s -> %s", id, want, got)
		}
	}
	afterToken, err := os.ReadFile(tokenPath)
	must(t, err)
	if string(afterToken) != string(token) || runStatus(next, "asking").Prompts.Request != request {
		t.Fatal("replacement changed the board token or open permission ID")
	}
	eventually(t, "the pending stop settles after the naturally exited worker is reaped", func() bool {
		reply, err := next.Call(ctx, stopExiting)
		must(t, err)
		if reply.Pending {
			return false
		}
		if st := ok(t, reply, nil); st.State != remote.RunEnded || st.EndReason != string(runs.Exited) {
			t.Fatalf("naturally exited run: %+v", st)
		}
		return true
	})
	args, err := json.Marshal(remote.SubscribeArgs{After: page.Cursor})
	must(t, err)
	_, err = next.Call(ctx, remote.Call{Op: remote.OpSubscribe, Run: &ref, Args: args})
	must(t, err)
	want := ack + 1
	for want <= cut.LastSeq+15 {
		select {
		case batch := <-next.Events():
			for _, event := range batch.Events {
				if batch.Run != ref || event.Seq != want {
					t.Fatalf("resumed event %d, wanted %d", event.Seq, want)
				}
				want++
			}
			must(t, next.Ack(remote.Ack{Run: ref, Cursor: batch.Cursor, Seq: want - 1}))
		case <-ctx.Done():
			t.Fatal("replacement did not forward output from the transfer")
		}
	}
	must(t, os.WriteFile(trigger, nil, 0o600))
	eventually(t, "bdd from the original worker", func() bool {
		raw, _ := os.ReadFile(answer)
		return strings.Contains(string(raw), "board from replacement")
	})
	reply, err = next.Call(ctx, acceptedInput)
	taken(t, reply, err)
	in := inputCall("follow-up", "idle", "after transfer")
	for range 2 {
		reply, err = next.Call(ctx, in)
		taken(t, reply, err)
	}
	reply, err = next.Call(ctx, decisionCall(t, remote.OpRespond, "decision", "asking",
		remote.RespondArgs{Request: request, Answer: json.RawMessage(`{"outcome":"once"}`)}))
	ok(t, reply, err)
	eventually(t, "input delivered and original permission answered", func() bool {
		st := runStatus(next, "idle")
		return st.Input != nil && st.Input.State == string(runs.Delivered) && runStatus(next, "asking").Prompts.Request == ""
	})
	raw, err = os.ReadFile(filepath.Join(l.Runs, "fixture", "idle.jsonl"))
	must(t, err)
	if strings.Count(string(raw), `"accepts":"before transfer"`) != 1 ||
		strings.Count(string(raw), `"accepts":"after transfer"`) != 1 || strings.Count(string(raw), `"accepts":"first turn`) != 1 {
		t.Fatalf("opening or follow-up replayed: %s", raw)
	}
	eventually(t, "targeted stop settles", func() bool {
		reply, err := next.Call(ctx, stopCall("end-launch-idle", "idle"))
		must(t, err)
		return !reply.Pending && ok(t, reply, err).State == remote.RunEnded
	})
	if got := pane("asking"); got != identities["asking"] {
		t.Fatalf("targeted stop touched the other pane: %s", got)
	}
	reply, err = next.Call(ctx, launchCall(t, "launch-updated", "updated", work, "new launch"))
	ok(t, reply, err)
	env, err := exec.CommandContext(ctx, "tmux", "-S", l.TmuxSocket, "show-environment", "-t",
		"=lunar-updated", "LUNAR_RELAY_FIXTURE_MODEL").CombinedOutput()
	if fault != "reconcile" && (err != nil || strings.TrimSpace(string(env)) != "LUNAR_RELAY_FIXTURE_MODEL=trust") {
		t.Fatalf("new agent did not receive the replacement adapter settings: %s (%v)", env, err)
	}
}

// replacementAuthSocket identifies which attach's endpoint the stable proxy
// reaches, with no real agent or credentials involved.
func replacementAuthSocket(t *testing.T, dir, label string) string {
	t.Helper()
	path := filepath.Join(dir, "auth-"+label)
	ln, err := net.Listen("unix", path)
	must(t, err)
	t.Cleanup(func() { ln.Close() })
	go func() {
		if c, err := ln.Accept(); err == nil {
			defer c.Close()
			io.WriteString(c, label)
		}
	}()
	return path
}

func TestLiveReleasedAttemptFencesPlainStartup(t *testing.T) {
	l := layout(t, idA, home(t))
	must(t, l.Prepare())
	must(t, l.CheckIdentity(true))
	opts := liveTestOptions(l)
	key := liveTestArgs(&Supervisor{opts: opts, instance: "source-instance"}, 100, time.Second)
	ctx := t.Context()
	j, err := journal.Open(ctx, l.Journal, journal.Options{})
	must(t, err)
	prepared := remote.LiveHandoverResult{Key: key.Key, Deadline: *key.Deadline, Phase: remote.LiveHandoverPrepared}
	must(t, j.PrepareHandover(ctx, prepared))
	released := prepared
	released.Phase = remote.LiveHandoverReleased
	must(t, j.ChangeHandover(ctx, prepared, released))
	must(t, j.Close())

	if _, err := Start(opts); !errors.Is(err, ErrRecoveryRequired) {
		t.Fatalf("ordinary startup over a released attempt: %v", err)
	}
	if err := Uninstall(ctx, l); !errors.Is(err, ErrUninstallBusy) {
		t.Fatalf("cleanup over a released attempt: %v", err)
	}
}
