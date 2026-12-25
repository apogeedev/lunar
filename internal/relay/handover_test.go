package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/relay/journal"
	"github.com/apogeedev/lunar/internal/relayfixture"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

const liveTestVersion = "lunar-relay/2.0.1"

func liveTestOptions(l Layout) Options {
	return Options{Layout: l, Software: liveTestVersion, Build: func() string { return strings.Repeat("a", 64) }}
}

// Exercise the source handler directly on the real server connection. The
// production protocol intentionally does not dispatch live handover.
func liveTestSession(t *testing.T, s *Supervisor) *session {
	t.Helper()
	eventually(t, "one attached controller", func() bool { return s.attached() == 1 })
	s.mu.Lock()
	defer s.mu.Unlock()
	for conn := range s.conns {
		return &session{s: s, conn: conn}
	}
	t.Fatal("no connection")
	return nil
}

func liveTestArgs(s *Supervisor, id int, ttl time.Duration) remote.LiveHandoverArgs {
	deadline := time.Now().Add(ttl)
	return remote.LiveHandoverArgs{Action: remote.LiveHandoverPrepare, Deadline: &deadline, Key: remote.LiveHandoverKey{
		Attempt: fmt.Sprintf("%032x", id),
		Source: remote.LiveHandoverSupervisor{Identity: s.opts.Layout.Identity, Instance: s.instance,
			Artifact: remote.RelayArtifact{Software: liveTestVersion, Build: s.opts.Build()}},
		Target: remote.RelayArtifact{Software: liveTestVersion, Build: strings.Repeat("b", 64)},
		Format: remote.LiveHandoverFormatV1,
	}}
}

func liveTestCall(c *session, ctx context.Context, args remote.LiveHandoverArgs) (remote.Reply, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return remote.Reply{}, err
	}
	return c.liveHandover(ctx, remote.Call{Op: remote.OpLiveHandover, Args: raw}, func(context.Context, remote.LiveHandoverKey) error { return nil })
}

func liveTestPhase(t *testing.T, args remote.LiveHandoverArgs, r remote.Reply, err error, want remote.LiveHandoverPhase) {
	t.Helper()
	var got remote.LiveHandoverResult
	if err != nil || json.Unmarshal(r.Result, &got) != nil || got.Key != args.Key || got.Phase != want {
		t.Fatalf("want %s, got %s (%v)", want, r.Result, err)
	}
}

func liveTestAction(args remote.LiveHandoverArgs, action remote.LiveHandoverAction) remote.LiveHandoverArgs {
	args.Action, args.Deadline = action, nil
	return args
}

func liveTestDrain(t *testing.T, s *Supervisor) *liveDrain {
	t.Helper()
	var d *liveDrain
	eventually(t, "the admission fence", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		d = s.drain
		return d != nil
	})
	return d
}

