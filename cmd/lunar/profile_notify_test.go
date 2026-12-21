package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/apogeedev/lunar/internal/notify"
)

// boardWatch is the watcher of one board, as the Mac app gives it: its own
// switches and runs, and a profileNotifier around the one system.
type boardWatch struct {
	mu    sync.Mutex
	runs  []notify.Run
	prefs notify.Prefs
	w     *notify.Watcher
}

func watchBoard(c *coordinator, id string, system notify.Notifier, prefs notify.Prefs) *boardWatch {
	b := &boardWatch{prefs: prefs}
	b.w = &notify.Watcher{
		Read: func(context.Context) ([]notify.Run, error) {
			b.mu.Lock()
			defer b.mu.Unlock()
			return append([]notify.Run(nil), b.runs...), nil
		},
		Prefs: func(context.Context) (notify.Prefs, error) {
			b.mu.Lock()
			defer b.mu.Unlock()
			return b.prefs, nil
		},
		Title:    func(_ context.Context, card string) string { return "Title of " + card },
		Notifier: profileNotifier{system, c, id},
	}
	return b
}

func (b *boardWatch) set(activity string) {
	b.setRun(notify.Run{ID: "run-1", CardID: "lunar-1", Activity: activity})
}

func (b *boardWatch) setRun(run notify.Run) {
	b.mu.Lock()
	b.runs = []notify.Run{run}
	b.mu.Unlock()
	b.w.Tick(context.Background())
}

func (b *boardWatch) tick() { b.w.Tick(context.Background()) }

// shown is what the system got since the last call, as
// profile|subtitle|id|title|card|run.
func shown(f *fakeSystem) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, n := range f.shown {
		out = append(out, strings.Join([]string{n.Profile, n.Subtitle, n.ID, n.Title, n.CardID, n.RunID}, "|"))
	}
	f.shown = nil
	return out
}

var both = notify.Prefs{Input: true, Finish: true}

