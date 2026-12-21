// Package remotehost runs the remote runs of one data root: it launches those the
// run store holds reserved, brings their status and events into it, and ends
// them, over the connections that the application has to its machines.
//
// The run store is the only state. A run is reserved there before anything is
// sent, under an operation ID that its relay keeps, so whatever is interrupted,
// here or on the way, is found out by asking for that ID. What was not answered
// is unknown, never failed, and the run keeps its card. Only the machine and account
// that a run was reserved on can answer for it: when the user lets the SSH
// destination lead to another, that one is asked nothing about the run.
//
// Any number of processes may have the data root open. One of them, the holder of
// Config.Lock, follows the runs; when it ends another takes over from the store.
// All can check directories, wait for a launch and stop a run.
package remotehost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/connmgr"
	"github.com/apogeedev/lunar/internal/runs"
)

const (
	defaultPoll    = time.Second
	defaultConfirm = 15 * time.Second
	defaultCall    = 30 * time.Second
	// defaultAct is less than the page waits for an answer.
	defaultAct = 12 * time.Second
	// asleep is a gap between ticks after which the computer must have slept.
	asleep = 30 * time.Second
	// inDoubtAfter is how long a follow-up may be on its way before its delivery
	// is shown as unknown, as launch.Options.AckTimeout is for a local one.
	inDoubtAfter = 30 * time.Second
	// storeEvery is how often a wait reads the run store.
	storeEvery = 100 * time.Millisecond
)

// Link is what a Connector must return: a connection to a relay, on which nothing
// but this package receives events. *connmgr.DeployLink is one. Connect with
// runsync.Limits.
type Link interface {
	connmgr.Link
	Relay() *remote.Conn
}

// Board is what a Host reads of the board.
type Board interface {
	RemoteTarget(ctx context.Context, id board.TargetID) (board.RemoteTarget, board.RemoteMachine, error)
	RemoteMachines(context.Context) ([]board.RemoteMachine, error)
}

// Access is what the user allows on the machines, and the only way to them.
type Access interface {
	// PrepareLaunch is launch.RemoteHost.Prepare.
	PrepareLaunch(ctx context.Context, id board.TargetID) (board.RemoteLaunch, error)
	// Follow makes what Conns knows of a machine follow what the user allows now,
	// and fails if its use is not allowed. It contacts nothing.
	Follow(id board.MachineID, destination string) error
	// Lease gives the connection to a machine, connecting if needed.
	Lease(ctx context.Context, id board.MachineID) (*connmgr.Lease, error)
}

// Config configures a Host. Runs, Board, Installation, Access, Conns and Lock are
// required.
type Config struct {
	Runs  *runs.Manager
	Board Board
	// Installation is the data root's own. Runs of another are left alone.
	Installation board.Installation
	Access       Access
	// CheckRuntime validates the selection on the same lease used for launch.
	// Transient failures wrap launch.ErrRemoteUnavailable.
	CheckRuntime func(context.Context, board.MachineID, *connmgr.Lease, string, string, string) error
	// CheckHandoffRuntime requires the remote account to offer the new selection.
	CheckHandoffRuntime func(context.Context, board.MachineID, *connmgr.Lease, string, string, string) error
	// Conns are the connections behind Access, whose links must be of type Link.
	// They are shared with other users. Its Inventory must ask Host.Demand.
	Conns *connmgr.Manager
	// Lock is a file that lets one process per data root follow the runs.
	Lock string
	// Poll is how often a relay is asked for its status; 1 s by default. Events
	// arrive by themselves.
	Poll time.Duration
	// ConfirmWithin bounds Confirm; 15 s by default.
	ConfirmWithin time.Duration
	// NotesWithin bounds how long the end of a run waits for notes that its agent
	// left on the machine to reach the board; a minute by default.
	NotesWithin time.Duration
	// CallTimeout bounds each call to a relay; 30 s by default. A relay that does
	// not answer for so long is taken for disconnected.
	CallTimeout time.Duration
	// InDoubtAfter is how long a follow-up waits for the relay's word before its
	// delivery is shown as unknown; 30 s by default. The relay is still asked.
	InDoubtAfter time.Duration
	// ActWithin bounds Act, connecting included; 12 s by default. The outcome of
	// what takes longer is found out later.
	ActWithin time.Duration
}