func TestLiveDrainSerializesAdmission(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	l, work := agentLayout(t)
	g := &gated{Adapter: relayfixture.Adapters(l.Runs)["fixture"], begun: make(chan struct{}), goOn: make(chan struct{})}
	opts := liveTestOptions(l)
	opts.Adapters = map[string]launch.Adapter{"fixture": g}
	s, _ := running(t, opts)
	var unblock sync.Once
	proceed := func() { unblock.Do(func() { close(g.goOn) }) }
	t.Cleanup(proceed)
	conn := controller(t, l)
	owner := liveTestSession(t, s)
	first := launchCall(t, "accepted", "first", work, "first message")
	g.armed.Store(true)

	// Freeze the accepted handler before j.Begin, and the launch itself before
	// spawning, in turn. Both are on the accepted side of the same fence.
	s.agents.opening.Lock()
	locked := true
	defer func() {
		if locked {
			s.agents.opening.Unlock()
		}
	}()
	launched := make(chan error, 1)
	go func() { _, err := s.command(ctx, first); launched <- err }()
	eventually(t, "admission before journal write", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.starting[first.Operation] > 0
	})
	args := liveTestArgs(s, 1, 10*time.Second)
	prepared := make(chan error, 1)
	go func() { _, err := liveTestCall(owner, ctx, args); prepared <- err }()
	d := liveTestDrain(t, s)

	opArgs, err := json.Marshal(remote.OperationArgs{Operation: first.Operation})
	must(t, err)
	r, err := s.command(ctx, first)
	if err != nil || !r.Pending {
		t.Fatalf("duplicate before journal write: %+v, %v", r, err)
	}
	for _, call := range []remote.Call{voidCall(first.Operation, "first"),
		{Op: remote.OpOperation, Args: opArgs}, {Op: remote.OpWithdraw, Args: opArgs}} {
		r, err := conn.Call(ctx, call)
		if err != nil || !r.Pending {
			t.Fatalf("%s before journal write: %+v, %v", call.Op, r, err)
		}
	}
	_, err = conn.Call(ctx, launchCall(t, "rejected", "second", work, "second message"))
	refused(t, err, remote.CodeBusy, remote.NotApplied)
	j, err := s.Journal()
	must(t, err)
	if _, err := j.Operation(ctx, "rejected"); !errors.Is(err, journal.ErrNotFound) {
		t.Fatalf("refused launch reached the journal: %v", err)
	}

	locked = false
	s.agents.opening.Unlock()
	select {
	case <-g.begun:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case <-d.ready:
		t.Fatal("prepared before accepted launch finished")
	default:
	}
	proceed()
	must(t, <-launched)
	must(t, <-prepared)
	r, err = s.command(ctx, first)
	ok(t, r, err)
	_, err = conn.Call(ctx, remote.Call{Op: remote.OpHandover})
	refused(t, err, remote.CodeBusy, remote.NotApplied)
	r, err = liveTestCall(owner, ctx, liveTestAction(args, remote.LiveHandoverCancel))
	liveTestPhase(t, args, r, err, remote.LiveHandoverCancelled)
	_, err = conn.Call(ctx, remote.Call{Op: remote.OpHandover})
	refused(t, err, remote.CodeBusy, remote.NotApplied) // still a live v1 conversation
	r, err = conn.Call(ctx, stopCall("stop-accepted", "first"))
	ok(t, r, err)
}

