package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/relay/journal"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

const (
	// driveEvery is how often live runs are read and driven, and superviseEvery
	// how often they are compared with tmux, as Lunar does for local runs.
	driveEvery     = 500 * time.Millisecond
	superviseEvery = 2 * time.Second
	// answerWithin is how long a launch or stop is waited for before its call is
	// answered as pending.
	answerWithin = 10 * time.Second
	// forwardPage is how many events are copied to the journal at a time.
	forwardPage = 64
	// maxOption bounds the model and effort of a launch, in bytes.
	maxOption = 256
)

// agents runs the relay's agents in its private tmux server, whether or not a
// controller is attached. It is the run store and controller Lunar uses for
// local runs, in the relay's state directory and without a board: each run
// stands in for its own card, and is started under its launch's operation ID.
//
// The run store has a run's state and events first. forward copies the events
// to the journal, one for one and in order, so the journal's last seq says where
// to go on, after a failure or a restart alike.
//
// A command is begun in the journal before anything is done and finished there
// once its outcome is certain. In between, and after a crash there, it is found
// out from the run store (settle).
type agents struct {
	layout   Layout
	adapters map[string]launch.Adapter
	journal  func() (*journal.Journal, error)
	logf     func(format string, args ...any)
	// environment is Options.Environment.
	admitBackground func() bool
	leaveBackground func()
	environment     func()
	agentEnv        func([]string) []string
	// context reads what a run may see of the board without a controller, or
	// returns nil.
	context func(context.Context, remote.RunRef) []byte

	cancel context.CancelFunc
	kick   chan struct{} // asks for a drive now
	wg     sync.WaitGroup

	opening sync.Mutex // held while opening
	// forwarding is held while events are copied, so that one copier never
	// seals a stream another is adding to.
	forwarding sync.Mutex

	mu      sync.Mutex
	runs    *runs.Manager // nil until everything could be opened
	control *launch.Controller
	stopped bool
	active  int // commands being performed or settled
	// unsealed are the runs whose record in the journal is not complete.
	unsealed map[string]bool
	// unsettled are the commands whose outcome is not known yet, by operation.
	unsettled map[string]remote.Call
	// contexts are those read for the runs being launched.
	contexts map[string][]byte
}

func newAgents(l Layout, adapters map[string]launch.Adapter, journal func() (*journal.Journal, error), logf func(string, ...any)) *agents {
	return &agents{layout: l, adapters: adapters, journal: journal, logf: logf, kick: make(chan struct{}, 1),
		unsealed: map[string]bool{}, unsettled: map[string]remote.Call{}, contexts: map[string][]byte{}}
}

// start begins the background work, which goes on until stop.
func (a *agents) start() {
	ctx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	a.wg.Go(func() { a.every(ctx, superviseEvery, nil, "supervise runs", a.supervise) })
	a.wg.Go(func() { a.every(ctx, driveEvery, a.kick, "drive runs", a.drive) })
}

// stop ends the background work, waits for commands being performed and closes
// the store. The agents go on in tmux.
func (a *agents) stop() {
	a.mu.Lock()
	a.stopped = true
	a.mu.Unlock()
	if a.cancel != nil {
		a.cancel()
	}
	a.wg.Wait()
	// Not while opening: nothing opens the store once stopped.
	a.opening.Lock()
	defer a.opening.Unlock()
	if a.control != nil {
		a.control.Wait()
		a.runs.Close()
	}
}

func (a *agents) every(ctx context.Context, interval time.Duration, now <-chan struct{}, name string, fn func(context.Context) error) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	last := ""
	for {
		var err error
		if a.admitBackground == nil || a.admitBackground() {
			err = fn(ctx)
			if a.leaveBackground != nil {
				a.leaveBackground()
			}
		}
		// A lasting failure is logged once.
		if err != nil && ctx.Err() == nil && err.Error() != last {
			a.logf("%s: %v", name, err)
		}
		last = ""
		if err != nil {
			last = err.Error()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-now:
		}
	}
}

// ready opens the run store, once, and finds what an earlier supervisor left: the
// runs whose record is not complete, and the commands it had begun.
func (a *agents) ready() error { return a.readyContext(context.Background()) }

