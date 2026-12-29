// Package runs owns Lunar's agent runs: at most one live tmux session per card,
// recorded under the data root at runs/db.sqlite so that it outlives Lunar.
//
// Runs never read or change the board. Closing a Manager leaves tmux running.
package runs

import (
	"context"
	"crypto/sha256"
	"database/sql"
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
	"time"
)

// Options configures a Manager. The zero value is the app's.
type Options struct {
	// Tmux is the tmux executable, "tmux" by default.
	Tmux string
	// SocketDir holds the tmux server socket, by default a private directory
	// in /tmp: socket paths have a short length limit.
	SocketDir string
	// Socket, if set, is the absolute path of the tmux server socket itself, in
	// place of one named after the data root in SocketDir. Its directory must be
	// private to the user, and no other data root may use it.
	Socket string
	// Existing opens and migrates the current store without creating it.
	Existing bool
	// DisableRecovery keeps relay-side runs out of the local recovery flow.
	DisableRecovery bool
}

// Manager is the run store of one data root together with its tmux sessions.
// It is safe for concurrent use, also by several processes.
type Manager struct {
	store        *store
	tmux         tmux
	socket       string
	lock         string
	claims       string
	recoverLocal bool
}

// Open opens the runs under the absolute data root.
func Open(ctx context.Context, root string, opts Options) (*Manager, error) {
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("data root %q must be an absolute path: %w", root, ErrInvalid)
	}
	if opts.Tmux == "" {
		opts.Tmux = "tmux"
	}
	if opts.SocketDir == "" {
		opts.SocketDir = "/tmp/lunar-" + strconv.Itoa(os.Getuid())
	}
	dir := filepath.Join(root, "runs")
	claims := filepath.Join(dir, "claims")
	if err := os.MkdirAll(claims, 0o700); err != nil {
		return nil, fmt.Errorf("create run directory: %w", err)
	}
	st, err := openStore(ctx, filepath.Join(dir, "db.sqlite"), opts.Existing)
	if err != nil {
		return nil, err
	}
	if opts.Socket == "" {
		sum := sha256.Sum256([]byte(filepath.Clean(root)))
		opts.Socket = filepath.Join(opts.SocketDir, fmt.Sprintf("%x", sum[:8]))
	}
	return &Manager{
		store:        st,
		tmux:         tmux{opts.Tmux},
		socket:       opts.Socket,
		lock:         filepath.Join(dir, "lock"),
		claims:       claims,
		recoverLocal: !opts.DisableRecovery,
	}, nil
}

// Close releases the store.
func (m *Manager) Close() error { return m.store.db.Close() }

// exclusive runs fn holding the supervision lock of the data root. Spawning,
// reconciling and ending all hold it, so none of them ever sees another's
// half-made session, in this process or another.
func (m *Manager) exclusive(fn func() error) error {
	f, err := os.OpenFile(m.lock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("lock runs: %w", err)
	}
	defer f.Close() // releases the lock
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock runs: %w", err)
	}
	return fn()
}

// Command is the process a run executes in its pane.
type Command struct {
	// Argv starts with an absolute path.
	Argv []string
	// Env holds KEY=VALUE additions to the environment of the tmux server, in
	// which a few variables are first brought up to date with Lunar's own.
	Env []string
}

// Start reserves the card and spawns its session. build is called once, after
// the reservation, with the new run; it must not call Start, End or Reconcile.
// spec.Cwd must be free of symbolic links, so that one put there since it was
// chosen is refused.
//
// A retry with the same non-empty requestKey returns the run of the first
// attempt, whatever became of it, and spawns nothing. A card that already has a
// live run returns that run with ErrCardBusy. If spawning fails the run is
// ended; if its worker may be running unseen the run stays reserved, holding the
// card, until Reconcile can tell. In both cases the error comes with the run.
func (m *Manager) Start(ctx context.Context, spec Spec, requestKey string, build func(Run) (Command, error)) (Run, error) {
	return m.start(ctx, spec, requestKey, nil, nil, build)
}