func TestLiveDrainKeepsAgentsAndCursors(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	l, work := agentLayout(t)
	s, _ := agentRelay(t, l, liveTestOptions(l))
	conn := controller(t, l)
	owner := liveTestSession(t, s)
	for _, run := range []struct{ id, prompt string }{
		{"idle", "idle conversation"},
		{"writing", "fixture:count=2000 fixture:every=5ms"},
		{"asking", "fixture:ask=permission"},
	} {
		r, err := conn.Call(ctx, launchCall(t, "launch-"+run.id, run.id, work, run.prompt))
		ok(t, r, err)
	}
	status := func() (st remote.Status) {
		r, err := conn.Call(ctx, remote.Call{Op: remote.OpStatus})
		must(t, err)
		must(t, json.Unmarshal(r.Result, &st))
		return st
	}
	var ask string
	eventually(t, "idle composer, active output and a pending decision", func() bool {
		var idle, writing bool
		for _, st := range status().Runs {
			switch st.Run.Run {
			case "idle":
				idle = st.AcceptsInput
			case "writing":
				writing = st.LastSeq > 5 && !st.AcceptsInput
			case "asking":
				ask = st.Prompts.Request
			}
		}
		return idle && writing && ask != ""
	})
	j, err := s.Journal()
	must(t, err)
	limits := remote.Limits{MaxFrame: remote.MaxFrameLimit, MaxBatch: 256}
	ref := refOf("writing")
	page, err := j.Read(ctx, ref, "", limits)
	must(t, err)
	if page.Cursor == "" {
		t.Fatal("fixture stream has no cursor")
	}
	must(t, j.Ack(ctx, ref, page.Cursor))

	args := liveTestArgs(s, 2, 10*time.Second)
	r, err := liveTestCall(owner, ctx, args)
	liveTestPhase(t, args, r, err, remote.LiveHandoverPrepared)
	cut, err := j.Stream(ctx, ref)
	must(t, err)
	if cut.Sealed || cut.AckedSeq == 0 {
		t.Fatalf("bad cursor at checkpoint: %+v", cut)
	}
	written := func() int {
		raw, err := os.ReadFile(filepath.Join(l.Runs, "fixture", "writing.jsonl"))
		must(t, err)
		return strings.Count(string(raw), "\n")
	}
	before := written()
	eventually(t, "agent output beyond the frozen journal", func() bool { return written() > before+5 })
	frozen, err := j.Stream(ctx, ref)
	must(t, err)
	if frozen != cut {
		t.Fatalf("stream changed during preparation: %+v -> %+v", cut, frozen)
	}
	idleRef := refOf("idle")
	_, err = conn.Call(ctx, remote.Call{Op: remote.OpSubscribe, Run: &idleRef})
	must(t, err)
	var acknowledged uint64
	select {
	case b := <-conn.Events():
		if b.Run != idleRef || len(b.Events) == 0 {
			t.Fatalf("unexpected event batch: %+v", b)
		}
		acknowledged = b.Events[len(b.Events)-1].Seq
		must(t, conn.Ack(remote.Ack{Run: idleRef, Cursor: b.Cursor, Seq: acknowledged}))
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stream, err := j.Stream(ctx, idleRef)
	must(t, err)
	if stream.AckedSeq != 0 {
		t.Fatalf("the acknowledgement advanced the prepared checkpoint: %+v", stream)
	}
	_, err = conn.Call(ctx, inputCall("message", "idle", "after cancel"))
	refused(t, err, remote.CodeBusy, remote.NotApplied)
	decision := decisionCall(t, remote.OpRespond, "decision", "asking",
		remote.RespondArgs{Request: ask, Answer: json.RawMessage(`{"outcome":"once"}`)})
	_, err = conn.Call(ctx, decision)
	refused(t, err, remote.CodeBusy, remote.NotApplied)
	r, err = liveTestCall(owner, ctx, args)
	liveTestPhase(t, args, r, err, remote.LiveHandoverPrepared)

	r, err = liveTestCall(owner, ctx, liveTestAction(args, remote.LiveHandoverCancel))
	liveTestPhase(t, args, r, err, remote.LiveHandoverCancelled)
	record, err := j.Handover(ctx, args.Key.Attempt)
	must(t, err)
	if record.Phase != remote.LiveHandoverCancelled || record.Key != args.Key {
		t.Fatalf("durable result: %+v", record)
	}
	eventually(t, "acknowledgement resumed after cancellation", func() bool {
		stream, err := j.Stream(ctx, idleRef)
		return err == nil && stream.AckedSeq == acknowledged
	})
	eventually(t, "journal resume past the checkpoint", func() bool {
		now, err := j.Stream(ctx, ref)
		return err == nil && now.LastSeq > cut.LastSeq+5
	})
	cursor, previous := page.Cursor, cut.AckedSeq
	for previous <= cut.LastSeq {
		next, err := j.Read(ctx, ref, cursor, limits)
		must(t, err)
		if len(next.Events) == 0 {
			t.Fatalf("resume stopped at %d, checkpoint %d", previous, cut.LastSeq)
		}
		for _, event := range next.Events {
			if event.Seq != previous+1 {
				t.Fatalf("event %d after %d", event.Seq, previous)
			}
			previous = event.Seq
		}
		cursor = next.Cursor
	}
	in := inputCall("message", "idle", "after cancel")
	for range 2 {
		r, err := conn.Call(ctx, in)
		taken(t, r, err)
	}
	r, err = conn.Call(ctx, decision)
	ok(t, r, err)
	eventually(t, "one delivered follow-up and the answered decision", func() bool {
		for _, st := range status().Runs {
			if st.Run.Run == "idle" && (st.Input == nil || st.Input.State != string(runs.Delivered)) ||
				st.Run.Run == "asking" && st.Prompts.Request != "" {
				return false
			}
		}
		return true
	})
	raw, err := os.ReadFile(filepath.Join(l.Runs, "fixture", "idle.jsonl"))
	must(t, err)
	if strings.Count(string(raw), `"accepts":"after cancel"`) != 1 {
		t.Fatalf("follow-up was not delivered once: %s", raw)
	}
}

func TestLiveDrainPartiallyWrittenJournal(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	l, work := agentLayout(t)
	opts := liveTestOptions(l)
	var reads atomic.Int32
	opts.Journal.FreeSpace = func(string) (uint64, error) {
		if reads.Load() > 0 && reads.Add(1) >= 5 {
			return 0, nil
		}
		return 1 << 40, nil
	}
	s, _ := agentRelay(t, l, opts)
	conn := controller(t, l)
	owner := liveTestSession(t, s)
	r, err := conn.Call(ctx, launchCall(t, "launched", "run", work, "fixture:ask=permission"))
	ok(t, r, err)
	ref := refOf("run")
	j, err := s.Journal()
	must(t, err)
	eventually(t, "the fixture's request", func() bool {
		p, err := s.agents.prompts(ctx, ref.Run)
		return err == nil && p.Request != ""
	})
	args := liveTestArgs(s, 3, 10*time.Second)
	if !s.admitLiveWork() {
		t.Fatal("could not admit fixture writer")
	}
	var release sync.Once
	doneWriting := func() { release.Do(s.leaveLiveWork) }
	defer doneWriting()
	prepared := make(chan error, 1)
	go func() { _, err := liveTestCall(owner, ctx, args); prepared <- err }()
	liveTestDrain(t, s)
	// Admission is fenced. Seed a known backlog after the last normal poll
	// so only the checkpoint can record it.
	eventually(t, "all background work parked", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.drainingWork == 1
	})
	stream, err := j.Stream(ctx, ref)
	must(t, err)
	last, target := stream.LastSeq, stream.LastSeq
	for i := range 2*forwardPage + 1 {
		ev, _, err := s.agents.runs.Append(ctx, ref.Run, fmt.Sprintf("checkpoint-fixture-%d", i),
			"notice", json.RawMessage(`{"text":"checkpoint fixture"}`))
		must(t, err)
		target = uint64(ev.Seq)
	}
	reads.Store(1)
	doneWriting()
	err = <-prepared
	refused(t, err, remote.CodeStorage, remote.NotApplied)
	stream, err = j.Stream(ctx, ref)
	must(t, err)
	if stream.LastSeq != last+forwardPage || stream.LastSeq >= target {
		t.Fatalf("wanted partial write after %d through %d, stream %+v", last, target, stream)
	}
	record, err := j.Handover(ctx, args.Key.Attempt)
	must(t, err)
	if record.Phase != remote.LiveHandoverBlocked {
		t.Fatalf("storage failure recorded %s", record.Phase)
	}
	reads.Store(0)
	eventually(t, "journal retries the missing suffix", func() bool {
		stream, err := j.Stream(ctx, ref)
		return err == nil && stream.LastSeq == target
	})
	r, err = conn.Call(ctx, stopCall("stop", ref.Run))
	ok(t, r, err)
}

