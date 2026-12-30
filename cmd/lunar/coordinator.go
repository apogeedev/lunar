package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/apogeedev/lunar/internal/profile"
)

// The coordinator is the Mac app's supervisor of every board in the catalog. One
// process, one window and one HTTP handler show one board, the active one; all
// the others run just the same: each has its own profile lock, stores, control
// loop, summary and title workers and notification observer, as the single
// board had before.
//
// # Rules
//
//   - A board is opened from its catalog entry when its status is ready, and
//     never otherwise: a missing or unsafe root is reported, not recreated.
//   - Every board holds its own profile lock (profile.AcquireDesktop) from before
//     its stores open until after they close. A board that is busy (another Lunar
//     has it), damaged or failing to open is recorded with its error and does not
//     affect the others. A busy board is tried again now and then, as the other
//     process may quit; any other failure waits for Retry.
//   - Selecting a board changes what the window shows, and nothing else. No
//     board stops, and no queue is paused, because of a selection.
//   - Add, Open, Retry and Select are serialized with each other.
//   - Every request to a board holds a lease on it. Quiesce, for export or
//     removal, refuses new leases, waits for the ones held, and leaves the board
//     open and owned (lock held, loops running) until Resume or Retire. An
//     operation that holds a lease and then wants maintenance calls
//     Lease.Quiesce, which gives up its own lease first, so it never waits for
//     itself.
//   - Stop, which Quit calls once, ends the dialogs and sign-ins, gives the held
//     leases a short grace, waits for maintenance in progress, and then stops the
//     boards in parallel and releases their locks. Agents go on in tmux.
//
// The coordinator knows nothing of AppKit. Tests give it a serviceFactory.
type boardService struct {
	// Handler serves the board's page and API.
	Handler http.Handler
	// Start begins the background work, once.
	Start func(ctx context.Context)
	// Cancel dismisses what waits for the person. Safe to repeat.
	Cancel func()
	// Left is told that the window no longer shows the board as it did in the
	// activation generation: no page of that one, or of an earlier one, can take
	// part in anything any more. It is called with the coordinator's lock held, so
	// it must neither wait nor call the coordinator. Nil if the board does not care.
	Left func(generation uint64)
	// Stop ends the background work and closes the stores. Agents go on in tmux.
	Stop func() error
	// Target says what a click on the notification about run of card opens.
	Target func(ctx context.Context, card, run string) (string, string, bool)
	// Lock is the board's profile lock. The coordinator closes it after Stop.
	Lock *profile.Lock
	// Pause holds back the board's background work and waits for what it
	// started. The returned function lets it go on. It fails with ErrNotIdle if
	// that does not end in time. Nil if the board cannot be paused.
	Pause func(ctx context.Context) (resume func(), err error)
	// Halt ends the background work that can start agents and waits for it,
	// leaving the stores readable. Nil if there is none to end.
	Halt func()
	// Live counts the agents that hold a card: every run that has not ended,
	// whatever it is doing, including those whose state is unknown. A board that
	// cannot say has no Live, and is never removed.
	Live func(ctx context.Context) (int, error)
	// OrphanCleanup reports whether deletion would abandon remote stop retries.
	OrphanCleanup func(ctx context.Context) (bool, error)
	// Folders lists the working folders registered on the board. A board that
	// cannot say has no Folders, and is never removed.
	Folders func(ctx context.Context) ([]string, error)

	app *application // of appFactory, for the tests of this package
}

// serviceFactory opens the services of one ready board, taking its profile lock
// first, or using held if it is not nil, which is then the caller's to close if
// the factory fails. If it fails it has released everything else it took.
type serviceFactory func(ctx context.Context, b profile.Board, held *profile.Lock) (*boardService, error)

var (
	// ErrNotRunning means the board has not started: it is opening, busy or
	// damaged. Status says why.
	ErrNotRunning = errors.New("the board is not running")
	// ErrQuiesced means the board is in maintenance.
	ErrQuiesced = errors.New("the board is in maintenance")
	// errKeepClosed marks a failure after which the board must not be opened
	// again where it was: its folder is not what its lock was taken on.
	errKeepClosed = errors.New("the folder of the board is not the one that was held")
	// ErrClosing means the app is quitting.
	ErrClosing = errors.New("the app is quitting")
	// ErrNotIdle means the background work of a board did not end in time to
	// pause it.
	ErrNotIdle = errors.New("the board's background work has not ended")
	// ErrStaleProfile means a page or a caller refers to a board that is not the
	// one shown any more, or was shown in an earlier generation.
	ErrStaleProfile  = errors.New("the page belongs to a board that is no longer shown")
	errFolderMissing = errors.New("the folder of the board is missing")
	// ErrUnknownBoard means no board of the catalog has this ID.
	ErrUnknownBoard = errors.New("no such board")
)

