package connmgr

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/apogeedev/lunar/internal/remote/deploy"
)

// Manager schedules connections. It is safe for concurrent use.
type Manager struct {
	cfg    Config
	clock  Clock
	ctx    context.Context
	cancel context.CancelFunc
	slots  chan struct{}

	mu         sync.Mutex
	closed     bool
	entries    map[Key]*entry
	connectors map[string]Connector
	sweep      Timer
	pending    []Snapshot
	doomed     []doomedLink           // detached links awaiting Close once the lock is released
	closing    map[string]*closeGroup // links being closed, by profile, until Close returns
	rev        uint64
	outbox     []Snapshot
	delivering bool
}

type doomedLink struct {
	inst string
	link Link
}

// closeGroup counts a profile's links that are detached but not yet closed,
// so StopProfile can wait for teardown another goroutine has begun.
type closeGroup struct {
	n    int
	done chan struct{}
}

type entry struct {
	key    Key
	target deploy.Target
	grant  deploy.Grant

	connectedAt  time.Time
	arch         string
	relayDetails RelayDetails

	rev        uint64
	state      State
	problem    *Problem
	lastCheck  time.Time
	lastSync   time.Time
	lastClean  time.Time
	failedAt   time.Time
	nextRetry  time.Time
	prevState  State
	link       Link
	leases     int
	attempt    *attempt
	retry      Timer
	retryGen   int
	idle       Timer
	idleGen    int
	sweeping   bool
	ctx        context.Context // the registration's lifetime: ends when the machine is dropped
	cancel     context.CancelFunc
	retryable  bool // the last failure may be retried by itself
	demand     bool // what the newest inventory reading found the inventory to want
	tseq       int  // numbers inventory readings in the order they were started
	dseq       int  // the number of the newest reading recorded in demand
	everFailed bool
}

type attempt struct {
	done     chan struct{}
	cancel   context.CancelFunc
	waiters  int
	updating bool
	probe    bool // a fresh check of a machine that already has a link
	keep     bool // wanted by the inventory, so no waiter leaving cancels it
	wake     bool // a wake asked for an immediate check while this attempt was stopped
	stopped  bool // cancelled for good: new callers wait for it to end instead of joining
	link     Link
	err      error
}