// StartWithKickoff is Start for a run that has a first turn to deliver, or an
// Opening. A run with an Opening is reserved as StartContinuation reserves one.
func (m *Manager) StartWithKickoff(ctx context.Context, spec Spec, requestKey string, kickoff Kickstart,
	build func(Run) (Command, error)) (Run, error) {
	var from *Continuation
	if o := kickoff.Opening; o != nil {
		from = &Continuation{ParentID: o.SourceID, Kind: ResumeKind(o.Mode)}
	}
	return m.start(ctx, spec, requestKey, &kickoff, from, build)
}

func (m *Manager) start(ctx context.Context, spec Spec, requestKey string, kickoff *Kickstart,
	from *Continuation, build func(Run) (Command, error)) (Run, error) {
	if spec.CardID == "" || spec.Runtime == "" || !filepath.IsAbs(spec.Cwd) {
		return Run{}, fmt.Errorf("run needs a card, a runtime and an absolute directory: %w", ErrInvalid)
	}
	// Once reserved, a caller going away must not abandon the spawn half way.
	ctx = context.WithoutCancel(ctx)
	var run Run
	err := m.exclusive(func() error {
		// Finalize a dead run of this card, so that it does not block.
		if err := m.reconcile(ctx, spec.CardID); err != nil {
			return err
		}
		if err := privateDir(filepath.Dir(m.socket)); err != nil {
			return err
		}
		// Nothing new is reserved that could not be spawned. A run that holds the
		// card or the key is still the answer.
		if _, missing := exec.LookPath(m.tmux.bin); missing != nil {
			held, err := m.store.runs(ctx, `card_id = ? AND (state <> ? OR request_key = NULLIF(?, ''))`, spec.CardID, Ended, requestKey)
			if err != nil {
				return err
			}
			if len(held) == 0 {
				return errors.Join(ErrNoTmux, missing)
			}
		}
		var created bool
		var err error
		run, created, err = m.store.reserve(ctx, spec, requestKey, m.socket, kickoff, from)
		if err != nil || !created {
			return err
		}
		err = m.spawn(ctx, run, build)
		if after, readErr := m.store.run(ctx, run.ID); readErr == nil {
			run = after
		}
		return err
	})
	return run, err
}

func (m *Manager) spawn(ctx context.Context, run Run, build func(Run) (Command, error)) error {
	var command Command
	checked, err := directory(run.Cwd)
	if err == nil {
		command, err = build(run)
		// Building can take a while, and fail for want of the directory. The
		// gate holds should it vanish or be replaced later still.
		now, gone := directory(run.Cwd)
		if gone == nil && !os.SameFile(checked, now) {
			gone = fmt.Errorf("%w: it was replaced", ErrNoDirectory)
		}
		if gone != nil {
			err = errors.Join(gone, err)
		}
	}
	if err == nil && (len(command.Argv) == 0 || !filepath.IsAbs(command.Argv[0]) || strings.Contains(command.Argv[0], "=")) {
		err = fmt.Errorf("command must start with an absolute path without '=': %w", ErrInvalid)
	}
	if err != nil {
		m.notStarted(ctx, run, err)
		return errors.Join(err, m.store.finishLocal(ctx, run.ID, SpawnFailed, false, run.Recovery && err == ErrForkRefused))
	}
	pane, err := m.launch(ctx, run, command, uint64(checked.Sys().(*syscall.Stat_t).Ino))
	if err == nil {
		pane.ServerStarted, err = processStarted(ctx, pane.ServerPID)
		if err == nil && pane.ServerStarted != "" {
			return m.store.attach(ctx, run.ID, pane)
		}
	}
	// The session may exist all the same: ask tmux.
	if checkErr := m.check(ctx, run, m.lister(ctx)); checkErr != nil {
		return errors.Join(err, checkErr)
	}
	after, readErr := m.store.run(ctx, run.ID)
	if readErr != nil || after.State == Starting {
		return readErr
	}
	if err == nil {
		return errors.New("tmux session ended as it started")
	}
	// A run still reserved may yet turn out to have started.
	if after.State == Ended {
		m.notStarted(ctx, run, err)
	}
	return err
}

