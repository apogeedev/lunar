package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/desktopstate"
	"github.com/apogeedev/lunar/internal/fileopen"
	"github.com/apogeedev/lunar/internal/folderpick"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/notify"
	"github.com/apogeedev/lunar/internal/remote/connmgr"
	"github.com/apogeedev/lunar/internal/remotehost"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/runtimes"
	"github.com/apogeedev/lunar/internal/summaries"
)

//go:embed web
var webFiles embed.FS

// folderPicker asks the person for a directory and returns its absolute path. It
// waits for the answer, and dismisses the chooser when ctx is cancelled. It fails
// with folderpick.ErrCancelled, ErrBusy or ErrUnsupported where they apply.
type folderPicker interface {
	Pick(ctx context.Context) (string, error)
}

// macApp is the Mac app, where it differs from a browser showing the page.
type macApp struct {
	Name string
	// OpenURL opens a web address in the system's browser. Its errors do not
	// contain the address, which may be private.
	OpenURL func(ctx context.Context, address string) error
	// Notifier shows the system's notifications about the live runs, in place of
	// the page's. Nil leaves them unsupported.
	Notifier notify.Notifier
	// Profiles serves the profiles API of the page (profiles_api.go).
	Profiles profilesService
	Updates  *updates
}

// applicationOptions are what a host may replace. The zero value is the CLI's.
type applicationOptions struct {
	// Picker chooses folders, with the osascript chooser by default. A given one
	// stays the host's to close.
	Picker folderPicker
	// Opener opens linked files, fileopen.New() by default. One with another Run
	// keeps all of fileopen's checks.
	Opener *fileopen.Opener
	// Web holds the page, with index.html at its root; pageFiles by default.
	Web fs.FS
	// Mac is set by the Mac app only.
	Mac *macApp
	// Runtimes and Runs configure runtime detection, that of the summary backends
	// included, and the tmux sessions. Tests set them to stay clear of the
	// installed CLIs and of real sessions.
	Runtimes runtimes.Options
	Runs     runs.Options
	// SSH configures the connections to SSH machines, and Profile is the name
	// that a machine shows for this board's relay, if any.
	SSH     sshOptions
	Profile string
	// Log receives the failures of background work, os.Stderr by default.
	Log io.Writer
}

// application is the running board of one data root, whatever shows it: the
// stores, the agents' control and the background work, behind one http.Handler.
//
// A host opens it, makes its own ingress ready, calls Start, and serves Handler.
// To quit, it first stops its ingress and then calls Stop. The host owns flags,
// listeners, windows, signals and what it prints; none of that belongs here. The
// application owns everything it opens, including Board, Runs and State, which the host
// may read and watch until Stop but never closes.
//
// Tests need no socket: see testApplication, which opens one on a temporary root
// and whose Handler takes httptest requests.
type application struct {
	Handler http.Handler
	Board   *board.Store
	Runs    *runs.Manager
	State   *desktopstate.Store // nil except in the Mac app

	prompts    []func()        // end what waits for the person; safe to repeat
	notifier   *notify.Watcher // nil but in the Mac app
	control    *launch.Controller
	remote     *remotehost.Host
	summarizer *summaries.Worker
	ssh        *sshAccess
	log        io.Writer

	gate       gate       // holds the loops back, see Pause
	mu         sync.Mutex // orders Start and Stop
	cancel     context.CancelFunc
	background sync.WaitGroup
	closers    []func() error // in the order opened
	stopped    bool
	stopErr    error
}

