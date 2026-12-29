package notify

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"
)

var both = Prefs{Input: true, Finish: true}

func run(activity string, id ...string) Run {
	r := "r1"
	if len(id) > 0 {
		r = id[0]
	}
	return Run{ID: r, CardID: "card-" + r, Activity: activity}
}

func between(was, now []Run) []Event { return Transitions(Next(nil, was), now, both, true) }

var (
	input  = []Event{{Kind: Input, RunID: "r1", CardID: "card-r1"}}
	finish = []Event{{Kind: Finish, RunID: "r1", CardID: "card-r1"}}
)

func same(t *testing.T, got, want []Event, msg ...any) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%v: got %v, want %v", msg, got, want)
	}
}

// The cases of qa/settings/notify.test.mjs, which the page's model passes.
func TestTransitions(t *testing.T) {
	same(t, Transitions(nil, []Run{run(Attention), run(Idle, "r2")}, both, true), nil, "the first read")
	for _, was := range []string{"starting", Idle, Working, "disconnected"} {
		same(t, between([]Run{run(was)}, []Run{run(Attention)}), input, was)
	}
	same(t, between([]Run{run(Attention)}, []Run{run(Attention)}), nil, "still attention")
	same(t, between([]Run{}, []Run{run(Attention)}), input, "a run that appeared")
	same(t, between([]Run{run(Working)}, []Run{run(Idle)}), finish, "working to idle")
	for _, was := range []string{"starting", Idle, Attention, "disconnected"} {
		same(t, between([]Run{run(was)}, []Run{run(Idle)}), nil, was)
		same(t, between([]Run{run(was)}, []Run{}), nil, was+" vanished")
	}
	same(t, between([]Run{}, []Run{run(Idle)}), nil, "appeared idle")
	same(t, between([]Run{run(Working)}, []Run{}), finish, "working vanished")
	same(t, between([]Run{run(Working)}, []Run{run("disconnected")}), nil, "disconnected")
	same(t, Transitions(Next(nil, []Run{run(Working)}), nil, both, true), nil, "a failed read")
	same(t, Transitions(Next(nil, []Run{run(Working)}), []Run{run(Idle)}, both, false), nil, "in front")
	same(t, Transitions(Next(nil, []Run{run(Working), run(Idle, "r2")}), []Run{run(Idle), run(Attention, "r2")}, Prefs{Input: true}, true),
		[]Event{{Kind: Input, RunID: "r2", CardID: "card-r2"}}, "input only")
	same(t, Transitions(Next(nil, []Run{run(Working), run(Idle, "r2")}), []Run{run(Idle), run(Attention, "r2")}, Prefs{Finish: true}, true),
		finish, "finish only")
	if b := Next(Next(nil, []Run{run(Working)}), nil); b["r1"].Activity != Working {
		t.Error("a failed read moved the baseline")
	}
}

// fake is the system: what it allows, whether Lunar is in front, and what it
// was given to show. It never asks anybody.
type fake struct {
	mu          sync.Mutex
	permission  Permission
	answer      Permission // what Request turns an undecided permission into
	foreground  bool
	failDeliver bool
	failPerm    bool
	asked       int
	shown       []Notice
}

func (f *fake) Permission(context.Context) (Permission, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failPerm {
		return "", errors.New("no answer")
	}
	return f.permission, nil
}

func (f *fake) Request(context.Context) (Permission, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	if f.permission == Undecided {
		f.permission = f.answer
	}
	return f.permission, nil
}

func (f *fake) Deliver(_ context.Context, n Notice) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failDeliver {
		return errors.New("refused")
	}
	f.shown = append(f.shown, n)
	return nil
}

func (f *fake) Foreground(context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.foreground
}

func (f *fake) take() []Notice {
	f.mu.Lock()
	defer f.mu.Unlock()
	shown := f.shown
	f.shown = nil
	return shown
}

// rig is a Watcher on controlled reads.
type rig struct {
	*Watcher
	sys    *fake
	prefs  Prefs
	runs   []Run
	fail   bool
	reads  int
	logged []string
}

func newRig() *rig {
	r := &rig{sys: &fake{permission: Granted}, prefs: both}
	r.Watcher = &Watcher{
		Read: func(context.Context) ([]Run, error) {
			r.reads++
			if r.fail {
				return nil, errors.New("tmux is gone")
			}
			return r.runs, nil
		},
		Prefs:    func(context.Context) (Prefs, error) { return r.prefs, nil },
		Title:    func(_ context.Context, card string) string { return "Title of " + card },
		Notifier: r.sys,
		Log:      func(err error) { r.logged = append(r.logged, err.Error()) },
	}
	return r
}