func TestLiveDrainRestoresAdmission(t *testing.T) {
	t.Parallel()
	for _, cause := range []string{"cancel", "expiry", "competing attach", "owner disconnect", "request cancellation"} {
		t.Run(cause, func(t *testing.T) {
			l := layout(t, idA, home(t))
			s, _ := running(t, liveTestOptions(l))
			client := controller(t, l)
			owner := liveTestSession(t, s)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			// Hold an admitted operation past cancellation or expiry, mimicking
			// an external dependency that cannot be cancelled by the drain.
			if !s.admitLiveWork() {
				t.Fatal("could not admit work")
			}
			defer s.leaveLiveWork()
			ttl := 5 * time.Second
			want := remote.LiveHandoverCancelled
			if cause == "expiry" {
				ttl, want = 400*time.Millisecond, remote.LiveHandoverExpired
			}
			args := liveTestArgs(s, 4, ttl)
			result := make(chan error, 1)
			go func() { _, err := liveTestCall(owner, ctx, args); result <- err }()
			d := liveTestDrain(t, s)
			other := &session{s: s, conn: nil}
			_, err := liveTestCall(other, t.Context(), liveTestAction(args, remote.LiveHandoverCancel))
			refused(t, err, remote.CodeBusy, remote.NotApplied)
			_, err = liveTestCall(owner, t.Context(), liveTestArgs(s, 5, time.Second))
			refused(t, err, remote.CodeBusy, remote.NotApplied)

			switch cause {
			case "cancel":
				r, err := liveTestCall(owner, t.Context(), liveTestAction(args, remote.LiveHandoverCancel))
				liveTestPhase(t, args, r, err, want)
			case "competing attach":
				controller(t, l)
			case "owner disconnect":
				client.Close()
			case "request cancellation":
				cancel()
			}
			select {
			case <-d.done:
			case <-time.After(3 * time.Second):
				t.Fatal("drain did not restore admission")
			}
			err = <-result
			switch cause {
			case "expiry":
				refused(t, err, remote.CodeHandoverExpired, remote.NotApplied)
			case "request cancellation":
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			default:
				refused(t, err, remote.CodeCancelled, remote.NotApplied)
			}
			r, err := liveTestCall(owner, t.Context(), liveTestAction(args, remote.LiveHandoverStatus))
			liveTestPhase(t, args, r, err, want)
			if !s.admitLiveWork() {
				t.Fatal("admission stayed fenced")
			}
			s.leaveLiveWork()
		})
	}
}