func (a *agents) readyContext(ctx context.Context) error {
	return a.openStores(ctx, false)
}

func (a *agents) openStores(ctx context.Context, existing bool) error {
	a.opening.Lock()
	defer a.opening.Unlock()
	a.mu.Lock()
	opened, stopped := a.runs != nil, a.stopped
	a.mu.Unlock()
	switch {
	case stopped:
		return errors.New("the relay supervisor has stopped")
	case opened:
		return nil
	}
	j, err := a.journal()
	if err != nil {
		return err
	}
	if err := privateDir(a.layout.Runs, a.layout.UID); err != nil {
		return err
	}
	if err := checkFile(filepath.Join(a.layout.Runs, "db.sqlite"), a.layout.UID); err != nil {
		return err
	}
	m, err := runs.Open(ctx, a.layout.Dir, runs.Options{Socket: a.layout.TmuxSocket, Existing: existing, DisableRecovery: true})
	if err != nil {
		return err
	}
	unsealed, unsettled := map[string]bool{}, map[string]remote.Call{}
	err = func() error {
		all, err := m.All(ctx)
		if err != nil {
			return err
		}
		for _, run := range all {
			s, err := j.Stream(ctx, refOf(run.ID))
			if err != nil && !errors.Is(err, journal.ErrNotFound) {
				return err
			}
			if !s.Sealed {
				unsealed[run.ID] = true
			}
		}
		calls, err := j.Pending(ctx)
		for _, call := range calls {
			if call.Op == remote.OpSetupApply {
				continue // the supervisor's own
			}
			unsettled[call.Operation] = call
		}
		return err
	}()
	if err != nil {
		m.Close()
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.runs, a.unsealed, a.unsettled = m, unsealed, unsettled
	a.control = launch.New(m, nil, launch.Options{Adapters: a.adapters, Environment: a.giveBdd})
	return nil
}

// giveBdd gives a reserved run its bdd command, and what that says without a
// controller, before its process starts.
func (a *agents) giveBdd(run runs.Run, env []string) ([]string, error) {
	a.mu.Lock()
	data := a.contexts[run.ID]
	a.mu.Unlock()
	if data != nil {
		j, err := a.journal()
		if err == nil {
			err = j.KeepCopy(context.Background(), refOf(run.ID), data, time.Now())
		}
		if err != nil {
			// The board is read again while the run lives.
			a.logf("keep the card of run %s: %v", run.ID, err)
		}
	}
	if a.agentEnv != nil {
		env = a.agentEnv(env)
	}
	return a.layout.giveBdd(run, env)
}

// busy reports whether there is work that needs this supervisor: a command, or a
// run that is live or whose last events are not all recorded.
func (a *agents) busy() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.active > 0 || len(a.unsealed) > 0 || len(a.unsettled) > 0
}

// refOf names a run's events. A relay binds each run once.
func refOf(runID string) remote.RunRef { return remote.RunRef{Run: runID, Generation: 1} }

func (a *agents) supervise(ctx context.Context) error {
	if err := a.readyContext(ctx); err != nil {
		return err
	}
	a.mu.Lock()
	idle := len(a.unsealed) == 0 && len(a.unsettled) == 0
	a.mu.Unlock()
	if idle {
		return nil
	}
	return errors.Join(a.runs.Reconcile(ctx), a.settlePending(context.WithoutCancel(ctx), nil))
}

// settlePending moves each eligible operation from pending to active for the
// duration of settlement. Operations whose outcome is unclear stay pending.
func (a *agents) settlePending(ctx context.Context, live map[string]bool) error {
	a.mu.Lock()
	calls := make([]remote.Call, 0, len(a.unsettled))
	for id, call := range a.unsettled {
		if call.Op == remote.OpStop && live[call.Run.Run] {
			continue // resume this accepted effect only after recovery
		}
		calls = append(calls, call)
		delete(a.unsettled, id)
	}
	a.active += len(calls)
	a.mu.Unlock()
	var errs []error
	for _, call := range calls {
		var cause error
		if isDecision(call.Op) {
			cause = errInterrupted
		}
		errs = append(errs, a.settle(ctx, call, cause))
	}
	return errors.Join(errs...)
}