func (r *rig) read(runs ...Run) []Notice {
	r.runs, r.fail = runs, false
	if runs == nil {
		r.runs = []Run{}
	}
	r.Tick(context.Background())
	return r.sys.take()
}

func (r *rig) failRead() []Notice {
	r.fail = true
	r.Tick(context.Background())
	return r.sys.take()
}

func TestWatcherDeliversWhileHidden(t *testing.T) {
	r := newRig()
	if shown := r.read(run(Attention), run(Working, "r2")); len(shown) != 0 {
		t.Fatalf("the first read notified: %v", shown)
	}
	shown := r.read(run(Working), run(Idle, "r2"))
	if len(shown) != 1 || shown[0] != (Notice{ID: "r2", Title: "Agent finished", Body: "Title of card-r2", CardID: "card-r2", RunID: "r2"}) {
		t.Fatalf("finish: %v", shown)
	}
	shown = r.read(run(Attention), run(Idle, "r2"))
	if len(shown) != 1 || shown[0] != (Notice{ID: "r1", Title: "Needs your input", Body: "Title of card-r1", CardID: "card-r1", RunID: "r1"}) {
		t.Fatalf("input: %v", shown)
	}
	if shown := r.read(run(Attention), run(Idle, "r2")); len(shown) != 0 {
		t.Fatalf("one alert per event, got another: %v", shown)
	}
	r.read(run(Working))
	if shown := r.read(); len(shown) != 1 || shown[0].Title != "Agent finished" || shown[0].ID != "r1" {
		t.Fatalf("a working run that ends: %v", shown)
	}
	if shown := r.read(); len(shown) != 0 {
		t.Fatalf("it ended twice: %v", shown)
	}
}

func TestWatcherKeepsTheBaselineAcrossFailedReads(t *testing.T) {
	r := newRig()
	r.read(run(Working))
	if shown := r.failRead(); len(shown) != 0 {
		t.Fatalf("a failed read notified: %v", shown)
	}
	if len(r.logged) != 1 {
		t.Fatalf("logged %v", r.logged)
	}
	r.failRead()
	if len(r.logged) != 1 {
		t.Fatalf("a lasting failure was logged again: %v", r.logged)
	}
	if shown := r.read(run(Idle)); len(shown) != 1 || shown[0].Title != "Agent finished" {
		t.Fatalf("the turn that ended during the failures: %v", shown)
	}
	r.read(run(Working))
	r.failRead()
	if shown := r.read(run("disconnected")); len(shown) != 0 {
		t.Fatalf("a lost run is no finish: %v", shown)
	}
}

func TestWatcherInFrontMovesTheBaselineOnly(t *testing.T) {
	r := newRig()
	r.sys.foreground = true
	r.read(run(Working))
	for _, step := range [][]Run{{run(Attention)}, {run(Working)}, {run(Idle)}, {run(Working)}} {
		if shown := r.read(step...); len(shown) != 0 {
			t.Fatalf("notified in front: %v", shown)
		}
	}
	r.sys.foreground = false
	if shown := r.read(run(Working)); len(shown) != 0 {
		t.Fatalf("what happened in front was notified later: %v", shown)
	}
	if shown := r.read(run(Attention)); len(shown) != 1 {
		t.Fatalf("hidden: %v", shown)
	}
}

func TestWatcherSwitches(t *testing.T) {
	r := newRig()
	r.prefs = Prefs{}
	r.read(run(Working))
	r.read(run(Attention))
	if r.reads != 0 {
		t.Fatalf("read the runs with both off: %d", r.reads)
	}
	r.prefs = Prefs{Finish: true}
	if shown := r.read(run(Attention)); len(shown) != 0 {
		t.Fatalf("turning one on notified what it found: %v", shown)
	}
	r.read(run(Working))
	if shown := r.read(run(Attention)); len(shown) != 0 {
		t.Fatalf("input is off: %v", shown)
	}
	r.read(run(Working))
	if shown := r.read(run(Idle)); len(shown) != 1 || shown[0].Title != "Agent finished" {
		t.Fatalf("finish is on: %v", shown)
	}
	// Off and on again starts over.
	r.read(run(Working))
	r.prefs = Prefs{}
	r.read(run(Working))
	r.prefs = Prefs{Finish: true}
	if shown := r.read(run(Idle)); len(shown) != 0 {
		t.Fatalf("compared with a read from before it was off: %v", shown)
	}
}

