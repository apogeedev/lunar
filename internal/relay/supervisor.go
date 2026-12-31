package relay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/relay/journal"
	"github.com/apogeedev/lunar/internal/remote"
)

// Defaults for a supervisor's timing.
const (
	// DefaultIdle is how long a supervisor with no connection and no live work
	// waits before it exits.
	DefaultIdle = 10 * time.Minute
	// DefaultHandshakeTimeout bounds a connection's handshake.
	DefaultHandshakeTimeout = 10 * time.Second
	// exitGrace is how long an exiting supervisor keeps accepting from its
	// backlog after unlinking its socket, so that a connection that reached it
	// just before is served rather than dropped.
	exitGrace = 100 * time.Millisecond
	// handoverGrace is how long a controller that was granted a handover has to
	// close its connection before the relay takes the handover back.
	handoverGrace = 5 * time.Second
)

// Options configure a supervisor.
type Options struct {
	Layout Layout
	// Hint is the sanitized profile hint, for logs only.
	Hint string
	// Software describes the relay in the handshake, such as
	// "lunar-relay/1.0.0".
	Software string
	// Build gives the SHA-256 of the relay's executable for its status, or ""
	// if it cannot tell. It may be nil.
	Build func() string
	// Idle is how long to wait, with no connection and no live work, before
	// exiting; zero means DefaultIdle.
	Idle time.Duration
	// HandshakeTimeout bounds each connection's handshake; zero means
	// DefaultHandshakeTimeout.
	HandshakeTimeout time.Duration
	// LiveWork reports whether work that must outlive every connection is
	// running, which keeps the supervisor from exiting. Nil means the relay's
	// private tmux server is reachable (see TmuxLive).
	LiveWork func() bool
	// Logf records what the supervisor does; nil discards it.
	Logf func(format string, args ...any)
	// Journal configures the relay's record of events.
	Journal journal.Options
	// Adapters are the runtimes this relay can run, by name. Without any it
	// runs no agents: it neither serves run.launch and run.stop nor announces
	// them.
	Adapters map[string]launch.Adapter
	// Environment brings this process's environment up to date, by which tools
	// and runtimes are found, before each readiness check and launch. Nil leaves
	// it as it is.
	Environment func()

	// LiveHandover enables the explicit internal handover path.
	LiveHandover *LiveHandoverOptions

	osRelease string // toolsetup.Options.OSRelease, in tests
	setupRoot bool   // toolsetup.Options.UID is 0, in tests
}

// Supervisor is a running relay: it holds the lock and listens on the socket
// of its layout until it is idle or its context ends.
type Supervisor struct {
	opts     Options
	instance string
	lock     *lockFile

	mu              sync.Mutex
	listeners       [2]supervisorListener
	closing         bool
	agentGeneration int
	agent           *forwardedAgent
	pending         int                  // connections accepted and still in their handshake
	conns           map[*remote.Conn]int // with the value of served when it attached
	lastActive      time.Time
	served          int // connections ever accepted, to notice one during exit
	// handingOver is set from a granted handover until the relay exits or
	// takes it back. The socket is unlinked meanwhile and calls are refused.
	handingOver bool
	// handover wakes Run once the granted controller left, or had its time.
	handover chan struct{}
	// commands counts the launches, stops and setups ever admitted, and serving those
	// being answered. A handover is granted only if neither tells of one since
	// it began to look for work, and none is admitted once it is granted.
	commands uint64
	serving  int

	// Live preparation shares mu with admission and connection bookkeeping.
	drain              *liveDrain
	drainingWork       int
	starting           map[string]int // admitted commands that may not have reached the journal
	boardUnconfirmed   bool
	drainStorageFailed bool // this source could not retire its durable prepared record
	lastDrain          remote.LiveHandoverResult
	recovering         bool
	recoveryPending    bool // confirmed holder awaits controller acknowledgement
	released           *liveDrain

	journalMu sync.Mutex
	journal   *journal.Journal // nil until it could be opened
	stopped   bool             // the lock is being released: open it no more

	agents *agents      // nil without adapters
	board  *boardServer // nil without agents
	setups *setups
	checks chan struct{} // holds an element for each readiness check at work

	signIns *signIns
}