func (a *agents) drive(ctx context.Context) error {
	if err := a.ready(); err != nil {
		return nil // supervise says so
	}
	a.mu.Lock()
	ids := make([]string, 0, len(a.unsealed))
	for id := range a.unsealed {
		ids = append(ids, id)
	}
	a.mu.Unlock()
	if len(ids) == 0 {
		return nil
	}
	errs := []error{a.control.Tick(ctx)}
	for _, id := range ids {
		errs = append(errs, a.forward(ctx, id))
	}
	return errors.Join(errs...)
}

// forward records in the journal what the run store has of a run beyond it, and
// completes the record of a run that has ended and is settled. After an error it
// starts again from the same event, so the journal never lacks one.
func (a *agents) forward(ctx context.Context, runID string) error {
	a.forwarding.Lock()
	defer a.forwarding.Unlock()
	j, err := a.journal()
	if err != nil {
		return err
	}
	run, err := a.runs.Run(ctx, runID)
	if err != nil {
		return err
	}
	if !run.Live() && a.adapters[run.Runtime] == nil {
		// No adapter of this build can read its end.
		if err := a.runs.CloseInteraction(ctx, runID); err != nil {
			return err
		}
	}
	// Read before the events: once it is settled, none is added.
	state, err := a.runs.Interaction(ctx, runID)
	if err != nil {
		return err
	}
	ref := refOf(runID)
	if err := j.Create(ctx, ref); err != nil {
		return err
	}
	s, err := j.Stream(ctx, ref)
	if err != nil {
		return err
	}
	// Take a finite cut even when a runtime is continuously producing output.
	last, err := a.runs.LastSeq(ctx, runID)
	if err != nil {
		return err
	}
	for after := int64(s.LastSeq); !s.Sealed && after < last; {
		events, err := a.runs.Events(ctx, runID, runs.Page{After: &after, Limit: forwardPage})
		if err != nil {
			return err
		}
		for len(events) > 0 && events[len(events)-1].Seq > last {
			events = events[:len(events)-1]
		}
		if len(events) == 0 {
			return fmt.Errorf("record events of run %s: expected an event after %d through %d", runID, after, last)
		}
		if err := record(ctx, j, ref, events); err != nil {
			return fmt.Errorf("record events of run %s: %w", runID, err)
		}
		after = events[len(events)-1].Seq
	}
	if run.Live() || !state.Closed {
		return nil
	}
	if !s.Sealed {
		if err := j.Seal(ctx, ref); err != nil {
			return err
		}
	}
	if err := a.layout.takeBdd(runID); err != nil {
		return err
	}
	a.mu.Lock()
	delete(a.unsealed, runID)
	a.mu.Unlock()
	return nil
}

// sourceKey names an event of the run store in the journal.
func sourceKey(seq int64) string { return fmt.Sprintf("e%d", seq) }

// record appends events, which follow the stream's last one. One that the
// protocol cannot carry is replaced by a notice that says so.
func record(ctx context.Context, j *journal.Journal, ref remote.RunRef, events []runs.Event) error {
	entries := make([]journal.Entry, len(events))
	for i, ev := range events {
		entries[i] = journal.Entry{SourceKey: sourceKey(ev.Seq), Kind: ev.Kind, Payload: ev.Payload}
	}
	last, err := j.Append(ctx, ref, entries...)
	if errors.Is(err, journal.ErrTooLarge) || errors.Is(err, journal.ErrInvalid) {
		for i, e := range entries {
			last, err = j.Append(ctx, ref, e)
			if errors.Is(err, journal.ErrTooLarge) || errors.Is(err, journal.ErrInvalid) {
				text, _ := json.Marshal(map[string]string{"text": fmt.Sprintf(
					"Lunar could not carry over an entry of the session here (%d bytes): %v", len(events[i].Payload), err)})
				last, err = j.Append(ctx, ref, journal.Entry{SourceKey: e.SourceKey, Kind: "notice", Payload: text})
			}
			if err != nil {
				return err
			}
		}
	}
	if err != nil {
		return err
	}
	if want := uint64(events[len(events)-1].Seq); last != want {
		return fmt.Errorf("the journal ends at event %d, expected %d", last, want)
	}
	return nil
}