// openApplication opens the services on root, an absolute path. Nothing runs in
// the background until Start. If it fails, all it had opened is closed again.
// ctx bounds only the opening.
func openApplication(ctx context.Context, root string, opts applicationOptions) (_ *application, err error) {
	if opts.Opener == nil {
		opts.Opener = fileopen.New()
	}
	if opts.Web == nil {
		if opts.Web, err = pageFiles(); err != nil {
			return nil, err
		}
	}
	if opts.Log == nil {
		opts.Log = os.Stderr
	}
	a := &application{log: opts.Log}
	defer func() {
		if err != nil {
			a.Stop()
		}
	}()

	if a.Board, err = board.Open(ctx, root); err != nil {
		return nil, err
	}
	a.closers = append(a.closers, a.Board.Close)
	if a.Runs, err = runs.Open(ctx, root, opts.Runs); err != nil {
		return nil, err
	}
	a.closers = append(a.closers, a.Runs.Close)

	if opts.Mac != nil {
		if a.State, err = desktopstate.Open(ctx, root); err != nil {
			return nil, err
		}
		a.closers = append(a.closers, a.State.Close)
	}

	backend := func(target board.SummaryTarget) summaries.Summarizer {
		switch target.Backend {
		case "codex":
			return summaries.Codex{Runtimes: opts.Runtimes}
		case "claude":
			return summaries.Claude{Runtimes: opts.Runtimes}
		case "opencode":
			return summaries.OpenCode{Runtimes: opts.Runtimes, Model: target.Model}
		}
		return nil
	}
	titles := newTitler(a.Board, titleMaker(root, backend))
	a.closers = append(a.closers, closer(titles.Close))
	// Closing it releases every child.
	flows := newOnboarding(opts.Runtimes)
	a.closers = append(a.closers, closer(flows.Close))
	a.prompts = append(a.prompts, flows.Close)
	if opts.Picker == nil {
		picker := folderpick.New()
		a.closers = append(a.closers, closer(picker.Close))
		a.prompts = append(a.prompts, picker.Close)
		opts.Picker = picker
	}

	if err := fixtureSSH(&opts.SSH); err != nil {
		return nil, err
	}
	if opts.SSH.Inventory == nil {
		// Asked once there is a machine to connect to, after a.remote is set.
		opts.SSH.Inventory = connmgr.InventoryFunc(func(k connmgr.Key) connmgr.Demand { return a.remote.Demand(k) })
	}
	if a.ssh, err = openSSHAccess(ctx, root, opts.Profile, a.Board, a.Runs, opts.SSH, a.gate.enter, opts.Log); err != nil {
		return nil, err
	}
	a.closers = append(a.closers, a.ssh.Close)
	a.prompts = append(a.prompts, a.ssh.Cancel)
	a.remote = remotehost.New(remotehost.Config{Runs: a.Runs, Board: a.Board, Installation: board.Installation(a.ssh.installation),
		Access: a.ssh, CheckRuntime: validateRemoteRuntime(a.ssh, opts.SSH.allowFixtureRuntime, false),
		CheckHandoffRuntime: validateRemoteRuntime(a.ssh, opts.SSH.allowFixtureRuntime, true), Conns: a.ssh.manager, Lock: filepath.Join(root, "runs", "remote.lock")})
	a.closers = append(a.closers, closer(a.remote.Close))
	detect := appDetect(opts.Runtimes)
	a.control = launch.New(a.Runs, a.Board, launch.Options{Workspace: root, Adapters: runtimeAdapters(root),
		ValidateTarget: validateTarget(detect, flows), Remote: a.remote, GuardRemoteReservation: a.ssh.guardReservation})
	a.summarizer = summaries.New(a.Runs, summaries.Options{
		Store: a.Board, Select: func(ctx context.Context, target board.SummaryTarget) (summaries.Model, error) {
			return backend(target).Select(ctx)
		}, Lock: filepath.Join(root, "runs", "summaries.lock")})
	a.notifier = a.notifications(opts.Mac)
	a.Handler, err = newWebHandler(opts.Web, a.Board, noticeSummarizers(detect, a.summarizer.Recheck), flows, opts.Runtimes,
		a.Runs, opts.Picker, opts.Opener, a.control, a.summarizer.Opened, titles, opts.Mac, a.State, a.ssh)
	if err != nil {
		return nil, err
	}
	a.Handler = fixtureRemote(a, a.Handler)
	return a, nil
}