// New returns a Manager. It connects to nothing until Start, and then only to
// what the inventory needs.
func New(cfg Config) *Manager {
	if cfg.Clock == nil {
		cfg.Clock = realClock{}
	}
	if cfg.MaxParallel <= 0 {
		cfg.MaxParallel = 4
	}
	if cfg.RetryInterval <= 0 {
		cfg.RetryInterval = 60 * time.Second
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 2 * time.Minute
	}
	if cfg.OnDemandGap <= 0 {
		cfg.OnDemandGap = 5 * time.Second
	}
	if cfg.CleanupInterval <= 0 {
		cfg.CleanupInterval = 5 * time.Minute
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{cfg: cfg, clock: cfg.Clock, ctx: ctx, cancel: cancel,
		slots: make(chan struct{}, cfg.MaxParallel), entries: map[Key]*entry{}, connectors: map[string]Connector{}, closing: map[string]*closeGroup{}}
}

// unlock releases the lock and then reports the changes made under it.
func (m *Manager) unlock() {
	doomed := m.doomed
	m.doomed = nil
	if m.cfg.Notify != nil && len(m.pending) > 0 {
		m.outbox = append(m.outbox, m.pending...)
		if !m.delivering {
			m.delivering = true
			go m.deliver()
		}
	}
	m.pending = nil
	m.mu.Unlock()
	m.closeAll(doomed)
}

// closeAll closes detached links outside the lock: closing can wait on the
// network and must never stall other machines. Each link stays counted in its
// profile's closeGroup until Close returns.
func (m *Manager) closeAll(doomed []doomedLink) {
	for _, d := range doomed {
		d.link.Close()
		m.release(d.inst)
	}
}

// hold counts one more unfinished teardown for the profile: a detached link
// or a connection attempt. m.mu is held.
func (m *Manager) hold(inst string) {
	g := m.closing[inst]
	if g == nil {
		g = &closeGroup{done: make(chan struct{})}
		m.closing[inst] = g
	}
	g.n++
}

// release ends one hold. It takes m.mu itself.
func (m *Manager) release(inst string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if g := m.closing[inst]; g != nil {
		if g.n--; g.n == 0 {
			delete(m.closing, inst)
			close(g.done)
		}
	}
}

// discard detaches a link for closing; the close runs when the lock is
// released by unlock. The link counts as closing for its profile until then.
func (m *Manager) discard(inst string, l Link) {
	m.doomed = append(m.doomed, doomedLink{inst, l})
	m.hold(inst)
}

// deliver hands changes to Notify one at a time, in the order they were made,
// off the caller's goroutine so a slow consumer delays nobody else.
func (m *Manager) deliver() {
	for {
		m.mu.Lock()
		if len(m.outbox) == 0 {
			m.delivering = false
			m.mu.Unlock()
			return
		}
		s := m.outbox[0]
		m.outbox = m.outbox[1:]
		m.mu.Unlock()
		m.cfg.Notify(s)
	}
}

func (m *Manager) snap(e *entry) Snapshot {
	s := Snapshot{Key: e.key, Destination: e.target.Destination, State: e.state, Connected: e.link != nil,
		RemoteIdentity: e.grant.Remote.ID(), Arch: e.arch, RelayDetails: e.relayDetails,
		ConnectedAt: e.connectedAt, LastCheck: e.lastCheck, LastSync: e.lastSync, NextRetry: e.nextRetry, LastCleanup: e.lastClean, Revision: e.rev}
	if e.problem != nil {
		p := *e.problem
		s.Problem = &p
	}
	return s
}

func (m *Manager) changed(e *entry) {
	m.rev++
	e.rev = m.rev
	m.pending = append(m.pending, m.snap(e))
}

// Register adds a machine, or updates its target and grant. It connects to
// nothing. A grant is that of the profile for this machine, from deploy.Confirm.
// Repeating it changes nothing. If the grant is for another remote machine or
// account, or the destination is another, the machine starts afresh: a link made
// under the earlier one is closed, as it leads elsewhere.
func (m *Manager) Register(t deploy.Target, g deploy.Grant) Key {
	k := Key{t.Identity.Installation, t.Identity.Machine}
	m.mu.Lock()
	defer m.unlock()
	if m.closed {
		return k
	}
	e := m.entries[k]
	if e != nil && e.target == t && e.grant.Remote == g.Remote && e.grant.Destination == g.Destination && e.grant.GrantedAt.Equal(g.GrantedAt) {
		return k
	}
	if e != nil && (e.target.Destination != t.Destination || e.grant.Remote != g.Remote) {
		m.drop(k)
		e = nil
	}
	if e == nil {
		e = &entry{key: k, state: NeverChecked}
		e.ctx, e.cancel = context.WithCancel(m.ctx)
		m.entries[k] = e
	}
	e.target, e.grant = t, g
	m.changed(e)
	return k
}

// Seed restores what was known before a restart: checks and syncs, never a
// connection. It does nothing for a machine that is not registered.
func (m *Manager) Seed(s Snapshot) {
	m.mu.Lock()
	defer m.unlock()
	e := m.entries[s.Key]
	if e == nil || e.state != NeverChecked || e.attempt != nil {
		return
	}
	switch s.State {
	case Reachable, Disconnected, Unsupported, ActionNeeded:
		e.state = s.State
		if s.State == Reachable {
			e.state = Disconnected // nothing is connected yet
		}
	}
	e.lastCheck, e.lastSync, e.lastClean = s.LastCheck, s.LastSync, s.LastCleanup
	e.arch, e.relayDetails = s.Arch, s.RelayDetails
	m.rev = max(m.rev, s.Revision) // new snapshots must outrank the restored one
	if s.Problem != nil {
		p := *s.Problem
		e.problem = &p
	}
	e.retryable = e.state == Disconnected
	m.changed(e)
}

// Snapshot returns the cached state of a machine. It does no I/O.
func (m *Manager) Snapshot(k Key) (Snapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.entries[k]
	if e == nil {
		return Snapshot{}, false
	}
	return m.snap(e), true
}

// Snapshots returns the cached state of a profile's machines, in machine
// order. It does no I/O.
func (m *Manager) Snapshots(installation string) []Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Snapshot
	for k, e := range m.entries {
		if k.Installation == installation {
			out = append(out, m.snap(e))
		}
	}
	slices.SortFunc(out, func(a, b Snapshot) int {
		switch {
		case a.Key.Machine < b.Key.Machine:
			return -1
		case a.Key.Machine > b.Key.Machine:
			return 1
		}
		return 0
	})
	return out
}