type slotState string

const (
	stateOpening slotState = "opening"
	stateRunning slotState = "running"
	stateFailed  slotState = "failed"
)

type slot struct {
	board  profile.Board
	state  slotState
	err    error
	svc    *boardService
	leases int
	// quiesced is set while a maintenance holds the board.
	quiesced bool
	drained  chan struct{} // closed when leases reaches zero, if someone waits
	retire   bool          // a Retire is in progress
}

// coordinatorOptions configure a coordinator.
type coordinatorOptions struct {
	Catalog *profile.Catalog
	Factory serviceFactory
	Log     io.Writer
	// Parallel bounds how many boards open at the same time, 3 by default.
	Parallel int
	// BusyRetry is how often a busy board is tried again, 5 seconds by default.
	BusyRetry time.Duration
	// Grace is how long Stop waits for requests, 2 seconds by default.
	Grace time.Duration
	// OnRemoved is told, after a board has left the catalog and stopped, which
	// one it was, so that the host drops what it keeps for it. Called without
	// any coordinator lock held.
	OnRemoved func(profile.Board)
	// ConfirmTTL is how long a deletion confirmation lasts, 60 seconds by default.
	ConfirmTTL time.Duration
}

type coordinator struct {
	cat       *profile.Catalog
	factory   serviceFactory
	log       io.Writer
	parallel  int
	busyRetry time.Duration
	grace     time.Duration
	onRemoved func(profile.Board)
	confirmTL time.Duration
	now       func() time.Time

	// opMu serializes Add, Open, Retry, Select and the opening of Start.
	opMu sync.Mutex
	// commitMu is held by an activation from the check that its board is
	// available until the board is published as shown, and by Quiesce while it
	// marks a board, so a maintenance either comes first, and the activation
	// fails, or after, and finds the board shown.
	commitMu sync.Mutex
	// beforeSelect, if set, runs in an activation just before the selection is
	// stored. Tests use it to meet the moment a maintenance could come.
	beforeSelect func()

	mu         sync.Mutex
	slots      map[string]*slot
	order      []string // by creation
	active     string   // the selection, which may not run
	shown      string   // the board the window showed at the last look, see viewLocked
	incomplete bool     // shutdown exceeded a grace period (under mu)
	gen        uint64   // activation generation: counts the changes of the board shown
	secret     [32]byte // signs the bindings of pages
	cmds       map[string]ProfileCommand
	confirm    map[string]confirmation // pending deletion confirmations, by token
	closing    bool
	ops        sync.WaitGroup // maintenance in progress

	ctx    context.Context
	cancel context.CancelFunc
	bg     sync.WaitGroup

	stopOnce sync.Once
	stopped  chan struct{}
	stopErr  error
}

func newCoordinator(opts coordinatorOptions) *coordinator {
	c := &coordinator{cat: opts.Catalog, factory: opts.Factory, log: opts.Log, parallel: opts.Parallel,
		busyRetry: opts.BusyRetry, grace: opts.Grace, slots: map[string]*slot{}, stopped: make(chan struct{}),
		onRemoved: opts.OnRemoved, confirmTL: opts.ConfirmTTL, now: time.Now}
	if c.confirmTL <= 0 {
		c.confirmTL = time.Minute
	}
	if c.log == nil {
		c.log = os.Stderr
	}
	if c.parallel < 1 {
		c.parallel = 3
	}
	if c.busyRetry <= 0 {
		c.busyRetry = 5 * time.Second
	}
	if c.grace <= 0 {
		c.grace = 2 * time.Second
	}
	c.cmds = map[string]ProfileCommand{"switch": c.switchCommand}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	if c.cat != nil {
		c.cat.SetCleanupGuard(c.registeredFolders)
	}
	if _, err := rand.Read(c.secret[:]); err != nil {
		panic(err)
	}
	return c
}