func TestLiveDrainTracksBoardCalls(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	l, work := agentLayout(t)
	s, _ := agentRelay(t, l, liveTestOptions(l))
	socket, err := dialSupervisor(l.Socket, l.UID)
	must(t, err)
	entered, finish := make(chan struct{}), make(chan struct{})
	var writes atomic.Int32
	var finishOnce sync.Once
	release := func() { finishOnce.Do(func() { close(finish) }) }
	conn, err := remote.Dial(ctx, socket, remote.Config{Identity: l.Identity, Capabilities: []string{remote.CapabilityBoard},
		Handler: remote.HandlerFunc(func(ctx context.Context, call remote.Call) (remote.Reply, error) {
			if call.Op != remote.OpBoard {
				return remote.Reply{}, remote.Errorf(remote.CodeUnsupportedOp, remote.NotApplied, "unexpected board call")
			}
			if writes.Add(1) == 1 {
				close(entered)
			}
			select {
			case <-finish:
				return marshalReply(remote.BoardResult{Stdout: []byte("done")})
			case <-ctx.Done():
				return remote.Reply{}, ctx.Err()
			}
		}),
	})
	must(t, err)
	t.Cleanup(func() { release(); conn.Close() })
	owner := liveTestSession(t, s)
	r, err := conn.Call(ctx, launchCall(t, "launched", "run", work, "hi"))
	ok(t, r, err)
	boardArgs := remote.BoardArgs{Args: []string{"update", "fixture-card", "--title", "test"}}
	answered := make(chan boardAnswer, 1)
	go s.board.answerCommand(ctx, refOf("run"), boardArgs, func(a boardAnswer) bool { answered <- a; return true })
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	args := liveTestArgs(s, 6, 10*time.Second)
	prepared := make(chan error, 1)
	go func() { _, err := liveTestCall(owner, ctx, args); prepared <- err }()
	d := liveTestDrain(t, s)
	s.board.answerCommand(ctx, refOf("run"), boardArgs, func(a boardAnswer) bool {
		if !strings.Contains(a.Error, nothingDone) {
			t.Errorf("new bdd command was not refused: %+v", a)
		}
		return true
	})
	select {
	case <-d.ready:
		t.Fatal("prepared with a board write in flight")
	default:
	}
	release()
	if a := <-answered; a.Result == nil || string(a.Result.Stdout) != "done" {
		t.Fatalf("accepted board call: %+v", a)
	}
	must(t, <-prepared)
	if writes.Load() != 1 {
		t.Fatalf("got %d board writes", writes.Load())
	}
	r, err = liveTestCall(owner, ctx, liveTestAction(args, remote.LiveHandoverCancel))
	liveTestPhase(t, args, r, err, remote.LiveHandoverCancelled)
}