// Start prepares the layout, takes the lock, removes a socket a dead
// supervisor left, and listens. It returns ErrLocked when another supervisor
// holds the lock, ErrUnsafe when a path is not private to the user, and
// ErrNamespace when the state directory belongs to another identity.
func Start(opts Options) (*Supervisor, error) {
	return start(context.Background(), opts, nil, nil)
}

func start(ctx context.Context, opts Options, replacement *remote.LiveHandoverKey, inherited *os.File) (*Supervisor, error) {
	if opts.Idle <= 0 {
		opts.Idle = DefaultIdle
	}
	if opts.HandshakeTimeout <= 0 {
		opts.HandshakeTimeout = DefaultHandshakeTimeout
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.Environment == nil {
		opts.Environment = func() {}
	}
	if opts.LiveWork == nil {
		sock := opts.Layout.TmuxSocket
		opts.LiveWork = func() bool { return TmuxLive(sock) }
	}
	l := opts.Layout
	if err := l.prepareRoot(); err != nil {
		return nil, err
	}
	guard, err := l.lockRoot(false)
	if err != nil {
		return nil, err
	}
	defer guard.Close()
	if err := l.checkRemoving(); err != nil {
		return nil, err
	}
	if err := l.Prepare(); err != nil {
		return nil, err
	}
	var lock *lockFile
	if inherited != nil {
		lock, err = inheritLock(l.Lock, l.UID, inherited)
	} else {
		lock, err = acquireLock(l.Lock, l.UID)
	}
	if err != nil {
		return nil, err
	}
	s := &Supervisor{opts: opts, lock: lock, conns: map[*remote.Conn]int{}, lastActive: time.Now(),
		handover: make(chan struct{}, 1), checks: make(chan struct{}, maxChecks), setups: newSetups()}
	s.signIns = newSignIns()
	s.recovering = replacement != nil
	if err := func() error {
		if err := l.checkIdentity(replacement == nil, replacement != nil); err != nil {
			return err
		}
		if s.instance, err = newInstance(); err != nil {
			return err
		}
		if replacement == nil {
			if err := lock.record(os.Getpid()); err != nil {
				return fmt.Errorf("record relay lock holder: %w", err)
			}
		}
		// Runs of an earlier supervisor may be live, so a journal that cannot
		// be opened, as on a full disk, does not keep the relay from starting.
		// Its status says so, and each use tries again.
		_, markerErr := os.Lstat(recoveryMarker(l))
		if markerErr != nil && !errors.Is(markerErr, os.ErrNotExist) {
			return recoveryRequired("inspect recovery marker", markerErr)
		}
		var j *journal.Journal
		if replacement != nil || markerErr == nil {
			j, err = openRecoveryJournal(ctx, l, opts.Journal)
			if err != nil {
				return recoveryRequired("open existing journal", err)
			}
			s.journal = j
		} else {
			j, err = s.Journal()
		}
		var released remote.LiveHandoverResult
		switch {
		case errors.Is(err, ErrUnsafe):
			return err
		case err != nil:
			opts.Logf("%v", err)
		default:
			released, err = j.ActiveHandover(ctx)
			if err != nil && !errors.Is(err, journal.ErrNotFound) {
				return recoveryRequired("read active attempt", err)
			}
			if replacement != nil {
				if err != nil || released.Key != *replacement {
					return fmt.Errorf("%w: no matching active attempt", ErrRecoveryRequired)
				}
				released, err = s.beginRecovery(ctx, j, released, inherited != nil)
				if err != nil {
					return err
				}
			} else if err == nil {
				return fmt.Errorf("%w: attempt %s is %s", ErrRecoveryRequired, released.Key.Attempt, released.Phase)
			} else if markerErr == nil {
				// Ordinary starts with no reservation can initialize or migrate
				// the journal. Recovery never does this before compatibility.
				closeErr := j.Close()
				s.journal = nil
				if closeErr != nil {
					return recoveryRequired("close recovery journal before initialization", closeErr)
				}
				if j, err = s.Journal(); err != nil {
					return recoveryRequired("initialize journal after checking recovery", err)
				}
			}
		}
		if len(opts.Adapters) > 0 {
			s.agents = newAgents(l, opts.Adapters, s.Journal, opts.Logf)
			s.agents.admitBackground = s.admitLiveWork
			s.agents.leaveBackground = s.leaveLiveWork
			s.agents.environment = opts.Environment
			s.agents.agentEnv = s.agentEnv
		}
		if replacement != nil {
			released, err = s.migrateRecoveryStores(ctx, j, released)
			if err != nil {
				return err
			}
		}
		if j != nil {
			if err := s.settleSetups(ctx); err != nil {
				if replacement != nil {
					return err
				}
				opts.Logf("settle interrupted changes: %v", err)
			}
		}
		if s.agents != nil {
			if replacement != nil {
				if err := s.agents.recover(ctx); err != nil {
					return fmt.Errorf("recover relay runs: %w", err)
				}
			}
			if s.board, err = startBoard(s); err != nil {
				return err
			}
			s.agents.context = s.board.read
		}
		if replacement != nil {
			if err := s.checkRecoveryState(ctx, released); err != nil {
				return s.blockRecovery(j, released, err)
			}
		}
		// Make the attach socket available before the compatibility socket.
		s.listeners = [2]supervisorListener{
			{path: l.AttachSocket, localAttach: true},
			{path: l.Socket},
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		for i := range s.listeners {
			if err := s.listen(&s.listeners[i]); err != nil {
				s.closing = true
				return err
			}
		}
		if replacement != nil {
			if err := lock.record(os.Getpid()); err != nil {
				s.closing = true
				return fmt.Errorf("record replacement lock holder: %w", err)
			}
			if err := s.confirmRecovery(ctx, j, released); err != nil {
				s.closing = true
				return err
			}
			s.recoveryPending = true
			s.recovering = false
		}
		if s.agents != nil {
			s.agents.start()
		}
		return nil
	}(); err != nil {
		s.shutdown()
		s.stopAgents()
		s.closeJournal()
		lock.release()
		return nil, err
	}
	opts.Logf("relay %s (%s) instance %s listening on %s", l.Key, opts.Hint, s.instance, l.Socket)
	return s, nil
}

// stopAgents ends the work on the agents, which go on in tmux.
func (s *Supervisor) stopAgents() {
	if s.board != nil {
		s.board.stop()
	}
	if s.agents != nil {
		s.agents.stop()
	}
}

// Instance is this supervisor process's ID, new on every start.
func (s *Supervisor) Instance() string { return s.instance }

func newInstance() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "r" + hex.EncodeToString(b[:]), nil
}

type supervisorListener struct {
	path        string
	localAttach bool
	ln          *net.UnixListener
	ino         uint64
	done        chan struct{}
}

// listen binds the socket afresh and serves it.
func (s *Supervisor) listen(l *supervisorListener) error {
	ln, ino, err := bind(l.path, s.opts.Logf)
	if err != nil {
		return err
	}
	done := make(chan struct{})
	l.ln, l.ino, l.done = ln, ino, done
	go s.acceptLoop(ln, done, l.localAttach)
	return nil
}

// bind listens at path, and returns the socket's inode. The caller holds the
// lock, so anything there is a dead supervisor's, or was put there by the user: it
// is removed, unless it is a directory.
func bind(path string, logf func(string, ...any)) (*net.UnixListener, uint64, error) {
	if fi, err := os.Lstat(path); err == nil {
		if fi.IsDir() {
			return nil, 0, &UnsafeError{Path: path, Reason: "is a directory, expected a socket"}
		}
		if err := os.Remove(path); err != nil {
			return nil, 0, fmt.Errorf("remove stale relay socket: %w", err)
		}
		logf("removed a stale socket at %s", path)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, 0, fmt.Errorf("inspect relay socket: %w", err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, 0, fmt.Errorf("listen on relay socket: %w", err)
	}
	ln.SetUnlinkOnClose(false)
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, 0, fmt.Errorf("restrict relay socket: %w", err)
	}
	ino, err := inode(path)
	if err != nil {
		ln.Close()
		return nil, 0, err
	}
	return ln, ino, nil
}

func inode(path string) (uint64, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return 0, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("socket inode cannot be read")
	}
	return uint64(st.Ino), nil
}