// Start opens every board of the catalog, active or not, in parallel and a few
// at a time, and selects the board of the last selection, or the oldest. A board
// that fails to open is recorded and reported on the log; Start itself fails
// only if the catalog does. It returns once all have been tried.
func (c *coordinator) Start(ctx context.Context) error {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	boards, err := c.cat.List()
	if err != nil {
		return err
	}
	active, err := c.cat.Active()
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.active = active.ID
	for _, b := range boards {
		c.slots[b.ID] = &slot{board: b, state: stateOpening}
		c.order = append(c.order, b.ID)
	}
	c.mu.Unlock()

	limit := make(chan struct{}, c.parallel)
	var wg sync.WaitGroup
	for _, b := range boards {
		wg.Add(1)
		limit <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-limit }()
			c.openSlot(ctx, b.ID, false)
		}()
	}
	wg.Wait()
	c.bg.Go(c.retryBusy)
	return nil
}

// openSlot opens the board of the slot, which is opening or failed, and records
// the outcome. Callers hold opMu, so no two open the same board.
func (c *coordinator) openSlot(ctx context.Context, id string, quiet bool) error {
	c.mu.Lock()
	s := c.slots[id]
	if s == nil {
		c.mu.Unlock()
		return fmt.Errorf("board %q: %w", id, ErrUnknownBoard)
	}
	if c.closing {
		c.mu.Unlock()
		return ErrClosing
	}
	if s.state == stateRunning {
		c.mu.Unlock()
		return nil
	}
	s.state, s.err = stateOpening, nil
	b := s.board
	c.mu.Unlock()

	svc, err := c.open(ctx, id, b)

	c.mu.Lock()
	if err == nil && c.closing {
		// Quit came in meanwhile: this one must not be left behind.
		c.mu.Unlock()
		err = errors.Join(ErrClosing, c.release(svc))
		c.mu.Lock()
	}
	defer c.mu.Unlock()
	if err != nil {
		s.state, s.err = stateFailed, err
		if !quiet && !errors.Is(err, ErrClosing) {
			fmt.Fprintf(c.log, "lunar: board %q did not start: %v\n", b.Name, err)
		}
		return err
	}
	s.state, s.svc = stateRunning, svc
	svc.Start(c.ctx)
	return nil
}

// open refreshes the entry of the catalog and opens the board if it may be.
func (c *coordinator) open(ctx context.Context, id string, b profile.Board) (*boardService, error) {
	fresh, err := c.cat.Get(id)
	if err != nil {
		return nil, err
	}
	b = fresh
	switch b.Status {
	case profile.StatusReady:
	case profile.StatusMissing:
		return nil, fmt.Errorf("%w, and Lunar does not recreate it: %w", errFolderMissing, profile.ErrUnsafe)
	default:
		return nil, fmt.Errorf("the folder of the board is not safe to open: %w", profile.ErrUnsafe)
	}
	// One root, one set of loops. The lock would refuse a second one in this
	// process too, but then it would say the root is busy.
	c.mu.Lock()
	defer c.mu.Unlock()
	for other, o := range c.slots {
		if other != id && o.svc != nil && sameDir(o.board.Root, b.Root) {
			return nil, fmt.Errorf("board %q already runs on this folder: %w", o.board.Name, profile.ErrUnsafe)
		}
	}
	c.slots[id].board = b
	c.mu.Unlock()
	defer c.mu.Lock()
	return c.factory(ctx, b, nil)
}

func sameDir(a, b string) bool {
	x, err1 := os.Stat(a)
	y, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}

// release stops a service and releases its lock.
func (c *coordinator) release(svc *boardService) error {
	err := svc.Stop()
	if svc.Lock != nil {
		err = errors.Join(err, svc.Lock.Close())
	}
	return err
}

// retryBusy tries the boards that another Lunar had again, until Stop.
func (c *coordinator) retryBusy() {
	tick := time.NewTicker(c.busyRetry)
	defer tick.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-tick.C:
		}
		c.mu.Lock()
		var busy []string
		for _, id := range c.order {
			if s := c.slots[id]; s.state == stateFailed && errors.Is(s.err, profile.ErrInUse) {
				busy = append(busy, id)
			}
		}
		c.mu.Unlock()
		for _, id := range busy {
			c.opMu.Lock()
			c.mu.Lock()
			stillBusy := c.slots[id] != nil && c.slots[id].state == stateFailed && errors.Is(c.slots[id].err, profile.ErrInUse)
			c.mu.Unlock()
			if stillBusy {
				c.openSlot(c.ctx, id, true)
			}
			c.opMu.Unlock()
		}
	}
}

