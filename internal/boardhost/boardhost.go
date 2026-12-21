// Package boardhost runs the bdd commands of agents on SSH machines on the board
// of their profile, here where the board is. It is the controller's side of
// remote.OpBoard.
//
// A command runs in this process with bdd's embedded runner under its delegated
// profile: no shell and no other process is started, no hook runs, no path that
// the agent names is opened, and the workspace and the actor are set here. Within
// that the agent may do anything to the board, other cards included.
//
// Whether it may at all is decided for each command, just before it runs: its run
// must have been reserved for the relay that the connection is with, must not
// have ended, and Config.Authorize must agree. Nothing is handed out that could
// be used later or elsewhere, so there is nothing to renew or to expire: a new
// connection carries on, and a run that ended has no access from then on.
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
	// Authorize reports why the agents on a machine may not use the board now, or
	// nil. It is asked for each command.
	Authorize func(ctx context.Context, machine string) error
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

// Handler serves the relay that a connection was made to as id. That identity,
// and nothing the relay says later, is what a run is checked against.
func (h *Host) Handler(id remote.Identity) remote.Handler {
	return remote.HandlerFunc(func(ctx context.Context, call remote.Call) (remote.Reply, error) {
		if call.Op != remote.OpBoard {
			return remote.Reply{}, refuse(remote.CodeUnsupportedOp, "Lunar does not serve that operation")
		}
		return h.serve(ctx, id, call)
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

func (h *Host) serve(ctx context.Context, id remote.Identity, call remote.Call) (remote.Reply, error) {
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

	ctx, cancel := context.WithTimeout(ctx, h.cfg.Timeout)
	defer cancel()
	// Known to Revoke and Close before it is authorized, so that they either
	// find it or have already made it be refused.
	c := &command{machine: id.Machine, cancel: cancel, done: make(chan struct{})}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return remote.Reply{}, errClosing
	}
	h.active[c] = struct{}{}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.active, c)
		h.mu.Unlock()
		close(c.done)
	}()

	select {
	case h.turn <- struct{}{}:
		defer func() { <-h.turn }()
	case <-ctx.Done():
		return remote.Reply{}, errBusy
	}
	if h.cfg.Enter != nil {
		leave, err := h.cfg.Enter(ctx)
		if err != nil {
			return remote.Reply{}, errBusy
		}
		defer leave()
	}
	run, err := h.authorize(ctx, id, *call.Run)
	if err != nil {
		return remote.Reply{}, err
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
	return h.run(ctx, run, args)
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
func (h *Host) authorize(ctx context.Context, id remote.Identity, ref remote.RunRef) (runs.Run, error) {
	run, err := h.cfg.Run(ctx, ref.Run)
	switch {
	case ctx.Err() != nil:
		return run, errBusy
	case err != nil && !errors.Is(err, runs.ErrNotFound):
		return run, refuse(remote.CodeStorage, "Lunar cannot read its sessions")
	case err != nil || run.Remote == nil || !run.Remote.At(id) || run.Remote.Ref(run.ID) != ref:
		return run, refuse(remote.CodeNotAuthorized, "Lunar does not know this session")
	case !run.Live():
		return run, refuse(remote.CodeNotAuthorized, "this session has ended in Lunar")
	}
	if err := h.cfg.Authorize(ctx, id.Machine); err != nil {
		if ctx.Err() != nil {
			return run, errBusy
		}
		return run, refuse(remote.CodeNotAuthorized, "Lunar's user does not trust this machine with the board")
	}
	return run, nil
}

// Actor is who the changes of a run are recorded as: the run that the relay named.
func Actor(run runs.Run) string { return "lunar-" + run.Runtime + "-" + run.ID }

func (h *Host) run(ctx context.Context, run runs.Run, args remote.BoardArgs) (reply remote.Reply, err error) {
	defer func() {
		// What an agent sends must not be able to end Lunar.
		if r := recover(); r != nil {
			reply, err = remote.Reply{}, remote.Errorf(remote.CodeFailed, remote.Unknown, "the command failed inside Lunar")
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
	result := remote.BoardResult{Exit: cli.Runner{
		Workspace: h.cfg.Workspace,
		Actor:     Actor(run),
		Stdin:     stdin,
		Stdout:    out.to(&out.stdout),
		Stderr:    out.to(&out.stderr),
		Profile:   cli.ProfileDelegated,
	}.Run(ctx, args.Args)}
	switch {
	case lacking && result.Exit != cli.ExitSuccess:
		return remote.Reply{}, refuse(remote.CodeInputNeeded, "the command reads its input, which was not sent")
	case result.Exit != cli.ExitSuccess && ctx.Err() != nil:
		return remote.Reply{}, remote.Errorf(remote.CodeCancelled, remote.Unknown, "the command was interrupted")
	case out.over:
		// Part of it could pass for the whole.
		result.Exit = max(result.Exit, cli.ExitOther)
		result.Stderr = fmt.Appendf(nil, "bdd: the command ran, but its output is over %d MiB and is not shown; ask for less\n", remote.MaxBoardOutput>>20)
	default:
		result.Stdout, result.Stderr = out.stdout.Bytes(), out.stderr.Bytes()
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return remote.Reply{}, err
	}
	return remote.Reply{Result: raw}, nil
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