// Host implements launch.RemoteHost. It is safe for concurrent use.
type Host struct {
	cfg Config

	// ticking is held by Tick, Quiesce and Close, which alone use these.
	ticking  sync.Mutex
	lock     *os.File
	resumed  bool // the last tick was followed by Quiesce
	lastTick time.Time
	closed   bool
	serving  sync.WaitGroup

	mu       sync.Mutex
	demand   map[string]connmgr.Demand // by machine
	sessions map[string]*session
	stopping map[string]*stopDelivery
	failures []error
}

var _ launch.RemoteHost = (*Host)(nil)

// New makes a Host. It connects for live runs, due cleanup or a user action.
func New(cfg Config) *Host {
	if cfg.Poll <= 0 {
		cfg.Poll = defaultPoll
	}
	if cfg.ConfirmWithin <= 0 {
		cfg.ConfirmWithin = defaultConfirm
	}
	if cfg.NotesWithin <= 0 {
		cfg.NotesWithin = time.Minute
	}
	if cfg.CallTimeout <= 0 {
		cfg.CallTimeout = defaultCall
	}
	if cfg.InDoubtAfter <= 0 {
		cfg.InDoubtAfter = inDoubtAfter
	}
	if cfg.ActWithin <= 0 {
		cfg.ActWithin = defaultAct
	}
	return &Host{cfg: cfg, demand: map[string]connmgr.Demand{}, sessions: map[string]*session{}}
}