// Add creates a board named name, which is checked as the catalog checks names,
// and starts it. If the board is created but cannot start, it is in the catalog
// and Status, and the error is returned with the board.
func (c *coordinator) Add(ctx context.Context, name string) (profile.Board, error) {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	if c.isClosing() {
		return profile.Board{}, ErrClosing
	}
	b, err := c.cat.Create(name, func(string) error { return nil })
	if err != nil {
		return profile.Board{}, err
	}
	c.mu.Lock()
	c.slots[b.ID] = &slot{board: b, state: stateOpening}
	c.order = append(c.order, b.ID)
	c.mu.Unlock()
	return b, c.openSlot(ctx, b.ID, false)
}

// Open starts a board of the catalog that is not running, as Retry does.
func (c *coordinator) Open(ctx context.Context, id string) error {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	if _, err := c.cat.Get(id); err != nil {
		return err
	}
	c.mu.Lock()
	if c.slots[id] == nil {
		b, _ := c.cat.Get(id)
		c.slots[id] = &slot{board: b, state: stateOpening}
		c.order = append(c.order, id)
	}
	c.mu.Unlock()
	return c.openSlot(ctx, id, false)
}

// Retry opens a board that failed to start, again.
func (c *coordinator) Retry(ctx context.Context, id string) error { return c.Open(ctx, id) }

// Select shows the board in the window and records it as the last selection. The
// board must be running. Nothing else changes, but the activation generation, if
// the board shown is another one.
func (c *coordinator) Select(id string) error {
	_, err := c.activate(id, 0, false)
	return err
}

// Activate is Select for a caller that decided on the board shown at generation
// from, the one of the page it serves: it fails with ErrStaleProfile, and
// changes nothing, if the board shown has changed since. It returns the
// generation of the board shown afterwards, which is from + 1 if the board
// changed, and from if id was shown already. Pages of the earlier generation are
// refused from then on, even if their board is shown again.
func (c *coordinator) Activate(id string, from uint64) (uint64, error) {
	return c.activate(id, from, true)
}

func (c *coordinator) activate(id string, from uint64, check bool) (uint64, error) {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	c.commitMu.Lock()
	defer c.commitMu.Unlock()
	c.mu.Lock()
	s := c.slots[id]
	c.viewLocked()
	switch {
	case c.closing:
		c.mu.Unlock()
		return 0, ErrClosing
	case check && from != c.gen:
		c.mu.Unlock()
		return 0, ErrStaleProfile
	case s == nil:
		c.mu.Unlock()
		return 0, fmt.Errorf("board %q: %w", id, ErrUnknownBoard)
	case s.state != stateRunning:
		c.mu.Unlock()
		return 0, fmt.Errorf("board %q: %w", s.board.Name, ErrNotRunning)
	case s.quiesced:
		// Its requests are refused, so a page of it would not load.
		c.mu.Unlock()
		return 0, fmt.Errorf("board %q: %w", s.board.Name, ErrQuiesced)
	}
	c.mu.Unlock()
	if c.beforeSelect != nil {
		c.beforeSelect()
	}
	if err := c.cat.SetActive(id); err != nil {
		return 0, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active = id
	c.viewLocked()
	return c.gen, nil
}

// viewLocked is currentLocked, and counts a change of the board shown, which is
// what starts a new generation. Every look at the board shown goes through it.
func (c *coordinator) viewLocked() *slot {
	s := c.currentLocked()
	id := ""
	if s != nil {
		id = s.board.ID
	}
	if id != c.shown {
		if old := c.slots[c.shown]; old != nil && old.svc != nil && old.svc.Left != nil {
			old.svc.Left(c.gen)
		}
		c.shown = id
		c.gen++
	}
	return s
}

func (c *coordinator) isClosing() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closing
}

// BoardStatus is what Status says of one board.
type BoardStatus struct {
	ID, Name, Root string
	State          string // opening, running or failed
	Err            error  // why it failed
	Active         bool   // what the window shows
	Selected       bool   // the last selection, which may not run
	Quiesced       bool
	Leases         int
}

