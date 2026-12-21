// Package boardhost runs the bdd commands of agents on SSH machines on the board
// of their profile, here where the board is. It is the controller's side of
// remote.OpBoard, OpBoardContext and OpBoardNote.
//
// A command runs in this process with bdd's embedded runner under its delegated
// profile: no shell and no other process is started, no hook runs, no path that
// the agent names is opened, and the workspace and the actor are set here. Within
// that the agent may do anything to the board, other cards included.
//
// Whether it may at all is decided for each command, just before it runs: its run
// must have been reserved for the relay that the connection is with, must not
// have ended, and the trust that Config.Authorize names must be the one the run was
// started under. Nothing is handed out that could be used later or elsewhere, so
// there is nothing to renew or to expire: a new connection carries on. A run that
// ended, or whose trust was taken back, has no access from then on, also if the
// machine is trusted again and nobody asked in between.
//
// Which run asks is what the relay says. It checks that the command comes from the
// run's own session, but the trust is in the machine's account as a whole: see
// docs/SSH_RELAY_SUPERVISOR.md.
package boardhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/apogeedev/bdd/cli"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

const (
	// DefaultTimeout bounds a command, waiting for its turn included.
	DefaultTimeout = time.Minute
	// maxSeen is how many operations are remembered, to run none twice.
	maxSeen = 4096
)

// Config is a board and who may use it.
type Config struct {
	// Workspace is the data root, whose .bdd is the board.
	Workspace string
	// Run reads a run from the profile's run store.
	Run func(ctx context.Context, id string) (runs.Run, error)
	// Notes is where the delivery of notes is recorded: the profile's run store.
	// Without it OpBoardContext and OpBoardNote are not served.
	Notes *runs.Manager
	// Authorize returns the trust under which the agents of a relay may use the
	// board now, or why they may not. Only runs with that runs.RemoteTarget.Trust
	// may. It is asked for each command, and must check that the trust is in the
	// machine and account that from.Identity names.
	Authorize func(ctx context.Context, from runs.Source) (trust string, err error)
	// Enter, if set, waits until the board may be written, and returns what to
	// call after.
	Enter func(context.Context) (func(), error)
	// Timeout is DefaultTimeout if zero.
	Timeout time.Duration
}

// Host runs commands on one board. It is safe for concurrent use.
type Host struct {
	cfg Config
	// turn is held by the command that runs. bdd's writers do not all wait for
	// each other: some of several at once would fail with a locked database.
	turn chan struct{}

	mu     sync.Mutex
	closed bool
	active map[*command]struct{}
	seen   map[string]bool
	order  []string // seen, oldest first
}

type command struct {
	machine string
	cancel  context.CancelFunc
	done    chan struct{}
}

// New returns a Host that serves until Close.
func New(cfg Config) *Host {
	if cfg.Timeout == 0 {
		cfg.Timeout = DefaultTimeout
	}
	return &Host{cfg: cfg, turn: make(chan struct{}, 1), active: map[*command]struct{}{}, seen: map[string]bool{}}
}

// Handler serves the relay that a connection was verified to lead to. That, and
// nothing the relay says later, is what a run is checked against: the relays of
// all machines that a destination has led to can call themselves the same.
func (h *Host) Handler(from runs.Source) remote.Handler {
	return remote.HandlerFunc(func(ctx context.Context, call remote.Call) (remote.Reply, error) {
		switch {
		case call.Op == remote.OpBoard:
			return h.serve(ctx, from, call)
		case call.Op == remote.OpBoardContext && h.cfg.Notes != nil:
			return h.context(ctx, from, call)
		case call.Op == remote.OpBoardNote && h.cfg.Notes != nil:
			return h.note(ctx, from, call)
		}
		return remote.Reply{}, refuse(remote.CodeUnsupportedOp, "Lunar does not serve that operation")
	})
}

// Revoke cancels the commands of a machine and waits until they have ended. Call
// it once Authorize refuses the machine: no command of it runs after that.
func (h *Host) Revoke(machine string) {
	h.end(func(c *command) bool { return c.machine == machine })
}

// Cancel refuses later commands and cancels those that run.
func (h *Host) Cancel() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for c := range h.active {
		c.cancel()
	}
}

// Close is Cancel that waits until every command has ended.
func (h *Host) Close() {
	h.Cancel()
	h.end(func(*command) bool { return true })
}