// unlinkSocket removes the path if it is still the socket we bound.
func unlinkSocket(path string, own uint64) {
	if ino, err := inode(path); err == nil && ino == own {
		os.Remove(path)
	}
}

func (s *Supervisor) unlinkOwn() {
	for _, l := range s.listeners {
		if l.ln != nil {
			unlinkSocket(l.path, l.ino)
		}
	}
}

// acceptLoop accepts on ln until it is closed, then closes done. Each
// connection is booked as pending before anything else, so that once done is
// closed every connection ln accepted is counted.
func (s *Supervisor) acceptLoop(ln *net.UnixListener, done chan<- struct{}, localAttach bool) {
	defer close(done)
	for {
		c, err := ln.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			s.opts.Logf("accept: %v", err)
			time.Sleep(20 * time.Millisecond)
			continue
		}
		s.mu.Lock()
		if s.closing || s.released != nil {
			s.mu.Unlock()
			c.Close()
			continue
		}
		s.pending++
		s.mu.Unlock()
		uid, err := peerUID(c)
		s.mu.Lock()
		if err != nil || uid != s.opts.Layout.UID {
			s.pending--
			s.mu.Unlock()
			s.opts.Logf("refused a connection from uid %d: %v", uid, err)
			c.Close()
			continue
		}
		s.served++
		s.abortLiveDrainLocked(nil)
		generation := s.served
		s.mu.Unlock()
		go s.handle(c, generation, localAttach)
	}
}