// status is what the relay reports of one run.
func (a *agents) status(ctx context.Context, run runs.Run) (remote.RunStatus, error) {
	st := remote.RunStatus{Run: refOf(run.ID), State: remote.RunStarting, EndReason: string(run.EndReason),
		Disconnected: run.Disconnected, RuntimeSession: run.RuntimeSession}
	switch run.State {
	case runs.Ready:
		st.State = remote.RunReady
	case runs.Ended:
		st.State = remote.RunEnded
	}
	var err error
	if st.Operation, err = a.runs.RequestKey(ctx, run.ID); err != nil {
		return st, err
	}
	in, err := a.runs.Input(ctx, run.ID, runs.Kickoff)
	if err != nil {
		return st, err
	}
	if in != nil {
		st.Kickoff = string(in.State)
	}
	if in, err = a.runs.Input(ctx, run.ID, runs.Queue); err != nil {
		return st, err
	}
	if in != nil && in.State != runs.Queued && in.State != runs.Cancelled {
		got := inputStatus(*in)
		st.Input = &got
	}
	if st.AcceptsInput, err = a.control.Accepts(ctx, run); err != nil {
		return st, err
	}
	j, err := a.journal()
	if err != nil {
		return st, err
	}
	s, err := j.Stream(ctx, st.Run)
	if err != nil && !errors.Is(err, journal.ErrNotFound) {
		return st, err
	}
	st.LastSeq, st.Complete = s.LastSeq, s.Sealed && run.State == runs.Ended
	if st.PendingNotes, err = j.Waiting(ctx, st.Run); err != nil || !run.Live() {
		return st, err
	}
	st.Prompts, err = a.prompts(ctx, run.ID)
	return st, err
}