// notStarted records why a run got no session: nothing else of it will say.
func (m *Manager) notStarted(ctx context.Context, run Run, err error) {
	text := "Lunar could not start the runtime: " + err.Error()
	switch {
	case errors.Is(err, ErrNoDirectory):
		text = "Lunar could not open the folder " + run.Cwd + ", so the runtime was not started."
	case errors.Is(err, ErrNoRuntime):
		text = "Lunar could not find a working “" + run.Runtime + "” command on its PATH, so the runtime was not started. Install it, restart Lunar if needed, and try again."
	case errors.Is(err, ErrNoTmux):
		text = "Lunar could not find tmux on its PATH, so the runtime was not started. Install it, restart Lunar if needed, and try again."
	}
	m.notice(ctx, run.ID, "lunar:not-started", text)
}

// directory checks that path is a directory and is not reached through a
// symbolic link: a run's directory is resolved when it is chosen, so a link
// there now leads somewhere else.
func directory(path string) (os.FileInfo, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil && resolved != filepath.Clean(path) {
		err = fmt.Errorf("%s now leads to %s", path, resolved)
	}
	var info os.FileInfo
	if err == nil {
		info, err = os.Stat(path)
	}
	if err == nil && !info.IsDir() {
		err = syscall.ENOTDIR
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNoDirectory, err)
	}
	return info, nil
}

// privateDir creates dir, refusing one that another user could write to.
func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create socket directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("check socket directory: %w", err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 || !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("socket directory %q is not private to this user", dir)
	}
	return nil
}

// Reconcile compares every live local run with tmux: a matching session is
// adopted (a reserved run's only if its pane is the process that claimed the
// run), a missing pane ends its run once its worker is gone too, and an unclear
// answer only marks the run disconnected. Remote runs are left alone.
func (m *Manager) Reconcile(ctx context.Context) error {
	return m.exclusive(func() error { return m.reconcile(ctx, "") })
}

// reconcile checks the live local runs of cardID, or all of them when it is
// empty. The caller holds the supervision lock.
func (m *Manager) reconcile(ctx context.Context, cardID string) error {
	live, err := m.store.runs(ctx, `state <> ? AND (? = '' OR card_id = ?)`+notRemote, Ended, cardID, cardID)
	if err != nil {
		return err
	}
	list := m.lister(ctx)
	var errs []error
	for _, run := range live {
		errs = append(errs, m.check(ctx, run, list))
	}
	return errors.Join(errs...)
}

// lister lists each server's panes once.
func (m *Manager) lister(ctx context.Context) func(string) ([]paneRow, error) {
	type result struct {
		rows []paneRow
		err  error
	}
	seen := map[string]result{}
	return func(socket string) ([]paneRow, error) {
		r, ok := seen[socket]
		if !ok {
			r.rows, r.err = m.tmux.panes(ctx, socket)
			seen[socket] = r
		}
		return r.rows, r.err
	}
}

// find returns run's recorded pane among rows: the ownership marker and every
// part of the identity must match, except a PID tmux no longer reports for a
// dead pane.
func find(run Run, rows []paneRow) (paneRow, bool) {
	for _, row := range rows {
		if row.owner != run.ID {
			continue
		}
		if p := run.Pane; row.ServerPID == p.ServerPID && row.SessionID == p.SessionID &&
			row.PaneID == p.PaneID && (row.PanePID == p.PanePID || row.dead && row.PanePID == 0) {
			return row, true
		}
	}
	return paneRow{}, false
}

// sight is what tmux says about a run's pane.
type sight int

const (
	unclear sight = iota
	present
	gone
	// unclaimed is a reservation's marked pane that cannot be identified yet,
	// because no process has claimed the run.
	unclaimed
)

