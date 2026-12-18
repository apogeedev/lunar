package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/apogeedev/lunar/internal/profile"
)

// replace puts a different directory, with a lock and a marker of its own, where
// the folder of b was, and the real folder aside.
func replace(t *testing.T, b profile.Board) (aside string, lock *profile.Lock) {
	t.Helper()
	aside = b.Root + ".aside"
	if err := os.Rename(b.Root, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(b.Root, 0o700); err != nil {
		t.Fatal(err)
	}
	var err error
	if lock, err = profile.AcquireDesktop(b.Root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	if err := os.WriteFile(filepath.Join(b.Root, "stranger"), []byte("not yours"), 0o600); err != nil {
		t.Fatal(err)
	}
	return aside, lock
}

// A folder swapped for another after the confirmation, at any point of the
// deletion, is never removed, and the board is not reopened on the stranger.
func TestDeleteNeverRemovesAFolderThatReplacedTheBoards(t *testing.T) {
	for name, arm := range map[string]func(x *deleteFixture, swap func()){
		"before the deletion": func(x *deleteFixture, swap func()) { swap() },
		"before the deletion, sharing the held lock file": func(x *deleteFixture, swap func()) {
			// A different directory holding a hard link to the lock the board holds.
			link := func() {
				aside := x.a.Root + ".aside"
				if err := os.Rename(x.a.Root, aside); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(x.a.Root, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(filepath.Join(aside, profile.LockName), filepath.Join(x.a.Root, profile.LockName)); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(x.a.Root, "stranger"), []byte("not yours"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			x.f.mu.Lock()
			x.f.onHalt[x.a.ID] = link
			x.f.mu.Unlock()
		},
		"while background work ends": func(x *deleteFixture, swap func()) {
			x.f.mu.Lock()
			x.f.onHalt[x.a.ID] = swap
			x.f.mu.Unlock()
		},
		"after the board stopped": func(x *deleteFixture, swap func()) {
			x.f.mu.Lock()
			x.f.onStop[x.a.ID] = swap
			x.f.mu.Unlock()
		},
	} {
		t.Run(name, func(t *testing.T) {
			x := threeBoards(t)
			page := x.page(t)
			token, _, err := x.c.ConfirmDelete(page, x.a.ID, x.a.Name)
			if err != nil {
				t.Fatal(err)
			}
			aside := x.a.Root + ".aside"
			arm(x, func() { aside, _ = replace(t, x.a) })
			startsBefore := x.f.count(x.f.starts, x.a.ID)
			_, err = x.c.DeleteProfile(context.Background(), page, DeleteRequest{ID: x.a.ID, Name: x.a.Name, Confirm: token})
			if err == nil {
				t.Fatal("deleted")
			}
			if !errors.Is(err, profile.ErrUnsafe) && !errors.Is(err, ErrBoardChanged) {
				t.Errorf("error %v", err)
			}
			if data, err := os.ReadFile(filepath.Join(x.a.Root, "stranger")); err != nil || string(data) != "not yours" {
				t.Fatalf("the replacement was touched: %q %v", data, err)
			}
			if data, err := os.ReadFile(filepath.Join(aside, "marker")); err != nil || string(data) != "Alpha" {
				t.Errorf("the real folder was touched: %q %v", data, err)
			}
			if x.f.count(x.f.starts, x.a.ID) != startsBefore {
				t.Error("the board was opened again on a folder that is not its own")
			}
			if st := status(t, x.c, x.a.ID); st.State == "running" {
				t.Errorf("a board with a stranger's folder runs: %+v", st)
			}
			if left, _ := x.cat.Detached(); len(left) != 0 {
				t.Errorf("detached: %v", left)
			}
			if len(x.gone) != 0 {
				t.Errorf("host told %v", x.gone)
			}
		})
	}
}

// The deletion cannot leave the app with nothing to show: a survivor that fails
// while the board is retiring stops it.
func TestDeleteNeedsASurvivorAtTheEnd(t *testing.T) {
	x := threeBoards(t)
	var back []func()
	x.f.mu.Lock()
	x.f.onHalt[x.a.ID] = func() {
		for _, b := range []profile.Board{x.def, x.b} {
			if err := os.Rename(b.Root, b.Root+".away"); err != nil {
				t.Error(err)
				continue
			}
			back = append(back, func() { os.Rename(b.Root+".away", b.Root) })
		}
	}
	x.f.mu.Unlock()
	_, err := x.remove(t, x.a)
	if !errors.Is(err, profile.ErrLastBoard) {
		t.Fatalf("got %v", err)
	}
	for _, f := range back {
		f()
	}
	x.stays(t, x.a)
	if _, err := x.cat.Get(x.a.ID); err != nil {
		t.Errorf("Alpha left the catalog: %v", err)
	}
	if len(x.gone) != 0 {
		t.Errorf("host told %v", x.gone)
	}
}

// A removal that may have moved the folder leaves the board down, never open on
// a folder recreated under the lock of the one that was moved.
func TestRetireAfterAnUncertainRemovalDoesNotReopenTheBoard(t *testing.T) {
	x := threeBoards(t)
	ctx := context.Background()
	m, err := x.c.Quiesce(ctx, x.a.ID)
	if err != nil {
		t.Fatal(err)
	}
	starts := x.f.count(x.f.starts, x.a.ID)
	err = m.RetireChecked(ctx, nil, func(string) error { return fmt.Errorf("save: %w", profile.ErrRemoving) })
	if !errors.Is(err, profile.ErrRemoving) {
		t.Fatalf("got %v", err)
	}
	if x.f.count(x.f.starts, x.a.ID) != starts {
		t.Error("the board was opened again")
	}
	if st := status(t, x.c, x.a.ID); st.State == "running" {
		t.Errorf("state %+v", st)
	}
	// Its lock is released, so that nothing is left holding a folder.
	l, err := profile.AcquireDesktop(x.a.Root)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	x.stays2(t, x.def)
}

func (x *deleteFixture) stays2(t *testing.T, b profile.Board) { x.stays(t, b) }

// A click on a notification of a board opens nothing in another board that has
// a card of the same ID, and the host hears of the deletion without the
// coordinator's operation lock held.
func TestNotificationOfADeletedBoardOpensNothing(t *testing.T) {
	x := threeBoards(t)
	ctx := context.Background()
	x.c.onRemoved = func(b profile.Board) {
		// As the host would: another operation of the coordinator.
		if !x.c.opMu.TryLock() {
			t.Error("the host was told with the operation lock held")
			return
		}
		x.c.opMu.Unlock()
		x.mu.Lock()
		x.gone = append(x.gone, b)
		x.mu.Unlock()
	}
	// Default is shown; the card of Alpha has the same ID in both. A click opens
	// it in the board of the notification, which the page switches to.
	if board, card, _, ok := x.c.NotificationTarget(ctx, x.def.ID, "lunar-1", "r"); !ok || board != x.def.ID || card != "lunar-1@Default" {
		t.Errorf("own board: %q %q %v", board, card, ok)
	}
	if board, card, _, ok := x.c.NotificationTarget(ctx, x.a.ID, "lunar-1", "r"); !ok || board != x.a.ID || card != "lunar-1@Alpha" {
		t.Errorf("a notification of another board: %q %q %v", board, card, ok)
	}
	if _, err := x.remove(t, x.a); err != nil {
		t.Fatal(err)
	}
	if len(x.gone) != 1 {
		t.Fatalf("host told %v", x.gone)
	}
	if board, card, _, ok := x.c.NotificationTarget(ctx, x.a.ID, "lunar-1", "r"); ok {
		t.Errorf("a notification of the deleted board opened %q in %q", card, board)
	}
	// The name, reused, is another board.
	again, err := x.c.Add(ctx, "Alpha")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := x.c.NotificationTarget(ctx, x.a.ID, "lunar-1", "r"); ok {
		t.Errorf("an old notification reached %s", again.Name)
	}
}

// A board whose stores did not stop cleanly is not detached: it is reported,
// its files stay, and it runs again.
func TestDeleteFailsWhenTheBoardDoesNotStop(t *testing.T) {
	x := threeBoards(t)
	x.f.mu.Lock()
	x.f.stopErr[x.a.ID] = errors.New("close stores")
	x.f.mu.Unlock()
	_, err := x.remove(t, x.a)
	if err == nil || !errors.Is(err, errDeleteFailed) {
		t.Fatalf("got %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(x.a.Root, "marker")); err != nil || string(data) != "Alpha" {
		t.Errorf("the files: %q %v", data, err)
	}
	if got, err := x.cat.Get(x.a.ID); err != nil || got.Status != profile.StatusReady {
		t.Errorf("the catalog: %+v %v", got, err)
	}
	if left, _ := x.cat.Detached(); len(left) != 0 {
		t.Errorf("detached %v", left)
	}
	if len(x.gone) != 0 {
		t.Errorf("host told %v", x.gone)
	}
}

// A notification sent by an earlier build with one board names no board, so a
// click on it opens nothing, even where a card has its ID. One whose card
// carries the board in front, as the first build with profiles sent, opens in
// that board.
func TestUnscopedNotificationOpensNothing(t *testing.T) {
	x := threeBoards(t)
	ctx := context.Background()
	if _, _, _, ok := x.c.NotificationTarget(ctx, "", "lunar-1", "r"); ok {
		t.Error("an unscoped notification opened a card")
	}
	if board, card, _, ok := x.c.NotificationTarget(ctx, "", x.a.ID+":lunar-1", "r"); !ok || board != x.a.ID || card != "lunar-1@Alpha" {
		t.Errorf("a card scoped by an earlier build: %q %q %v", board, card, ok)
	}
}

// A stop that fails while the folder was replaced does not reopen the board on
// the replacement: the failure path checks the folder and the lock too.
func TestDeleteWithAStopErrorAndAReplacedFolderKeepsTheBoardDown(t *testing.T) {
	x := threeBoards(t)
	page := x.page(t)
	token, _, err := x.c.ConfirmDelete(page, x.a.ID, x.a.Name)
	if err != nil {
		t.Fatal(err)
	}
	aside := x.a.Root + ".aside"
	x.f.mu.Lock()
	x.f.onStop[x.a.ID] = func() { aside, _ = replace(t, x.a) }
	x.f.stopErr[x.a.ID] = errors.New("close stores")
	x.f.mu.Unlock()
	startsBefore := x.f.count(x.f.starts, x.a.ID)
	_, err = x.c.DeleteProfile(context.Background(), page, DeleteRequest{ID: x.a.ID, Name: x.a.Name, Confirm: token})
	if err == nil {
		t.Fatal("deleted")
	}
	if !errors.Is(err, profile.ErrUnsafe) {
		t.Errorf("error %v", err)
	}
	if x.f.count(x.f.starts, x.a.ID) != startsBefore {
		t.Error("the board was opened again on a folder that is not its own")
	}
	if st := status(t, x.c, x.a.ID); st.State == "running" {
		t.Errorf("a board with a stranger's folder runs: %+v", st)
	}
	if data, err := os.ReadFile(filepath.Join(x.a.Root, "stranger")); err != nil || string(data) != "not yours" {
		t.Errorf("the replacement was touched: %q %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(aside, "marker")); err != nil || string(data) != "Alpha" {
		t.Errorf("the real folder was touched: %q %v", data, err)
	}
}