// MarkSynced records that history was synced over the machine's link.
func (m *Manager) MarkSynced(k Key) {
	m.mu.Lock()
	defer m.unlock()
	if e := m.entries[k]; e != nil {
		e.lastSync = m.clock.Now().UTC()
		m.changed(e)
	}
}

// Start begins the scheduled cleanup and connects for what the inventory
// needs. Saved machines with no live, unresolved or terminating run stay
// untouched.
func (m *Manager) Start() {
	m.mu.Lock()
	if m.closed || m.sweep != nil {
		m.mu.Unlock()
		return
	}
	m.sweep = m.clock.AfterFunc(m.cfg.CleanupInterval, m.sweepDue)
	m.mu.Unlock()
	m.Reconcile()
}

// Reconcile compares the inventory with the connections: it connects for new
// demand, and lets go of a link nothing needs. Call it when runs change.
func (m *Manager) Reconcile() {
	for _, k := range m.keys() {
		m.reconcile(k)
	}
}

func (m *Manager) keys() []Key {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.SortedFunc(func(yield func(Key) bool) {
		for k := range m.entries {
			if !yield(k) {
				return
			}
		}
	}, func(a, b Key) int {
		if a.Installation != b.Installation {
			if a.Installation < b.Installation {
				return -1
			}
			return 1
		}
		if a.Machine < b.Machine {
			return -1
		} else if a.Machine > b.Machine {
			return 1
		}
		return 0
	})
}

func (m *Manager) reconcile(k Key) {
	m.mu.Lock()
	e := m.entries[k]
	if e == nil {
		m.mu.Unlock()
		return
	}
	mark := e.nextMark()
	m.mu.Unlock()
	read := m.cfg.Inventory.Demand(k).Wants()
	m.mu.Lock()
	defer m.unlock()
	if m.entries[k] != e || m.closed {
		return
	}
	wants := e.settle(read, mark)
	if !wants {
		if e.attempt != nil && !e.attempt.updating {
			e.attempt.keep = false
		}
		m.armIdle(e)
		return
	}
	m.stopIdle(e)
	if e.attempt != nil {
		e.attempt.keep = true
		return
	}
	// A pending retry stays: it is the delay that prevents a storm.
	if e.retry == nil {
		if e.link == nil && (e.state == NeverChecked || e.retryable) {
			m.begin(e, true)
		} else if e.link != nil && e.relayDetails.retryUpgrade() {
			m.armRetry(e)
			m.changed(e)
		}
	}
}

// Wake tells the manager the computer woke from sleep: whatever the
// inventory needs and has no link is tried at once, ignoring the retry delay.
// Machines that need the user's action are left for a refresh.
func (m *Manager) Wake() {
	for _, k := range m.keys() {
		m.mu.Lock()
		e := m.entries[k]
		var mark int
		if e != nil {
			mark = e.nextMark()
		}
		m.mu.Unlock()
		if e == nil {
			continue
		}
		read := m.cfg.Inventory.Demand(k).Wants()
		m.mu.Lock()
		wants := e.settle(read, mark)
		switch {
		case m.entries[k] != e || m.closed || !wants:
		case e.attempt != nil:
			e.attempt.keep = true
			if e.attempt.stopped {
				// It cannot be revived: ask for a replacement once it has unwound.
				e.attempt.wake = true
			}
		case e.link != nil:
			// The link may be stale after sleep without having reported it: check it.
			m.start(e, true, true, false)
		case e.state == NeverChecked || e.retryable:
			m.begin(e, true)
		}
		m.unlock()
	}
}

// begin starts the shared attempt of e. m.mu is held.
func (m *Manager) begin(e *entry, keep bool) *attempt {
	return m.start(e, keep, false, false)
}