func (s *Supervisor) handle(c *net.UnixConn, generation int, localAttach bool) {
	ctx, cancel := context.WithTimeout(context.Background(), s.opts.HandshakeTimeout)
	defer cancel()
	var endpoint string
	if localAttach {
		deadline, _ := ctx.Deadline()
		c.SetReadDeadline(deadline)
		var size [1]byte
		var path [255]byte
		_, err := io.ReadFull(c, size[:])
		if err == nil {
			_, err = io.ReadFull(c, path[:size[0]])
		}
		if err != nil {
			c.Close()
			s.mu.Lock()
			s.pending--
			s.mu.Unlock()
			return
		}
		c.SetReadDeadline(time.Time{})
		endpoint = string(path[:size[0]])
	}
	sess := &session{s: s, ready: make(chan struct{}), staging: make(chan struct{}, 1), subscribed: map[remote.RunRef]bool{}}
	capabilities := []string{remote.CapabilityPaths, remote.CapabilityHandover, remote.CapabilityReadiness, remote.CapabilitySetup}
	capabilities = append(capabilities, remote.CapabilitySignIn)
	if s.opts.LiveHandover != nil {
		capabilities = append(capabilities, remote.CapabilityLiveHandover)
	}
	if s.agents != nil {
		capabilities = append(capabilities, remote.CapabilityRuns, remote.CapabilityContinuation, remote.CapabilityBoard, remote.CapabilityInput, remote.CapabilityInteraction)
		if runtime.GOOS == "linux" {
			capabilities = append(capabilities, remote.CapabilityFileRead, remote.CapabilityFileDownload)
		}
	}
	conn, err := remote.Accept(ctx, c, remote.Config{
		Identity:     s.opts.Layout.Identity,
		Instance:     s.instance,
		Software:     s.opts.Software,
		Capabilities: capabilities,
		Limits:       remote.Limits{MaxFrame: remote.MaxFrameLimit},
		Handler:      remote.HandlerFunc(sess.serveCall),
	})
	cancel()
	s.mu.Lock()
	s.pending--
	if err != nil {
		// Not activity: a controller that this relay cannot serve, such as one
		// of an incompatible version that keeps trying, must not keep it from
		// exiting when idle, after which a compatible one can start.
		s.mu.Unlock()
		s.opts.Logf("handshake refused: %v", err)
		return
	}
	if s.closing || s.released != nil {
		s.mu.Unlock()
		conn.Close()
		return
	}
	s.lastActive = time.Now()
	s.conns[conn] = s.served
	if localAttach && generation > s.agentGeneration {
		s.agentGeneration = generation
		s.clearAgent()
		if conn.Err() == nil {
			s.agent = s.forwardAgent(conn, endpoint)
		}
	}
	s.mu.Unlock()
	s.opts.Logf("controller attached (%d attached)", s.attached())
	if s.board != nil {
		s.board.syncNow()
	}
	sess.conn = conn
	close(sess.ready)
	go sess.recordAcks()
	go func() {
		// A controller sends no events; take any so the connection's reader
		// never waits on them.
		for range conn.Events() {
		}
	}()
	<-conn.Done()
	s.mu.Lock()
	if generation == s.agentGeneration {
		s.clearAgent()
	}
	delete(s.conns, conn)
	s.abortLiveDrainLocked(conn)
	s.lastActive = time.Now()
	left := s.handingOver || s.released != nil
	s.mu.Unlock()
	s.signIns.drop(sess)
	if left {
		s.wakeHandover()
	}
	s.opts.Logf("controller detached: %v", conn.Err())
}