func closer(fn func()) func() error {
	return func() error { fn(); return nil }
}

// Start begins the background work: reconciling runs with tmux, driving them,
// following the remote ones and summarizing them. Call it once the host is sure to go on, so that a start that
// fails leaves the runs alone. The work ends when ctx is cancelled or on Stop,
// which is needed either way. Later calls, and any after Stop, do nothing.
func (a *application) Start(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped || a.cancel != nil {
		return
	}
	ctx, a.cancel = context.WithCancel(ctx)
	a.ssh.manager.Start()
	a.background.Go(func() { supervise(ctx, a.Runs, a.gate.hold(a.Runs.Reconcile), a.log) })
	// Often enough that a queued message follows an idle report closely.
	a.background.Go(func() { every(ctx, 500*time.Millisecond, "drive runs", a.gate.hold(a.control.Tick), a.log) })
	a.background.Go(func() { every(ctx, 500*time.Millisecond, "follow remote runs", a.gate.hold(a.remote.Tick), a.log) })
	a.background.Go(func() { every(ctx, time.Second, "summarize runs", a.gate.hold(a.summarizer.Tick), a.log) })
	if a.notifier != nil {
		a.background.Go(func() { a.notifier.Run(ctx, notifyEvery) })
	}
}

// Pause holds back the loops that launch, drive, reconcile and summarize, and
// waits for the work they started, so that nothing of the board writes its
// stores but a request, which the caller keeps out. It returns the function that
// lets them go on. If the work does not end before ctx does, the loops stay held
// until it has, then go on by themselves, and the error is ErrNotIdle. Only one
// pause is held at a time. Stop ends a pause.
func (a *application) Pause(ctx context.Context) (func(), error) {
	if !a.gate.pause() {
		return nil, fmt.Errorf("another pause is in progress: %w", ErrNotIdle)
	}
	drained := make(chan struct{})
	go func() {
		a.gate.running.Wait()
		// Nothing starts them again, so these may wait. Remote runs are followed
		// between the ticks too; the next one connects again.
		a.remote.Quiesce()
		a.control.Wait()
		a.summarizer.Wait()
		close(drained)
	}()
	select {
	case <-drained:
		return a.gate.resume, nil
	case <-ctx.Done():
		go func() { <-drained; a.gate.resume() }()
		return nil, fmt.Errorf("%w: %w", ErrNotIdle, ctx.Err())
	}
}

// gate lets a loop's ticks run, or holds them back.
type gate struct {
	mu      sync.Mutex
	held    bool
	free    chan struct{} // closed when what holds it back ends
	running sync.WaitGroup
}

// hold wraps tick so that it does nothing while the gate is held, and so that
// pause can wait for the ticks that run.
func (g *gate) hold(tick func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		g.mu.Lock()
		if g.held {
			g.mu.Unlock()
			return nil
		}
		g.running.Add(1)
		g.mu.Unlock()
		defer g.running.Done()
		return tick(ctx)
	}
}

// pause holds the ticks back, which is false if they are held already.
func (g *gate) pause() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held {
		return false
	}
	g.held = true
	g.free = make(chan struct{})
	return true
}

func (g *gate) resume() {
	g.mu.Lock()
	if g.held {
		g.held = false
		close(g.free)
	}
	g.mu.Unlock()
}