func (m *Manager) start(e *entry, keep, probe, manual bool) *attempt {
	m.stopRetry(e)
	m.stopIdle(e)
	ctx, cancel := context.WithCancel(m.ctx)
	a := &attempt{done: make(chan struct{}), cancel: cancel, keep: keep, probe: probe}
	e.attempt = a
	e.prevState = e.state
	e.state = Probing
	m.changed(e)
	c := m.connector(e.key.Installation)
	t, g := e.target, e.grant
	request := deployProbe{manual: manual}
	if current, ok := e.link.(*DeployLink); ok {
		request.current = current.Session
	}
	// The attempt counts as unfinished teardown for its profile until run has
	// published or discarded whatever it connected, so StopProfile can wait.
	inst := e.key.Installation
	m.hold(inst)
	go func() {
		defer m.release(inst)
		m.run(context.WithValue(ctx, deployProbeKey{}, request), e, a, c, t, g)
	}()
	return a
}

func (m *Manager) connector(installation string) Connector {
	c, ok := m.connectors[installation]
	if !ok {
		c = m.cfg.Connectors(installation)
		m.connectors[installation] = c
	}
	return c
}

func (m *Manager) run(ctx context.Context, e *entry, a *attempt, c Connector, t deploy.Target, g deploy.Grant) {
	var link Link
	var err error
	select {
	case m.slots <- struct{}{}:
		// Both cases may be ready: a request cancelled while queued must not dial.
		if err = ctx.Err(); err == nil {
			// Queued work whose demand ended while it waited for the slot settles
			// without dialing, and is not a network failure.
			m.mu.Lock()
			if a.waiters == 0 && !a.keep {
				a.stopped = true // new callers wait for the teardown instead of joining
				a.cancel()
				err = context.Canceled
			}
			m.mu.Unlock()
		}
		if err == nil {
			link, err = c.Connect(ctx, t, g, func(stage deploy.Stage) {
				if stage != deploy.StageUpdating {
					return
				}
				m.mu.Lock()
				defer m.unlock()
				if m.entries[e.key] == e && !m.closed {
					a.updating, a.keep = true, true
					e.relayDetails.UpgradeState = deploy.UpgradeUpdating
					e.relayDetails.UpgradePending = true
					e.relayDetails.UpgradeReason = ""
					m.changed(e)
				}
			})
		}
		<-m.slots
	case <-ctx.Done():
		err = ctx.Err()
	}
	mark := m.demandMark(e)
	wants := m.cfg.Inventory.Demand(e.key).Wants()

	m.mu.Lock()
	defer m.unlock()
	wants = e.settle(wants, mark)
	now := m.clock.Now().UTC()
	e.attempt = nil
	var replacement bool
	details, observed := link.(interface{ MachineDetails() (string, RelayDetails) })
	if next, ok := link.(*DeployLink); ok {
		if old, ok := e.link.(*DeployLink); ok {
			replacement = old.Relay() != next.Relay()
			if !replacement {
				link = old // metadata comes from the fresh observation below
			}
		}
	}
	cancelled := ctx.Err() != nil
	a.cancel()
	switch {
	case m.entries[e.key] != e || m.closed:
		// Stopped or removed while connecting: leave nothing behind.
		if link != nil {
			m.discard(e.key.Installation, link)
		}
		a.err = errors.Join(ErrClosed, err)
		if cancelled {
			a.err = context.Canceled
		}
	case cancelled || err != nil && errors.Is(err, context.Canceled):
		// A link that arrived after the cancel is discarded like one that never came.
		if link != nil && link != e.link {
			m.discard(e.key.Installation, link)
		}
		if a.updating {
			e.relayDetails.UpgradeState = deploy.UpgradeDeferred
			e.relayDetails.UpgradeReason = deploy.UpgradeUnconfirmed
		}
		if e.state == Probing {
			// Only an attempt that still owns the state restores it: a transport loss
			// recorded meanwhile, and its retry, stand.
			e.state = e.prevState
		}
		if a.wake && wants && e.link != nil {
			// A wake arrived while this attempt unwound: probe the link again at once.
			m.start(e, true, true, false)
		} else if a.wake && wants && e.link == nil && (e.state == NeverChecked || e.retryable) {
			// A wake arrived while this attempt unwound: check again at once.
			m.begin(e, true)
		} else {
			m.restoreRetry(e, wants) // starting this attempt dropped the retry the live work relies on
			m.idleIfUnused(e)
		}
		m.changed(e)
		a.err = context.Canceled
	case err != nil:
		if l := e.link; l != nil && a.probe {
			// The fresh check failed, so the link it was meant to confirm cannot be trusted.
			e.link = nil
			m.stopIdle(e)
			m.discard(e.key.Installation, l)
		}
		st, p, retry := classify(err)
		if errors.Is(err, deploy.ErrRecoveryRequired) {
			e.relayDetails.UpgradePending = true
			e.relayDetails.UpgradeState = deploy.UpgradeRecoveryRequired
			e.relayDetails.UpgradeReason = deploy.UpgradeRecovery
		} else if e.relayDetails.UpgradeState == deploy.UpgradeUpdating || e.relayDetails.UpgradeState == deploy.UpgradeRecoveryRequired {
			e.relayDetails.UpgradeState = deploy.UpgradeDeferred
			e.relayDetails.UpgradeReason = deploy.UpgradeUnconfirmed
		}
		e.state, e.problem, e.retryable = st, &p, retry
		e.lastCheck, e.failedAt = now, now
		e.everFailed = true
		a.err = err
		if retry && wants {
			m.armRetry(e)
		} else {
			// A retry armed meanwhile, such as by a link dropping during this check, no longer applies.
			m.stopRetry(e)
		}
		m.changed(e)
	default:
		e.arch, e.relayDetails = "", RelayDetails{}
		if observed {
			e.arch, e.relayDetails = details.MachineDetails()
		}
		e.state, e.problem, e.retryable = Reachable, nil, true
		e.lastCheck = now
		m.stopRetry(e)
		if old := e.link; old != nil && a.probe && !replacement && !closedLink(old) {
			// The check passed: keep the link in use, drop the probe's.
			if link != old {
				m.discard(e.key.Installation, link)
			}
			link = old
		} else {
			if old != nil {
				e.link = nil
				m.discard(e.key.Installation, old)
			}
			e.link, e.connectedAt = link, now
			go m.watch(e, link)
		}
		a.link = link
		if wants && e.relayDetails.retryUpgrade() {
			m.armRetry(e)
		}
		if !wants && e.leases == 0 && a.waiters == 0 {
			m.armIdle(e)
		}
		m.changed(e)
	}
	close(a.done)
}