func TestLiveDrainBoardWriteOutcomes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		reply remote.Reply
		err   error
		safe  bool
	}{
		{name: "unknown", err: remote.Errorf(remote.CodeCancelled, remote.Unknown, "interrupted")},
		{name: "still pending", err: remote.Errorf(remote.CodeBusy, remote.StillPending, "running")},
		{name: "uncertain input request", err: remote.Errorf(remote.CodeInputNeeded, remote.Unknown, "input requested")},
		{name: "failed", err: remote.Errorf(remote.CodeFailed, remote.Failed, "failed")},
		{name: "pending reply", reply: remote.Reply{Pending: true}},
		{name: "unreadable reply", reply: remote.Reply{Result: json.RawMessage(`"unreadable"`)}},
		{name: "null reply", reply: remote.Reply{Result: json.RawMessage(`null`)}},
		{name: "not applied", err: remote.Errorf(remote.CodeCancelled, remote.NotApplied, "refused"), safe: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			l := layout(t, idA, home(t))
			s, _ := agentRelay(t, l, liveTestOptions(l))
			socket, err := dialSupervisor(l.Socket, l.UID)
			must(t, err)
			var writes atomic.Int32
			conn, err := remote.Dial(ctx, socket, remote.Config{Identity: l.Identity, Capabilities: []string{remote.CapabilityBoard},
				Handler: remote.HandlerFunc(func(ctx context.Context, call remote.Call) (remote.Reply, error) {
					if call.Op != remote.OpBoard {
						return remote.Reply{}, remote.Errorf(remote.CodeUnsupportedOp, remote.NotApplied, "unexpected call")
					}
					writes.Add(1)
					return tc.reply, tc.err
				}),
			})
			must(t, err)
			t.Cleanup(func() { conn.Close() })
			owner := liveTestSession(t, s)
			wantAnswer := outcomeUnknown
			if tc.safe {
				wantAnswer = nothingDone
			}
			boardArgs := remote.BoardArgs{Args: []string{"update", "fixture-card", "--title", "test"}}
			s.board.answerCommand(ctx, refOf("run"), boardArgs, func(a boardAnswer) bool {
				if !strings.Contains(a.Error, wantAnswer) {
					t.Errorf("board answer %+v, want %q", a, wantAnswer)
				}
				return true
			})

			args := liveTestArgs(s, 9, 5*time.Second)
			r, err := liveTestCall(owner, ctx, args)
			if tc.safe {
				liveTestPhase(t, args, r, err, remote.LiveHandoverPrepared)
				r, err = liveTestCall(owner, ctx, liveTestAction(args, remote.LiveHandoverCancel))
				liveTestPhase(t, args, r, err, remote.LiveHandoverCancelled)
			} else {
				refused(t, err, remote.CodeBusy, remote.NotApplied)
				r, err = liveTestCall(owner, ctx, liveTestAction(args, remote.LiveHandoverStatus))
				liveTestPhase(t, args, r, err, remote.LiveHandoverBlocked)
			}
			if writes.Load() != 1 {
				t.Fatalf("got %d board writes", writes.Load())
			}
		})
	}
}

func TestLiveDrainBoardNoteOutcomes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		reply remote.Reply
	}{
		{name: "pending", reply: remote.Reply{Pending: true, Result: json.RawMessage(`{}`)}},
		{name: "null", reply: remote.Reply{Result: json.RawMessage(`null`)}},
		{name: "unreadable", reply: remote.Reply{Result: json.RawMessage(`"unreadable"`)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("durable retry", func(t *testing.T) { testLiveDrainBoardNote(t, tc.reply, false) })
			t.Run("queue failure", func(t *testing.T) { testLiveDrainBoardNote(t, tc.reply, true) })
		})
	}
}

