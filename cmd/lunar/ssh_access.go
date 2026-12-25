package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/boardhost"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/relayassets"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/connmgr"
	"github.com/apogeedev/lunar/internal/remote/consent"
	"github.com/apogeedev/lunar/internal/remote/deploy"
	"github.com/apogeedev/lunar/internal/remote/openssh"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/runsync"
	"github.com/apogeedev/lunar/internal/sshtarget"
)

// # SSH machines
//
// sshAccess is the one authority on what a board may do on SSH machines. It
// runs the setup that adds a directory or asks for consent, keeps the consent
// (package consent) and owns the connections (package connmgr). The HTTP API on
// it is in ssh_api.go and described in docs/SSH_SETUP_API.md.
//
// Three things are asked for separately: installing the relay, trusting the
// machine's agents with the board, and changing its runtimes. A setup asks for
// the first two, each by name. The third is never granted for good: each change
// is confirmed by itself (ssh_changes.go).
//
// A setup first tests, which changes nothing on the machine. It then waits for
// a confirmation, unless the machine it found is one that the user has already
// agreed to. Only then does it connect, which installs the relay if needed, and
// save. The confirmation is single use, expires, and is bound to this profile,
// the machine record and the identity that the test found; deploy.Connect
// checks that identity again each time it connects.

var (
	// ErrRelayConsent means the user has not agreed to a relay on the machine,
	// or agreed to another machine than the destination now leads to.
	ErrRelayConsent error = notAllowed("the relay is not authorized on this machine")
	// ErrBoardTrust means the user has not trusted the machine with the board.
	ErrBoardTrust      error = notAllowed("the machine is not trusted with this board")
	ErrIdentityChanged error = notAllowed("the SSH destination leads to another machine")
	ErrSetupNotFound         = errors.New("unknown SSH setup")
	// ErrSetupBusy means a confirmed setup of the same destination is at work.
	ErrSetupBusy      = errors.New("an SSH setup of this machine is in progress")
	ErrSetupConfirm   = errors.New("the SSH setup is not confirmed")
	ErrSetupExpired   = errors.New("the SSH setup has expired")
	ErrMachineBusy    = errors.New("the machine has conversations that have not ended")
	errMachineRemoved = errors.New("the machine was removed")
)

// notAllowed is an error by which PrepareLaunch refuses a launch for good.
type notAllowed string

func (e notAllowed) Error() string { return string(e) }
func (e notAllowed) Unwrap() error { return launch.ErrRemoteNotAllowed }

const (
	// maxSetups bounds the setups that are not over, and keptSetups how long one
	// that is can be read.
	maxSetups  = 16
	keptSetups = 10 * time.Minute
	// inspectTimeout bounds the relay's answer about a directory.
	inspectTimeout = 30 * time.Second
)

// sshOptions are what a host or a test may replace. The zero value is the
// installed ssh, and the relays that came with this Lunar.
type sshOptions struct {
	Client  *openssh.Client
	Assets  deploy.Assets
	Version string
	// Connector connects with the board's deployer; connmgr.Deploy by default.
	Connector func(*deploy.Deployer) connmgr.Connector
	// Inventory tells what needs a connection: the remote runs, in an
	// application. Without one, only a request of the user connects.
	Inventory connmgr.Inventory
	// Retry is the delay before a lost connection that is needed is made again,
	// a minute by default.
	Retry time.Duration
	Now   func() time.Time

	allowFixtureRuntime bool
}

// lazyAssets loads the bundled relays when they are first needed, so that a
// Lunar without them still starts.
type lazyAssets struct {
	load func() (*relayassets.Bundle, error)
}

func bundledAssets(version string) deploy.Assets {
	return lazyAssets{sync.OnceValues(func() (*relayassets.Bundle, error) { return relayassets.Load(version) })}
}

func (l lazyAssets) Artifact(arch string) (relayassets.Artifact, error) {
	b, err := l.load()
	if err != nil {
		return relayassets.Artifact{}, err
	}
	return b.Artifact(arch)
}

func (l lazyAssets) Binary(arch string) ([]byte, error) {
	b, err := l.load()
	if err != nil {
		return nil, err
	}
	return b.Binary(arch)
}

func (l lazyAssets) Compressed(arch string) ([]byte, error) {
	b, err := l.load()
	if err != nil {
		return nil, err
	}
	return b.Compressed(arch)
}