// Two boards copied from one another have a run and a card of the same IDs.
// Each notifies about its own, named for its profile, and neither replaces the
// other's notification.
func TestIdenticallyNumberedRunsOfTwoProfiles(t *testing.T) {
	x := threeBoards(t)
	system := &fakeSystem{permission: notify.Granted}
	def, alpha := watchBoard(x.c, x.def.ID, system, both), watchBoard(x.c, x.a.ID, system, both)
	def.set(notify.Working)
	alpha.set(notify.Working)
	def.set(notify.Idle)
	alpha.set(notify.Idle)
	got := shown(system)
	want := []string{
		x.def.ID + "|Default|" + x.def.ID + ":run-1|Agent finished|lunar-1|run-1",
		x.a.ID + "|Alpha|" + x.a.ID + ":run-1|Agent finished|lunar-1|run-1",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// The same run of the same profile keeps its identifier, so its next
	// notification replaces the last.
	def.set(notify.Attention)
	if again := shown(system); len(again) != 1 || !strings.Contains(again[0], "|"+x.def.ID+":run-1|Needs your input|") {
		t.Errorf("the next of the same run: %v", again)
	}
}

// Each profile has its own two switches; permission is the app's.
func TestEachProfileKeepsItsOwnSwitches(t *testing.T) {
	x := threeBoards(t)
	system := &fakeSystem{permission: notify.Granted}
	def := watchBoard(x.c, x.def.ID, system, notify.Prefs{Input: true})
	alpha := watchBoard(x.c, x.a.ID, system, notify.Prefs{Finish: true})
	beta := watchBoard(x.c, x.b.ID, system, notify.Prefs{})
	for _, b := range []*boardWatch{def, alpha, beta} {
		b.set(notify.Working)
		b.set(notify.Attention)
		b.set(notify.Working)
		b.set(notify.Idle)
	}
	got := strings.Join(shown(system), "\n")
	want := x.def.ID + "|Default|" + x.def.ID + ":run-1|Needs your input|lunar-1|run-1\n" +
		x.a.ID + "|Alpha|" + x.a.ID + ":run-1|Agent finished|lunar-1|run-1"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	// Without the system's permission none notifies, and none asks for it.
	system.set(func(f *fakeSystem) { f.permission = notify.Undecided })
	def.set(notify.Working)
	def.set(notify.Attention)
	if got := shown(system); len(got) != 0 || system.asked != 0 {
		t.Errorf("without permission: %v, asked %d", got, system.asked)
	}
}

// While the person looks at Lunar, only the profile shown is quiet: the others
// notify as they do while the window is hidden, when all of them do.
func TestOnlyTheShownProfileIsInFront(t *testing.T) {
	x := threeBoards(t)
	system := &fakeSystem{permission: notify.Granted, foreground: true}
	def, alpha := watchBoard(x.c, x.def.ID, system, both), watchBoard(x.c, x.a.ID, system, both)
	if x.c.Active() != x.def.ID {
		t.Fatal("Default is not shown")
	}
	def.set(notify.Working)
	alpha.set(notify.Working)
	def.set(notify.Attention)
	alpha.set(notify.Attention)
	if got := shown(system); len(got) != 1 || !strings.HasPrefix(got[0], x.a.ID+"|Alpha|") {
		t.Fatalf("in front: %v", got)
	}
	system.set(func(f *fakeSystem) { f.foreground = false })
	def.set(notify.Working)
	alpha.set(notify.Working)
	def.set(notify.Idle)
	alpha.set(notify.Idle)
	if got := shown(system); len(got) != 2 {
		t.Fatalf("hidden: %v", got)
	}
}

// Switching back and forth changes which profile is quiet, and nothing that
// was already told is told again.
func TestRepeatedSwitchesNotifyNothingTwice(t *testing.T) {
	x := threeBoards(t)
	system := &fakeSystem{permission: notify.Granted, foreground: true}
	def, alpha := watchBoard(x.c, x.def.ID, system, both), watchBoard(x.c, x.a.ID, system, both)
	setRemote := func(w *boardWatch, activity string) {
		w.setRun(notify.Run{ID: "run-1", CardID: "lunar-1", Activity: activity,
			Remote: &notify.RemoteRun{Machine: "machine", Label: "lab", Prompt: "q1"}})
	}
	setRemote(def, notify.Working)
	setRemote(alpha, notify.Working)
	setRemote(def, notify.Attention)
	setRemote(alpha, notify.Attention)
	if got := shown(system); len(got) != 1 ||
		got[0] != x.a.ID+"|Alpha|"+x.a.ID+":remote:machine:run-1|Needs your input|lunar-1|run-1" {
		t.Fatalf("first: %v", got)
	}
	for i := 0; i < 6; i++ {
		to := x.a.ID
		if i%2 == 1 {
			to = x.def.ID
		}
		if err := x.c.Select(to); err != nil {
			t.Fatal(err)
		}
		def.tick()
		alpha.tick()
		def.tick()
		alpha.tick()
	}
	if got := shown(system); len(got) != 0 {
		t.Fatalf("after switches: %v", got)
	}
	// A new event of the profile no longer shown is told once.
	if x.c.Active() != x.def.ID {
		t.Fatal("Default is not shown")
	}
	setRemote(alpha, notify.Working)
	setRemote(alpha, notify.Idle)
	alpha.tick()
	if got := shown(system); len(got) != 1 || !strings.Contains(got[0], "|Agent finished|") {
		t.Fatalf("a later finish: %v", got)
	}
}

// A profile that was deleted delivers nothing more, and a click on what it
// delivered before opens nothing anywhere.
func TestDeletedProfileNotifiesNothing(t *testing.T) {
	x := threeBoards(t)
	system := &fakeSystem{permission: notify.Granted}
	n := profileNotifier{system, x.c, x.a.ID}
	if err := n.Deliver(context.Background(), notify.Notice{ID: "r", CardID: "c", RunID: "r"}); err != nil {
		t.Fatal(err)
	}
	shown(system)
	if _, err := x.remove(t, x.a); err != nil {
		t.Fatal(err)
	}
	if err := n.Deliver(context.Background(), notify.Notice{ID: "r", CardID: "c", RunID: "r"}); !errors.Is(err, errNoBoard) {
		t.Errorf("deliver after deletion: %v", err)
	}
	if got := shown(system); len(got) != 0 {
		t.Errorf("delivered %v", got)
	}
	if n.Foreground(context.Background()) {
		t.Error("a deleted profile is in front")
	}
}

// A click opens in the profile of the notification, whichever is shown, and
// never in another that has a card of the same ID: not while its board is in
// maintenance, and not once it is gone.
func TestClickFromAnotherProfileTargetsThatProfile(t *testing.T) {
	x := threeBoards(t)
	ctx := context.Background()
	if x.c.Active() != x.def.ID {
		t.Fatal("Default is not shown")
	}
	board, card, run, ok := x.c.NotificationTarget(ctx, x.b.ID, "lunar-1", "r1")
	if !ok || board != x.b.ID || card != "lunar-1@Beta" || run != "r1" {
		t.Fatalf("got %q %q %q %v", board, card, run, ok)
	}
	m, err := x.c.Quiesce(ctx, x.b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := x.c.NotificationTarget(ctx, x.b.ID, "lunar-1", "r1"); ok {
		t.Error("a board in maintenance opened a card")
	}
	m.Resume()
	if _, _, _, ok := x.c.NotificationTarget(ctx, "0123456789abcdef0123456789abcdef", "lunar-1", "r1"); ok {
		t.Error("an unknown profile opened a card")
	}
}