// observe looks for run's pane. A dead one is removed and counts as gone.
func (m *Manager) observe(ctx context.Context, run Run, list func(string) ([]paneRow, error)) (sight, Pane) {
	rows, err := list(run.Socket)
	if err != nil {
		return unclear, Pane{}
	}
	if run.Pane.PaneID == "" {
		return m.observeReserved(ctx, run, rows)
	}
	row, found := find(run, rows)
	if found {
		started, err := processStarted(ctx, row.ServerPID)
		if err != nil || started != run.Pane.ServerStarted {
			return unclear, Pane{}
		}
		if !row.dead {
			pid, err := m.WorkerPID(ctx, run.ID)
			if err != nil || pid != row.PanePID {
				return unclear, Pane{}
			}
		}
	}
	switch {
	case found && !row.dead:
		return present, row.Pane
	case found:
		m.lastWords(ctx, run, row.Pane)
		if err := m.tmux.kill(ctx, run.Socket, run.ID, row.Pane); err != nil {
			return unclear, Pane{}
		}
	case run.Pane.ServerPID != 0 && !slices.ContainsFunc(rows, func(r paneRow) bool { return r.ServerPID == run.Pane.ServerPID }):
		// The run's server did not answer at the socket. If it is still running
		// it has only become unreachable, as when the socket file is removed,
		// even if a newer server now listens there.
		started, err := processStarted(ctx, run.Pane.ServerPID)
		if err != nil || started == run.Pane.ServerStarted {
			return unclear, Pane{}
		}
	}
	return gone, Pane{}
}

// lastWords records what a worker printed if it exited before it was ready, which is
// where a runtime says why. It is best effort.
func (m *Manager) lastWords(ctx context.Context, run Run, pane Pane) {
	if run.State == Ready {
		return
	}
	if said := m.tmux.lastLines(ctx, run.Socket, run.ID, pane); said != "" {
		m.notice(ctx, run.ID, "lunar:last-words", "The session stopped before it was ready. It last printed:\n\n"+said)
	}
}

// notice adds a remark of Lunar's to the run's record. It is best effort.
func (m *Manager) notice(ctx context.Context, runID, key, text string) {
	payload, err := json.Marshal(map[string]string{"text": text})
	if err == nil {
		_, _, _ = m.store.appendEvent(ctx, runID, key, "notice", payload)
	}
}

// observeReserved looks for the pane of a run without a recorded identity. The
// marker is not enough: it stays when a pane is respawned with another process.
// Only the process that claimed the run is adopted; any other is left alone.
func (m *Manager) observeReserved(ctx context.Context, run Run, rows []paneRow) (sight, Pane) {
	var live, dead []paneRow
	for _, row := range rows {
		switch {
		case row.owner != run.ID:
		case row.dead:
			dead = append(dead, row)
		default:
			live = append(live, row)
		}
	}
	if len(live) == 0 {
		if len(dead) > 0 {
			m.lastWords(ctx, run, dead[0].Pane)
			if m.tmux.kill(ctx, run.Socket, run.ID, dead[0].Pane) != nil {
				return unclear, Pane{}
			}
		}
		return gone, Pane{}
	}
	w, claimed, err := m.claim(run.ID)
	if err != nil {
		return unclear, Pane{}
	}
	if !claimed {
		return unclaimed, Pane{}
	}
	for _, row := range live {
		if row.PanePID != w.pid {
			continue
		}
		started, err := processStarted(ctx, row.PanePID)
		if err != nil {
			return unclear, Pane{}
		}
		if started == w.started {
			return present, row.Pane
		}
	}
	return gone, Pane{}
}

// check brings one live local run up to date. Only a store failure is an error.
// A remote run has no pane or worker here to look for.
func (m *Manager) check(ctx context.Context, run Run, list func(string) ([]paneRow, error)) error {
	return m.checkExit(ctx, run, list, Exited, m.recoverLocal, false)
}