// enter waits until the gate is not held, for work that must be done rather than
// skipped, and returns the function to call after it.
func (g *gate) enter(ctx context.Context) (func(), error) {
	for {
		g.mu.Lock()
		if !g.held {
			g.running.Add(1)
			g.mu.Unlock()
			return g.running.Done, nil
		}
		free := g.free
		g.mu.Unlock()
		select {
		case <-free:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Cancel dismisses the folder chooser, ends sign-ins, SSH setups and checks, and refuses later ones,
// so that the requests waiting for them end. A host that waits for its requests
// before Stop calls it first. A given Picker is the host's to dismiss.
func (a *application) Cancel() {
	for _, end := range a.prompts {
		end()
	}
}

// Halt ends the background work, the launches among it, and waits for what it
// had started, leaving the stores open to read. Stop still follows. A host that
// wants to know the runs cannot change before it removes the board calls it.
func (a *application) Halt() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.stopped {
		a.ssh.Halt()
	}
	if a.stopped || a.cancel == nil {
		return
	}
	a.cancel()
	a.background.Wait()
	a.remote.Close()
	a.control.Wait()
	a.summarizer.Wait()
}

// Stop ends the background work, notifications included, and then closes the SSH connections, picker, onboarding, titles,
// desktop state, runs and board, in that order. Agents go on in tmux. Call it after the host
// stops taking requests. Any later or concurrent call waits for the first and
// returns its result.
func (a *application) Stop() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopped {
		return a.stopErr
	}
	a.stopped = true
	if a.cancel != nil {
		a.cancel()
		a.background.Wait()
		// What the last ticks started, which still uses the stores.
		a.control.Wait()
		a.summarizer.Wait()
		a.summarizer.Close()
	}
	var errs []error
	for i := len(a.closers) - 1; i >= 0; i-- {
		errs = append(errs, a.closers[i]())
	}
	a.stopErr = errors.Join(errs...)
	return a.stopErr
}

// supervise reconciles the runs with tmux until ctx is cancelled. It starts
// with the runs left by an earlier process, and leaves tmux running when it
// stops.
func supervise(ctx context.Context, agents *runs.Manager, reconcile func(context.Context) error, stderr io.Writer) {
	every(ctx, 2*time.Second, "reconcile runs", reconcile, stderr)
}

// every runs fn now and then at each interval until ctx is cancelled.
func every(ctx context.Context, interval time.Duration, name string, fn func(context.Context) error, stderr io.Writer) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	last := ""
	for {
		err := fn(ctx)
		// A lasting failure is reported once.
		if err != nil && ctx.Err() == nil && err.Error() != last {
			fmt.Fprintf(stderr, "lunar: %s: %v\n", name, err)
		}
		last = ""
		if err != nil {
			last = err.Error()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// appDetect is the runtime detection the app serves: the common row, with the
// no-turn model probe for signed-in runtimes that support it.
func appDetect(opts runtimes.Options) func(context.Context) runtimes.Snapshot {
	opts.ProbeModels = true
	return func(ctx context.Context) runtimes.Snapshot {
		// The runtimes and their sign-ins belong to the person, not to a board:
		// however many boards the app supervises, only a few probes run at once.
		select {
		case probeSlots <- struct{}{}:
			defer func() { <-probeSlots }()
		case <-ctx.Done():
		}
		return runtimes.Detect(ctx, opts)
	}
}

// probeSlots bounds the runtime probes of all boards of the process, which each
// start the CLIs of the runtimes. A request that waits for one is cancelled with
// its context.
var probeSlots = make(chan struct{}, 2)

type backendFactory func(board.SummaryTarget) summaries.Summarizer

// noticeSummarizers calls changed whenever a summary runtime is found in another
// state than the last time, as after signing in or an update.
func noticeSummarizers(detect func(context.Context) runtimes.Snapshot, changed func()) func(context.Context) runtimes.Snapshot {
	type state struct {
		path      string
		installed runtimes.InstallState
		supported runtimes.VersionState
		version   string
		auth      runtimes.AuthState
	}
	var mu sync.Mutex
	var last [3]state
	return func(ctx context.Context) runtimes.Snapshot {
		snap := detect(ctx)
		var now [3]state
		for _, row := range snap.Runtimes {
			i := slices.Index(board.SummaryRuntimes(), row.ID)
			if i >= 0 {
				now[i] = state{row.Install.Path, row.Install.State, row.Version.State, row.Version.Value, row.Auth.State}
			}
		}
		mu.Lock()
		if now != last {
			last = now
			changed()
		}
		mu.Unlock()
		return snap
	}
}