// demandMark numbers an inventory reading; take it just before the reading.
// Readings are ordered by when they were started, and under m.mu only the
// newest one seen decides what the inventory wants: a reading that was
// overtaken by a newer one, however late it arrives, is replaced by it. That
// orders every demand update against the transitions and starts that follow it.
func (m *Manager) demandMark(e *entry) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return e.nextMark()
}

// nextMark numbers a reading. m.mu is held.
func (e *entry) nextMark() int {
	e.tseq++
	return e.tseq
}

// settle records the reading taken at mark if it is the newest so far and
// returns the demand the newest reading found. m.mu is held.
func (e *entry) settle(read bool, mark int) bool {
	if mark > e.dseq {
		e.demand, e.dseq = read, mark
	}
	return e.demand
}

// restoreRetry re-arms the live retry a cancelled attempt displaced. m.mu is held.
func (m *Manager) restoreRetry(e *entry, wants bool) {
	if wants && e.retry == nil && (e.link != nil && e.relayDetails.retryUpgrade() || e.link == nil && (e.state == NeverChecked || e.retryable)) {
		m.armRetry(e)
	}
}

func closedLink(l Link) bool {
	select {
	case <-l.Done():
		return true
	default:
		return false
	}
}

// watch notices the end of a link.
func (m *Manager) watch(e *entry, l Link) {
	<-l.Done()
	mark := m.demandMark(e)
	wants := m.cfg.Inventory.Demand(e.key).Wants()
	m.mu.Lock()
	defer m.unlock()
	wants = e.settle(wants, mark)
	if e.link != l {
		return // closed by the manager
	}
	m.lost(e, wants)
}

