package connmgr

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/deploy"
	"github.com/apogeedev/lunar/internal/remote/openssh"
)

// fakeClock is a clock that moves only when told.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	c    *fakeClock
	at   time.Time
	f    func()
	done bool
}

func newClock() *fakeClock { return &fakeClock{now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *fakeClock) AfterFunc(d time.Duration, f func()) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{c: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return t
}
func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := !t.done
	t.done = true
	return was
}

// Advance moves time, firing due timers in order, each outside the lock.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	target := c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var next *fakeTimer
		for _, t := range c.timers {
			if !t.done && !t.at.After(target) && (next == nil || t.at.Before(next.at)) {
				next = t
			}
		}
		if next == nil {
			c.now = target
			c.mu.Unlock()
			return
		}
		next.done = true
		if next.at.After(c.now) {
			c.now = next.at
		}
		c.mu.Unlock()
		next.f()
		settle()
	}
}

// settle lets goroutines that were started run.
func settle() { time.Sleep(15 * time.Millisecond) }

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out: %s", what)
}

type fakeLink struct {
	gate   chan struct{} // when set, Close blocks until it is closed
	begun  chan struct{} // when set, closed as Close starts
	done   chan struct{}
	once   sync.Once
	closed atomic.Bool
}

func newLink() *fakeLink                  { return &fakeLink{done: make(chan struct{})} }
func (l *fakeLink) Done() <-chan struct{} { return l.done }
func (l *fakeLink) Close() error {
	if l.begun != nil {
		close(l.begun)
	}
	if l.gate != nil {
		<-l.gate
	}
	l.closed.Store(true)
	l.once.Do(func() { close(l.done) })
	return nil
}
func (l *fakeLink) lose() { l.once.Do(func() { close(l.done) }) }

type describedLink struct {
	*fakeLink
	details RelayDetails
}

func (l describedLink) MachineDetails() (string, RelayDetails) { return "amd64", l.details }

// lab is a Manager over fakes.
type lab struct {
	t     *testing.T
	clock *fakeClock
	m     *Manager

	mu      sync.Mutex
	demand  map[Key]Demand
	calls   map[Key]int
	links   []*fakeLink
	results map[Key]func(ctx context.Context) (Link, error)
	built   map[string]int
	running int
	peak    int
}

func newLab(t *testing.T, mod func(*Config)) *lab {
	l := &lab{t: t, clock: newClock(), demand: map[Key]Demand{}, calls: map[Key]int{},
		results: map[Key]func(context.Context) (Link, error){}, built: map[string]int{}}
	cfg := Config{Clock: l.clock,
		Inventory: InventoryFunc(func(k Key) Demand { l.mu.Lock(); defer l.mu.Unlock(); return l.demand[k] }),
		Connectors: func(inst string) Connector {
			l.mu.Lock()
			l.built[inst]++
			l.mu.Unlock()
			return ConnectorFunc(func(ctx context.Context, tg deploy.Target, g deploy.Grant, _ func(deploy.Stage)) (Link, error) {
				k := Key{tg.Identity.Installation, tg.Identity.Machine}
				l.mu.Lock()
				l.calls[k]++
				l.running++
				l.peak = max(l.peak, l.running)
				f := l.results[k]
				l.mu.Unlock()
				defer func() { l.mu.Lock(); l.running--; l.mu.Unlock() }()
				if f == nil {
					return l.ok(k)
				}
				return f(ctx)
			})
		}}
	if mod != nil {
		mod(&cfg)
	}
	l.m = New(cfg)
	t.Cleanup(l.m.Close)
	return l
}

func (l *lab) ok(Key) (Link, error) {
	lk := newLink()
	l.mu.Lock()
	l.links = append(l.links, lk)
	l.mu.Unlock()
	return lk, nil
}

func (l *lab) add(inst, machine string) Key {
	tg := deploy.Target{Identity: remote.Identity{Installation: inst, Machine: machine}, Destination: machine + ".example"}
	return l.m.Register(tg, deploy.Grant{Installation: inst, Machine: machine, Destination: tg.Destination, GrantedAt: l.clock.Now()})
}

func (l *lab) set(k Key, d Demand) { l.mu.Lock(); l.demand[k] = d; l.mu.Unlock() }
func (l *lab) count(k Key) int     { l.mu.Lock(); defer l.mu.Unlock(); return l.calls[k] }
func (l *lab) total() (n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.calls {
		n += c
	}
	return
}
func (l *lab) fail(k Key, err error) {
	l.mu.Lock()
	l.results[k] = func(context.Context) (Link, error) { return nil, err }
	l.mu.Unlock()
}
func (l *lab) heal(k Key) { l.mu.Lock(); delete(l.results, k); l.mu.Unlock() }
func (l *lab) state(k Key) State {
	s, _ := l.m.Snapshot(k)
	return s.State
}

var (
	live        = Demand{Live: true}
	errUnreach  = &openssh.Error{Destination: "a", Kind: openssh.ErrUnreachable}
	errHostKey  = &openssh.Error{Destination: "a", Kind: openssh.ErrChangedHostKey, Guidance: "check the key"}
	errPlatform = &openssh.Error{Destination: "a", Kind: openssh.ErrUnsupportedPlatform}
)

func TestStartupWithoutActivityConnectsToNothing(t *testing.T) {
	l := newLab(t, nil)
	a, b := l.add("i1", "m1"), l.add("i1", "m2")
	l.set(a, Demand{Orphans: true}) // orphans alone are for the scheduled cleanup
	l.m.Start()
	l.clock.Advance(time.Hour)
	if n := l.total(); n != 0 {
		t.Fatalf("%d connections after launch with idle targets", n)
	}
	for _, k := range []Key{a, b} {
		s, _ := l.m.Snapshot(k)
		if s.State != NeverChecked || !s.LastCheck.IsZero() || s.Connected {
			t.Fatalf("%v: %+v", k, s)
		}
	}
}

func TestStartupConnectsForLiveUnresolvedAndTerminating(t *testing.T) {
	l := newLab(t, nil)
	keys := []Key{l.add("i1", "a"), l.add("i1", "b"), l.add("i1", "c"), l.add("i1", "idle")}
	l.set(keys[0], Demand{Live: true})
	l.set(keys[1], Demand{Unresolved: true})
	l.set(keys[2], Demand{Terminating: true})
	l.m.Start()
	for _, k := range keys[:3] {
		eventually(t, "connected", func() bool { s, _ := l.m.Snapshot(k); return s.State == Reachable && s.Connected })
	}
	if l.count(keys[3]) != 0 {
		t.Fatal("the idle machine was contacted")
	}
}

func TestSettingsReadsCacheOnly(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	for range 5 {
		l.m.Snapshots("i1")
		l.m.Snapshot(k)
	}
	if l.total() != 0 {
		t.Fatal("reading snapshots connected")
	}
}

func TestHiddenProfileIsOnlyServedWhileItHasWork(t *testing.T) {
	l := newLab(t, nil)
	hidden := l.add("hidden", "m")
	shown := l.add("shown", "m")
	other := Key{"hidden", "unregistered"}
	l.set(other, live) // demand of a machine nobody registered
	l.m.Start()
	l.clock.Advance(10 * time.Minute)
	if l.total() != 0 {
		t.Fatal("connected without demand on a registered machine")
	}
	l.set(hidden, live)
	l.m.Reconcile()
	eventually(t, "hidden profile with live run", func() bool { return l.state(hidden) == Reachable })
	if l.count(shown) != 0 || l.count(other) != 0 {
		t.Fatal("another machine was contacted")
	}
}

func TestLiveRetryEveryMinute(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	l.fail(k, errUnreach)
	l.set(k, live)
	l.m.Start()
	eventually(t, "first attempt", func() bool { return l.state(k) == Disconnected })
	s, _ := l.m.Snapshot(k)
	if s.NextRetry.IsZero() || s.LastCheck.IsZero() || s.Problem == nil || s.Problem.Code != "unreachable" {
		t.Fatalf("%+v", s)
	}
	l.clock.Advance(59 * time.Second)
	if l.count(k) != 1 {
		t.Fatalf("retried early: %d", l.count(k))
	}
	l.clock.Advance(time.Second)
	eventually(t, "second attempt", func() bool { return l.count(k) == 2 })
	settle()
	l.clock.Advance(60 * time.Second)
	eventually(t, "third attempt", func() bool { return l.count(k) == 3 })
	l.heal(k)
	l.clock.Advance(60 * time.Second)
	eventually(t, "reachable", func() bool { return l.state(k) == Reachable })
	l.clock.Advance(10 * time.Minute)
	if l.count(k) != 4 {
		t.Fatalf("kept dialing after success: %d", l.count(k))
	}
}