func (s *Supervisor) attached() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// serveCall answers the operations this relay serves. Ops are looked up here
// by name; nothing a call carries is run.
func (c *session) serveCall(ctx context.Context, call remote.Call) (remote.Reply, error) {
	s := c.s
	select {
	case <-c.ready:
	case <-ctx.Done():
		return remote.Reply{}, ctx.Err()
	}
	if call.Op == remote.OpLiveHandover && s.opts.LiveHandover != nil && c.conn.Peer().Has(remote.CapabilityLiveHandover) {
		return c.liveHandover(ctx, call, s.opts.LiveHandover.Verify)
	}
	switch call.Op {
	case remote.OpLaunch, remote.OpStop, remote.OpInput, remote.OpInputVoid, remote.OpTrust, remote.OpRespond, remote.OpInterrupt:
		if s.agents != nil {
			return s.command(ctx, call)
		}
	case remote.OpSetupApply:
		return s.command(ctx, call)
	case remote.OpOperation, remote.OpWithdraw:
		// Also during a handover: "busy" would not say what became of it.
		return s.operation(ctx, call)
	}
	if s.isHandingOver() {
		return remote.Reply{}, errHandingOver
	}
	switch call.Op {
	case remote.OpCheckContinuation:
		if s.agents != nil {
			return s.agents.checkContinuation(ctx, call)
		}
	case remote.OpHandover:
		return s.grantHandover(ctx, false)
	case remote.OpQuiesceUninstall:
		return s.grantHandover(ctx, true)
	case remote.OpStatus:
		build := ""
		if s.opts.Build != nil {
			build = s.opts.Build()
		}
		st := remote.Status{Instance: s.instance, Software: s.opts.Software, Build: build,
			Runs: []remote.RunStatus{}, Storage: s.storage(ctx)}
		if s.opts.LiveHandover != nil {
			st.HandoverFormat = remote.LiveHandoverFormatV1
			j, err := s.Journal()
			if err != nil {
				return remote.Reply{}, failure(remote.CodeStorage, remote.NotApplied, err)
			}
			record, err := j.ActiveHandover(ctx)
			if err == nil {
				st.LiveHandover = &record
			} else if !errors.Is(err, journal.ErrNotFound) {
				return remote.Reply{}, failure(remote.CodeStorage, remote.NotApplied, err)
			}

		}
		if s.agents != nil {
			list, err := s.agents.statuses(ctx)
			if err != nil {
				// Not an empty list: that would say there are no runs.
				return remote.Reply{}, failure(remote.CodeStorage, remote.NotApplied, err)
			}
			st.Runs = list
		}
		return marshalReply(st)
	case remote.OpSubscribe:
		return c.subscribe(ctx, call)
	case remote.OpFileRead:
		if s.agents != nil {
			return c.readFile(ctx, call)
		}
	case remote.OpFileDownload:
		if s.agents != nil {
			return c.downloadFile(ctx, call)
		}
	case remote.OpPathInspect:
		return s.pathInspect(call)
	case remote.OpPathComplete:
		return s.pathComplete(ctx, call)
	case remote.OpReadiness:
		return s.withLiveAdmission(func() (remote.Reply, error) { return c.readiness(ctx, call) })
	case remote.OpSignInStart, remote.OpSignInStatus, remote.OpSignInInput, remote.OpSignInCancel:
		if call.Op == remote.OpSignInStatus {
			return c.signIn(ctx, call)
		}
		return s.withLiveAdmission(func() (remote.Reply, error) { return c.signIn(ctx, call) })
	case remote.OpSetupPlan:
		return s.withLiveAdmission(func() (remote.Reply, error) { return s.setupPlan(ctx, call) })
	}
	return remote.Reply{}, remote.Errorf(remote.CodeUnsupportedOp, remote.NotApplied, "this relay does not serve that operation")
}