// lost records the end of the entry's current link. m.mu is held. Whoever
// sees the ended transport first, the watcher or a request, records it once.
func (m *Manager) lost(e *entry, wants bool) {
	e.link = nil
	m.stopIdle(e)
	if e.attempt != nil && e.attempt.updating {
		m.changed(e)
		return
	}
	now := m.clock.Now().UTC()
	e.state, e.lastCheck, e.failedAt = Disconnected, now, now
	e.everFailed = true // an observed loss starts the same cooldown as a failed attempt
	e.problem = &Problem{Code: "connection_lost", Detail: "the connection to the machine ended"}
	e.retryable = true
	if wants && !m.closed && m.entries[e.key] == e {
		m.armRetry(e)
	}
	m.changed(e)
}

// idleIfUnused restores idle closure for a link nobody holds or awaits and
// nothing live needs. m.mu is held.
func (m *Manager) idleIfUnused(e *entry) {
	if e.link != nil && e.leases == 0 && !e.demand && !m.closed && m.entries[e.key] == e {
		m.armIdle(e)
	}
}

func (m *Manager) armRetry(e *entry) {
	m.stopRetry(e)
	e.retryGen++
	gen := e.retryGen
	e.nextRetry = m.clock.Now().Add(m.cfg.RetryInterval).UTC()
	e.retry = m.clock.AfterFunc(m.cfg.RetryInterval, func() { m.retryDue(e, gen) })
}

func (m *Manager) stopRetry(e *entry) {
	if e.retry != nil {
		e.retry.Stop()
		e.retry = nil
	}
	e.retryGen++
	e.nextRetry = time.Time{}
}

func (m *Manager) retryDue(e *entry, gen int) {
	mark := m.demandMark(e)
	wants := m.cfg.Inventory.Demand(e.key).Wants()
	m.mu.Lock()
	defer m.unlock()
	wants = e.settle(wants, mark)
	if e.retryGen != gen || m.closed || m.entries[e.key] != e {
		return
	}
	e.retry, e.nextRetry = nil, time.Time{}
	switch {
	case wants && e.link == nil && e.attempt == nil && (e.state == NeverChecked || e.retryable):
		m.begin(e, true)
	case wants && e.link != nil && e.attempt == nil && e.relayDetails.retryUpgrade():
		m.start(e, true, true, false)
	default:
		m.changed(e)
	}
}

func (m *Manager) armIdle(e *entry) {
	if e.link == nil || e.leases > 0 || e.idle != nil {
		return
	}
	e.idleGen++
	gen := e.idleGen
	e.idle = m.clock.AfterFunc(m.cfg.IdleTimeout, func() { m.idleDue(e, gen) })
}

func (m *Manager) stopIdle(e *entry) {
	if e.idle != nil {
		e.idle.Stop()
		e.idle = nil
	}
	e.idleGen++
}

func (m *Manager) idleDue(e *entry, gen int) {
	mark := m.demandMark(e)
	wants := m.cfg.Inventory.Demand(e.key).Wants()
	m.mu.Lock()
	defer m.unlock()
	wants = e.settle(wants, mark)
	if e.idleGen != gen {
		return
	}
	e.idle = nil
	if wants || e.leases > 0 || e.link == nil {
		return
	}
	l := e.link
	e.link = nil
	m.discard(e.key.Installation, l)
	m.changed(e)
}

// Lease is a use of a machine's link; release it when done. The link stays
// open at least that long.
type Lease struct {
	m           *Manager
	e           *entry
	link        Link
	connectedAt time.Time
	once        sync.Once
}

// Link is the connection.
func (l *Lease) Link() Link { return l.link }

// ConnectedAt belongs to the leased link even if the pool has replaced it.
func (l *Lease) ConnectedAt() time.Time { return l.connectedAt }

// Remote is the machine and account that the link was made to. A link is never
// kept for another: see Register.
func (l *Lease) Remote() deploy.Remote {
	l.m.mu.Lock()
	defer l.m.mu.Unlock()
	return l.e.grant.Remote
}

// Release gives the link back. It is safe to call more than once.
func (l *Lease) Release() {
	l.once.Do(func() {
		mark := l.m.demandMark(l.e)
		wants := l.m.cfg.Inventory.Demand(l.e.key).Wants()
		l.m.mu.Lock()
		defer l.m.unlock()
		wants = l.e.settle(wants, mark)
		l.e.leases--
		if !wants {
			l.m.armIdle(l.e)
		}
	})
}