func TestNoRetryWithoutLiveWork(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	l.fail(k, errUnreach)
	if _, err := l.m.Refresh(context.Background(), k); err == nil {
		t.Fatal("no error")
	}
	l.clock.Advance(10 * time.Minute)
	if l.count(k) != 1 {
		t.Fatalf("%d attempts", l.count(k))
	}
}

func TestRetryStopsWhenTheWorkEnds(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	l.fail(k, errUnreach)
	l.set(k, live)
	l.m.Start()
	eventually(t, "failed", func() bool { return l.state(k) == Disconnected })
	l.set(k, Demand{})
	l.clock.Advance(5 * time.Minute)
	if l.count(k) != 1 {
		t.Fatalf("retried for a finished run: %d", l.count(k))
	}
}

func TestSleepWakeAttemptsAtOnce(t *testing.T) {
	l := newLab(t, nil)
	k, idle := l.add("i1", "m"), l.add("i1", "idle")
	l.fail(k, errUnreach)
	l.set(k, live)
	l.m.Start()
	eventually(t, "failed", func() bool { return l.state(k) == Disconnected })
	l.clock.Advance(20 * time.Second)
	l.heal(k)
	l.m.Wake()
	eventually(t, "reachable at once", func() bool { return l.state(k) == Reachable })
	if l.count(idle) != 0 {
		t.Fatal("wake contacted an idle machine")
	}
	// The old retry timer must not fire a second dial.
	l.clock.Advance(2 * time.Minute)
	if l.count(k) != 2 {
		t.Fatalf("%d attempts", l.count(k))
	}
}

func TestWakeLeavesTrustErrorsForRefresh(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	l.fail(k, errHostKey)
	l.set(k, live)
	l.m.Start()
	eventually(t, "action needed", func() bool { return l.state(k) == ActionNeeded })
	s, _ := l.m.Snapshot(k)
	if s.Problem.Code != "changed_host_key" || s.Problem.Guidance == "" || !s.NextRetry.IsZero() {
		t.Fatalf("%+v", s)
	}
	l.clock.Advance(30 * time.Minute)
	l.m.Wake()
	l.m.Reconcile()
	settle()
	if l.count(k) != 1 {
		t.Fatalf("a trust error was retried: %d", l.count(k))
	}
	l.heal(k)
	snap, err := l.m.Refresh(context.Background(), k)
	if err != nil || snap.State != Reachable || snap.Problem != nil {
		t.Fatalf("%+v %v", snap, err)
	}
}

func TestUnsupportedMachineIsNotRetried(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	l.fail(k, errPlatform)
	l.set(k, live)
	l.m.Start()
	eventually(t, "unsupported", func() bool { return l.state(k) == Unsupported })
	l.clock.Advance(time.Hour)
	if l.count(k) != 1 {
		t.Fatal("retried an unsupported machine")
	}
}

func TestRefreshesAreDeduplicated(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	gate := make(chan struct{})
	l.mu.Lock()
	l.results[k] = func(context.Context) (Link, error) { <-gate; return l.ok(k) }
	l.mu.Unlock()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s, err := l.m.Refresh(context.Background(), k); err != nil || s.State != Reachable {
				t.Errorf("%+v %v", s, err)
			}
		}()
	}
	eventually(t, "attempt under way", func() bool { return l.state(k) == Probing })
	settle()
	close(gate)
	wg.Wait()
	if l.count(k) != 1 {
		t.Fatalf("%d connections for 8 refreshes", l.count(k))
	}
}

func TestRefreshBypassesRetryDelayAndCooldown(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	l.fail(k, errUnreach)
	l.set(k, live)
	l.m.Start()
	eventually(t, "failed", func() bool { return l.state(k) == Disconnected })
	// On demand soon after a failure: answered from the failure.
	if _, err := l.m.Acquire(context.Background(), k); !errors.Is(err, ErrCoolingDown) {
		t.Fatalf("%v", err)
	}
	l.heal(k)
	if s, err := l.m.Refresh(context.Background(), k); err != nil || s.State != Reachable {
		t.Fatalf("%+v %v", s, err)
	}
	l.clock.Advance(10 * time.Minute)
	if l.count(k) != 2 {
		t.Fatalf("%d", l.count(k))
	}
}

func TestSimultaneousMachinesAreBounded(t *testing.T) {
	l := newLab(t, func(c *Config) { c.MaxParallel = 2 })
	var keys []Key
	for _, n := range []string{"a", "b", "c", "d", "e", "f"} {
		k := l.add("i1", n)
		keys = append(keys, k)
		l.set(k, live)
		l.mu.Lock()
		l.results[k] = func(context.Context) (Link, error) { time.Sleep(30 * time.Millisecond); return l.ok(k) }
		l.mu.Unlock()
	}
	l.m.Start()
	for _, k := range keys {
		eventually(t, "reachable", func() bool { return l.state(k) == Reachable })
	}
	if l.peak > 2 {
		t.Fatalf("%d connections at once", l.peak)
	}
}