func testLiveDrainBoardNote(t *testing.T, uncertain remote.Reply, failQueue bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	l := layout(t, idA, home(t))
	s, _ := running(t, liveTestOptions(l))
	// Drive note delivery explicitly so a background retry cannot race the
	// assertions about the durable queue.
	b := &boardServer{s: s, noting: map[string]chan struct{}{}, stale: map[string]bool{}, wake: make(chan struct{}, 1)}
	j, err := s.Journal()
	must(t, err)
	if failQueue {
		db, err := sql.Open("sqlite", l.Journal)
		must(t, err)
		_, err = db.ExecContext(ctx, `CREATE TRIGGER fail_note_insert BEFORE INSERT ON board_notes
			BEGIN SELECT RAISE(ABORT, 'fixture note insert failure'); END`)
		closeErr := db.Close()
		must(t, err)
		must(t, closeErr)
	}

	socket, err := dialSupervisor(l.Socket, l.UID)
	must(t, err)
	var mu sync.Mutex
	var calls []string
	// The controller applies each operation once, even when its acknowledgment
	// is lost. The first two acknowledgments are ambiguous.
	applied := map[string]remote.BoardNote{}
	conn, err := remote.Dial(ctx, socket, remote.Config{Identity: l.Identity, Capabilities: []string{remote.CapabilityBoardSync},
		Handler: remote.HandlerFunc(func(ctx context.Context, call remote.Call) (remote.Reply, error) {
			var note remote.BoardNote
			if call.Op != remote.OpBoardNote || json.Unmarshal(call.Args, &note) != nil {
				return remote.Reply{}, remote.Errorf(remote.CodeInvalidArgs, remote.NotApplied, "unexpected call")
			}
			mu.Lock()
			defer mu.Unlock()
			calls = append(calls, call.Operation)
			if _, exists := applied[call.Operation]; !exists {
				applied[call.Operation] = note
			}
			if len(calls) <= 2 {
				return uncertain, nil
			}
			return marshalReply(remote.BoardResult{})
		}),
	})
	must(t, err)
	t.Cleanup(func() { conn.Close() })
	owner := liveTestSession(t, s)
	run := refOf("run")
	card := copied{BoardContext: remote.BoardContext{Card: "fixture-card"}}
	cmd := ownCommand{body: "fixture note", json: true}
	answer := b.note(ctx, run, cmd, card, nil)
	args := liveTestArgs(s, 13, 5*time.Second)
	if failQueue {
		if !strings.Contains(answer.Error, "the note cannot be kept") || !strings.Contains(answer.Error, outcomeUnknown) {
			t.Fatalf("expected an uncertain queue failure, got %+v", answer)
		}
		_, err := liveTestCall(owner, ctx, args)
		refused(t, err, remote.CodeBusy, remote.NotApplied)
		r, err := liveTestCall(owner, ctx, liveTestAction(args, remote.LiveHandoverStatus))
		liveTestPhase(t, args, r, err, remote.LiveHandoverBlocked)
		return
	}

	var pending struct {
		Pending   bool   `json:"pending"`
		Operation string `json:"operation"`
	}
	if answer.Result == nil || json.Unmarshal(answer.Result.Stdout, &pending) != nil || !pending.Pending || pending.Operation == "" {
		t.Fatalf("expected a queued note, got %+v", answer)
	}
	assertQueued := func() {
		t.Helper()
		notes, err := j.Notes(ctx, run, false)
		must(t, err)
		if len(notes) != 1 || notes[0].Operation != pending.Operation {
			t.Fatalf("expected queued operation %s, got %+v", pending.Operation, notes)
		}
	}
	assertQueued()
	deliver := func() int {
		t.Helper()
		release, err := b.noteTurn(ctx, run)
		must(t, err)
		defer release()
		left, err := b.deliver(ctx, run, time.Second)
		must(t, err)
		return left
	}
	if left := deliver(); left != 1 {
		t.Fatalf("expected one note after uncertain retry, got %d", left)
	}
	assertQueued()
	r, err := liveTestCall(owner, ctx, args)
	liveTestPhase(t, args, r, err, remote.LiveHandoverPrepared)
	assertQueued()
	r, err = liveTestCall(owner, ctx, liveTestAction(args, remote.LiveHandoverCancel))
	liveTestPhase(t, args, r, err, remote.LiveHandoverCancelled)
	if left := deliver(); left != 0 {
		t.Fatalf("expected the confirmed note to be removed, got %d left", left)
	}
	notes, err := j.Notes(ctx, run, false)
	must(t, err)
	if len(notes) != 0 {
		t.Fatalf("confirmed note is still queued: %+v", notes)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 3 || calls[0] != pending.Operation || calls[1] != pending.Operation || calls[2] != pending.Operation {
		t.Fatalf("expected three calls for operation %s, got %v", pending.Operation, calls)
	}
	if note := applied[pending.Operation]; len(applied) != 1 || note.Card != card.Card || string(note.Body) != cmd.body {
		t.Fatalf("expected one applied note, got %+v", applied)
	}
}

func TestLiveDrainTerminalWriteFailureFencesReplacement(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	l := layout(t, idA, home(t))
	s, _ := running(t, liveTestOptions(l))
	j, err := s.Journal()
	must(t, err)

	// Reject only the terminal update. The prepared insert and journal reads
	// still succeed, so neither ordinary storage nor live work keeps us here.
	db, err := sql.Open("sqlite", l.Journal)
	must(t, err)
	_, err = db.ExecContext(ctx, `CREATE TRIGGER fail_handover_update BEFORE UPDATE ON live_handover
		BEGIN SELECT RAISE(ABORT, 'fixture terminal write failure'); END`)
	closeErr := db.Close()
	must(t, err)
	must(t, closeErr)

	client := controller(t, l)
	owner := liveTestSession(t, s)
	args := liveTestArgs(s, 10, 5*time.Second)
	r, err := liveTestCall(owner, ctx, args)
	liveTestPhase(t, args, r, err, remote.LiveHandoverPrepared)
	r, err = liveTestCall(owner, ctx, liveTestAction(args, remote.LiveHandoverCancel))
	liveTestPhase(t, args, r, err, remote.LiveHandoverBlocked)
	record, err := j.Handover(ctx, args.Key.Attempt)
	must(t, err)
	if record.Phase != remote.LiveHandoverPrepared {
		t.Fatalf("durable phase = %s, want prepared", record.Phase)
	}
	if !s.admitLiveWork() {
		t.Fatal("admission stayed fenced")
	}
	s.leaveLiveWork()
	_, err = liveTestCall(owner, ctx, liveTestArgs(s, 11, 5*time.Second))
	refused(t, err, remote.CodeStorage, remote.NotApplied)
	for _, op := range []string{remote.OpHandover, remote.OpQuiesceUninstall} {
		_, err = client.Call(ctx, remote.Call{Op: op})
		refused(t, err, remote.CodeBusy, remote.NotApplied)
	}

	client.Close()
	eventually(t, "controller detached", func() bool { return s.attached() == 0 })
	s.mu.Lock()
	s.lastActive = time.Now().Add(-s.opts.Idle)
	s.mu.Unlock()
	if s.idle() || s.exitIfStillIdle() {
		t.Fatal("supervisor allowed idle exit with an unresolved prepared attempt")
	}
	controller(t, l)
}

func TestLiveDrainPrepareRetryDuringCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	l := layout(t, idA, home(t))
	s, _ := running(t, liveTestOptions(l))
	j, err := s.Journal()
	must(t, err)
	controller(t, l)
	owner := liveTestSession(t, s)
	args := liveTestArgs(s, 12, 8*time.Second)
	r, err := liveTestCall(owner, ctx, args)
	liveTestPhase(t, args, r, err, remote.LiveHandoverPrepared)
	d := liveTestDrain(t, s)

	// Hold the SQLite writer lock without changing the prepared record so
	// cancellation cannot finish its terminal write while the owner retries.
	db, err := sql.Open("sqlite", l.Journal)
	must(t, err)
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	must(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `UPDATE live_handover SET result = result WHERE 0`)
	must(t, err)

	controller(t, l)
	select {
	case <-d.ctx.Done():
	case <-ctx.Done():
		t.Fatal("competing controller did not cancel the live handover")
	}
	status := liveTestAction(args, remote.LiveHandoverStatus)
	_, err = liveTestCall(owner, ctx, status)
	refused(t, err, remote.CodeBusy, remote.NotApplied)
	_, err = liveTestCall(owner, ctx, args)
	refused(t, err, remote.CodeBusy, remote.NotApplied)

	must(t, tx.Rollback())
	select {
	case <-d.done:
	case <-ctx.Done():
		t.Fatal("live handover did not finish cancellation")
	}
	r, err = liveTestCall(owner, ctx, status)
	liveTestPhase(t, args, r, err, remote.LiveHandoverCancelled)
	record, err := j.Handover(ctx, args.Key.Attempt)
	must(t, err)
	if record.Phase != remote.LiveHandoverCancelled {
		t.Fatalf("durable phase = %s, want cancelled", record.Phase)
	}
}