func TestWatcherWithoutPermission(t *testing.T) {
	for _, p := range []Permission{Denied, Undecided, Unsupported} {
		r := newRig()
		r.sys.permission = p
		r.read(run(Working))
		r.read(run(Idle))
		if r.reads != 0 || r.sys.asked != 0 || len(r.sys.take()) != 0 {
			t.Fatalf("%s: reads %d, asked %d", p, r.reads, r.sys.asked)
		}
	}
	r := newRig()
	r.read(run(Working))
	r.sys.failPerm = true
	r.read(run(Idle))
	r.sys.failPerm = false
	if len(r.logged) != 1 {
		t.Fatalf("logged %v", r.logged)
	}
	// The permission could not be read, so the runs were not either: the
	// baseline still has the working run.
	if shown := r.read(run(Idle)); len(shown) != 1 {
		t.Fatalf("after the permission came back: %v", shown)
	}
}

func TestWatcherReportsRefusedDeliveries(t *testing.T) {
	r := newRig()
	r.read(run(Working))
	r.sys.failDeliver = true
	r.read(run(Idle))
	r.sys.failDeliver = false
	if len(r.logged) != 1 {
		t.Fatalf("logged %v", r.logged)
	}
	// Not tried again: the event is past.
	if shown := r.read(run(Idle)); len(shown) != 0 {
		t.Fatalf("redelivered: %v", shown)
	}
}

func TestWatcherRunStopsWithItsContext(t *testing.T) {
	r := newRig()
	var mu sync.Mutex
	ticks := 0
	read := r.Read
	r.Read = func(ctx context.Context) ([]Run, error) {
		mu.Lock()
		ticks++
		mu.Unlock()
		return read(ctx)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx, time.Millisecond) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not return")
	}
	mu.Lock()
	n := ticks
	mu.Unlock()
	if n < 2 {
		t.Fatalf("ticked %d times", n)
	}
	time.Sleep(10 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if ticks != n {
		t.Fatal("read after it returned")
	}
}

func TestNoticeInAProfile(t *testing.T) {
	n := Notice{ID: "r1", Title: Titles[Input], Body: "Card", CardID: "c1", RunID: "r1"}
	a, b := n.In("pa", "Work"), n.In("pb", "Home")
	if a.ID == b.ID || a.ID != "pa:r1" || b.ID != "pb:r1" {
		t.Errorf("identifiers %q %q", a.ID, b.ID)
	}
	if a.Profile != "pa" || a.Subtitle != "Work" || a.CardID != "c1" || a.RunID != "r1" || a.Title != n.Title || a.Body != "Card" {
		t.Errorf("%+v", a)
	}
	if n.ID != "r1" || n.Profile != "" {
		t.Errorf("the original changed: %+v", n)
	}
}

func TestAsyncQuestionTransitions(t *testing.T) {
	active := run(Working)
	active.QuestionIDs = []string{"old"}
	active.Remote = &RemoteRun{Machine: "m1"}
	before := Next(nil, []Run{active})

	paused := active
	paused.QuestionIDs = nil
	paused.Remote = &RemoteRun{Machine: "m1", Paused: true}
	same(t, Transitions(before, []Run{paused}, both, true), nil, "paused")
	before = Next(before, []Run{paused})
	same(t, Transitions(before, []Run{active}, both, true), nil, "same question after reconnect")

	active.QuestionIDs = []string{"old", "q1", "q2"}
	now := []Run{active}
	same(t, Transitions(before, now, both, false), []Event{
		{Kind: Input, RunID: active.ID, CardID: active.CardID, Machine: "m1", QuestionID: "q1"},
		{Kind: Input, RunID: active.ID, CardID: active.CardID, Machine: "m1", QuestionID: "q2"},
	}, "new questions in the foreground")
	same(t, Transitions(Next(before, now), now, both, true), nil, "already seen")
	same(t, Transitions(nil, now, both, true), nil, "first read")
	same(t, Transitions(before, now, Prefs{Finish: true}, true), nil, "input off")
}