func TestTransportLossRetriesOnlyLiveWork(t *testing.T) {
	l := newLab(t, nil)
	a, b := l.add("i1", "a"), l.add("i1", "b")
	l.set(a, live)
	l.m.Start()
	eventually(t, "a up", func() bool { return l.state(a) == Reachable })
	if _, err := l.m.Refresh(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	links := slicesCopy(l.links)
	l.mu.Unlock()
	for _, lk := range links {
		lk.lose()
	}
	eventually(t, "both lost", func() bool { return l.state(a) == Disconnected && l.state(b) == Disconnected })
	s, _ := l.m.Snapshot(a)
	if s.Connected || s.Problem == nil || s.Problem.Code != "connection_lost" || s.NextRetry.IsZero() {
		t.Fatalf("%+v", s)
	}
	if sb, _ := l.m.Snapshot(b); !sb.NextRetry.IsZero() {
		t.Fatal("scheduled a retry for a machine without work")
	}
	l.clock.Advance(time.Minute)
	eventually(t, "a back", func() bool { return l.state(a) == Reachable })
	l.clock.Advance(10 * time.Minute)
	if l.count(b) != 1 || l.count(a) != 2 {
		t.Fatalf("a=%d b=%d", l.count(a), l.count(b))
	}
}

func slicesCopy[T any](s []T) []T { return append([]T(nil), s...) }

func TestCancellationOfTheOnlyWaiterStopsTheAttempt(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	started := make(chan struct{})
	var cancelled atomic.Bool
	l.mu.Lock()
	l.results[k] = func(ctx context.Context) (Link, error) {
		close(started)
		<-ctx.Done()
		cancelled.Store(true)
		return nil, ctx.Err()
	}
	l.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { _, err := l.m.Acquire(ctx, k); errc <- err }()
	<-started
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	eventually(t, "attempt cancelled", func() bool { return cancelled.Load() && l.state(k) == NeverChecked })
	s, _ := l.m.Snapshot(k)
	if s.Problem != nil || !s.LastCheck.IsZero() {
		t.Fatalf("cancelling recorded a failure: %+v", s)
	}
	l.clock.Advance(10 * time.Minute)
	if l.count(k) != 1 {
		t.Fatal("cancelled attempt was retried")
	}
}

func TestOneWaiterLeavingDoesNotCancelTheOthers(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	gate := make(chan struct{})
	l.mu.Lock()
	l.results[k] = func(ctx context.Context) (Link, error) {
		select {
		case <-gate:
			return l.ok(k)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	l.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	go l.m.Acquire(ctx, k)
	eventually(t, "probing", func() bool { return l.state(k) == Probing })
	got := make(chan error, 1)
	go func() {
		lease, err := l.m.Acquire(context.Background(), k)
		if lease != nil {
			lease.Release()
		}
		got <- err
	}()
	settle()
	cancel()
	settle()
	close(gate)
	if err := <-got; err != nil {
		t.Fatal(err)
	}
	if l.count(k) != 1 {
		t.Fatalf("%d", l.count(k))
	}
}

func TestCancellationKeepsAttemptWantedByLiveWork(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	gate := make(chan struct{})
	l.mu.Lock()
	l.results[k] = func(ctx context.Context) (Link, error) {
		select {
		case <-gate:
			return l.ok(k)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	l.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	go l.m.Acquire(ctx, k)
	eventually(t, "probing", func() bool { return l.state(k) == Probing })
	l.set(k, live)
	l.m.Reconcile()
	cancel()
	settle()
	close(gate)
	eventually(t, "reachable", func() bool { return l.state(k) == Reachable })
}

func TestStopProfileLeavesNothingBehind(t *testing.T) {
	l := newLab(t, nil)
	k, other := l.add("stop", "m"), l.add("keep", "m")
	l.fail(k, errUnreach)
	l.set(k, live)
	l.set(other, live)
	l.m.Start()
	eventually(t, "both tried", func() bool { return l.count(k) == 1 && l.state(other) == Reachable })
	l.m.StopProfile("stop")
	l.clock.Advance(time.Hour)
	l.m.Wake()
	l.m.Reconcile()
	settle()
	if l.count(k) != 1 {
		t.Fatalf("a stopped profile connected: %d", l.count(k))
	}
	if _, ok := l.m.Snapshot(k); ok || len(l.m.Snapshots("stop")) != 0 {
		t.Fatal("stopped profile is still listed")
	}
	if _, err := l.m.Acquire(context.Background(), k); !errors.Is(err, ErrUnknown) {
		t.Fatalf("%v", err)
	}
	if l.state(other) != Reachable || l.links[0].closed.Load() && l.count(other) != 1 {
		t.Fatal("another profile was disturbed")
	}
}

func TestStopProfileDuringAnAttemptClosesTheResult(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	gate := make(chan struct{})
	l.mu.Lock()
	l.results[k] = func(context.Context) (Link, error) { <-gate; return l.ok(k) }
	l.mu.Unlock()
	l.set(k, live)
	l.m.Start()
	eventually(t, "dialing", func() bool { return l.count(k) == 1 })
	stopped := make(chan struct{})
	go func() { l.m.StopProfile("i1"); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("StopProfile returned while the dial was still running")
	case <-time.After(100 * time.Millisecond):
	}
	close(gate) // this fake dial ignores cancellation, so it ends only now
	<-stopped
	eventually(t, "link closed", func() bool { l.mu.Lock(); defer l.mu.Unlock(); return len(l.links) == 1 && l.links[0].closed.Load() })
}

func TestIdleLinksCloseButNotForLiveWork(t *testing.T) {
	l := newLab(t, nil)
	idle, busy := l.add("i1", "idle"), l.add("i1", "busy")
	l.set(busy, live)
	lease, err := l.m.Acquire(context.Background(), idle)
	if err != nil {
		t.Fatal(err)
	}
	l.m.Start()
	eventually(t, "busy up", func() bool { return l.state(busy) == Reachable })
	l.clock.Advance(10 * time.Minute)
	if s, _ := l.m.Snapshot(idle); !s.Connected {
		t.Fatal("closed a link in use")
	}
	lease.Release()
	l.clock.Advance(119 * time.Second)
	if s, _ := l.m.Snapshot(idle); !s.Connected {
		t.Fatal("closed before the idle time")
	}
	l.clock.Advance(time.Second)
	s, _ := l.m.Snapshot(idle)
	if s.Connected || s.State != Reachable || s.LastCheck.IsZero() {
		t.Fatalf("%+v", s)
	}
	if sb, _ := l.m.Snapshot(busy); !sb.Connected {
		t.Fatal("closed the link of live work")
	}
	l.clock.Advance(time.Hour)
	if l.count(idle) != 1 || l.count(busy) != 1 {
		t.Fatal("idle close caused a reconnect")
	}
}

func TestEndOfLiveWorkLetsTheLinkIdleOut(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	l.set(k, live)
	l.m.Start()
	eventually(t, "up", func() bool { return l.state(k) == Reachable })
	l.set(k, Demand{})
	l.m.Reconcile()
	l.clock.Advance(3 * time.Minute)
	if s, _ := l.m.Snapshot(k); s.Connected {
		t.Fatal("still connected")
	}
}

func TestProfilesShareNothing(t *testing.T) {
	l := newLab(t, nil)
	a, b := l.add("profile-a", "same"), l.add("profile-b", "same")
	l.fail(a, errHostKey)
	l.set(a, live)
	l.set(b, live)
	l.m.Start()
	eventually(t, "b up", func() bool { return l.state(b) == Reachable })
	if l.state(a) != ActionNeeded {
		t.Fatalf("%v", l.state(a))
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.built["profile-a"] != 1 || l.built["profile-b"] != 1 {
		t.Fatalf("connectors: %v", l.built)
	}
	if len(l.links) != 1 {
		t.Fatal("profiles share a link")
	}
}

func TestMachineLinkIsSharedByDirectories(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	var leases []*Lease
	for range 3 {
		ls, err := l.m.Acquire(context.Background(), k)
		if err != nil {
			t.Fatal(err)
		}
		leases = append(leases, ls)
	}
	if l.count(k) != 1 || leases[0].Link() != leases[2].Link() {
		t.Fatal("not shared")
	}
}

func TestOrphanCleanupHasItsOwnSchedule(t *testing.T) {
	var cleaned atomic.Int32
	l := newLab(t, func(c *Config) {
		c.Cleanup = func(context.Context, Key, Link) error { cleaned.Add(1); return nil }
	})
	orph, plain := l.add("i1", "orph"), l.add("i1", "plain")
	l.set(orph, Demand{Orphans: true})
	l.m.Start()
	l.clock.Advance(4 * time.Minute)
	if l.total() != 0 {
		t.Fatal("orphans alone connected before their schedule")
	}
	l.clock.Advance(time.Minute)
	eventually(t, "cleanup", func() bool { return cleaned.Load() == 1 })
	if l.count(plain) != 0 || l.count(orph) != 1 {
		t.Fatal("wrong machines")
	}
	s, _ := l.m.Snapshot(orph)
	if s.LastCleanup.IsZero() {
		t.Fatal("no cleanup time")
	}
	l.clock.Advance(5 * time.Minute)
	eventually(t, "second cleanup", func() bool { return cleaned.Load() == 2 })
	if l.count(orph) != 2 { // the link idled out between sweeps
		t.Fatalf("%d connections", l.count(orph))
	}
}

func TestSeedRestoresTimesWithoutConnecting(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	at := l.clock.Now().Add(-time.Hour)
	l.m.Seed(Snapshot{Key: k, State: Reachable, LastCheck: at, LastSync: at})
	s, _ := l.m.Snapshot(k)
	if s.State != Disconnected || s.Connected || !s.LastSync.Equal(at) || l.total() != 0 {
		t.Fatalf("%+v", s)
	}
}

func TestNotifyReportsChanges(t *testing.T) {
	var mu sync.Mutex
	var states []State
	l := newLab(t, func(c *Config) {
		c.Notify = func(s Snapshot) { mu.Lock(); states = append(states, s.State); mu.Unlock() }
	})
	k := l.add("i1", "m")
	if _, err := l.m.Refresh(context.Background(), k); err != nil {
		t.Fatal(err)
	}
	eventually(t, "reachable reported", func() bool { mu.Lock(); defer mu.Unlock(); return slices.Contains(states, Reachable) })
	mu.Lock()
	defer mu.Unlock()
	want := []State{NeverChecked, Probing, Reachable}
	if len(states) < 3 || states[0] != want[0] || states[1] != want[1] || states[len(states)-1] != Reachable {
		t.Fatalf("%v", states)
	}
}

func TestClassifyDeployErrors(t *testing.T) {
	st, p, retry := classify(&deploy.Error{Kind: deploy.ErrNoExec, Guidance: "g"})
	if st != ActionNeeded || retry || p.Code != "noexec" {
		t.Fatalf("%v %v %v", st, p, retry)
	}
	st, _, retry = classify(&deploy.Error{Kind: deploy.ErrStart, Retry: true})
	if st != Disconnected || !retry {
		t.Fatal("start failure should retry")
	}
	st, _, retry = classify(&openssh.Error{Kind: openssh.ErrAuthentication})
	if st != ActionNeeded || retry {
		t.Fatal("authentication must not be retried")
	}
}

func TestRefreshChecksAgainOverAnExistingLink(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	if _, err := l.m.Refresh(context.Background(), k); err != nil {
		t.Fatal(err)
	}
	first, _ := l.m.Snapshot(k)
	l.clock.Advance(time.Minute)
	// A healthy check keeps the link in use and closes the probe's.
	s, err := l.m.Refresh(context.Background(), k)
	if err != nil || s.State != Reachable || !s.Connected || !s.LastCheck.After(first.LastCheck) || l.count(k) != 2 {
		t.Fatalf("%+v %v calls=%d", s, err, l.count(k))
	}
	l.mu.Lock()
	kept, probe := l.links[0], l.links[1]
	l.mu.Unlock()
	if kept.closed.Load() || !probe.closed.Load() {
		t.Fatal("the live link was not preserved")
	}
	// A failing check is reported, not answered from the cache.
	l.clock.Advance(time.Minute)
	l.fail(k, errUnreach)
	s, err = l.m.Refresh(context.Background(), k)
	if err == nil || s.State != Disconnected || s.Problem == nil || l.count(k) != 3 {
		t.Fatalf("%+v %v calls=%d", s, err, l.count(k))
	}
	if !s.LastCheck.After(first.LastCheck.Add(time.Minute)) {
		t.Fatal("the failed check was not recorded")
	}
}

func TestRefreshReplacesRelayDiagnosticsAfterOffline(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	pending := RelayDetails{
		RelayVersion: "2.0.0", RelayBuild: "old", ExpectedRelayVersion: "2.0.0", ExpectedRelayBuild: "new",
		UpgradePending: true, UpgradeReason: deploy.UpgradeBusy,
	}
	answer := func(details RelayDetails) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.results[k] = func(context.Context) (Link, error) {
			return describedLink{newLink(), details}, nil
		}
	}
	answer(pending)
	s, err := l.m.Refresh(t.Context(), k)
	if err != nil || !s.Connected || s.RelayDetails != pending {
		t.Fatalf("connected: %+v, %v", s, err)
	}

	l.fail(k, errUnreach)
	s, err = l.m.Refresh(t.Context(), k)
	if err == nil || s.State != Disconnected || s.Connected || s.RelayDetails != pending {
		t.Fatalf("disconnected: %+v, %v", s, err)
	}

	current := pending
	current.RelayBuild, current.UpgradePending, current.UpgradeReason = current.ExpectedRelayBuild, false, ""
	answer(current)
	s, err = l.m.Refresh(t.Context(), k)
	if err != nil || !s.Connected || s.RelayDetails != current {
		t.Fatalf("reconnected: %+v, %v", s, err)
	}
}

func TestDeferredRelayUpgradeRetriesWithLiveDemand(t *testing.T) {
	clock := newClock()
	old, next := newLink(), newLink()
	entered, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	var calls atomic.Int32
	m := New(Config{
		Clock:     clock,
		Inventory: InventoryFunc(func(Key) Demand { return live }),
		Connectors: func(string) Connector {
			return ConnectorFunc(func(ctx context.Context, _ deploy.Target, _ deploy.Grant, progress func(deploy.Stage)) (Link, error) {
				switch calls.Add(1) {
				case 1:
					return describedLink{old, RelayDetails{UpgradeState: deploy.UpgradeDeferred, UpgradePending: true, UpgradeReason: deploy.UpgradeBusy}}, nil
				case 2:
					progress(deploy.StageUpdating)
					old.lose()
					close(entered)
					select {
					case <-release:
						return describedLink{next, RelayDetails{UpgradeState: deploy.UpgradeReady}}, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				default:
					return nil, errors.New("unexpected upgrade attempt")
				}
			})
		},
	})
	t.Cleanup(m.Close)
	t.Cleanup(finish)
	target := deploy.Target{Identity: remote.Identity{Installation: "i1", Machine: "m"}, Destination: "lab"}
	k := m.Register(target, deploy.Grant{})
	m.Start()
	eventually(t, "deferred upgrade", func() bool {
		s, _ := m.Snapshot(k)
		return s.UpgradeState == deploy.UpgradeDeferred && !s.NextRetry.IsZero()
	})
	clock.Advance(time.Minute)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("upgrade was not retried while a run had live demand")
	}
	eventually(t, "replacement transport gap", func() bool {
		s, _ := m.Snapshot(k)
		return !s.Connected
	})
	s, _ := m.Snapshot(k)
	if s.UpgradeState != deploy.UpgradeUpdating || s.State == Disconnected || s.Problem != nil {
		t.Fatalf("replacement was reported as transport failure: %+v", s)
	}
	if _, err := m.Acquire(t.Context(), k); !errors.Is(err, ErrRelayUpdating) {
		t.Fatalf("a control caller could acquire a link during upgrade: %v", err)
	}
	finish()
	eventually(t, "confirmed replacement", func() bool {
		s, _ := m.Snapshot(k)
		return s.UpgradeState == deploy.UpgradeReady && s.Connected && !s.UpgradePending && s.NextRetry.IsZero()
	})
	lease, err := m.Acquire(t.Context(), k)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	if lease.Link().Done() != next.Done() {
		t.Fatal("caller did not receive the confirmed transport")
	}
}

func TestIncompatibleRelayUpgradeStaysDeferredWithoutRetry(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	link := newLink()
	details := RelayDetails{UpgradeState: deploy.UpgradeDeferred, UpgradePending: true, UpgradeReason: deploy.UpgradeIncompatible}
	l.results[k] = func(context.Context) (Link, error) {
		return describedLink{link, details}, nil
	}
	l.set(k, live)
	l.m.Start()
	eventually(t, "incompatible relay", func() bool {
		s, _ := l.m.Snapshot(k)
		return s.RelayDetails == details
	})
	l.clock.Advance(2 * time.Minute)
	s, _ := l.m.Snapshot(k)
	if !s.Connected || s.State != Reachable || s.UpgradeBlocked() || !s.NextRetry.IsZero() || l.count(k) != 1 {
		t.Fatalf("incompatible relay should keep serving without retry: %+v, calls %d", s, l.count(k))
	}
}

func TestConcurrentRefreshesOverALinkShareOneCheck(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	if _, err := l.m.Refresh(context.Background(), k); err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	l.mu.Lock()
	l.results[k] = func(context.Context) (Link, error) { <-gate; return l.ok(k) }
	l.mu.Unlock()
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := l.m.Refresh(context.Background(), k); err != nil {
				t.Error(err)
			}
		}()
	}
	eventually(t, "check under way", func() bool { return l.count(k) == 2 })
	settle()
	close(gate)
	wg.Wait()
	if l.count(k) != 2 {
		t.Fatalf("%d connector calls", l.count(k))
	}
}

func TestScheduledCleanupRespectsBlockedMachines(t *testing.T) {
	for name, err := range map[string]error{"trust": errHostKey, "unsupported": errPlatform} {
		t.Run(name, func(t *testing.T) {
			var cleaned atomic.Int32
			l := newLab(t, func(c *Config) {
				c.Cleanup = func(context.Context, Key, Link) error { cleaned.Add(1); return nil }
			})
			k := l.add("i1", "m")
			l.set(k, Demand{Orphans: true})
			l.fail(k, err)
			l.m.Start()
			l.clock.Advance(5 * time.Minute)
			eventually(t, "first sweep tried", func() bool { return l.count(k) == 1 })
			l.clock.Advance(10 * time.Minute)
			if l.count(k) != 1 || cleaned.Load() != 0 {
				t.Fatalf("sweeps retried a blocked machine: %d", l.count(k))
			}
			l.heal(k)
			if _, err := l.m.Refresh(context.Background(), k); err != nil {
				t.Fatal(err)
			}
			l.clock.Advance(5 * time.Minute)
			eventually(t, "sweep after refresh", func() bool { return cleaned.Load() == 1 })
		})
	}
}

func TestCancelledRequestNeverDials(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := l.m.Acquire(ctx, k); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	if _, err := l.m.Refresh(ctx, k); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	settle()
	if l.total() != 0 || l.state(k) != NeverChecked {
		t.Fatalf("a cancelled request dialed: %d %v", l.total(), l.state(k))
	}
	// Also with a link already open: no lease for a caller that is gone.
	if _, err := l.m.Refresh(context.Background(), k); err != nil {
		t.Fatal(err)
	}
	if _, err := l.m.Acquire(ctx, k); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
}

func TestQueuedAttemptCancelledBeforeItsSlotDoesNotDial(t *testing.T) {
	l := newLab(t, func(c *Config) { c.MaxParallel = 1 })
	a, b := l.add("i1", "a"), l.add("i1", "b")
	gate := make(chan struct{})
	l.mu.Lock()
	l.results[a] = func(context.Context) (Link, error) { <-gate; return l.ok(a) }
	l.mu.Unlock()
	go l.m.Refresh(context.Background(), a)
	eventually(t, "slot taken", func() bool { return l.count(a) == 1 })
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { _, err := l.m.Acquire(ctx, b); errc <- err }()
	eventually(t, "queued", func() bool { return l.state(b) == Probing })
	cancel()
	<-errc
	close(gate)
	eventually(t, "first done", func() bool { return l.state(a) == Reachable })
	settle()
	if l.count(b) != 0 {
		t.Fatal("a cancelled queued attempt dialed")
	}
}

func TestNotifyIsOrderedForASlowConsumer(t *testing.T) {
	var mu sync.Mutex
	var revs []uint64
	var last Snapshot
	release := make(chan struct{})
	l := newLab(t, func(c *Config) {
		c.Notify = func(s Snapshot) {
			if s.State == Probing {
				<-release // a slow consumer
			}
			mu.Lock()
			if len(revs) > 0 && s.Revision <= revs[len(revs)-1] {
				t.Errorf("revision %d after %d", s.Revision, revs[len(revs)-1])
			}
			revs = append(revs, s.Revision)
			last = s
			mu.Unlock()
		}
	})
	k := l.add("i1", "m")
	if _, err := l.m.Refresh(context.Background(), k); err != nil {
		t.Fatal(err) // the manager does not wait for its consumer
	}
	close(release)
	eventually(t, "delivered", func() bool { mu.Lock(); defer mu.Unlock(); return last.State == Reachable })
	if cur, _ := l.m.Snapshot(k); cur.Revision != last.Revision {
		t.Fatalf("last delivered %d, current %d", last.Revision, cur.Revision)
	}
}

func TestCancelledRefreshKeepsTheLiveRetry(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	l.fail(k, errUnreach)
	l.set(k, live)
	l.m.Start()
	eventually(t, "disconnected", func() bool { return l.state(k) == Disconnected })
	gate := make(chan struct{})
	l.mu.Lock()
	l.results[k] = func(ctx context.Context) (Link, error) {
		select {
		case <-gate:
			return nil, errUnreach
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	l.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	go l.m.Refresh(ctx, k)
	eventually(t, "refresh under way", func() bool { return l.state(k) == Probing })
	cancel()
	settle()
	l.heal(k)
	close(gate)
	settle()
	if s, _ := l.m.Snapshot(k); s.NextRetry.IsZero() {
		t.Fatalf("the retry was lost: %+v", s)
	}
	l.clock.Advance(time.Minute)
	eventually(t, "retried", func() bool { return l.state(k) == Reachable })
}

func TestOrdinaryAcquireWaitsForRefreshOnBlockedMachines(t *testing.T) {
	for name, err := range map[string]error{"trust": errHostKey, "unsupported": errPlatform,
		"authentication": &openssh.Error{Destination: "a", Kind: openssh.ErrAuthentication}} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t, nil)
			k := l.add("i1", "m")
			l.fail(k, err)
			if _, e := l.m.Refresh(context.Background(), k); e == nil {
				t.Fatal("expected a failure")
			}
			l.clock.Advance(time.Hour)
			if _, e := l.m.Acquire(context.Background(), k); !errors.Is(e, ErrNeedsAction) || l.count(k) != 1 {
				t.Fatalf("%v calls=%d", e, l.count(k))
			}
			l.heal(k)
			if _, e := l.m.Refresh(context.Background(), k); e != nil {
				t.Fatal(e)
			}
			lease, e := l.m.Acquire(context.Background(), k)
			if e != nil {
				t.Fatal(e)
			}
			lease.Release()
		})
	}
}

func TestStopProfileCancelsActiveCleanup(t *testing.T) {
	started := make(chan struct{})
	var ended atomic.Bool
	l := newLab(t, func(c *Config) {
		c.Cleanup = func(ctx context.Context, _ Key, _ Link) error {
			close(started)
			<-ctx.Done()
			ended.Store(true)
			return nil // a callback that ignores the cancellation and reports success
		}
	})
	k := l.add("i1", "m")
	l.set(k, Demand{Orphans: true})
	l.m.Start()
	l.clock.Advance(5 * time.Minute)
	<-started
	l.m.StopProfile("i1")
	eventually(t, "cleanup cancelled", ended.Load)
	settle()
	if _, ok := l.m.Snapshot(k); ok {
		t.Fatal("the machine came back")
	}
}

func TestCleanupResultDoesNotLandOnAReplacedRegistration(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	l := newLab(t, func(c *Config) {
		c.Cleanup = func(context.Context, Key, Link) error {
			close(started)
			<-release
			return nil
		}
	})
	k := l.add("i1", "m")
	l.set(k, Demand{Orphans: true})
	l.m.Start()
	l.clock.Advance(5 * time.Minute)
	<-started
	l.m.Remove(k)
	l.add("i1", "m")
	close(release)
	settle()
	if s, _ := l.m.Snapshot(k); !s.LastCleanup.IsZero() {
		t.Fatalf("a stale cleanup was recorded: %+v", s)
	}
}

func TestWakeChecksAnApparentlyOpenLink(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	l.set(k, live)
	l.m.Start()
	eventually(t, "reachable", func() bool { return l.state(k) == Reachable })
	l.clock.Advance(time.Hour)
	l.fail(k, errUnreach) // the old link has not reported its loss
	l.m.Wake()
	eventually(t, "noticed", func() bool { return l.state(k) == Disconnected })
	if l.count(k) != 2 {
		t.Fatalf("%d attempts", l.count(k))
	}
	if s, _ := l.m.Snapshot(k); s.Connected || s.NextRetry.IsZero() {
		t.Fatalf("%+v", s)
	}
	// A healthy link survives the wake check.
	l.heal(k)
	l.clock.Advance(time.Minute)
	eventually(t, "reachable again", func() bool { return l.state(k) == Reachable })
	l.m.Wake()
	settle()
	if s, _ := l.m.Snapshot(k); s.State != Reachable || !s.Connected {
		t.Fatalf("%+v", s)
	}
}

func TestOldLinkDroppingDuringABlockedCheckLeavesNoRetry(t *testing.T) {
	for name, err := range map[string]error{"trust": errHostKey, "unsupported": errPlatform,
		"authentication": &openssh.Error{Destination: "a", Kind: openssh.ErrAuthentication}} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t, nil)
			k := l.add("i1", "m")
			l.set(k, live)
			l.m.Start()
			eventually(t, "reachable", func() bool { return l.state(k) == Reachable })
			gate := make(chan struct{})
			l.mu.Lock()
			l.results[k] = func(context.Context) (Link, error) { <-gate; return nil, err }
			old := l.links[0]
			l.mu.Unlock()
			go l.m.Refresh(context.Background(), k)
			eventually(t, "checking", func() bool { return l.state(k) == Probing })
			old.lose() // the watch arms a live retry meanwhile
			settle()
			close(gate)
			eventually(t, "blocked", func() bool { s, _ := l.m.Snapshot(k); return s.State == ActionNeeded || s.State == Unsupported })
			if s, _ := l.m.Snapshot(k); !s.NextRetry.IsZero() {
				t.Fatalf("a retry is still pending: %+v", s)
			}
			l.clock.Advance(5 * time.Minute)
			settle()
			if n := l.count(k); n != 2 {
				t.Fatalf("%d attempts", n)
			}
		})
	}
}