// Status lists the boards in creation order.
func (c *coordinator) Status() []BoardStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	cur := c.currentLocked()
	var out []BoardStatus
	for _, id := range c.order {
		s := c.slots[id]
		out = append(out, BoardStatus{ID: id, Name: s.board.Name, Root: s.board.Root, State: string(s.state), Err: s.err,
			Active: s == cur, Selected: id == c.active, Quiesced: s.quiesced, Leases: s.leases})
	}
	return out
}

// Active is the ID of the board the window shows, or "" if none runs. It is the
// last selection, or, while that one does not run, the oldest board that does.
func (c *coordinator) Active() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.currentLocked(); s != nil {
		return s.board.ID
	}
	return ""
}

func (c *coordinator) currentLocked() *slot {
	if s := c.slots[c.active]; s != nil && s.state == stateRunning {
		return s
	}
	for _, id := range c.order {
		if s := c.slots[id]; s.state == stateRunning {
			return s
		}
	}
	return nil
}

// Lease is the right to use a running board for one operation, such as a
// request. Release it when done; it is safe to repeat.
type Lease struct {
	c    *coordinator
	s    *slot
	done sync.Once
	// Service is the board's services, usable until Release.
	Service *boardService
}

// Acquire leases the board with the ID, or fails with ErrNotRunning, ErrQuiesced
// or ErrClosing.
func (c *coordinator) Acquire(id string) (*Lease, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.slots[id]
	if s == nil {
		return nil, fmt.Errorf("board %q: %w", id, ErrUnknownBoard)
	}
	return c.leaseLocked(s)
}

func (c *coordinator) leaseLocked(s *slot) (*Lease, error) {
	switch {
	case c.closing:
		return nil, ErrClosing
	case s.state != stateRunning:
		return nil, fmt.Errorf("board %q: %w", s.board.Name, ErrNotRunning)
	case s.quiesced:
		return nil, fmt.Errorf("board %q: %w", s.board.Name, ErrQuiesced)
	}
	s.leases++
	return &Lease{c: c, s: s, Service: s.svc}, nil
}

// Release gives the lease back.
func (l *Lease) Release() {
	l.done.Do(func() {
		l.c.mu.Lock()
		defer l.c.mu.Unlock()
		l.c.dropLocked(l.s)
	})
}

func (c *coordinator) dropLocked(s *slot) {
	s.leases--
	if s.leases == 0 && s.drained != nil {
		close(s.drained)
		s.drained = nil
	}
}

// Quiesce is Coordinator.Quiesce for the holder of the lease, which it gives
// up: the lease is gone whether Quiesce succeeds or not.
func (l *Lease) Quiesce(ctx context.Context) (*Maintenance, error) {
	released := false
	l.done.Do(func() { released = true })
	if !released {
		return nil, errors.New("the lease is already released")
	}
	return l.c.quiesce(ctx, l.s, true)
}

// Quiesce stops new leases on the board and waits for those held to end. The
// board stays open and owned. It fails with ErrQuiesced if the board is in
// maintenance already, and with ctx's error if the leases do not end in time,
// in which case the board is as before. Call Resume or Retire on the result.
// An operation that holds a lease must use Lease.Quiesce.
func (c *coordinator) Quiesce(ctx context.Context, id string) (*Maintenance, error) {
	c.mu.Lock()
	s := c.slots[id]
	c.mu.Unlock()
	if s == nil {
		return nil, fmt.Errorf("board %q: %w", id, ErrUnknownBoard)
	}
	return c.quiesce(ctx, s, false)
}

func (c *coordinator) quiesce(ctx context.Context, s *slot, held bool) (*Maintenance, error) {
	c.commitMu.Lock()
	c.mu.Lock()
	fail := func(err error) (*Maintenance, error) {
		if held {
			c.dropLocked(s)
		}
		c.mu.Unlock()
		c.commitMu.Unlock()
		return nil, err
	}
	switch {
	case c.closing:
		return fail(ErrClosing)
	case s.state != stateRunning:
		return fail(fmt.Errorf("board %q: %w", s.board.Name, ErrNotRunning))
	case s.quiesced:
		return fail(fmt.Errorf("board %q: %w", s.board.Name, ErrQuiesced))
	}
	s.quiesced = true
	if held {
		c.dropLocked(s)
	}
	c.mu.Unlock()
	c.commitMu.Unlock()
	if err := c.waitDrained(ctx, s); err != nil {
		c.mu.Lock()
		s.quiesced = false
		c.mu.Unlock()
		return nil, err
	}
	return &Maintenance{c: c, s: s}, nil
}