func (h *Host) end(match func(*command) bool) {
	var waits []chan struct{}
	h.mu.Lock()
	for c := range h.active {
		if match(c) {
			c.cancel()
			waits = append(waits, c.done)
		}
	}
	h.mu.Unlock()
	for _, done := range waits {
		<-done
	}
}

func refuse(code, format string, args ...any) *remote.Error {
	return remote.Errorf(code, remote.NotApplied, format, args...)
}

func (h *Host) serve(ctx context.Context, from runs.Source, call remote.Call) (remote.Reply, error) {
	var args remote.BoardArgs
	switch {
	case call.Run == nil || call.Operation == "":
		return remote.Reply{}, refuse(remote.CodeInvalidArgs, "a run and an operation are needed")
	case json.Unmarshal(call.Args, &args) != nil:
		return remote.Reply{}, refuse(remote.CodeInvalidArgs, "the command cannot be read")
	}
	if err := args.Validate(); err != nil {
		return remote.Reply{}, refuse(remote.CodeInvalidArgs, "%v", err)
	}

	ctx, leave, err := h.enter(ctx, from)
	if err != nil {
		return remote.Reply{}, err
	}
	defer leave()
	run, err := h.authorize(ctx, from, *call.Run)
	if err != nil {
		return remote.Reply{}, err
	}
	if h.cfg.Notes != nil {
		// The command may write a note that could be taken for one left begun.
		if err := h.settle(ctx, run); err != nil {
			return remote.Reply{}, errNotes
		}
	}
	h.mu.Lock()
	closed, first := h.closed, h.first(run.ID+"/"+call.Operation)
	h.mu.Unlock()
	switch {
	case closed:
		return remote.Reply{}, errClosing
	case !first:
		return remote.Reply{}, remote.Errorf(remote.CodeOperationReused, remote.Unknown, "this command was run before")
	}
	result, err := h.run(ctx, run, args)
	if err != nil {
		return remote.Reply{}, err
	}
	return replyOf(result)
}

func replyOf(v any) (remote.Reply, error) {
	raw, err := json.Marshal(v)
	return remote.Reply{Result: raw}, err
}

// enter waits for the turn of a command of a machine. Until leave is called,
// Revoke and Close find the command, cancel ctx and wait for it.
func (h *Host) enter(ctx context.Context, from runs.Source) (_ context.Context, leave func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, h.cfg.Timeout)
	undo := []func(){cancel}
	release := func() {
		for _, f := range slices.Backward(undo) {
			f()
		}
	}
	defer func() {
		if err != nil {
			release()
		}
	}()
	// Known to Revoke and Close before it is authorized, so that they either
	// find it or have already made it be refused.
	c := &command{machine: from.Relay.Machine, cancel: cancel, done: make(chan struct{})}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, nil, errClosing
	}
	h.active[c] = struct{}{}
	h.mu.Unlock()
	undo = append(undo, func() {
		h.mu.Lock()
		delete(h.active, c)
		h.mu.Unlock()
		close(c.done)
	})
	select {
	case h.turn <- struct{}{}:
		undo = append(undo, func() { <-h.turn })
	case <-ctx.Done():
		return nil, nil, errBusy
	}
	if h.cfg.Enter != nil {
		done, err := h.cfg.Enter(ctx)
		if err != nil {
			return nil, nil, errBusy
		}
		undo = append(undo, done)
	}
	if h.cfg.Notes != nil {
		unlock, err := h.cfg.Notes.LockRemoteNotes(ctx)
		if err != nil && ctx.Err() == nil {
			return nil, nil, errNotes
		} else if err != nil {
			return nil, nil, errBusy
		}
		undo = append(undo, unlock)
	}
	return ctx, release, nil
}

var (
	errClosing = refuse(remote.CodeClosing, "Lunar is closing this board")
	errBusy    = refuse(remote.CodeBusy, "Lunar was busy with this board")
)

// first records an operation, and reports whether it is new. h.mu is held.
func (h *Host) first(operation string) bool {
	if h.seen[operation] {
		return false
	}
	if len(h.order) >= maxSeen {
		delete(h.seen, h.order[0])
		h.order = h.order[1:]
	}
	h.seen[operation] = true
	h.order = append(h.order, operation)
	return true
}