func TestLateSuccessAfterCancelKeepsTheLiveRetry(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	l.fail(k, errUnreach)
	l.set(k, live)
	l.m.Start()
	eventually(t, "disconnected", func() bool { return l.state(k) == Disconnected })
	l.set(k, Demand{}) // live work pauses
	gate := make(chan struct{})
	l.mu.Lock()
	l.results[k] = func(context.Context) (Link, error) { <-gate; return newLink(), nil } // ignores the cancel
	l.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	go l.m.Refresh(ctx, k)
	eventually(t, "refresh under way", func() bool { return l.state(k) == Probing })
	cancel()
	settle()
	l.set(k, live) // the work returns while the cancellation settles
	l.m.Reconcile()
	l.heal(k)
	close(gate)
	eventually(t, "settled", func() bool { return l.state(k) == Disconnected })
	if s, _ := l.m.Snapshot(k); s.NextRetry.IsZero() || s.Connected {
		t.Fatalf("the retry was lost: %+v", s)
	}
	l.clock.Advance(time.Minute)
	eventually(t, "retried", func() bool { return l.state(k) == Reachable })
}

func TestSeededRevisionDoesNotOutrankNewChecks(t *testing.T) {
	var mu sync.Mutex
	var last Snapshot
	l := newLab(t, func(c *Config) {
		c.Notify = func(s Snapshot) { mu.Lock(); last = s; mu.Unlock() }
	})
	k := l.add("i1", "m")
	l.m.Seed(Snapshot{Key: k, State: Disconnected, Revision: 100, LastCheck: l.clock.Now()})
	if s, _ := l.m.Snapshot(k); s.Revision <= 100 {
		t.Fatalf("seeded revision not outranked: %d", s.Revision)
	}
	if _, err := l.m.Refresh(context.Background(), k); err != nil {
		t.Fatal(err)
	}
	eventually(t, "delivered", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return last.State == Reachable && last.Revision > 100
	})
}