// Acquire returns the link of a machine for an action of the user, such as a
// selection, onboarding or a read-only file request, connecting if needed.
// Requests for one machine share a single attempt. Soon after a failure it
// answers with that failure instead of dialing again.
func (m *Manager) Acquire(ctx context.Context, k Key) (*Lease, error) {
	return m.acquire(ctx, k, onDemand)
}

// AcquireReady borrows an existing link without starting or joining a dial.
func (m *Manager) AcquireReady(k Key, identity deploy.Remote) *Lease {
	m.mu.Lock()
	defer m.unlock()
	e := m.entries[k]
	if m.closed || e == nil || e.state != Reachable || e.relayDetails.UpgradeBlocked() || e.grant.Remote != identity || e.link == nil || closedLink(e.link) {
		return nil
	}
	e.leases++
	m.stopIdle(e)
	return &Lease{m: m, e: e, link: e.link, connectedAt: e.connectedAt}
}

// Refresh checks a machine now, whatever delay or earlier failure there was,
// sharing an attempt already under way. The machine is left connected only
// while something needs it. The snapshot is the result, success or not.
func (m *Manager) Refresh(ctx context.Context, k Key) (Snapshot, error) {
	l, err := m.acquire(ctx, k, refresh)
	if l != nil {
		l.Release()
	}
	s, ok := m.Snapshot(k)
	if !ok && err == nil {
		err = ErrUnknown
	}
	return s, err
}

type mode int

const (
	onDemand  mode = iota // a user action
	refresh               // an explicit refresh: a fresh check, no delay
	scheduled             // background work: held to the rules of live retries
)

func (m *Manager) acquire(ctx context.Context, k Key, md mode) (*Lease, error) {
	for {
		l, err, again := m.acquireOnce(ctx, k, md)
		if !again {
			return l, err
		}
	}
}

// acquireOnce reports again when it only waited for a cancelled attempt to end.
func (m *Manager) acquireOnce(ctx context.Context, k Key, md mode) (*Lease, error, bool) {
	if err := ctx.Err(); err != nil {
		return nil, err, false
	}
	manual := md == refresh
	m.mu.Lock()
	e := m.entries[k]
	if e == nil {
		m.mu.Unlock()
		return nil, ErrUnknown, false
	}
	mark := e.nextMark()
	m.mu.Unlock()
	read := m.cfg.Inventory.Demand(k).Wants()
	m.mu.Lock()
	wants := e.settle(read, mark)
	if l := e.link; l != nil && m.entries[k] == e && !m.closed && closedLink(l) {
		// The transport ended and the watcher has yet to record it: never hand it out.
		m.lost(e, wants)
	}
	switch {
	case m.entries[k] != e:
		m.unlock()
		return nil, ErrUnknown, false
	case m.closed:
		m.unlock()
		return nil, ErrClosed, false
	case ctx.Err() != nil:
		// Cancelled while the inventory was read: neither lease nor dial.
		m.unlock()
		return nil, ctx.Err(), false
	case !manual && e.relayDetails.UpgradeBlocked():
		m.unlock()
		return nil, ErrRelayUpdating, false
	case e.link != nil && !manual:
		e.leases++
		m.stopIdle(e)
		l := &Lease{m: m, e: e, link: e.link, connectedAt: e.connectedAt}
		m.unlock()
		return l, nil, false
	}
	a := e.attempt
	if a != nil && a.stopped {
		// Joining it would hand this caller the cancellation of another: wait for the teardown.
		m.unlock()
		select {
		case <-a.done:
			return nil, nil, true
		case <-ctx.Done():
			return nil, ctx.Err(), false
		}
	}
	if a == nil {
		if !manual && e.state != NeverChecked && !e.retryable {
			// Trust, authentication and platform failures wait for an explicit refresh.
			m.unlock()
			return nil, ErrNeedsAction, false
		}
		if !manual && e.everFailed && e.state != NeverChecked && m.clock.Now().Before(e.failedAt.Add(m.cfg.OnDemandGap)) {
			m.unlock()
			return nil, ErrCoolingDown, false
		}
		// What live work wants is not given up because a caller leaves.
		a = m.start(e, wants, manual && e.link != nil, manual)
	}
	a.waiters++
	m.unlock()

	select {
	case <-a.done:
	case <-ctx.Done():
		m.mu.Lock()
		a.waiters--
		if a.waiters == 0 {
			select {
			case <-a.done:
				// The attempt had already published: the last waiter leaving
				// restores idle closure for the link it produced.
				m.idleIfUnused(e)
			default:
				if !a.keep {
					a.stopped = true
					a.cancel()
				}
			}
		}
		m.unlock()
		return nil, ctx.Err(), false
	}
	m.mu.Lock()
	defer m.unlock()
	a.waiters--
	if a.err != nil {
		return nil, a.err, false
	}
	if err := ctx.Err(); err != nil {
		// Both the result and the cancellation were ready: the cancellation wins.
		if a.waiters == 0 {
			m.idleIfUnused(e)
		}
		return nil, err, false
	}
	if e.link != nil && e.link == a.link && closedLink(e.link) {
		m.lost(e, e.demand)
	}
	if !manual && e.relayDetails.UpgradeBlocked() {
		return nil, ErrRelayUpdating, false
	}
	if e.link == nil || e.link != a.link {
		return nil, ErrClosed, false
	}
	e.leases++
	m.stopIdle(e)
	return &Lease{m: m, e: e, link: e.link, connectedAt: e.connectedAt}, nil, false
}