func (c *coordinator) waitDrained(ctx context.Context, s *slot) error {
	for {
		c.mu.Lock()
		if s.leases == 0 {
			c.mu.Unlock()
			return nil
		}
		if s.drained == nil {
			s.drained = make(chan struct{})
		}
		ch := s.drained
		c.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Maintenance is a board that has been quiesced: no request is in flight or let
// in, and the board is still open with its lock held, so nothing else can use
// its folder. End it with Resume or Retire.
type Maintenance struct {
	c    *coordinator
	s    *slot
	once sync.Once
}

// Root is the folder of the board. Use it only until Resume or Retire.
func (m *Maintenance) Root() string { return m.s.board.Root }

// ID is the ID of the board.
func (m *Maintenance) ID() string { return m.s.board.ID }

// Resume lets requests in again.
func (m *Maintenance) Resume() {
	m.once.Do(func() {
		m.c.mu.Lock()
		m.s.quiesced = false
		m.c.mu.Unlock()
	})
}

// Retire stops the board's services, closing its stores but keeping its lock,
// calls fn with its folder, and then releases the lock and forgets the board.
// fn is where a removal goes, as the catalog wants the lock held around it. If
// fn fails the board is opened again and fn's error returned. Retire fails with
// ErrClosing if the app is quitting, and the board stays as it is.
func (m *Maintenance) Retire(ctx context.Context, fn func(root string) error) error {
	return m.RetireChecked(ctx, nil, fn)
}

// RetireChecked is Retire, which first ends the board's background work, so
// that nothing can start an agent, and calls verify, with the board still
// readable and its lock held. If verify fails the board is opened again, fn is
// not called, and verify's error is returned.
func (m *Maintenance) RetireChecked(ctx context.Context, verify func(ctx context.Context, svc *boardService) error, fn func(root string) error) error {
	c, s := m.c, m.s
	var err error
	ran := false
	m.once.Do(func() {
		ran = true
		c.mu.Lock()
		if c.closing {
			s.quiesced = false
			c.mu.Unlock()
			err = ErrClosing
			return
		}
		// Quit waits for what this does to the folder, but not for a maintenance
		// that only holds requests back.
		c.ops.Add(1)
		defer c.ops.Done()
		svc := s.svc
		s.retire = true
		c.mu.Unlock()

		svc.Cancel()
		if verify != nil {
			if svc.Halt != nil {
				svc.Halt()
			}
			err = verify(ctx, svc)
		}
		if stopErr := svc.Stop(); stopErr != nil {
			fmt.Fprintf(c.log, "lunar: stop board %q: %v\n", s.board.Name, stopErr)
			// A board whose stores did not close cleanly is not detached: its
			// files stay as they are, and it is opened again below.
			if err == nil {
				err = fmt.Errorf("stop board %q: %w", s.board.Name, stopErr)
			}
		}
		if err == nil {
			err = fn(s.board.Root)
		}
		if err != nil && (errors.Is(err, errKeepClosed) || errors.Is(err, profile.ErrRemoving)) {
			// What is at the board's folder may not be the board, or the catalog
			// may have moved it: opening it again could build a board there under
			// a lock that belongs to something else. It stays down, with its lock
			// released, until the catalog says what it is.
			c.mu.Lock()
			s.retire, s.quiesced = false, false
			s.state, s.err, s.svc = stateFailed, err, nil
			c.mu.Unlock()
			err = errors.Join(err, svc.Lock.Close())
			return
		}
		if err != nil {
			// Still ours only if the folder is the one the lock was taken in and
			// holds the lock's file, whatever failed: a stop that failed may have
			// let something else take the folder's place. If either is uncertain
			// the board stays down.
			if _, perr := svc.Lock.Pin(s.board.Root); perr != nil {
				c.mu.Lock()
				s.retire, s.quiesced = false, false
				s.state, s.err, s.svc = stateFailed, errors.Join(err, errKeepClosed, perr), nil
				c.mu.Unlock()
				err = errors.Join(err, errKeepClosed, perr, svc.Lock.Close())
				return
			}
			again, openErr := c.factory(ctx, s.board, svc.Lock)
			c.mu.Lock()
			s.retire = false
			if openErr != nil {
				s.state, s.err, s.svc = stateFailed, openErr, nil
				svc.Lock.Close()
				err = errors.Join(err, openErr)
			} else {
				s.svc = again
				again.Start(c.ctx)
			}
			s.quiesced = false
			c.mu.Unlock()
			return
		}
		lockErr := svc.Lock.Close()
		c.mu.Lock()
		delete(c.slots, s.board.ID)
		for i, id := range c.order {
			if id == s.board.ID {
				c.order = append(c.order[:i], c.order[i+1:]...)
				break
			}
		}
		c.mu.Unlock()
		err = lockErr
	})
	if !ran {
		return errors.New("the maintenance has ended")
	}
	return err
}

// Paused holds back, for at most wait, the board's background work, its loops that launch, drive,
// reconcile and summarize, waits for what they started, calls fn with the folder
// of the board and its exclusive profile lock, and lets the board go on, whatever
// fn returns. The board stays open with the same services, sessions and agents:
// it is for work that reads the folder of a board that stays. With the board
// quiesced, no request writes either. If the loops do not end in time, or the
// board cannot be paused, fn is not called and the error is ErrNotIdle; the board
// is as before. fn's context ends if the app quits. The maintenance ends with
// this call. It fails with ErrClosing if the app is quitting.
func (m *Maintenance) Paused(ctx context.Context, wait time.Duration, fn func(ctx context.Context, root string, lock *profile.Lock) error) error {
	c, s := m.c, m.s
	var err error
	ran := false
	m.once.Do(func() {
		ran = true
		defer func() {
			c.mu.Lock()
			s.quiesced = false
			c.mu.Unlock()
		}()
		c.mu.Lock()
		if c.closing {
			c.mu.Unlock()
			err = ErrClosing
			return
		}
		// Quit waits for what this does to the folder.
		c.ops.Add(1)
		defer c.ops.Done()
		svc := s.svc
		c.mu.Unlock()
		if svc == nil || svc.Pause == nil || svc.Lock == nil {
			err = fmt.Errorf("board %q: %w", s.board.Name, ErrNotIdle)
			return
		}
		pctx, stop := context.WithTimeout(ctx, wait)
		resume, perr := svc.Pause(pctx)
		stop()
		if perr != nil {
			err = perr
			return
		}
		defer resume()
		run, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(c.ctx, cancel)()
		err = fn(run, s.board.Root, svc.Lock)
	})
	if !ran {
		return errors.New("the maintenance has ended")
	}
	return err
}

// unscopeCard splits the card of a notification sent by a build that put the
// board's ID in front of the card, "<id>:<card>". A card with no board is of a
// build with one board, and comes from no board of the app that can be named.
func unscopeCard(card string) (board, rest string) {
	if i := strings.IndexByte(card, ':'); i == 32 {
		return card[:i], card[i+1:]
	}
	return "", card
}

// NotificationTarget is what a click on a notification of the board with the ID
// profile opens: that board, and in it the run of the card, the card's
// conversation if the run is no longer the card's, or nothing (ok false). It is
// the board of the notification, shown or not; the page switches to it. A
// board that is gone, does not run or is in maintenance opens nothing, and no
// other board is ever asked for a card of the same ID. A notification without a
// board, as an earlier build with one board sent, opens nothing either.
func (c *coordinator) NotificationTarget(ctx context.Context, profile, card, run string) (string, string, string, bool) {
	if profile == "" {
		profile, card = unscopeCard(card)
	}
	if profile == "" {
		return "", "", "", false
	}
	l, err := c.Acquire(profile)
	if err != nil {
		return "", "", "", false
	}
	defer l.Release()
	if l.Service.Target == nil {
		return "", "", "", false
	}
	card, run, ok := l.Service.Target(ctx, card, run)
	if !ok {
		return "", "", "", false
	}
	return profile, card, run, true
}

// BoardName is the name of the board with the ID, as the person sees it, and
// whether the coordinator has that board.
func (c *coordinator) BoardName(id string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := c.slots[id]; s != nil {
		return s.board.Name, true
	}
	return "", false
}

// unavailable shows why there is no board to show.
func (c *coordinator) unavailable(w http.ResponseWriter, why error) {
	var b strings.Builder
	b.WriteString("<!doctype html><meta charset=utf-8><title>Lunar</title><body style=\"font:14px system-ui;margin:2em\"><h1>Lunar has no board to show</h1>")
	if why != nil {
		b.WriteString("<p>" + html.EscapeString(why.Error()) + "</p>")
	}
	b.WriteString("<ul>")
	for _, st := range c.Status() {
		msg := st.State
		if st.Err != nil {
			msg = st.Err.Error()
		}
		fmt.Fprintf(&b, "<li><b>%s</b>: %s</li>", html.EscapeString(st.Name), html.EscapeString(msg))
	}
	b.WriteString("</ul><p>Quit other Lunar windows or commands that use these boards and reopen Lunar.</p>")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Retry-After", "2")
	w.WriteHeader(http.StatusServiceUnavailable)
	io.WriteString(w, b.String())
}

// Cancel dismisses what waits for the person in every board, so that the
// requests waiting for it end. A host calls it before waiting for its requests.
func (c *coordinator) Cancel() {
	c.mu.Lock()
	var all []*boardService
	for _, s := range c.slots {
		if s.svc != nil {
			all = append(all, s.svc)
		}
	}
	c.mu.Unlock()
	for _, svc := range all {
		svc.Cancel()
	}
}

// Stop ends every board, once, however often and from wherever it is called.
// Later calls wait for the first and return its result.
func (c *coordinator) Stop() error {
	c.stopOnce.Do(func() {
		defer close(c.stopped)
		c.mu.Lock()
		c.closing = true
		c.mu.Unlock()
		c.cancel() // the retry loop; the boards stop below
		c.bg.Wait()
		c.Cancel()
		// Requests get a grace, as the command line gives its connections.
		deadline, stop := context.WithTimeout(context.Background(), c.grace)
		c.mu.Lock()
		slots := make([]*slot, 0, len(c.slots))
		for _, s := range c.slots {
			slots = append(slots, s)
		}
		c.mu.Unlock()
		for _, s := range slots {
			if c.waitDrained(deadline, s) != nil {
				c.mu.Lock()
				c.incomplete = true
				c.mu.Unlock()
			}
		}
		stop()
		// A Retire in progress is let finish, so that no folder is half changed. No
		// other starts: it checks closing under the lock that set it. A board that
		// is only quiesced is stopped like the others.
		opsDone := make(chan struct{})
		go func() { c.ops.Wait(); close(opsDone) }()
		select {
		case <-opsDone:
		case <-time.After(5 * time.Second):
			c.mu.Lock()
			c.incomplete = true
			c.mu.Unlock()
			fmt.Fprintln(c.log, "lunar: a board is still in maintenance; quitting anyway")
		}

		c.mu.Lock()
		var running []*boardService
		for _, s := range c.slots {
			if s.svc != nil && s.state == stateRunning {
				running = append(running, s.svc)
				s.state, s.svc = stateFailed, nil
				s.err = ErrClosing
			}
		}
		c.mu.Unlock()
		errs := make([]error, len(running))
		var wg sync.WaitGroup
		for i, svc := range running {
			wg.Go(func() { errs[i] = c.release(svc) })
		}
		wg.Wait()
		c.stopErr = errors.Join(errs...)
	})
	<-c.stopped
	return c.stopErr
}

// Adopt starts a board that was published to the catalog by someone else, such
// as an import, and records it with the others. The board is in the catalog and
// Status either way: if it cannot start, the error is returned and a Retry may
// open it.
func (c *coordinator) Adopt(ctx context.Context, b profile.Board) error {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	// The board is in the catalog already, so it is recorded even if the app is
	// quitting: it is then a board that did not start, as the catalog and the
	// list must agree.
	c.mu.Lock()
	if c.slots[b.ID] == nil {
		c.slots[b.ID] = &slot{board: b, state: stateOpening}
		c.order = append(c.order, b.ID)
	}
	if c.closing {
		if s := c.slots[b.ID]; s.state != stateRunning {
			s.state, s.err = stateFailed, ErrClosing
		}
		c.mu.Unlock()
		return ErrClosing
	}
	c.mu.Unlock()
	return c.openSlot(ctx, b.ID, false)
}

// ProfileInfo is the entry of the profiles list for a board.
func (c *coordinator) ProfileInfo(id string) ProfileInfo { return infoOf(status1(c, id)) }