func TestDemandReconciledWhileAFailureIsRecordedKeepsTheRetry(t *testing.T) {
	var armed atomic.Bool
	read, release := make(chan struct{}), make(chan struct{})
	var l *lab
	l = newLab(t, func(c *Config) {
		c.Inventory = InventoryFunc(func(k Key) Demand {
			l.mu.Lock()
			d := l.demand[k]
			l.mu.Unlock()
			if armed.CompareAndSwap(true, false) {
				close(read) // the result's own read of the inventory: idle
				<-release
			}
			return d
		})
	})
	k := l.add("i1", "m")
	l.mu.Lock()
	l.results[k] = func(context.Context) (Link, error) { armed.Store(true); return nil, errUnreach }
	l.mu.Unlock()
	go l.m.Acquire(context.Background(), k)
	<-read
	l.set(k, live) // live work appears while the failure is being recorded
	l.m.Reconcile()
	close(release)
	eventually(t, "disconnected", func() bool { return l.state(k) == Disconnected })
	if s, _ := l.m.Snapshot(k); s.NextRetry.IsZero() {
		t.Fatalf("no retry armed: %+v", s)
	}
	l.heal(k)
	l.clock.Advance(time.Minute)
	eventually(t, "retried", func() bool { return l.state(k) == Reachable })
}