func (m *Manager) checkExit(ctx context.Context, run Run, list func(string) ([]paneRow, error), reason EndReason, remember, refused bool) error {
	if run.Remote != nil {
		return nil
	}
	seen, pane := m.observe(ctx, run, list)
	switch {
	case seen == present && run.State == Reserved:
		var err error
		pane.ServerStarted, err = processStarted(ctx, pane.ServerPID)
		if err != nil || pane.ServerStarted == "" {
			return m.store.setDisconnected(ctx, run.ID, true)
		}
		return m.store.attach(ctx, run.ID, pane)
	case seen == present || seen == unclaimed:
		return m.store.setDisconnected(ctx, run.ID, false)
	case seen == unclear && run.State != Reserved:
		return m.store.setDisconnected(ctx, run.ID, true)
	}
	// The pane is gone, or tmux cannot say whether a reservation ever got one.
	// Either way the card is freed only once no worker of this run is running
	// or can still start.
	w, err := m.fence(run.ID)
	if err != nil {
		return err
	}
	if w.alive(ctx) {
		return m.store.setDisconnected(ctx, run.ID, true)
	}
	if run.State == Reserved {
		return m.store.finish(ctx, run.ID, SpawnFailed)
	}
	return m.store.finishLocal(ctx, run.ID, reason, remember, refused)
}

// End terminates one run's pane and worker and no other. Ending an ended run
// dismisses its interruption, if any. If either cannot be confirmed gone, the
// run stays live and the error is ErrUncertain. A remote run is ErrRemote.
func (m *Manager) End(ctx context.Context, id string) (Run, error) {
	return m.end(ctx, id, nil, false)
}

// EndShowing is End, only while the pane still shows the last frame read from
// term, which the tmux server checks in one step with closing it. Otherwise the
// run is left as it is and the error wraps ErrNotSent.
func (m *Manager) EndShowing(ctx context.Context, id string, term *Terminal) (Run, error) {
	if term.runID != id || term.height == 0 {
		return Run{}, ErrNotSent
	}
	return m.end(ctx, id, term, false)
}

// RefuseFork stops an unready native recovery after a definitive adapter
// refusal. The refusal is durable only once the pane and worker are fenced.
func (m *Manager) RefuseFork(ctx context.Context, id string) (Run, error) {
	return m.end(ctx, id, nil, true)
}

func (m *Manager) end(ctx context.Context, id string, term *Terminal, refused bool) (Run, error) {
	ctx = context.WithoutCancel(ctx)
	var run Run
	err := m.exclusive(func() error {
		var err error
		if run, err = m.store.run(ctx, id); err != nil {
			return err
		}
		if refused && (run.State == Reserved || !run.Recovery || run.RecoveryReady || run.Lineage == nil || run.Lineage.Kind != Native) {
			return ErrConflict
		}
		if !run.Live() {
			if refused {
				_, err = m.store.change(ctx, `UPDATE runs SET recovery = 2
					WHERE id = ? AND state = 'ended' AND end_reason = 'exited' AND recovery = 1`, id)
				return err
			}
			if run.Interrupted && term == nil {
				_, err = m.store.change(ctx, `UPDATE runs SET interrupted = NULL WHERE id = ? AND interrupted = 1`, id)
				if err == nil {
					run.Interrupted = false
				}
			}
			return err
		}
		if run.Remote != nil {
			return errRemoteRun(id)
		}
		reason, observedReason := Stopped, Exited
		if refused {
			reason, observedReason = SpawnFailed, SpawnFailed
		}
		if err := m.checkExit(ctx, run, m.lister(ctx), observedReason, false, refused); err != nil {
			return err
		}
		if run, err = m.store.run(ctx, id); err != nil || !run.Live() {
			return err
		}
		// An unclaimed pane is left alone: fencing below keeps it from becoming
		// this run's worker.
		seen, pane := m.observe(ctx, run, m.lister(ctx))
		if term != nil && seen != present {
			return ErrNotSent
		}
		switch seen {
		case unclear:
			return ErrUncertain
		case present:
			kill := func() error { return m.tmux.kill(ctx, run.Socket, run.ID, pane) }
			if term != nil {
				kill = func() error { return term.close(ctx) }
			}
			if err := kill(); err != nil {
				return err
			}
			// A server that exits with its last pane gives odd answers meanwhile.
			rows, err := m.tmux.panes(ctx, run.Socket)
			for deadline := time.Now().Add(killGrace); err != nil && time.Now().Before(deadline); {
				time.Sleep(20 * time.Millisecond)
				rows, err = m.tmux.panes(ctx, run.Socket)
			}
			if err != nil {
				return err
			}
			// A pane respawned since it was observed is no longer this run's:
			// it stays, and the claim below decides whether the run can end.
			if _, survived := find(Run{ID: run.ID, Pane: pane}, rows); survived {
				return fmt.Errorf("pane survived: %w", ErrUncertain)
			}
		}
		// Closing the pane only hangs the worker up, which it may ignore.
		w, err := m.fence(id)
		if err != nil {
			return err
		}
		if err := w.terminate(ctx); err != nil {
			return errors.Join(err, m.store.setDisconnected(ctx, id, true))
		}
		if err := m.store.finishLocal(ctx, id, reason, false, refused); err != nil {
			return err
		}
		run, err = m.store.run(ctx, id)
		return err
	})
	return run, err
}