var errHandingOver = remote.Errorf(remote.CodeBusy, remote.NotApplied, "this relay is making way for another version")

// command serves setup.apply and what is done to a run, unless a handover was granted. Then
// it begins nothing, and still says what became of a command begun before.
func (s *Supervisor) command(ctx context.Context, call remote.Call) (remote.Reply, error) {
	s.mu.Lock()
	admitted := !s.handingOver && s.drain == nil && !s.closing
	starting := s.starting[call.Operation] > 0
	if admitted {
		if s.starting == nil {
			s.starting = make(map[string]int)
		}
		s.starting[call.Operation]++
		s.commands++
		s.serving++
	}
	s.mu.Unlock()
	if !admitted {
		var reply remote.Reply
		var err error
		switch call.Op {
		case remote.OpSetupApply:
			reply, err = s.setupApply(ctx, call, false)
		case remote.OpInputVoid:
			// A void can address an input with the same operation ID.
			if targetErr := checkTarget(call); targetErr != nil {
				reply, err = s.agents.invalid(ctx, call, targetErr)
			} else {
				reply, err = s.lookupOperation(ctx, call.Operation, errHandingOver, false)
			}
		default:
			reply, err = s.agents.refuse(ctx, call, remote.CodeBusy, errors.New(errHandingOver.Message))
		}
		return guardStarting(reply, err, starting)
	}
	defer func() {
		s.mu.Lock()
		s.serving--
		s.starting[call.Operation]--
		if s.starting[call.Operation] == 0 {
			delete(s.starting, call.Operation)
		}
		s.mu.Unlock()
	}()
	switch call.Op {
	case remote.OpSetupApply:
		return s.setupApply(ctx, call, true)
	case remote.OpLaunch:
		return s.agents.launch(ctx, call)
	case remote.OpInput:
		return s.agents.input(ctx, call)
	case remote.OpInputVoid:
		return s.agents.voidInput(ctx, call)
	case remote.OpTrust, remote.OpRespond, remote.OpInterrupt:
		return s.agents.decide(ctx, call)
	}
	return s.agents.stopRun(ctx, call)
}