func TestAcquireDuringCancellationGetsItsOwnResult(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	started := make(chan struct{}, 2)
	gate := make(chan struct{})
	l.mu.Lock()
	l.results[k] = func(ctx context.Context) (Link, error) {
		started <- struct{}{}
		if l.count(k) == 1 {
			<-ctx.Done()
			<-gate // keeps tearing down after it saw the cancel
			return nil, ctx.Err()
		}
		return l.ok(k)
	}
	l.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := l.m.Acquire(ctx, k); first <- err }()
	<-started
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	type res struct {
		lease *Lease
		err   error
	}
	second := make(chan res, 1)
	go func() { le, err := l.m.Acquire(context.Background(), k); second <- res{le, err} }()
	settle()
	close(gate)
	r := <-second
	if r.err != nil || r.lease == nil {
		t.Fatalf("active caller got %v", r.err)
	}
	r.lease.Release()
	if n := l.count(k); n != 2 {
		t.Fatalf("dials = %d, want 2", n)
	}
}

func TestDemandEndingWhileConnectingStillClosesTheIdleLink(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	l.set(k, live)
	gate := make(chan struct{})
	l.mu.Lock()
	l.results[k] = func(context.Context) (Link, error) { <-gate; return l.ok(k) }
	l.mu.Unlock()
	l.m.Start()
	eventually(t, "dialing", func() bool { return l.count(k) == 1 }) // past the slot queue
	eventually(t, "connecting", func() bool { return l.state(k) == Probing })
	l.set(k, Demand{}) // the last live run ends while the link is being established
	l.m.Reconcile()
	close(gate)
	eventually(t, "connected", func() bool { s, _ := l.m.Snapshot(k); return s.Connected })
	l.clock.Advance(3 * time.Minute)
	eventually(t, "idle link closed", func() bool { s, _ := l.m.Snapshot(k); return !s.Connected })
}

func TestDemandArrivingWhileTransportLossIsPublishedKeepsTheRetry(t *testing.T) {
	var armed atomic.Bool
	read, release := make(chan struct{}), make(chan struct{})
	var l *lab
	l = newLab(t, func(c *Config) {
		c.Inventory = InventoryFunc(func(k Key) Demand {
			l.mu.Lock()
			d := l.demand[k]
			l.mu.Unlock()
			if armed.CompareAndSwap(true, false) {
				close(read) // the watcher's own read of the inventory: idle
				<-release
			}
			return d
		})
	})
	k := l.add("i1", "m")
	lease, err := l.m.Acquire(context.Background(), k)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
	armed.Store(true)
	l.mu.Lock()
	lk := l.links[0]
	l.mu.Unlock()
	lk.lose()
	<-read
	l.set(k, live) // live work appears while the loss is being recorded
	l.m.Reconcile()
	close(release)
	eventually(t, "disconnected", func() bool { return l.state(k) == Disconnected })
	if s, _ := l.m.Snapshot(k); s.NextRetry.IsZero() {
		t.Fatalf("no retry armed: %+v", s)
	}
	l.clock.Advance(time.Minute)
	eventually(t, "retried", func() bool { return l.state(k) == Reachable })
}

func TestStaleWakeReadCannotStartAConnection(t *testing.T) {
	var armed atomic.Bool
	read, release := make(chan struct{}), make(chan struct{})
	var l *lab
	l = newLab(t, func(c *Config) {
		c.Inventory = InventoryFunc(func(k Key) Demand {
			l.mu.Lock()
			d := l.demand[k]
			l.mu.Unlock()
			if armed.CompareAndSwap(true, false) {
				close(read) // sampled live; the answer is held
				<-release
			}
			return d
		})
	})
	k := l.add("i1", "m")
	l.set(k, live)
	armed.Store(true)
	done := make(chan struct{})
	go func() { l.m.Wake(); close(done) }()
	<-read
	l.set(k, Demand{}) // the work ends and a newer reconciliation sees it
	l.m.Reconcile()
	close(release)
	<-done
	settle()
	if n := l.count(k); n != 0 {
		t.Fatalf("a stale reading started %d connections", n)
	}
	if s, _ := l.m.Snapshot(k); s.State != NeverChecked {
		t.Fatalf("state %v", s.State)
	}
}

func TestStaleReconcileReadCannotStartAConnection(t *testing.T) {
	var armed atomic.Bool
	read, release := make(chan struct{}), make(chan struct{})
	var l *lab
	l = newLab(t, func(c *Config) {
		c.Inventory = InventoryFunc(func(k Key) Demand {
			l.mu.Lock()
			d := l.demand[k]
			l.mu.Unlock()
			if armed.CompareAndSwap(true, false) {
				close(read)
				<-release
			}
			return d
		})
	})
	k := l.add("i1", "m")
	l.set(k, live)
	armed.Store(true)
	done := make(chan struct{})
	go func() { l.m.Reconcile(); close(done) }()
	<-read
	l.set(k, Demand{})
	l.m.Reconcile()
	close(release)
	<-done
	settle()
	if n := l.count(k); n != 0 {
		t.Fatalf("a stale reading started %d connections", n)
	}
}

func TestAcquireCancelledDuringItsInventoryReadGetsNoLease(t *testing.T) {
	var armed atomic.Bool
	read, release := make(chan struct{}), make(chan struct{})
	var l *lab
	l = newLab(t, func(c *Config) {
		c.Inventory = InventoryFunc(func(k Key) Demand {
			l.mu.Lock()
			d := l.demand[k]
			l.mu.Unlock()
			if armed.CompareAndSwap(true, false) {
				close(read)
				<-release
			}
			return d
		})
	})
	k := l.add("i1", "m")
	lease, err := l.m.Acquire(context.Background(), k)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
	armed.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	type res struct {
		l   *Lease
		err error
	}
	out := make(chan res, 1)
	go func() { l, err := l.m.Acquire(ctx, k); out <- res{l, err} }()
	<-read
	cancel()
	close(release)
	r := <-out
	if r.l != nil || !errors.Is(r.err, context.Canceled) {
		t.Fatalf("lease %v err %v", r.l, r.err)
	}
}

func TestAcquireCancelledDuringItsInventoryReadDoesNotDial(t *testing.T) {
	var armed atomic.Bool
	read, release := make(chan struct{}), make(chan struct{})
	var l *lab
	l = newLab(t, func(c *Config) {
		c.Inventory = InventoryFunc(func(k Key) Demand {
			l.mu.Lock()
			d := l.demand[k]
			l.mu.Unlock()
			if armed.CompareAndSwap(true, false) {
				close(read)
				<-release
			}
			return d
		})
	})
	k := l.add("i1", "m")
	armed.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan error, 1)
	go func() { _, err := l.m.Acquire(ctx, k); out <- err }()
	<-read
	cancel()
	close(release)
	if err := <-out; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if n := l.count(k); n != 0 {
		t.Fatalf("dialed %d times", n)
	}
}