// statuses reports every run.
func (a *agents) statuses(ctx context.Context) ([]remote.RunStatus, error) {
	if err := a.ready(); err != nil {
		return nil, err
	}
	all, err := a.runs.All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]remote.RunStatus, 0, len(all))
	for _, run := range all {
		st, err := a.status(ctx, run)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

// continuationSource resolves the exact original launch in this relay's namespace.
func (a *agents) continuationSource(ctx context.Context, args remote.ContinuationArgs) (runs.Run, error) {
	ref := args.Source
	if ref.Run.Generation != 1 || remote.ValidID(ref.Run.Run) != nil || remote.ValidID(ref.Operation) != nil ||
		args.Start != string(runs.StartNative) && args.Start != string(runs.StartHandoff) {
		return runs.Run{}, failure(remote.CodeInvalidArgs, remote.NotApplied, runs.ErrInvalid)
	}
	source, err := a.boundRun(ctx, ref.Run.Run, ref.Operation)
	if errors.Is(err, runs.ErrNotFound) || err == nil && (source.Live() || source.Cwd != args.Cwd ||
		ref.Session != "" && source.RuntimeSession != ref.Session ||
		args.Start == string(runs.StartNative) && (ref.Session == "" || source.Runtime != args.Runtime)) {
		return runs.Run{}, failure(remote.CodeNoSession, remote.NotApplied, launch.ErrNativeUnavailable)
	}
	if err != nil {
		return runs.Run{}, err
	}
	if args.Start == string(runs.StartNative) {
		reason, err := a.control.ProbeNative(ctx, source)
		if err != nil {
			return runs.Run{}, err
		}
		if reason != "" {
			return runs.Run{}, failure(reason, remote.NotApplied, launch.ErrNativeUnavailable)
		}
	}
	return source, nil
}

func (a *agents) checkContinuation(ctx context.Context, call remote.Call) (remote.Reply, error) {
	if err := a.ready(); err != nil {
		return remote.Reply{}, failure(remote.CodeFailed, remote.NotApplied, err)
	}
	var args remote.ContinuationArgs
	if err := json.Unmarshal(call.Args, &args); err != nil {
		return remote.Reply{}, failure(remote.CodeInvalidArgs, remote.NotApplied, err)
	}
	_, err := a.continuationSource(ctx, args)
	var refusal *remote.Error
	if err != nil && !errors.As(err, &refusal) {
		err = failure(remote.CodeFailed, remote.NotApplied, err)
	}
	return remote.Reply{}, err
}

// launch serves run.launch.
func (a *agents) launch(ctx context.Context, call remote.Call) (remote.Reply, error) {
	refuse := func(format string, args ...any) (remote.Reply, error) {
		return a.invalid(ctx, call, fmt.Errorf(format, args...))
	}
	if err := checkTarget(call); err != nil {
		return refuse("%w", err)
	}
	var args remote.LaunchArgs
	if err := json.Unmarshal(call.Args, &args); err != nil {
		return refuse("launch arguments: %w", err)
	}
	switch runs.StartMode(args.Start) {
	case "", runs.StartFresh:
		if args.Source != nil || args.Standing != "" {
			return refuse("a fresh run cannot have a continuation source")
		}
	case runs.StartNative, runs.StartHandoff:
		if args.Source == nil || args.Prompt != "" {
			return refuse("a continuation needs a source and an empty composer")
		}
	default:
		return refuse("this relay cannot start a session as %q", clip(args.Start))
	}
	if o := strings.TrimSpace(string(args.Options)); o != "" && o != "null" && o != "{}" {
		return refuse("this relay takes no runtime options")
	}
	if m := board.PermissionMode(args.Mode); m != board.ModeAuto && m != board.ModeYOLO {
		return refuse("a launch needs a permission mode, auto or yolo")
	}
	for _, v := range []string{args.Runtime, args.Model, args.Effort} {
		if len(v) > maxOption || strings.ContainsFunc(v, unicode.IsControl) {
			return refuse("a runtime, model or effort is not valid")
		}
	}
	return a.perform(ctx, call, func(ctx context.Context) error {
		if a.adapters[args.Runtime] == nil {
			return launch.ErrUnsupported
		}
		// The directory the user chose, or none: never another one.
		if info := inspectDir(args.Cwd); !filepath.IsAbs(args.Cwd) || info.State != remote.PathOK || info.Canonical != args.Cwd {
			if info.State == remote.PathOK {
				return fmt.Errorf("%w: %s is not the canonical path of a directory", runs.ErrNoDirectory, args.Cwd)
			}
			return fmt.Errorf("%w: %s is %s", runs.ErrNoDirectory, args.Cwd, info.State)
		}
		a.environment()
		if data := a.context(ctx, *call.Run); data != nil {
			a.mu.Lock()
			a.contexts[call.Run.Run] = data
			a.mu.Unlock()
			defer func() {
				a.mu.Lock()
				delete(a.contexts, call.Run.Run)
				a.mu.Unlock()
			}()
		}
		p := launch.Prepared{RunID: call.Run.Run, Key: call.Operation, Dir: args.Cwd,
			Runtime: args.Runtime, Model: args.Model, Effort: args.Effort, Mode: board.PermissionMode(args.Mode),
			System: args.System, Prompt: args.Prompt}
		if args.Source != nil {
			source, err := a.continuationSource(ctx, remote.ContinuationArgs{
				Source: *args.Source, Cwd: args.Cwd, Runtime: args.Runtime, Start: args.Start})
			if err != nil {
				return err
			}
			if runs.StartMode(args.Start) == runs.StartNative && (p.Model != source.Model || p.Effort != source.Effort) {
				return runs.ErrInvalid
			}
			_, err = a.control.PreparedContinuation(ctx, p, runs.StartMode(args.Start), source, args.Standing)
			return err
		}
		_, err := a.control.LaunchPrepared(ctx, p)
		return err
	})
}

// stopRun serves run.stop.
func (a *agents) stopRun(ctx context.Context, call remote.Call) (remote.Reply, error) {
	if err := checkTarget(call); err != nil {
		return a.invalid(ctx, call, err)
	}
	// Settling a stop performs it, as often as it takes.
	return a.perform(ctx, call, func(context.Context) error { return nil })
}

func checkTarget(call remote.Call) error {
	if err := remote.ValidID(call.Operation); err != nil {
		return fmt.Errorf("operation: %w", err)
	}
	if call.Run == nil {
		return errors.New("a run generation is needed")
	}
	if err := remote.ValidID(call.Run.Run); err != nil {
		return fmt.Errorf("run: %w", err)
	}
	if call.Run.Generation != 1 {
		return errors.New("this relay serves generation 1 of a run")
	}
	return nil
}

// perform begins the operation of call, does it once however often it is asked,
// and answers with its outcome. It goes on when the connection is gone.
func (a *agents) perform(ctx context.Context, call remote.Call, do func(context.Context) error) (remote.Reply, error) {
	if err := a.ready(); err != nil {
		return a.earlier(ctx, call, err)
	}
	j, err := a.journal()
	if err != nil {
		return a.earlier(ctx, call, err)
	}
	a.mu.Lock()
	if a.stopped {
		a.mu.Unlock()
		return a.earlier(ctx, call, errors.New("the relay supervisor is stopping"))
	}
	a.active++
	a.wg.Add(1)
	a.mu.Unlock()
	release := func() {
		a.mu.Lock()
		a.active--
		a.mu.Unlock()
		a.wg.Done()
	}
	work := context.WithoutCancel(ctx)
	reply, begun, err := j.Begin(work, call)
	if !begun {
		release()
		var own *remote.Error
		switch {
		case err == nil || errors.As(err, &own):
			return reply, err
		case errors.Is(err, journal.ErrReused):
			return remote.Reply{}, reused(err)
		}
		return a.earlier(ctx, call, err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer a.wg.Done()
		// settle takes over the count of active commands.
		if err := a.settle(work, call, do(work)); err != nil {
			a.logf("%s of run %s: %v", call.Op, call.Run.Run, err)
		}
		select {
		case a.kick <- struct{}{}:
		default:
		}
	}()
	if _, bound := remote.StopLaunch(call.Operation); call.Op == remote.OpStop && bound {
		return remote.Reply{Pending: true}, nil
	}
	late := time.NewTimer(answerWithin)
	defer late.Stop()
	select {
	case <-done:
	case <-late.C:
	case <-ctx.Done():
	}
	if reply, err = j.Operation(work, call.Operation); errors.Is(err, journal.ErrStorage) {
		return remote.Reply{}, failure(remote.CodeStorage, remote.Unknown, err)
	}
	return reply, err
}

// invalid refuses a call whose arguments or target are not valid. That says
// nothing about an operation begun before under the same ID, which may be running.
func (a *agents) invalid(ctx context.Context, call remote.Call, cause error) (remote.Reply, error) {
	return a.refuse(ctx, call, remote.CodeInvalidArgs, cause)
}

// refuse answers a call that is not begun, with code unless its operation was
// begun before.
func (a *agents) refuse(ctx context.Context, call remote.Call, code string, cause error) (remote.Reply, error) {
	refusal := failure(code, remote.NotApplied, cause)
	if remote.ValidID(call.Operation) != nil {
		// No operation has such an ID.
		return remote.Reply{}, refusal
	}
	return a.recorded(ctx, call, cause, refusal)
}

// earlier answers a call that could not be begun because of cause.
func (a *agents) earlier(ctx context.Context, call remote.Call, cause error) (remote.Reply, error) {
	return a.recorded(ctx, call, cause, failure(remote.CodeStorage, remote.NotApplied, cause))
}

// reused is Unknown, not refused: the operation of that ID may be running.
func reused(err error) *remote.Error {
	return failure(remote.CodeOperationReused, remote.Unknown, err)
}

// recorded answers a call that is not begun, because of cause, from the journal.
// Only if that says that the operation never arrived is the answer refusal.
func (a *agents) recorded(ctx context.Context, call remote.Call, cause error, refusal *remote.Error) (remote.Reply, error) {
	unknown := failure(remote.CodeStorage, remote.Unknown, cause)
	j, err := a.journal()
	if err != nil {
		return remote.Reply{}, unknown
	}
	reply, err := j.Answer(ctx, call)
	var own *remote.Error
	switch {
	case err == nil || errors.As(err, &own):
		return reply, err
	case errors.Is(err, journal.ErrReused):
		return remote.Reply{}, reused(err)
	case errors.Is(err, journal.ErrNotFound):
		return remote.Reply{}, refusal
	}
	return remote.Reply{}, unknown
}

// settle finds out what became of a begun command, which the caller counted as
// active, and records it. cause is why performing it failed, if it did and this
// process did it. A command whose outcome is not certain yet stays pending, and
// supervise settles it again.
func (a *agents) settle(ctx context.Context, call remote.Call, cause error) error {
	var run runs.Run
	var sent *remote.InputStatus
	var refused *remote.Error
	var err error
	settled := false
	switch call.Op {
	case remote.OpLaunch:
		run, refused, settled, err = a.launched(ctx, call, cause)
	case remote.OpStop:
		run, refused, settled, err = a.ended(ctx, call)
	case remote.OpInput:
		sent, refused, settled, err = a.sent(ctx, call, cause)
	case remote.OpInputVoid:
		refused, settled = errVoided, true
	case remote.OpTrust, remote.OpRespond, remote.OpInterrupt:
		run, refused, settled, err = a.decided(ctx, call, cause)
	default:
		err = fmt.Errorf("operation %s is of an unknown kind %q", call.Operation, call.Op)
	}
	if settled && err == nil {
		err = a.finish(ctx, call, run, sent, refused)
		settled = err == nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.active--
	if !settled {
		a.unsettled[call.Operation] = call
	}
	return err
}

// finish records the outcome of a command: refused, or else sent, or else the state
// of run.
func (a *agents) finish(ctx context.Context, call remote.Call, run runs.Run, sent *remote.InputStatus, refused *remote.Error) error {
	j, err := a.journal()
	if err != nil {
		return err
	}
	if refused != nil {
		return j.Finish(ctx, call.Operation, remote.Reply{}, refused)
	}
	var result any = sent
	if sent == nil {
		if result, err = a.status(ctx, run); err != nil {
			return err
		}
	}
	reply, err := marshalReply(result)
	if err != nil {
		return err
	}
	return j.Finish(ctx, call.Operation, reply, nil)
}

func (a *agents) boundRun(ctx context.Context, id, operation string) (runs.Run, error) {
	run, err := a.runs.Run(ctx, id)
	if err != nil {
		return runs.Run{}, err
	}
	key, err := a.runs.RequestKey(ctx, id)
	if err == nil && key != operation {
		err = runs.ErrNotFound
	}
	return run, err
}

// launched tells what became of a launch from the run store: a run reserved
// under its operation, or none, which means that nothing was started.
func (a *agents) launched(ctx context.Context, call remote.Call, cause error) (run runs.Run, refused *remote.Error, settled bool, err error) {
	id := call.Run.Run
	run, err = a.boundRun(ctx, id, call.Operation)
	if errors.Is(err, runs.ErrNotFound) {
		if _, err := a.runs.Run(ctx, id); err == nil {
			return run, failure(remote.CodeRunExists, remote.Failed, errors.New("another operation launched this run")), true, nil
		} else if !errors.Is(err, runs.ErrNotFound) {
			return run, nil, false, err
		}
		if cause == nil {
			cause = errors.New("the relay stopped before the launch began")
		}
		var refusal *remote.Error
		if errors.As(cause, &refusal) {
			return run, refusal, true, nil
		}
		return run, failure(launchCode(cause), remote.NotApplied, cause), true, nil
	}
	if err != nil {
		return run, nil, false, err
	}
	a.mu.Lock()
	a.unsealed[id] = true
	a.mu.Unlock()
	if err := a.forward(ctx, id); err != nil {
		// It is tried again with every drive, and does not undo the launch.
		a.logf("run %s: %v", id, err)
	}
	switch {
	case run.State == runs.Reserved:
		// Whether its process runs cannot be told yet.
		return run, nil, false, cause
	case run.EndReason == runs.SpawnFailed:
		if cause == nil {
			cause = errors.New("the run ended before its process was seen to start")
		}
		return run, failure(remote.CodeLaunchFailed, remote.Failed, cause), true, nil
	}
	return run, nil, true, nil
}

// ended ends the run of a stop, if it has not ended, and no other.
func (a *agents) ended(ctx context.Context, call remote.Call) (run runs.Run, refused *remote.Error, settled bool, err error) {
	if operation, bound := remote.StopLaunch(call.Operation); bound {
		run, err = a.boundRun(ctx, call.Run.Run, operation)
		if err != nil && !errors.Is(err, runs.ErrNotFound) {
			return run, nil, false, err
		}
	}
	if err == nil {
		run, err = a.control.End(ctx, call.Run.Run)
	}
	if errors.Is(err, runs.ErrNotFound) {
		return run, failure(remote.CodeNotFound, remote.NotApplied, errors.New("this relay has no such run")), true, nil
	}
	if err != nil {
		return run, nil, false, err
	}
	if err := a.forward(ctx, run.ID); err != nil {
		a.logf("run %s: %v", run.ID, err)
	}
	return run, nil, true, nil
}

func launchCode(err error) string {
	switch {
	case errors.Is(err, launch.ErrUnsupported):
		return remote.CodeUnsupportedRuntime
	case errors.Is(err, launch.ErrUnsupportedInput):
		return remote.CodeUnsupportedInput
	case errors.Is(err, runs.ErrNoDirectory):
		return remote.CodeInvalidDirectory
	case errors.Is(err, runs.ErrNoTmux):
		return remote.CodeMissingTool
	case errors.Is(err, runs.ErrInvalid):
		return remote.CodeInvalidArgs
	}
	return remote.CodeFailed
}

// failure makes the error a call is answered with.
func failure(code string, outcome remote.Outcome, err error) *remote.Error {
	return remote.Errorf(code, outcome, "%s", clip(err.Error()))
}

// clip shortens text for a message, within the protocol's limit.
func clip(s string) string {
	const most = 1000
	if len(s) > most {
		s = strings.ToValidUTF8(s[:most], "") + "…"
	}
	return s
}

// working excludes live runs and journaled operations waiting for reconciliation.
// With admission fenced, the remaining asynchronous writers can only finish.
func (a *agents) working() bool {
	a.mu.Lock()
	active, control := a.active, a.control
	a.mu.Unlock()
	return active != 0 || control != nil && control.Settling()
}

func (a *agents) checkpoint(ctx context.Context) error {
	if err := a.readyContext(ctx); err != nil {
		return err
	}
	a.mu.Lock()
	ids := make([]string, 0, len(a.unsealed))
	for id := range a.unsealed {
		ids = append(ids, id)
	}
	a.mu.Unlock()
	for _, id := range ids {
		if err := a.forward(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// recover restores the existing stores and observations before any background
// poll or controller can send input. Pending outcomes use restart settlement.
func (a *agents) recover(ctx context.Context) error {
	if _, err := os.Lstat(filepath.Join(a.layout.Runs, "db.sqlite")); err != nil {
		return err
	}
	if err := a.openStores(ctx, true); err != nil {
		return err
	}
	all, err := a.runs.All(ctx)
	if err != nil {
		return err
	}
	for _, run := range all {
		if run.Live() && (run.Remote != nil || run.Socket != a.layout.TmuxSocket || a.adapters[run.Runtime] == nil) {
			return fmt.Errorf("run %s has an unsupported namespace or runtime", run.ID)
		}
	}
	if err := a.runs.Reconcile(ctx); err != nil {
		return err
	}
	live := make(map[string]bool)
	for id := range a.unsealed {
		run, err := a.runs.Run(ctx, id)
		if err != nil {
			return err
		}
		live[id] = run.Live()
		if err := a.control.Recover(ctx, id); err != nil {
			return err
		}
	}
	if err := a.settlePending(ctx, live); err != nil {
		return err
	}
	return a.checkpoint(ctx)
}