// grantHandover serves remote.OpHandover. A granted handover unlinks the
// socket, so that from then on an attach starts a successor, which waits for
// the lock. Run then exits when the controller has left.
func (s *Supervisor) grantHandover(ctx context.Context, uninstall bool) (remote.Reply, error) {
	s.mu.Lock()
	before, serving := s.commands, s.serving
	liveDrain := s.drain != nil
	s.mu.Unlock()
	if liveDrain {
		return remote.Reply{}, errHandingOver
	}
	why := "an operation is in progress"
	if serving == 0 {
		why = s.inUse(ctx)
		if uninstall && why == "" {
			j, err := s.Journal()
			if err != nil || settledJournal(ctx, j) != nil {
				why = "the relay has unsettled records"
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.recoveryPending:
		why = "live recovery is awaiting confirmation"
	case s.drainStorageFailed:
		why = "a prepared live handover could not be closed"
	case why != "":
	case s.commands != before:
		// It may have begun after inUse looked.
		why = "an operation has just begun"
	case uninstall && (s.signIns.busy() || s.setups.busy()):
		why = "an installation or sign-in is in progress"
	case s.handingOver || s.drain != nil || s.pending > 0 || len(s.conns) != 1:
		why = "another controller is attached"
	}
	if why != "" {
		return remote.Reply{}, remote.Errorf(remote.CodeBusy, remote.NotApplied, "%s", why)
	}
	s.handingOver = true
	s.unlinkOwn()
	time.AfterFunc(handoverGrace, s.wakeHandover)
	s.opts.Logf("handing over to another version")
	return remote.Reply{}, nil
}

// inUse says what a handover would interrupt, or "" if nothing. What it cannot
// tell counts. A command that is no longer answered may still be performed, and
// may start the tmux server, so that is looked for after the commands.
func (s *Supervisor) inUse(ctx context.Context) string {
	if s.agents != nil {
		// Until the run store is open, busy knows of no earlier runs.
		if err := s.agents.ready(); err != nil {
			return "the relay's runs cannot be read"
		}
		if s.agents.busy() {
			return "conversations are running"
		}
	}
	j, err := s.Journal()
	if err != nil {
		return "the relay's record cannot be read"
	}
	if ops, err := j.Pending(ctx); err != nil {
		return "the relay's record cannot be read"
	} else if len(ops) > 0 {
		return "an operation is in progress"
	}
	if s.opts.LiveWork() {
		return "conversations are running"
	}
	return ""
}

func (s *Supervisor) isHandingOver() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handingOver
}

func (s *Supervisor) wakeHandover() {
	select {
	case s.handover <- struct{}{}:
	default:
	}
}

// finishHandover exits for a granted handover, and reports whether it did. If a
// controller is attached or work became live after all, the relay goes on.
func (s *Supervisor) finishHandover() bool {
	if !s.isHandingOver() {
		return false // an earlier one's timer
	}
	if !s.liveWork() && s.exitIfStillIdle() {
		return true
	}
	s.mu.Lock()
	s.handingOver = false
	s.mu.Unlock()
	s.keepSocket()
	return false
}

// Run serves until the supervisor has been idle for Options.Idle, has handed
// over, or ctx ends. Idle means no connection, none in its handshake, and no
// live work. Either way it stops listening and removes its socket before releasing the
// lock, and it never touches the tmux server or its sessions. When ctx ends,
// attached connections are closed; an idle exit has none.
func (s *Supervisor) Run(ctx context.Context) error {
	defer s.lock.release()
	if err := s.run(ctx); err != nil {
		return err
	}
	if s.released == nil {
		return nil
	}
	defer s.released.rootGuard.Close()
	limit, cancel := context.WithTimeout(ctx, DefaultStartTimeout)
	defer cancel()
	if err := s.opts.LiveHandover.StartTarget(limit, s.released.Key, s.lock.f); err != nil {
		s.opts.Logf("live handover %s: replacement failed: %v", s.released.Key.Attempt, err)
		return err
	}
	return nil
}

func (s *Supervisor) run(ctx context.Context) error {
	defer s.closeJournal()
	defer s.stopAgents()
	defer s.signIns.stop()
	defer s.setups.stop()
	tick := min(max(s.opts.Idle/4, 10*time.Millisecond), 15*time.Second)
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			s.shutdown()
			s.opts.Logf("stopped: %v", context.Cause(ctx))
			return nil
		case <-s.handover:
			s.mu.Lock()
			released := s.released != nil
			s.mu.Unlock()
			if released {
				s.shutdown()
				return nil
			}
			if s.finishHandover() {
				s.opts.Logf("exited to hand over")
				return nil
			}
			continue
		case <-t.C:
		}
		s.mu.Lock()
		releasing := s.released != nil
		s.mu.Unlock()
		if releasing || s.isHandingOver() {
			continue
		}
		s.keepSocket()
		if s.idle() && s.exitIfStillIdle() {
			s.opts.Logf("exited after %v idle", s.opts.Idle)
			return nil
		}
	}
}