// Demand is what the remote runs need of a machine, while this process follows
// them. It is for the Inventory of Config.Conns.
func (h *Host) Demand(k connmgr.Key) connmgr.Demand {
	if k.Installation != string(h.cfg.Installation) {
		return connmgr.Demand{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.demand[k.Machine]
}

// Tick compares the live remote runs with the connections and starts what is
// missing. Call it often; it does not wait for a machine. What failed since the
// last call in the background is returned.
func (h *Host) Tick(ctx context.Context) error {
	h.ticking.Lock()
	defer h.ticking.Unlock()
	if h.closed {
		return nil
	}
	// By the wall clock: the monotonic one may stand still in sleep.
	now := time.Now().Round(0)
	slept := !h.lastTick.IsZero() && now.Sub(h.lastTick) > asleep
	h.lastTick = now

	live, err := h.work(ctx)
	if err != nil {
		return err
	}
	if len(live) == 0 && h.lock == nil {
		return nil
	}
	if held, err := h.acquire(); !held {
		return err
	}
	h.mu.Lock()
	errs := h.failures
	h.failures = nil
	h.mu.Unlock()
	errs = append(errs, h.cfg.Runs.ExpireRemoteInputs(ctx, now.Add(-h.cfg.InDoubtAfter)))

	h.setDemand(live)
	for machine := range live {
		if err := h.followMachine(ctx, machine); err != nil {
			errs = append(errs, err)
		}
	}
	h.cfg.Conns.Reconcile()
	if slept || h.resumed {
		// No delay of a retry applies.
		h.cfg.Conns.Wake()
	}
	h.resumed = false
	for machine, list := range live {
		snap, known := h.cfg.Conns.Snapshot(h.key(machine))
		switch {
		case snap.Connected && (h.Demand(h.key(machine)).Wants() || stopDue(list, snap.RemoteIdentity, now, snap.ConnectedAt)):
			h.serve(machine, "")
		case !snap.Connected && stopDue(list, snap.RemoteIdentity, now, time.Time{}) && !h.Demand(h.key(machine)).Wants():
			h.serve(machine, snap.RemoteIdentity)
		case !known || snap.Problem != nil:
			// The last check failed, though another may be under way.
			for _, run := range list {
				if run.Live() && !run.Disconnected {
					_, err := h.cfg.Runs.RemoteDisconnected(ctx, run.ID)
					errs = append(errs, err)
				}
			}
		}
	}
	return errors.Join(errs...)
}

// work groups this profile's live remote runs and pending cleanup by machine.
func (h *Host) work(ctx context.Context) (map[string][]runs.Run, error) {
	all, err := h.cfg.Runs.RemoteWork(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string][]runs.Run{}
	for _, run := range all {
		if run.Remote.Installation == string(h.cfg.Installation) {
			out[run.Remote.Machine] = append(out[run.Remote.Machine], run)
		}
	}
	return out, nil
}

func (h *Host) setDemand(live map[string][]runs.Run) {
	demand := map[string]connmgr.Demand{}
	for machine, list := range live {
		var d connmgr.Demand
		for _, run := range list {
			d.Unresolved = d.Unresolved || run.State == runs.Reserved
			d.Live = d.Live || run.Live() && run.State != runs.Reserved
			d.Terminating = d.Terminating || run.Live() && run.Remote.Stop != nil
			d.Orphans = d.Orphans || !run.Live()
		}
		demand[machine] = d
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.demand = demand
}

func (h *Host) key(machine string) connmgr.Key {
	return connmgr.Key{Installation: string(h.cfg.Installation), Machine: machine}
}

// follow is Access.Follow for the machine of a directory, which may have been
// removed since.
func (h *Host) follow(ctx context.Context, machine, target string) error {
	_, m, err := h.cfg.Board.RemoteTarget(ctx, board.TargetID(target))
	if err != nil {
		return err
	}
	if string(m.ID) != machine {
		return fmt.Errorf("remote directory %s is not on machine %s: %w", target, machine, runs.ErrConflict)
	}
	return h.cfg.Access.Follow(m.ID, m.Destination)
}

// A stop is attached to the machine, independent of edits to its folders.
func (h *Host) followMachine(ctx context.Context, machine string) error {
	all, err := h.cfg.Board.RemoteMachines(ctx)
	if err != nil {
		return err
	}
	for _, m := range all {
		if string(m.ID) == machine {
			return h.cfg.Access.Follow(m.ID, m.Destination)
		}
	}
	return board.ErrMachineNotFound
}

func (h *Host) acquire() (bool, error) {
	if h.lock != nil {
		return true, nil
	}
	if err := os.MkdirAll(filepath.Dir(h.cfg.Lock), 0o700); err != nil {
		return false, fmt.Errorf("lock remote runs: %w", err)
	}
	f, err := os.OpenFile(h.cfg.Lock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, fmt.Errorf("lock remote runs: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false, nil
		}
		return false, fmt.Errorf("lock remote runs: %w", err)
	}
	h.lock = f
	return true, nil
}

// Quiesce stops following the runs and waits for the work on them, so that
// nothing here writes the run store until the next Tick, which goes on. Agents
// keep running. The connections are left to their other users, but for those that
// events of runs arrive on.
func (h *Host) Quiesce() {
	h.ticking.Lock()
	defer h.ticking.Unlock()
	h.quiesce()
}

func (h *Host) quiesce() {
	h.mu.Lock()
	// First, so that no lost connection is made again.
	h.demand = map[string]connmgr.Demand{}
	for _, s := range h.sessions {
		s.cancel()
	}
	h.mu.Unlock()
	h.serving.Wait()
	h.cfg.Conns.Reconcile()
	h.resumed = true
}

// Close is Quiesce for good, and lets another process follow the runs. Close it
// before Config.Conns.
func (h *Host) Close() {
	h.ticking.Lock()
	defer h.ticking.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	h.quiesce()
	if h.lock != nil {
		h.lock.Close()
		h.lock = nil
	}
}

func (h *Host) report(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failures = append(h.failures, err)
}

// connect gives the connection to a machine for an action of the user, if it leads
// to the machine and account that identity names.
func (h *Host) connect(ctx context.Context, machine, target, identity string) (*remote.Conn, func(), error) {
	if err := h.follow(ctx, machine, target); err != nil {
		return nil, nil, err
	}
	conn, lease, err := h.lease(ctx, machine, identity)
	if err != nil && !errors.Is(err, launch.ErrRemoteChanged) {
		err = fmt.Errorf("%w: %w", launch.ErrRemoteUnavailable, err)
	}
	if err != nil {
		return nil, nil, err
	}
	return conn, lease.Release, nil
}

func (h *Host) lease(ctx context.Context, machine, identity string) (*remote.Conn, *connmgr.Lease, error) {
	lease, err := h.cfg.Access.Lease(ctx, board.MachineID(machine))
	if err != nil {
		return nil, nil, err
	}
	if !leadsTo(lease, identity) {
		lease.Release()
		return nil, nil, launch.ErrRemoteChanged
	}
	link, ok := lease.Link().(Link)
	if !ok {
		lease.Release()
		return nil, nil, fmt.Errorf("a connector gave a %T", lease.Link())
	}
	return link.Relay(), lease, nil
}

// leadsTo reports whether a connection is to the machine and account that
// identity names. No name is no machine.
func leadsTo(lease *connmgr.Lease, identity string) bool {
	return identity != "" && lease.Remote().ID() == identity
}

// call makes one bounded call.
func (h *Host) call(ctx context.Context, conn *remote.Conn, c remote.Call) (remote.Reply, error) {
	ctx, cancel := context.WithTimeout(ctx, h.cfg.CallTimeout)
	defer cancel()
	return conn.Call(ctx, c)
}

// Prepare implements launch.RemoteHost.
func (h *Host) Prepare(ctx context.Context, id board.TargetID) (board.RemoteLaunch, error) {
	return h.cfg.Access.PrepareLaunch(ctx, id)
}

// CheckLaunch implements launch.RemoteHost.
func (h *Host) CheckLaunch(ctx context.Context, where board.RemoteLaunch, runtime, model, effort string) (string, error) {
	return h.checkLaunch(ctx, where, runtime, model, effort, h.cfg.CheckRuntime)
}

func (h *Host) CheckHandoffLaunch(ctx context.Context, where board.RemoteLaunch, runtime, model, effort string) (string, error) {
	check := h.cfg.CheckHandoffRuntime
	if check == nil {
		check = h.cfg.CheckRuntime
	}
	return h.checkLaunch(ctx, where, runtime, model, effort, check)
}

func (h *Host) checkLaunch(ctx context.Context, where board.RemoteLaunch, runtime, model, effort string,
	check func(context.Context, board.MachineID, *connmgr.Lease, string, string, string) error) (string, error) {
	if err := h.follow(ctx, string(where.Machine), string(where.Target)); err != nil {
		return "", err
	}
	conn, lease, err := h.lease(ctx, string(where.Machine), where.Identity)
	if err != nil {
		// Connecting may have found another machine than the one allowed.
		if _, refused := h.Prepare(ctx, where.Target); errors.Is(refused, launch.ErrRemoteNotAllowed) {
			return "", refused
		}
		if !errors.Is(err, launch.ErrRemoteChanged) {
			err = fmt.Errorf("%w: %w", launch.ErrRemoteUnavailable, err)
		}
		return "", err
	}
	defer lease.Release()
	if !conn.Peer().Has(remote.CapabilityBoard) {
		return "", launch.ErrRemoteRelay
	}
	dir, err := h.directory(ctx, conn, where.Dir)
	if err != nil {
		return "", err
	}
	if check != nil {
		if err := check(ctx, where.Machine, lease, runtime, model, effort); err != nil {
			return "", err
		}
	}
	return dir, nil
}

func (h *Host) directory(ctx context.Context, conn *remote.Conn, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, h.cfg.CallTimeout)
	defer cancel()
	dir, err := remote.ValidateDir(ctx, conn, remote.PathArgs{Base: "/", Rel: strings.TrimPrefix(path, "/")})
	var refused *remote.PathError
	switch {
	case errors.As(err, &refused):
		return "", fmt.Errorf("%w: %w", launch.ErrRemoteDirectory, err)
	case err != nil:
		return "", fmt.Errorf("%w: %w", launch.ErrRemoteUnavailable, err)
	case dir != path:
		return "", fmt.Errorf("%w: the registered directory now resolves to another path", launch.ErrRemoteDirectory)
	}
	return dir, nil
}

// Confirm implements launch.RemoteHost. The process that follows the runs, which
// need not be this one, sends the launch.
func (h *Host) Confirm(ctx context.Context, runID string) (runs.Run, error) {
	run, err := h.await(ctx, runID, func(run runs.Run) bool { return run.State != runs.Reserved })
	if err == nil && run.State == runs.Ended && run.EndReason == runs.SpawnFailed {
		err = launch.ErrRemoteLaunch
	}
	return run, err
}

// await reads a run until ok or the time is up, and returns it as it then is,
// also when ctx ends: the caller has to know which run it leaves.
func (h *Host) await(ctx context.Context, runID string, ok func(runs.Run) bool) (runs.Run, error) {
	late := time.NewTimer(h.cfg.ConfirmWithin)
	defer late.Stop()
	for {
		run, err := h.cfg.Runs.Run(context.WithoutCancel(ctx), runID)
		if err != nil || ok(run) {
			return run, err
		}
		select {
		case <-ctx.Done():
			return run, ctx.Err()
		case <-late.C:
			return run, nil
		case <-time.After(storeEvery):
		}
	}
}

// decode reads a reply's result.
func decode[T any](r remote.Reply) (v T, err error) {
	if err = json.Unmarshal(r.Result, &v); err != nil {
		err = fmt.Errorf("the relay's answer cannot be read: %w", err)
	}
	return v, err
}

func (h *Host) continuationLink(ctx context.Context, where board.RemoteLaunch) (*remote.Conn, func(), error) {
	conn, release, err := h.connect(ctx, string(where.Machine), string(where.Target), where.Identity)
	if err != nil {
		return nil, nil, err
	}
	if !conn.Peer().Has(remote.CapabilityBoard) || !conn.Peer().Has(remote.CapabilityContinuation) {
		release()
		return nil, nil, launch.ErrRemoteRelay
	}
	if _, err := h.directory(ctx, conn, where.Dir); err != nil {
		release()
		return nil, nil, err
	}
	return conn, release, nil
}

// CheckContinuation checks the source on the verified relay before reserving a run.
func (h *Host) CheckContinuation(ctx context.Context, where board.RemoteLaunch, args remote.ContinuationArgs) error {
	conn, release, err := h.continuationLink(ctx, where)
	if err != nil {
		return err
	}
	defer release()
	raw, err := json.Marshal(args)
	if err != nil {
		return err
	}
	_, err = h.call(ctx, conn, remote.Call{Op: remote.OpCheckContinuation, Args: raw})
	var refusal *remote.Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &refusal) && refusal.Code == remote.CodeUnsupportedOp:
		return launch.ErrRemoteRelay
	case errors.As(err, &refusal):
		return refusal
	default:
		return fmt.Errorf("%w: %w", launch.ErrRemoteUnavailable, err)
	}
}

func (h *Host) ContinuationCatalog(ctx context.Context, where board.RemoteLaunch) (remote.Readiness, error) {
	conn, release, err := h.continuationLink(ctx, where)
	if err != nil {
		return remote.Readiness{}, err
	}
	defer release()
	got, err := remote.CheckReadiness(ctx, conn)
	if err != nil {
		return got, fmt.Errorf("%w: %w", launch.ErrRemoteUnavailable, err)
	}
	return got, nil
}