type sshAccess struct {
	board   *board.Store
	agents  *runs.Manager
	consent *consent.Store
	deploy  *deploy.Deployer
	manager *connmgr.Manager
	// host runs the bdd commands of the machines' agents.
	host *boardhost.Host

	installation string
	hint         string
	now          func() time.Time
	// enter waits until the board may be written, and returns what to call after.
	enter func(context.Context) (func(), error)
	log   io.Writer

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// admin orders starting, confirming, revoking and removing, so that a
	// revocation is never undone by a setup that began before it.
	admin sync.Mutex

	mu     sync.Mutex
	closed bool
	setups map[string]*sshSetup
	// pending are the agreements of confirmed setups that are not saved yet.
	pending map[string]deploy.Grant
	// readiness is what the machines were found to have for running agents.
	readiness map[board.MachineID]*sshReadiness
	// signIns are those on the machines, by ID (ssh_signin.go).
	signIns map[string]*sshSignIn
	// downloads are cancelled when their profile leaves the window.
	downloads map[context.Context]context.CancelFunc
	// left is the last activation generation whose pages have been retired.
	left uint64
	// changes are those of the machines' tools, by ID.
	changes map[string]*sshChange
}

// openSSHAccess connects to nothing.
func openSSHAccess(ctx context.Context, root, hint string, store *board.Store, agents *runs.Manager, opts sshOptions,
	enter func(context.Context) (func(), error), log io.Writer) (*sshAccess, error) {
	installation, err := store.Installation(ctx)
	if err != nil {
		return nil, err
	}
	agreed, err := consent.Open(root, string(installation))
	if err != nil {
		return nil, err
	}
	if opts.Client == nil {
		opts.Client = &openssh.Client{}
	}
	if opts.Version == "" {
		opts.Version = Version
	}
	if opts.Assets == nil {
		opts.Assets = bundledAssets(opts.Version)
	}
	if opts.Connector == nil {
		opts.Connector = connmgr.Deploy
	}
	if opts.Inventory == nil {
		opts.Inventory = connmgr.InventoryFunc(func(connmgr.Key) connmgr.Demand { return connmgr.Demand{} })
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &sshAccess{board: store, agents: agents, consent: agreed, installation: string(installation), hint: hint,
		now: opts.Now, enter: enter, log: log, setups: map[string]*sshSetup{}, pending: map[string]deploy.Grant{},
		readiness: map[board.MachineID]*sshReadiness{}, changes: map[string]*sshChange{}, signIns: map[string]*sshSignIn{},
		deploy: &deploy.Deployer{SSH: opts.Client, Assets: opts.Assets, Version: opts.Version, Now: opts.Now,
			Config: remote.Config{Software: "lunar/" + opts.Version, Limits: runsync.Limits,
				Capabilities: []string{remote.CapabilityBoard, remote.CapabilityBoardSync}}}}
	s.host = boardhost.New(boardhost.Config{Workspace: root, Run: agents.Run, Notes: agents, Authorize: s.boardAccess, Enter: enter})
	s.deploy.Serve = func(t deploy.Target, r deploy.Remote) remote.Handler {
		return s.host.Handler(runs.Source{Relay: t.Identity, Identity: r.ID()})
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	inner := opts.Connector(s.deploy)
	s.manager = connmgr.New(connmgr.Config{
		Connectors: func(string) connmgr.Connector { return s.checked(inner) },
		Inventory:  opts.Inventory, RetryInterval: opts.Retry,
	})
	machines, err := store.RemoteMachines(ctx)
	if err != nil {
		s.Close()
		return nil, err
	}
	for _, m := range machines {
		if err := s.register(m.ID, m.Destination); err != nil {
			// It grants nothing, and the machine is shown without consent.
			fmt.Fprintf(log, "lunar: %v\n", err)
		}
	}
	return s, nil
}

// checked is the connector that all connections go through. The agreement is
// read again for each, as another process of this data root may have revoked it.
func (s *sshAccess) checked(inner connmgr.Connector) connmgr.Connector {
	return connmgr.ConnectorFunc(func(ctx context.Context, t deploy.Target, g deploy.Grant, progress func(deploy.Stage)) (connmgr.Link, error) {
		machine := t.Identity.Machine
		unlock, err := s.consent.LockManagement(machine, false)
		if err != nil {
			return nil, err
		}
		defer unlock()
		s.mu.Lock()
		pending, ok := s.pending[machine]
		s.mu.Unlock()
		r, saved, err := s.consent.Get(machine)
		if err != nil {
			return nil, err
		}
		if r.Uninstall == "pending" || (!ok || pending != g) &&
			(!saved || r.Uninstall != "" || r.Relay.Remote != g.Remote || !r.Relay.Covers(t)) {
			g = deploy.Grant{} // refused before anything is contacted
		}
		if !g.Covers(t) {
			return nil, &deploy.Error{Kind: deploy.ErrNotAuthorized, Guidance: "Review what Lunar installs on this machine and agree to it."}
		}
		return inner.Connect(ctx, t, g, func(stage deploy.Stage) {
			s.progress(machine, stage)
			if progress != nil {
				progress(stage)
			}
		})
	})
}

func (s *sshAccess) key(id board.MachineID) connmgr.Key {
	return connmgr.Key{Installation: s.installation, Machine: string(id)}
}

func (s *sshAccess) target(id board.MachineID, destination string) deploy.Target {
	return deploy.Target{Identity: remote.Identity{Installation: s.installation, Machine: string(id)}, Destination: destination, Hint: s.hint}
}

// agreed returns what the user agreed to for the machine at destination.
func (s *sshAccess) agreed(id board.MachineID, destination string) (consent.Record, bool, error) {
	r, ok, err := s.consent.Get(string(id))
	if err != nil || !ok || r.Uninstall != "" || !r.Relay.Covers(s.target(id, destination)) {
		return consent.Record{}, false, err
	}
	return r, true, nil
}

// register makes the connections of a machine follow the saved consent: without
// any, the machine is unknown to them.
func (s *sshAccess) register(id board.MachineID, destination string) error {
	r, ok, err := s.agreed(id, destination)
	if !ok {
		s.manager.Remove(s.key(id))
		return err
	}
	s.manager.Register(s.target(id, destination), r.Relay)
	return nil
}

// Follow is register for a machine that has remote runs, by which a change of
// the consent in another process holds here too. It fails with ErrRelayConsent
// without any. While a setup connects under a new agreement it does nothing.
func (s *sshAccess) Follow(id board.MachineID, destination string) error {
	s.mu.Lock() // so that no setup is confirmed meanwhile
	defer s.mu.Unlock()
	if _, ok := s.pending[string(id)]; ok {
		return nil
	}
	if err := s.register(id, destination); err != nil {
		return err
	}
	if _, ok := s.manager.Snapshot(s.key(id)); !ok {
		return ErrRelayConsent
	}
	return nil
}

// PrepareLaunch is the only way to a remote launch: board.PrepareRemoteLaunch
// for a directory on a machine where the relay is authorized and whose agents
// are trusted with the board. It contacts nothing. Call it again before a launch
// is sent, and use Lease to reach the machine.
func (s *sshAccess) PrepareLaunch(ctx context.Context, id board.TargetID) (board.RemoteLaunch, error) {
	l, err := s.board.PrepareRemoteLaunch(ctx, id)
	if err != nil {
		return board.RemoteLaunch{}, err
	}
	if l.Identity, l.BoardTrust, err = s.launchable(l.Machine, l.Destination); err != nil {
		if errors.Is(err, ErrIdentityChanged) {
			err = fmt.Errorf("%w: %w", launch.ErrRemoteChanged, err)
		}
		return board.RemoteLaunch{}, err
	}
	if snap, ok := s.manager.Snapshot(s.key(l.Machine)); ok && snap.UpgradeBlocked() {
		return board.RemoteLaunch{}, connmgr.ErrRelayUpdating
	}
	return l, nil
}

// launchable returns the ID of the remote identity on which launches are allowed,
// and the trust in it that its agents run under, or why nothing may be launched.
func (s *sshAccess) launchable(id board.MachineID, destination string) (identity, trust string, err error) {
	r, ok, err := s.agreed(id, destination)
	switch {
	case err != nil:
		return "", "", err
	case !ok:
		return "", "", ErrRelayConsent
	case !r.Trusted():
		return "", "", ErrBoardTrust
	}
	if snap, ok := s.manager.Snapshot(s.key(id)); ok && snap.Problem != nil && snap.Problem.Code == codeIdentityChanged {
		return "", "", ErrIdentityChanged
	}
	return r.Relay.Remote.ID(), r.Board.ID, nil
}

// boardAccess returns the trust under which agents of a relay may use the board
// now, or why they may not: what a launch there needs, without its directory. The
// trust must be in the machine and account that the relay's connection leads to.
func (s *sshAccess) boardAccess(ctx context.Context, from runs.Source) (trust string, err error) {
	m, err := s.machine(ctx, board.MachineID(from.Relay.Machine))
	if err != nil {
		return "", err
	}
	identity, trust, err := s.launchable(m.ID, m.Destination)
	if err != nil {
		return "", err
	}
	if identity != from.Identity {
		// Agreed to in another process: this connection is about to be replaced.
		return "", ErrIdentityChanged
	}
	return trust, nil
}

// Lease gives a connection to a machine that the user has authorized.
func (s *sshAccess) Lease(ctx context.Context, id board.MachineID) (*connmgr.Lease, error) {
	return s.manager.Acquire(ctx, s.key(id))
}

// checkLaunchDirectory checks only the canonical path of a saved target.
func (s *sshAccess) checkLaunchDirectory(ctx context.Context, machine board.MachineID, target board.TargetID) error {
	where, err := s.PrepareLaunch(ctx, target)
	if err != nil {
		return err
	}
	if where.Machine != machine {
		return board.ErrTargetNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	lease, err := s.Lease(ctx, machine)
	if err != nil {
		return launch.ErrRemoteUnavailable
	}
	defer lease.Release()
	if lease.Remote().ID() != where.Identity {
		return launch.ErrRemoteChanged
	}
	caller, err := callerOf(lease.Link())
	if err != nil {
		return launch.ErrRemoteRelay
	}
	path, err := remote.ValidateDir(ctx, caller, remote.PathArgs{Base: "/", Rel: strings.TrimPrefix(where.Dir, "/")})
	var refused *remote.PathError
	switch {
	case errors.As(err, &refused):
		return launch.ErrRemoteDirectory
	case err != nil:
		return launch.ErrRemoteUnavailable
	case path != where.Dir:
		return launch.ErrRemoteDirectory
	}
	return nil
}

// callerOf is what path requests go through on a link.
func callerOf(l connmgr.Link) (remote.Caller, error) {
	switch l := l.(type) {
	case *connmgr.DeployLink:
		return l.Session.Conn, nil
	case remote.Caller:
		return l, nil
	}
	return nil, errors.New("the connection takes no requests")
}

// machine returns a machine that is on the list.
func (s *sshAccess) machine(ctx context.Context, id board.MachineID) (board.RemoteMachine, error) {
	all, err := s.board.RemoteMachines(ctx)
	if err != nil {
		return board.RemoteMachine{}, err
	}
	for _, m := range all {
		if m.ID == id {
			return m, nil
		}
	}
	return board.RemoteMachine{}, board.ErrMachineNotFound
}

// Refresh checks an authorized machine now. A machine that cannot be reached is
// no error: its state says so.
func (s *sshAccess) Refresh(ctx context.Context, id board.MachineID) (sshMachine, error) {
	m, err := s.machine(ctx, id)
	if err != nil {
		return sshMachine{}, err
	}
	if _, err := s.authorized(ctx, id); err != nil {
		return sshMachine{}, err
	}
	s.RuntimesChanged(id)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	_, err = s.manager.Refresh(ctx, s.key(id))
	switch {
	case s.ctx.Err() != nil:
		return sshMachine{}, ErrClosing
	case ctx.Err() != nil:
		return sshMachine{}, ctx.Err()
	case errors.Is(err, connmgr.ErrUnknown):
		return sshMachine{}, board.ErrMachineNotFound // removed meanwhile
	}
	return s.view(ctx, m)
}

// RevokeTrust takes back the trust in a machine with the board. The relay and
// what runs there stay, but its agents have no access to the board any more, also
// if the machine is trusted again: that is for sessions started from then on.
func (s *sshAccess) RevokeTrust(ctx context.Context, id board.MachineID) (sshMachine, error) {
	s.admin.Lock()
	defer s.admin.Unlock()
	m, err := s.machine(ctx, id)
	if err != nil {
		return sshMachine{}, err
	}
	s.end(func(st *sshSetup) bool { return st.machine == id })
	if err := s.consent.RevokeBoard(string(id)); err != nil {
		return sshMachine{}, err
	}
	s.host.Revoke(string(id))
	return s.view(ctx, m)
}

// Remove takes a machine and its directories off the list and revokes all
// consent. Nothing on the machine is changed or stopped, so one with runs that
// have not ended is refused. Adding it again asks again.
func (s *sshAccess) Remove(ctx context.Context, id board.MachineID) error {
	return s.removeMachine(ctx, id, false)
}

func (s *sshAccess) removeMachine(ctx context.Context, id board.MachineID, abandon bool) error {
	s.admin.Lock()
	defer s.admin.Unlock()
	unlock, err := s.consent.LockManagement(string(id), true)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := s.machine(ctx, id); err != nil {
		return err
	}
	if r, ok, err := s.consent.Get(string(id)); err != nil {
		return err
	} else if ok && r.Uninstall == "pending" {
		return deploy.ErrUninstallIncomplete
	}
	orphans, err := s.removableWork(ctx, id, "")
	if err != nil {
		return err
	}
	if len(orphans) > 0 && !abandon {
		return errAbandonRequired
	}
	s.end(func(st *sshSetup) bool { return st.machine == id })
	s.endSignIns(func(f *sshSignIn) bool { return f.Machine == id })
	ctx = context.WithoutCancel(ctx)
	if err := s.agents.AbandonRemoteStops(ctx, orphans); err != nil {
		return err
	}
	if err := s.consent.Revoke(string(id)); err != nil {
		return err
	}
	s.host.Revoke(string(id))
	s.manager.Remove(s.key(id))
	s.mu.Lock()
	delete(s.readiness, id)
	s.forgetChanges(id)
	s.mu.Unlock()
	return s.board.RemoveRemoteMachine(ctx, id)
}

// Cancel ends all setups, checks and commands of agents, and refuses later ones.
func (s *sshAccess) Cancel() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.host.Cancel()
	s.cancel()
}

// Halt is Cancel that waits for what the setups and commands were writing.
func (s *sshAccess) Halt() {
	s.Cancel()
	s.host.Close()
	s.wg.Wait()
}

// Close also closes the connections. Agents on the machines go on.
func (s *sshAccess) Close() error {
	s.Halt()
	s.manager.StopProfile(s.installation)
	s.manager.Close()
	return nil
}

// States of a setup.
const (
	setupTesting    = "testing"
	setupConfirm    = "confirm"
	setupConnecting = "connecting"
	setupDone       = "done"
	setupFailed     = "failed"
	setupCancelled  = "cancelled"
	setupExpired    = "expired"
)

// Steps of a setup, in order.
const (
	stepResolve   = "resolve"
	stepConnect   = "connect"
	stepRelay     = "relay"
	stepDirectory = "directory"
	stepInstall   = "install"
	stepSave      = "save"
)

type sshStep struct {
	ID string `json:"id"`
	// Status is pending, running, ok, failed or skipped.
	Status string `json:"status"`
	// Stage is what a running step is at, a deploy.Stage.
	Stage   string      `json:"stage,omitempty"`
	Problem *sshProblem `json:"problem,omitempty"`
}

// sshRequest is what a setup asks the user to agree to.
type sshRequest struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
	// Relay is set when the relay needs the user's agreement, and says why.
	Relay *sshRelayRequest `json:"relay"`
	// Board is set when the machine is not trusted with the board yet. It may be
	// left out of the answer, and agents are then not launched there.
	Board bool `json:"board"`
}

type sshRelayRequest struct {
	// Reason is "first_install" or "identity_changed".
	Reason       string `json:"reason"`
	Version      string `json:"version"`
	Arch         string `json:"arch"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
	TransferSize int64  `json:"transferSize"`
	Path         string `json:"path"`
	Present      bool   `json:"present"`
}

// sshSetup is one attempt. Its fields change under sshAccess.mu.
type sshSetup struct {
	id          string
	machine     board.MachineID
	destination string
	dir         *sshtarget.Dir // nil when only consent is asked for
	// saved is whether the machine was on the list when the setup began.
	saved bool

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{} // closed when no work of the setup is under way

	state   string
	steps   []sshStep
	route   *openssh.Route
	path    string // the canonical directory, once known
	target  *board.RemoteTarget
	request *sshRequest
	problem *sshProblem
	ended   time.Time
}

func (st *sshSetup) over() bool {
	switch st.state {
	case setupDone, setupFailed, setupCancelled, setupExpired:
		return true
	}
	return false
}

// step makes id the running step, and those before it done. s.mu is held.
func (st *sshSetup) step(id string, stage deploy.Stage) {
	for i := range st.steps {
		p := &st.steps[i]
		if p.ID == id {
			p.Status, p.Stage = "running", string(stage)
			return
		}
		if p.Status == "running" || p.Status == "pending" {
			p.Status, p.Stage = "ok", ""
		}
	}
}

// settle ends every step that runs. s.mu is held.
func (st *sshSetup) settle(status string, p *sshProblem) {
	for i := range st.steps {
		if st.steps[i].Status == "running" {
			st.steps[i].Status, st.steps[i].Stage, st.steps[i].Problem = status, "", p
		}
	}
}

// finish ends the setup. s.mu is held.
func (s *sshAccess) finish(st *sshSetup, state string, p *sshProblem) {
	switch state {
	case setupDone:
		st.settle("ok", nil)
	case setupFailed:
		st.settle("failed", p)
	default:
		st.settle("skipped", nil)
	}
	for i := range st.steps {
		if st.steps[i].Status == "pending" {
			st.steps[i].Status = "skipped"
		}
	}
	if st.request != nil {
		s.deploy.Decline(st.request.Token)
		st.request = nil
	}
	st.state, st.problem, st.ended = state, p, s.now()
	st.cancel()
}

// expire ends a setup whose confirmation is too late. s.mu is held.
func (s *sshAccess) expire(st *sshSetup) {
	if st.state == setupConfirm && !s.now().Before(st.request.ExpiresAt) {
		s.finish(st, setupExpired, nil)
	}
}

// end cancels the setups that match and waits until they are over.
func (s *sshAccess) end(match func(*sshSetup) bool) {
	var waits []chan struct{}
	s.mu.Lock()
	for _, st := range s.setups {
		if st.over() || !match(st) {
			continue
		}
		if st.state == setupConfirm {
			s.finish(st, setupCancelled, nil)
			continue
		}
		st.cancel()
		waits = append(waits, st.done)
	}
	s.mu.Unlock()
	for _, done := range waits {
		<-done
	}
}

// progress shows what the connection to a machine is at in its setup.
func (s *sshAccess) progress(machine string, stage deploy.Stage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range s.setups {
		if st.machine == board.MachineID(machine) && st.state == setupConnecting && stage != deploy.StageReady {
			if i := slices.IndexFunc(st.steps, func(p sshStep) bool { return p.ID == stepInstall }); st.steps[i].Status == "running" {
				st.steps[i].Stage = string(stage)
			}
		}
	}
}

// Add starts the setup of a directory on a destination, as the user typed them.
// Text that cannot be either is an *sshInputError.
func (s *sshAccess) Add(ctx context.Context, destination, directory string) (sshSetupView, error) {
	destination = strings.TrimSpace(destination)
	if err := sshtarget.ValidateDestination(destination); err != nil {
		return sshSetupView{}, &sshInputError{"invalid_destination", err}
	}
	if _, err := board.CanonicalDestination(destination); err != nil {
		return sshSetupView{}, &sshInputError{"invalid_destination", sshtarget.ErrMalformed}
	}
	dir, err := sshtarget.ParseDir(directory)
	if err != nil {
		return sshSetupView{}, &sshInputError{"invalid_directory", err}
	}
	s.admin.Lock()
	defer s.admin.Unlock()
	m, err := s.board.MachineByDestination(ctx, destination)
	switch {
	case errors.Is(err, board.ErrMachineNotFound):
		if m.ID, err = board.NewMachineID(); err != nil {
			return sshSetupView{}, err
		}
		m.Removed = true
	case err != nil:
		return sshSetupView{}, err
	case m.Removed:
		// Consent ended with the removal, however that was done.
		if err := s.consent.Revoke(string(m.ID)); err != nil {
			return sshSetupView{}, err
		}
	}
	return s.begin(m.ID, destination, &dir, !m.Removed)
}

// Authorize starts a setup that asks for what a saved machine lacks: the relay,
// after an identity change or in a copied profile, or the board.
func (s *sshAccess) Authorize(ctx context.Context, id board.MachineID) (sshSetupView, error) {
	s.admin.Lock()
	defer s.admin.Unlock()
	m, err := s.machine(ctx, id)
	if err != nil {
		return sshSetupView{}, err
	}
	return s.begin(id, m.Destination, nil, true)
}

// begin starts the test. s.admin is held.
func (s *sshAccess) begin(id board.MachineID, destination string, dir *sshtarget.Dir, saved bool) (sshSetupView, error) {
	if r, ok, err := s.consent.Get(string(id)); err != nil {
		return sshSetupView{}, err
	} else if ok && r.Uninstall == "pending" {
		return sshSetupView{}, deploy.ErrUninstallIncomplete
	}

	same := func(st *sshSetup) bool { return st.destination == destination }
	s.mu.Lock()
	active := 0
	for key, st := range s.setups {
		s.expire(st)
		switch {
		case st.over():
			if s.now().Sub(st.ended) >= keptSetups {
				delete(s.setups, key)
			}
		case same(st) && st.state == setupConnecting:
			s.mu.Unlock()
			return sshSetupView{}, ErrSetupBusy
		case !same(st):
			active++
		}
	}
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return sshSetupView{}, ErrClosing
	}
	if active >= maxSetups {
		return sshSetupView{}, ErrSetupBusy
	}
	// A newer request takes the place of one that was not confirmed.
	s.end(same)

	st := &sshSetup{id: rand.Text(), machine: id, destination: destination, dir: dir, saved: saved, state: setupTesting}
	for _, name := range []string{stepResolve, stepConnect, stepRelay, stepDirectory, stepInstall, stepSave} {
		if dir != nil || name != stepDirectory {
			st.steps = append(st.steps, sshStep{ID: name, Status: "pending"})
		}
	}
	st.ctx, st.cancel = context.WithCancel(s.ctx)
	st.step(stepResolve, "")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return sshSetupView{}, ErrClosing
	}
	s.setups[st.id] = st
	s.work(st, s.test)
	return s.viewSetup(st), nil
}

// work runs fn for the setup, and ends the setup if fn fails. s.mu is held.
func (s *sshAccess) work(st *sshSetup, fn func(*sshSetup) error) {
	done := make(chan struct{})
	st.done = done
	s.wg.Go(func() {
		defer close(done)
		err := fn(st)
		if err == nil {
			return
		}
		var p *sshProblem
		if st.ctx.Err() == nil {
			p = s.problem(err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if p == nil {
			s.finish(st, setupCancelled, nil)
			return
		}
		s.finish(st, setupFailed, p)
	})
}

// test looks at the machine without changing it.
func (s *sshAccess) test(st *sshSetup) error {
	t := s.target(st.machine, st.destination)
	plan, err := s.deploy.PrepareDir(st.ctx, t, st.dir, func(stage deploy.Stage, route openssh.Route) {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch stage {
		case deploy.StageProbing:
			st.route = &route
			st.step(stepConnect, stage)
		case deploy.StageChecking:
			st.step(stepRelay, stage)
		}
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	if st.dir != nil {
		st.step(stepDirectory, "")
	}
	s.mu.Unlock()
	if st.dir != nil {
		if err := probedDir(plan.Dir); err != nil {
			s.deploy.Decline(plan.ID)
			return err
		}
	}
	known, ok := consent.Record{}, false
	if st.saved {
		if known, ok, err = s.agreed(st.machine, st.destination); err != nil {
			s.deploy.Decline(plan.ID)
			return err
		}
	}
	same := ok && known.Relay.Remote == plan.Remote

	s.mu.Lock()
	defer s.mu.Unlock()
	st.settle("ok", nil)
	if st.dir != nil {
		st.path = plan.Dir.Path
	}
	if st.ctx.Err() != nil {
		s.deploy.Decline(plan.ID)
		return st.ctx.Err()
	}
	// Another folder on a machine agreed to asks nothing.
	if same && (st.dir != nil || known.Trusted()) {
		s.deploy.Decline(plan.ID)
		s.connecting(st, nil)
		return nil
	}
	st.request = &sshRequest{Token: plan.ID, ExpiresAt: plan.ExpiresAt, Board: !same || !known.Trusted()}
	if !same {
		st.request.Relay = &sshRelayRequest{Reason: "first_install", Version: plan.Version, Arch: plan.Arch, SHA256: plan.SHA256,
			Size: plan.Size, TransferSize: plan.TransferSize, Path: plan.Path, Present: plan.Present}
		if ok {
			st.request.Relay.Reason = "identity_changed"
		}
	}
	st.state = setupConfirm
	return nil
}

// sshConfirmation is the user's answer. Each agreement is given by name.
type sshConfirmation struct {
	Token string `json:"token"`
	Relay bool   `json:"relay"`
	Board bool   `json:"board"`
}

// Confirm takes the answer to what a setup asks. A wrong token, and an answer
// that lacks what is needed, change nothing.
func (s *sshAccess) Confirm(id string, in sshConfirmation) (sshSetupView, error) {
	s.admin.Lock()
	defer s.admin.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.setups[id]
	if st == nil {
		return sshSetupView{}, ErrSetupNotFound
	}
	s.expire(st)
	switch {
	case s.closed:
		return sshSetupView{}, ErrClosing
	case st.state == setupExpired:
		return sshSetupView{}, ErrSetupExpired
	case st.state != setupConfirm || subtle.ConstantTimeCompare([]byte(in.Token), []byte(st.request.Token)) != 1:
		return sshSetupView{}, ErrSetupConfirm
	case st.request.Relay != nil && !in.Relay:
		return sshSetupView{}, ErrRelayConsent
	case st.request.Relay == nil && !in.Board:
		return sshSetupView{}, ErrBoardTrust
	}
	grant, err := s.deploy.Confirm(in.Token, s.target(st.machine, st.destination))
	if err != nil {
		s.finish(st, setupExpired, nil)
		return sshSetupView{}, ErrSetupExpired
	}
	r := consent.Record{Relay: grant}
	if in.Board {
		r.Board = &consent.Board{Remote: grant.Remote, GrantedAt: grant.GrantedAt}
	}
	s.pending[string(st.machine)] = grant
	st.request = nil
	s.connecting(st, &r)
	return s.viewSetup(st), nil
}

// connecting goes on to connect and save; r is what the user has just agreed
// to, or nil if the saved consent is enough. s.mu is held.
func (s *sshAccess) connecting(st *sshSetup, r *consent.Record) {
	st.state = setupConnecting
	for i := range st.steps {
		if st.steps[i].ID == stepInstall {
			st.steps[i].Status = "running"
		}
	}
	s.work(st, func(st *sshSetup) error { return s.connect(st, r) })
}

func (s *sshAccess) connect(st *sshSetup, r *consent.Record) (err error) {
	unlock, err := s.consent.LockManagement(string(st.machine), false)
	if err != nil {
		// Confirm records this grant before dispatching the worker.
		s.mu.Lock()
		delete(s.pending, string(st.machine))
		s.mu.Unlock()
		return err
	}
	defer unlock()
	key, target := s.key(st.machine), s.target(st.machine, st.destination)
	if r != nil {
		// A connection made under an earlier agreement is not used for this one.
		s.manager.Remove(key)
		s.manager.Register(target, r.Relay)
		defer func() {
			s.mu.Lock()
			delete(s.pending, string(st.machine))
			s.mu.Unlock()
			if err != nil {
				// Back to what is saved, which for a new machine is nothing.
				if e := s.register(st.machine, st.destination); e != nil {
					fmt.Fprintf(s.log, "lunar: %v\n", e)
				}
			}
		}()
	} else if err := s.register(st.machine, st.destination); err != nil {
		return err
	}
	lease, err := s.manager.Acquire(st.ctx, key)
	if errors.Is(err, connmgr.ErrNeedsAction) || errors.Is(err, connmgr.ErrCoolingDown) {
		// An earlier failure. The user has asked for this, and the test passed.
		if _, err = s.manager.Refresh(st.ctx, key); err == nil {
			lease, err = s.manager.Acquire(st.ctx, key)
		}
	}
	if err != nil {
		return err
	}
	defer lease.Release()

	// The relay is on the machine now: save the machine first, so that it can be
	// managed whatever happens to the directory.
	if r != nil {
		if st.dir == nil {
			s.mu.Lock()
			st.step(stepSave, "")
			s.mu.Unlock()
		}
		if err := s.commit(st, func(ctx context.Context) error { return s.saveMachine(ctx, st, *r) }); err != nil {
			return err
		}
	}
	if st.dir == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.finish(st, setupDone, nil)
		return nil
	}
	s.mu.Lock()
	st.settle("ok", nil)
	for i := range st.steps {
		if st.steps[i].ID == stepDirectory {
			st.steps[i].Status = "running"
		}
	}
	s.mu.Unlock()
	caller, err := callerOf(lease.Link())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(st.ctx, inspectTimeout)
	defer cancel()
	path, err := remote.ValidateDir(ctx, caller, remote.PathArgs{Base: string(st.dir.Base), Rel: st.dir.Rel})
	if err != nil {
		return err
	}
	s.mu.Lock()
	st.path = path
	st.settle("ok", nil)
	st.step(stepSave, "")
	s.mu.Unlock()
	return s.commit(st, func(ctx context.Context) error {
		if m, err := s.board.MachineByDestination(ctx, st.destination); err != nil || m.Removed || m.ID != st.machine {
			return errors.Join(errMachineRemoved, err)
		}
		saved, err := s.board.AddRemoteTargetAs(ctx, st.destination, path, st.dir.String())
		if err != nil {
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		st.target = &saved
		s.finish(st, setupDone, nil)
		return nil
	})
}

// commit writes to the stores unless the setup was cancelled. What it has begun
// it finishes.
func (s *sshAccess) commit(st *sshSetup, write func(context.Context) error) error {
	leave, err := s.enter(st.ctx)
	if err != nil {
		return err
	}
	defer leave()
	if err := st.ctx.Err(); err != nil {
		return err
	}
	return write(context.WithoutCancel(st.ctx))
}

func (s *sshAccess) saveMachine(ctx context.Context, st *sshSetup, r consent.Record) error {
	// Consent without a machine on the list grants nothing.
	if err := s.consent.Put(r); err != nil {
		return err
	}
	if err := s.board.AddRemoteMachine(ctx, st.machine, st.destination); err != nil {
		return errors.Join(err, s.consent.Revoke(string(st.machine)))
	}
	return nil
}

// Setup reads a setup.
func (s *sshAccess) Setup(id string) (sshSetupView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.setups[id]
	if st == nil {
		return sshSetupView{}, ErrSetupNotFound
	}
	s.expire(st)
	return s.viewSetup(st), nil
}

// CancelSetup ends a setup and returns how it ended: a setup that has saved
// already is done.
func (s *sshAccess) CancelSetup(id string) (sshSetupView, error) {
	if _, err := s.Setup(id); err != nil {
		return sshSetupView{}, err
	}
	s.end(func(st *sshSetup) bool { return st.id == id })
	return s.Setup(id)
}