// authorize finds the run that asks, if it may use the board now. What it says of
// a run of another relay is what it says of one that does not exist.
func (h *Host) authorize(ctx context.Context, from runs.Source, ref remote.RunRef) (runs.Run, error) {
	run, err := h.find(ctx, from, ref)
	if err != nil {
		return run, err
	}
	return run, h.allow(ctx, from, run)
}

// find finds the run that a relay names, if it is one of that relay.
func (h *Host) find(ctx context.Context, from runs.Source, ref remote.RunRef) (runs.Run, error) {
	run, err := h.cfg.Run(ctx, ref.Run)
	switch {
	case ctx.Err() != nil:
		return run, errBusy
	case err != nil && !errors.Is(err, runs.ErrNotFound):
		return run, refuse(remote.CodeStorage, "Lunar cannot read its sessions")
	case err != nil || run.Remote == nil || !run.Remote.At(from) || run.Remote.Ref(run.ID) != ref:
		return run, refuse(remote.CodeNotAuthorized, "Lunar does not know this session")
	}
	return run, nil
}

// allow reports why a run may not use the board now, or nil.
func (h *Host) allow(ctx context.Context, from runs.Source, run runs.Run) error {
	if !run.Live() {
		return refuse(remote.CodeNotAuthorized, "this session has ended in Lunar")
	}
	trust, err := h.cfg.Authorize(ctx, from)
	switch {
	case err != nil && ctx.Err() != nil:
		return errBusy
	case err != nil:
		return refuse(remote.CodeNotAuthorized, "Lunar's user does not trust this machine with the board")
	case trust == "" || run.Remote.Trust != trust:
		return refuse(remote.CodeNotAuthorized, "the trust that this session was started under was taken back; a new session is needed")
	}
	return nil
}

// Actor is who the changes of a run are recorded as: the run that the relay named.
func Actor(run runs.Run) string { return "lunar-" + run.Runtime + "-" + run.ID }

func (h *Host) run(ctx context.Context, run runs.Run, args remote.BoardArgs) (result remote.BoardResult, err error) {
	defer func() {
		// What an agent sends must not be able to end Lunar.
		if r := recover(); r != nil {
			result, err = remote.BoardResult{}, remote.Errorf(remote.CodeFailed, remote.Unknown, "the command failed inside Lunar")
		}
	}()
	out := &output{left: remote.MaxBoardOutput}
	// bdd takes in all of its stdin before it opens the board, and fails if it
	// cannot, so a command that lacked its input has done nothing.
	var stdin io.Reader = bytes.NewReader(args.Stdin)
	lacking := false
	if args.Stdin == nil {
		stdin = readerFunc(func([]byte) (int, error) {
			lacking = true
			return 0, errors.New("the input was not sent")
		})
	}
	result.Exit = cli.Runner{
		Workspace: h.cfg.Workspace,
		Actor:     Actor(run),
		Stdin:     stdin,
		Stdout:    out.to(&out.stdout),
		Stderr:    out.to(&out.stderr),
		Profile:   cli.ProfileDelegated,
	}.Run(ctx, args.Args)
	switch {
	case lacking && result.Exit != cli.ExitSuccess:
		return result, refuse(remote.CodeInputNeeded, "the command reads its input, which was not sent")
	case result.Exit != cli.ExitSuccess && ctx.Err() != nil:
		return result, remote.Errorf(remote.CodeCancelled, remote.Unknown, "the command was interrupted")
	case out.over:
		// Part of it could pass for the whole.
		result.Exit = max(result.Exit, cli.ExitOther)
		result.Stderr = fmt.Appendf(nil, "bdd: the command ran, but its output is over %d MiB and is not shown; ask for less\n", remote.MaxBoardOutput>>20)
	default:
		result.Stdout, result.Stderr = out.stdout.Bytes(), out.stderr.Bytes()
	}
	return result, nil
}

// output keeps what a command writes, up to a limit for both streams.
type output struct {
	mu             sync.Mutex
	stdout, stderr bytes.Buffer
	left           int
	over           bool
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func (o *output) to(b *bytes.Buffer) io.Writer {
	return writerFunc(func(p []byte) (int, error) {
		o.mu.Lock()
		defer o.mu.Unlock()
		if len(p) > o.left {
			o.over, o.left = true, 0
			return len(p), nil
		}
		o.left -= len(p)
		return b.Write(p)
	})
}