func TestLiveDrainPreparedOwnerDisconnect(t *testing.T) {
	l := layout(t, idA, home(t))
	s, _ := running(t, liveTestOptions(l))
	client := controller(t, l)
	owner := liveTestSession(t, s)
	ctx := t.Context()
	args := liveTestArgs(s, 7, 5*time.Second)
	r, err := liveTestCall(owner, ctx, args)
	liveTestPhase(t, args, r, err, remote.LiveHandoverPrepared)
	d := liveTestDrain(t, s)
	client.Close()
	select {
	case <-d.done:
	case <-time.After(3 * time.Second):
		t.Fatal("owner disconnect left a prepared fence")
	}
	controller(t, l)
	next := liveTestSession(t, s)
	r, err = liveTestCall(next, ctx, liveTestAction(args, remote.LiveHandoverStatus))
	liveTestPhase(t, args, r, err, remote.LiveHandoverCancelled)

	// Retiring a newer attempt does not allow the earlier one to be reused.
	newer := liveTestArgs(s, 8, 5*time.Second)
	r, err = liveTestCall(next, ctx, newer)
	liveTestPhase(t, newer, r, err, remote.LiveHandoverPrepared)
	r, err = liveTestCall(next, ctx, liveTestAction(newer, remote.LiveHandoverCancel))
	liveTestPhase(t, newer, r, err, remote.LiveHandoverCancelled)
	_, err = liveTestCall(next, ctx, args)
	refused(t, err, remote.CodeHandoverStale, remote.NotApplied)
	r, err = liveTestCall(next, ctx, liveTestAction(args, remote.LiveHandoverStatus))
	liveTestPhase(t, args, r, err, remote.LiveHandoverCancelled)
}