// Run returns the run with id.
func (m *Manager) Run(ctx context.Context, id string) (Run, error) { return m.store.run(ctx, id) }

// Live returns the runs that hold their cards, oldest first.
func (m *Manager) Live(ctx context.Context) ([]Run, error) {
	return m.store.runs(ctx, `state <> ?`, Ended)
}

// Interrupted returns the exact runs still eligible for local recovery.
func (m *Manager) Interrupted(ctx context.Context) ([]Run, error) {
	return m.store.runs(ctx, `interrupted = 1`)
}

// All returns every run, live or ended, oldest first.
func (m *Manager) All(ctx context.Context) ([]Run, error) { return m.store.runs(ctx, `1`) }

// RequestKey returns the request key a run was started under, empty if none.
func (m *Manager) RequestKey(ctx context.Context, id string) (string, error) {
	var key string
	err := m.store.db.QueryRowContext(ctx, `SELECT COALESCE(request_key, '') FROM runs WHERE id = ?`, id).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("read run: %w", err)
	}
	return key, nil
}

// ByKey returns the run a request key first made on a card.
func (m *Manager) ByKey(ctx context.Context, cardID, key string) (Run, error) {
	return scanRun(m.store.db.QueryRowContext(ctx,
		`SELECT `+columns+` FROM runs WHERE card_id = ? AND request_key = ?`, cardID, key))
}

// Latest returns the card's most recent run, live or ended.
func (m *Manager) Latest(ctx context.Context, cardID string) (Run, error) {
	all, err := m.store.runs(ctx, `card_id = ?`, cardID)
	if err != nil {
		return Run{}, err
	}
	if len(all) == 0 {
		return Run{}, ErrNotFound
	}
	return all[len(all)-1], nil
}

// MarkReady records that a starting run accepts input.
func (m *Manager) MarkReady(ctx context.Context, id string) error {
	tx, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE runs SET state = ?, recovery = CASE WHEN recovery = 1 THEN 3 ELSE recovery END
		WHERE id = ? AND state IN (?, ?)`,
		Ready, id, Starting, Ready)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		tx.Rollback()
		return m.allowed(ctx, id, false, nil)
	}
	if err := retireInterruption(ctx, tx, id); err != nil {
		return err
	}
	return tx.Commit()
}

// SetRuntimeSession records the runtime's own session ID, which then stays.
func (m *Manager) SetRuntimeSession(ctx context.Context, id, session string) error {
	if session == "" {
		return ErrInvalid
	}
	ok, err := m.store.change(ctx, `UPDATE runs SET runtime_session = ?1 WHERE id = ?2 AND runtime_session IN ('', ?1)`,
		session, id)
	return m.allowed(ctx, id, ok, err)
}

func (m *Manager) allowed(ctx context.Context, id string, ok bool, err error) error {
	if err != nil || ok {
		return err
	}
	if _, err := m.store.run(ctx, id); err != nil {
		return err
	}
	return ErrConflict
}

// Append records an event of a run, once per source key. Ended runs accept
// events too, so that the end of a transcript can be saved.
func (m *Manager) Append(ctx context.Context, id, sourceKey, kind string, payload json.RawMessage) (Event, bool, error) {
	return m.store.appendEvent(ctx, id, sourceKey, kind, payload)
}

// Events returns a page of a run's events in order.
func (m *Manager) Events(ctx context.Context, id string, p Page) ([]Event, error) {
	return m.store.events(ctx, id, p)
}