// keepSocket listens again when a socket path no longer leads to this
// supervisor's socket, as after a temporary-file cleaner removed it.
func (s *Supervisor) keepSocket() {
	if s.board != nil {
		s.board.keep()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || s.released != nil {
		return
	}
	for i := range s.listeners {
		l := &s.listeners[i]
		if ino, err := inode(l.path); err == nil && ino == l.ino {
			continue
		}
		s.opts.Logf("socket %s was removed or replaced; listening again", l.path)
		l.ln.Close()
		if err := s.listen(l); err != nil {
			s.opts.Logf("listen again: %v", err)
		}
	}
}

func (s *Supervisor) idle() bool {
	s.mu.Lock()
	quiet := s.drain == nil && !s.drainStorageFailed && s.pending == 0 && len(s.conns) == 0 && time.Since(s.lastActive) >= s.opts.Idle
	s.mu.Unlock()
	return quiet && !s.liveWork()
}

func (s *Supervisor) liveWork() bool {
	return s.opts.LiveWork() || s.setups.busy() || s.agents != nil && s.agents.busy()
}

// exitIfStillIdle unlinks the socket, so that new attaches start a successor,
// then keeps accepting for exitGrace. It then closes the listener and waits
// for its accept loop to return, so that a connection accepted at that moment
// is counted rather than dropped. If a connection arrived after all, it
// listens again and reports false.
func (s *Supervisor) exitIfStillIdle() bool {
	s.mu.Lock()
	if s.drain != nil || s.recoveryPending || s.drainStorageFailed || s.pending != 0 || len(s.conns) != 0 {
		s.mu.Unlock()
		return false
	}
	before := s.served
	s.unlinkOwn()
	listeners := s.listeners
	s.mu.Unlock()
	time.Sleep(exitGrace)
	for _, l := range listeners {
		l.ln.Close()
		<-l.done
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.released != nil {
		return false // the live handover owns shutdown
	}
	if s.served == before && s.pending == 0 && len(s.conns) == 0 {
		return true
	}
	s.opts.Logf("a controller attached while exiting; staying")
	for i := range s.listeners {
		if err := s.listen(&s.listeners[i]); err != nil {
			s.opts.Logf("listen again: %v", err)
		}
	}
	return false
}

func (s *Supervisor) shutdown() {
	s.mu.Lock()
	s.closing = true
	drain := s.drain
	s.abortLiveDrainLocked(nil)
	for _, l := range s.listeners {
		if l.ln != nil {
			l.ln.Close()
		}
	}
	s.unlinkOwn()
	s.clearAgent()
	conns := make([]*remote.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	listeners := s.listeners
	s.mu.Unlock()
	for _, l := range listeners {
		if l.done != nil {
			<-l.done
		}
	}
	for _, c := range conns {
		c.Close()
	}
	if drain != nil {
		<-drain.done
	}
}

// TmuxLive reports whether a tmux server answers at socket. A missing socket,
// or one nobody listens on, is no live work; any other failure to tell counts
// as live, so that a supervisor never exits on a doubt.
func TmuxLive(socket string) bool {
	c, err := net.DialTimeout("unix", socket, time.Second)
	if err == nil {
		c.Close()
		return true
	}
	return !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ECONNREFUSED)
}