// Remove forgets one machine, closing its link.
func (m *Manager) Remove(k Key) {
	m.mu.Lock()
	defer m.unlock()
	m.drop(k)
}

// StopProfile forgets every machine of a stopped profile: attempts are
// cancelled, timers stopped and links closed, and nothing reconnects. Remote
// agents keep running. Register machines again when the profile starts.
func (m *Manager) StopProfile(installation string) {
	m.mu.Lock()
	for k := range m.entries {
		if k.Installation == installation {
			m.drop(k)
		}
	}
	delete(m.connectors, installation)
	// Links of this profile detached earlier (idle expiry, a lost transport)
	// may still be closing in another goroutine: wait for them too, outside
	// the lock, so a restarted profile never overlaps its old teardown.
	g := m.closing[installation]
	m.unlock()
	if g != nil {
		<-g.done
	}
}

func (m *Manager) drop(k Key) {
	e := m.entries[k]
	if e == nil {
		return
	}
	m.stopRetry(e)
	m.stopIdle(e)
	if e.attempt != nil {
		e.attempt.cancel()
	}
	if e.cancel != nil {
		e.cancel()
	}
	if l := e.link; l != nil {
		e.link = nil
		m.discard(e.key.Installation, l)
	}
	delete(m.entries, k)
}

// Close stops everything. Agents on the machines keep running.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.unlock()
	if m.closed {
		return
	}
	m.closed = true
	m.cancel()
	if m.sweep != nil {
		m.sweep.Stop()
	}
	for k := range m.entries {
		m.drop(k)
	}
}

// sweepDue runs the orphan cleanup, on its own schedule.
func (m *Manager) sweepDue() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.sweep = m.clock.AfterFunc(m.cfg.CleanupInterval, m.sweepDue)
	m.mu.Unlock()
	if m.cfg.Cleanup == nil {
		return
	}
	for _, k := range m.keys() {
		// Take the registration before asking the inventory, so the answer is
		// only ever applied to the registration it was about.
		m.mu.Lock()
		e := m.entries[k]
		m.mu.Unlock()
		if e == nil || !m.cfg.Inventory.Demand(k).Orphans {
			continue
		}
		m.mu.Lock()
		start := m.entries[k] == e && !m.closed && !e.sweeping
		if start {
			e.sweeping = true
		}
		m.mu.Unlock()
		if start {
			go m.cleanup(k, e)
		}
	}
}

func (m *Manager) cleanup(k Key, e *entry) {
	defer func() { m.mu.Lock(); e.sweeping = false; m.mu.Unlock() }()
	l, err := m.acquire(e.ctx, k, scheduled)
	if err != nil {
		return
	}
	defer l.Release()
	if err := m.cfg.Cleanup(e.ctx, k, l.Link()); err != nil {
		return
	}
	m.mu.Lock()
	defer m.unlock()
	if m.entries[k] != e {
		return // stopped, removed or registered again meanwhile
	}
	e.lastClean = m.clock.Now().UTC()
	m.changed(e)
}