func TestCancelledRefreshKeepsATransportLossRecordedMeanwhile(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	lease, err := l.m.Acquire(context.Background(), k)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
	l.mu.Lock()
	orig := l.links[0]
	l.mu.Unlock()
	entered := make(chan struct{})
	l.mu.Lock()
	l.results[k] = func(ctx context.Context) (Link, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	l.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { l.m.Refresh(ctx, k); close(done) }()
	<-entered
	orig.lose()
	eventually(t, "loss recorded", func() bool { s, _ := l.m.Snapshot(k); return s.State == Disconnected })
	cancel()
	<-done
	settle() // the cancelled attempt ends on its own
	s, _ := l.m.Snapshot(k)
	if s.State != Disconnected || s.Connected || s.Problem == nil || s.Problem.Code != "connection_lost" {
		t.Fatalf("the loss was overwritten: %+v", s)
	}
}

func TestOrphanSweepDoesNotUseAnOldRegistrationsReading(t *testing.T) {
	var armed atomic.Bool
	read, release := make(chan struct{}), make(chan struct{})
	var cleaned atomic.Int32
	var l *lab
	l = newLab(t, func(c *Config) {
		c.Cleanup = func(context.Context, Key, Link) error { cleaned.Add(1); return nil }
		c.Inventory = InventoryFunc(func(k Key) Demand {
			l.mu.Lock()
			d := l.demand[k]
			l.mu.Unlock()
			if d.Orphans && armed.CompareAndSwap(true, false) {
				close(read)
				<-release
			}
			return d
		})
	})
	k := l.add("i1", "m")
	l.set(k, Demand{Orphans: true})
	l.m.Start()
	armed.Store(true)
	go l.clock.Advance(5 * time.Minute)
	<-read
	l.m.StopProfile("i1")
	l.set(k, Demand{})
	l.add("i1", "m")
	close(release)
	settle()
	if n := l.count(k); n != 0 || cleaned.Load() != 0 {
		t.Fatalf("the replacement was dialled %d times, cleaned %d", n, cleaned.Load())
	}
}

func TestObservedTransportLossStartsTheCooldown(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	acquire := func() error {
		lease, err := l.m.Acquire(context.Background(), k)
		if err == nil {
			lease.Release()
		}
		return err
	}
	if err := acquire(); err != nil {
		t.Fatal(err)
	}
	l.mu.Lock()
	l.links[0].lose()
	l.mu.Unlock()
	eventually(t, "loss recorded", func() bool { return l.state(k) == Disconnected })
	if err := acquire(); !errors.Is(err, ErrCoolingDown) {
		t.Fatalf("an immediate request after a loss: %v", err)
	}
	if l.count(k) != 1 {
		t.Fatalf("%d dials", l.count(k))
	}
	l.clock.Advance(6 * time.Second)
	if err := acquire(); err != nil || l.count(k) != 2 {
		t.Fatalf("after the cooldown: %v calls=%d", err, l.count(k))
	}
	l.mu.Lock()
	l.links[1].lose()
	l.mu.Unlock()
	eventually(t, "second loss", func() bool { return l.state(k) == Disconnected })
	if _, err := l.m.Refresh(context.Background(), k); err != nil || l.count(k) != 3 {
		t.Fatalf("explicit refresh: %v calls=%d", err, l.count(k))
	}
}

// lateCtx reports cancellation through Err only, so a caller can have both its
// request's result and its cancellation ready when it looks.
type lateCtx struct {
	context.Context
	cancelled atomic.Bool
}

func (c *lateCtx) Err() error {
	if c.cancelled.Load() {
		return context.Canceled
	}
	return nil
}

func TestCancellationAtTheLeaseHandoffGrantsNothingAndIdlesTheLink(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	gate, entered := make(chan struct{}), make(chan struct{})
	l.mu.Lock()
	l.results[k] = func(context.Context) (Link, error) {
		close(entered)
		<-gate
		return l.ok(k)
	}
	l.mu.Unlock()
	ctx := &lateCtx{Context: context.Background()}
	type res struct {
		l   *Lease
		err error
	}
	out := make(chan res, 1)
	go func() { lease, err := l.m.Acquire(ctx, k); out <- res{lease, err} }()
	<-entered
	ctx.cancelled.Store(true)
	close(gate)
	r := <-out
	if r.l != nil || !errors.Is(r.err, context.Canceled) {
		t.Fatalf("lease %v err %v", r.l, r.err)
	}
	l.clock.Advance(3 * time.Minute)
	if s, _ := l.m.Snapshot(k); s.Connected {
		t.Fatalf("the link stayed open with nobody using it: %+v", s)
	}
}

func TestCancellationAfterTheResultKeepsALiveLinkOpen(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	l.set(k, live)
	gate, entered := make(chan struct{}), make(chan struct{})
	l.mu.Lock()
	l.results[k] = func(context.Context) (Link, error) {
		close(entered)
		<-gate
		return l.ok(k)
	}
	l.mu.Unlock()
	ctx := &lateCtx{Context: context.Background()}
	out := make(chan error, 1)
	go func() { _, err := l.m.Acquire(ctx, k); out <- err }()
	<-entered
	ctx.cancelled.Store(true)
	close(gate)
	if err := <-out; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	l.clock.Advance(3 * time.Minute)
	if s, _ := l.m.Snapshot(k); !s.Connected {
		t.Fatalf("live work lost its link: %+v", s)
	}
}

func TestAcquireNeverHandsOutAnEndedLinkWhileTheWatcherIsReading(t *testing.T) {
	var armed atomic.Bool
	read, release := make(chan struct{}), make(chan struct{})
	var l *lab
	l = newLab(t, func(c *Config) {
		c.Inventory = InventoryFunc(func(k Key) Demand {
			l.mu.Lock()
			d := l.demand[k]
			l.mu.Unlock()
			if armed.CompareAndSwap(true, false) {
				close(read)
				<-release
			}
			return d
		})
	})
	k := l.add("i1", "m")
	lease, err := l.m.Acquire(context.Background(), k)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
	armed.Store(true)
	l.mu.Lock()
	l.links[0].lose()
	l.mu.Unlock()
	<-read // the watcher is inside its inventory read
	lease, err = l.m.Acquire(context.Background(), k)
	if lease != nil || !errors.Is(err, ErrCoolingDown) {
		t.Fatalf("lease %v err %v", lease, err)
	}
	close(release)
	settle()
	s, _ := l.m.Snapshot(k)
	if s.Connected || s.State != Disconnected || s.Problem == nil || s.Problem.Code != "connection_lost" {
		t.Fatalf("%+v", s)
	}
	if l.count(k) != 1 {
		t.Fatalf("%d dials", l.count(k))
	}
	l.clock.Advance(6 * time.Second)
	if lease, err := l.m.Acquire(context.Background(), k); err != nil || l.count(k) != 2 {
		t.Fatalf("after the cooldown: %v calls=%d", err, l.count(k))
	} else {
		lease.Release()
	}
}

// slowDoneCtx hands out its Done channel only once released, so a caller can
// be held just before it selects between its result and its cancellation.
type slowDoneCtx struct {
	context.Context
	armed   atomic.Bool
	reached chan struct{}
	release chan struct{}
}

func (c *slowDoneCtx) Done() <-chan struct{} {
	if c.armed.CompareAndSwap(true, false) {
		close(c.reached)
		<-c.release
	}
	return c.Context.Done()
}

func TestCancellationWithBothReadyOnARealDoneChannelIdlesTheLink(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	gate, entered := make(chan struct{}), make(chan struct{})
	l.mu.Lock()
	l.results[k] = func(context.Context) (Link, error) {
		close(entered)
		<-gate
		return l.ok(k)
	}
	l.mu.Unlock()
	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := &slowDoneCtx{Context: base, reached: make(chan struct{}), release: make(chan struct{})}
	ctx.armed.Store(true)
	out := make(chan error, 1)
	go func() {
		lease, err := l.m.Acquire(ctx, k)
		if lease != nil {
			lease.Release()
		}
		out <- err
	}()
	<-entered
	<-ctx.reached // the caller is about to select
	close(gate)
	eventually(t, "reachable", func() bool { return l.state(k) == Reachable })
	cancel()
	close(ctx.release)
	if err := <-out; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	l.clock.Advance(3 * time.Minute)
	if s, _ := l.m.Snapshot(k); s.Connected {
		t.Fatalf("the link stayed open with nobody using it: %+v", s)
	}
}

func TestInlineLossIsNotifiedBeforeTheWatcherResumes(t *testing.T) {
	var armed atomic.Bool
	read, release := make(chan struct{}), make(chan struct{})
	var l *lab
	got := make(chan Snapshot, 16)
	l = newLab(t, func(c *Config) {
		c.Notify = func(s Snapshot) { got <- s }
		c.Inventory = InventoryFunc(func(k Key) Demand {
			l.mu.Lock()
			d := l.demand[k]
			l.mu.Unlock()
			if armed.CompareAndSwap(true, false) {
				close(read)
				<-release
			}
			return d
		})
	})
	k := l.add("i1", "m")
	lease, err := l.m.Acquire(context.Background(), k)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
	armed.Store(true)
	l.mu.Lock()
	l.links[0].lose()
	l.mu.Unlock()
	<-read // the watcher is inside its inventory read
	if _, err := l.m.Acquire(context.Background(), k); !errors.Is(err, ErrCoolingDown) {
		t.Fatal(err)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case s := <-got:
			if s.State == Disconnected {
				close(release)
				return
			}
		case <-deadline:
			close(release)
			t.Fatal("no Disconnected notification while the watcher was paused")
		}
	}
}

func TestSlowLinkCloseDoesNotStallOtherProfiles(t *testing.T) {
	l := newLab(t, nil)
	k, other := l.add("stop", "m"), l.add("keep", "m")
	slow := newLink()
	slow.gate, slow.begun = make(chan struct{}), make(chan struct{})
	var open sync.Once
	release := func() { open.Do(func() { close(slow.gate) }) }
	defer release() // a failure must not leave the close hanging
	l.mu.Lock()
	l.results[k] = func(context.Context) (Link, error) { return slow, nil }
	l.mu.Unlock()
	lease, err := l.m.Acquire(context.Background(), k)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
	stopped := make(chan struct{})
	go func() { l.m.StopProfile("stop"); close(stopped) }()
	select {
	case <-slow.begun:
	case <-time.After(5 * time.Second):
		t.Fatal("close never started")
	}
	answered := make(chan struct{})
	go func() { l.m.Snapshot(other); l.m.Snapshots("keep"); close(answered) }()
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("another profile stalled behind a slow link close")
	}
	select {
	case <-stopped:
		t.Fatal("StopProfile returned before the link finished closing")
	default:
	}
	release()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("StopProfile did not finish")
	}
	if !slow.closed.Load() {
		t.Fatal("link not closed")
	}
}

func TestStopProfileWaitsForAnIdleExpiryClose(t *testing.T) {
	l := newLab(t, nil)
	k, other := l.add("stop", "m"), l.add("keep", "m")
	slow := newLink()
	slow.gate, slow.begun = make(chan struct{}), make(chan struct{})
	var open sync.Once
	release := func() { open.Do(func() { close(slow.gate) }) }
	defer release()
	l.mu.Lock()
	l.results[k] = func(context.Context) (Link, error) { return slow, nil }
	l.mu.Unlock()
	lease, err := l.m.Acquire(context.Background(), k)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
	// The fake clock fires timers inside Advance, so the gated close blocks it.
	go l.clock.Advance(10 * time.Minute) // idle expiry detaches the link and starts closing it
	select {
	case <-slow.begun:
	case <-time.After(5 * time.Second):
		t.Fatal("idle close never started")
	}
	stopped := make(chan struct{})
	go func() { l.m.StopProfile("stop"); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("StopProfile returned while the idle-expired link was still closing")
	case <-time.After(100 * time.Millisecond):
	}
	// Another profile stays responsive while the close is pending.
	answered := make(chan struct{})
	go func() { l.m.Snapshot(other); close(answered) }()
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("another profile stalled behind the pending close")
	}
	release()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("StopProfile did not finish")
	}
	if !slow.closed.Load() {
		t.Fatal("link not closed")
	}
}

func TestStopProfileWaitsForAConnectionNotYetPublished(t *testing.T) {
	var armed atomic.Bool
	read, release := make(chan struct{}), make(chan struct{})
	var open sync.Once
	free := func() { open.Do(func() { close(release) }) }
	defer free() // a failure must not leave the attempt hanging
	var l *lab
	l = newLab(t, func(c *Config) {
		c.Inventory = InventoryFunc(func(k Key) Demand {
			l.mu.Lock()
			d := l.demand[k]
			l.mu.Unlock()
			if armed.CompareAndSwap(true, false) {
				close(read)
				<-release
			}
			return d
		})
	})
	k := l.add("stop", "m")
	fresh := newLink()
	l.mu.Lock()
	l.results[k] = func(context.Context) (Link, error) { armed.Store(true); return fresh, nil }
	l.mu.Unlock()
	acquired := make(chan struct{})
	go func() {
		if lease, err := l.m.Acquire(context.Background(), k); err == nil {
			lease.Release()
		}
		close(acquired)
	}()
	select {
	case <-read: // connected, not yet published
	case <-time.After(5 * time.Second):
		t.Fatal("the attempt never reached its inventory read")
	}
	stopped := make(chan struct{})
	go func() { l.m.StopProfile("stop"); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("StopProfile returned while a connection was still unpublished")
	case <-time.After(100 * time.Millisecond):
	}
	free()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("StopProfile did not finish")
	}
	if !fresh.closed.Load() {
		t.Fatal("the connection was left open after StopProfile returned")
	}
	<-acquired
}

func TestWakeDuringACancelledAttemptStartsAReplacementAtOnce(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	started := make(chan struct{}, 2)
	gate := make(chan struct{})
	l.mu.Lock()
	l.results[k] = func(ctx context.Context) (Link, error) {
		started <- struct{}{}
		if l.count(k) == 1 {
			<-ctx.Done()
			<-gate // keeps unwinding after it saw the cancel
			return nil, ctx.Err()
		}
		return l.ok(k)
	}
	l.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := l.m.Acquire(ctx, k); first <- err }()
	<-started
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	l.set(k, live)
	l.m.Wake()
	close(gate)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("no replacement dial without advancing the clock")
	}
	settle()
	if n := l.count(k); n != 2 {
		t.Fatalf("dials = %d, want 2", n)
	}
	if s, _ := l.m.Snapshot(k); s.State != Reachable {
		t.Fatalf("state %v", s.State)
	}
}

func TestWakeDuringACancelledRefreshProbeChecksTheExistingLinkAtOnce(t *testing.T) {
	l := newLab(t, nil)
	k := l.add("i1", "m")
	if _, err := l.m.Refresh(context.Background(), k); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 4)
	gate := make(chan struct{})
	l.mu.Lock()
	l.results[k] = func(ctx context.Context) (Link, error) {
		started <- struct{}{}
		if l.count(k) == 2 {
			<-ctx.Done()
			<-gate // keeps unwinding after it saw the cancel
			return nil, ctx.Err()
		}
		return nil, errUnreach // the replacement probe finds the transport gone
	}
	l.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, err := l.m.Refresh(ctx, k); first <- err }()
	<-started
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	l.set(k, live)
	l.m.Wake()
	close(gate)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("no replacement probe without advancing the clock")
	}
	eventually(t, "transport failure recorded", func() bool {
		s, _ := l.m.Snapshot(k)
		return s.State == Disconnected && !s.Connected
	})
	if n := l.count(k); n != 3 {
		t.Fatalf("connects = %d, want 3", n)
	}
}

func TestQueuedBackgroundAttemptWithWithdrawnDemandDoesNotDial(t *testing.T) {
	l := newLab(t, func(c *Config) { c.MaxParallel = 1 })
	a, b := l.add("i1", "a"), l.add("i1", "b")
	gate := make(chan struct{})
	l.mu.Lock()
	l.results[a] = func(context.Context) (Link, error) { <-gate; return l.ok(a) }
	l.mu.Unlock()
	go l.m.Refresh(context.Background(), a)
	eventually(t, "slot taken", func() bool { return l.count(a) == 1 })
	l.set(b, live)
	l.m.Reconcile()
	eventually(t, "queued", func() bool { return l.state(b) == Probing })
	l.set(b, Demand{})
	l.m.Reconcile()
	close(gate)
	eventually(t, "first done", func() bool { return l.state(a) == Reachable })
	eventually(t, "queued work settled", func() bool { return l.state(b) != Probing })
	settle()
	if n := l.count(b); n != 0 {
		t.Fatalf("withdrawn queued work dialed %d times", n)
	}
	if s, _ := l.m.Snapshot(b); s.State != NeverChecked {
		t.Fatalf("state %v: settling queued work is not a network failure", s.State)
	}
	// An explicit request does not depend on the inventory.
	if _, err := l.m.Refresh(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	if n := l.count(b); n != 1 {
		t.Fatalf("explicit refresh dials = %d, want 1", n)
	}
}

// A machine agreed to anew at another identity is another machine: the link to
// the earlier one is not used for it. Repeating a registration changes nothing.
func TestRegisterKeepsALinkOnlyForTheSameRemote(t *testing.T) {
	l := newLab(t, nil)
	target := deploy.Target{Identity: remote.Identity{Installation: "i1", Machine: "m"}, Destination: "m.example"}
	grant := deploy.Grant{Installation: "i1", Machine: "m", Destination: "m.example", GrantedAt: l.clock.Now()}
	k := l.m.Register(target, grant)
	if _, err := l.m.Refresh(context.Background(), k); err != nil {
		t.Fatal(err)
	}
	before, _ := l.m.Snapshot(k)
	l.m.Register(target, grant)
	if now, _ := l.m.Snapshot(k); now.Revision != before.Revision || !now.Connected {
		t.Fatalf("repeated: %+v, before %+v", now, before)
	}
	grant.GrantedAt = l.clock.Now().Add(time.Hour)
	l.m.Register(target, grant)
	if now, _ := l.m.Snapshot(k); !now.Connected {
		t.Fatalf("agreed to again: %+v", now)
	}
	grant.Remote.UID = "1001"
	l.m.Register(target, grant)
	if now, _ := l.m.Snapshot(k); now.Connected || now.State != NeverChecked || !l.links[0].closed.Load() {
		t.Fatalf("another account: %+v", now)
	}
}
