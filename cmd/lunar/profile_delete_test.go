package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/profile"
	"github.com/apogeedev/lunar/internal/runs"
)

type deleteFixture struct {
	c      *coordinator
	f      *fake
	cat    *profile.Catalog
	layout profile.Layout
	def    profile.Board // Default, which is shown
	a, b   profile.Board
	log    *syncBuffer
	gone   []profile.Board
	mu     sync.Mutex
}

// threeBoards runs Default (shown), Alpha and Beta on disposable roots, each
// with a marker file.
func threeBoards(t *testing.T) *deleteFixture {
	t.Helper()
	cat, layout := openCatalog(t)
	x := &deleteFixture{cat: cat, layout: layout, f: newFake()}
	var log *syncBuffer
	x.c, log = testCoordinator(t, cat, x.f.factory(t))
	x.log = log
	x.c.onRemoved = func(b profile.Board) { x.mu.Lock(); x.gone = append(x.gone, b); x.mu.Unlock() }
	ctx := context.Background()
	if err := x.c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	var err error
	if x.a, err = x.c.Add(ctx, "Alpha"); err != nil {
		t.Fatal(err)
	}
	if x.b, err = x.c.Add(ctx, "Beta"); err != nil {
		t.Fatal(err)
	}
	x.def, _ = cat.Get(x.c.Active())
	for _, b := range []profile.Board{x.def, x.a, x.b} {
		if err := os.WriteFile(filepath.Join(b.Root, "marker"), []byte(b.Name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return x
}

func (x *deleteFixture) page(t *testing.T) Binding {
	t.Helper()
	p, ok := x.c.Binding()
	if !ok {
		t.Fatal("nothing shown")
	}
	return p
}

// remove asks and confirms, as a page would, and returns the answer of the last step.
func (x *deleteFixture) remove(t *testing.T, b profile.Board) (DeleteResult, error) {
	t.Helper()
	page := x.page(t)
	token, _, err := x.c.ConfirmDelete(page, b.ID, b.Name)
	if err != nil {
		return DeleteResult{}, err
	}
	return x.c.DeleteProfile(context.Background(), page, DeleteRequest{ID: b.ID, Name: b.Name, Confirm: token})
}

func (x *deleteFixture) stays(t *testing.T, b profile.Board) {
	t.Helper()
	if got, err := x.cat.Get(b.ID); err != nil || got.Status != profile.StatusReady {
		t.Errorf("%s is not in the catalog any more: %+v, %v", b.Name, got, err)
	}
	if st := status(t, x.c, b.ID); st.State != "running" || st.Quiesced {
		t.Errorf("%s does not run: %+v", b.Name, st)
	}
	if data, err := os.ReadFile(filepath.Join(b.Root, "marker")); err != nil || string(data) != b.Name {
		t.Errorf("%s lost its files: %q, %v", b.Name, data, err)
	}
}

func TestDeleteNeedsAConfirmationForThatBoardNamePageAndMoment(t *testing.T) {
	x := threeBoards(t)
	ctx := context.Background()
	page := x.page(t)
	del := func(b profile.Board, token string) error {
		_, err := x.c.DeleteProfile(ctx, page, DeleteRequest{ID: b.ID, Name: b.Name, Confirm: token})
		return err
	}
	token, ttl, err := x.c.ConfirmDelete(page, x.a.ID, x.a.Name)
	if err != nil || token == "" || ttl <= 0 {
		t.Fatalf("confirm: %q %v %v", token, ttl, err)
	}
	// Asking is not deleting.
	x.stays(t, x.a)

	for name, try := range map[string]func() error{
		"absent":        func() error { return del(x.a, "") },
		"made up":       func() error { return del(x.a, "0123456789abcdef0123456789abcdef") },
		"another board": func() error { return del(x.b, token) },
		"another name":  func() error { return del(profile.Board{ID: x.a.ID, Name: "alpha"}, token) },
		"another page": func() error {
			p := page
			p.Generation++
			_, err := x.c.DeleteProfile(ctx, p, DeleteRequest{ID: x.a.ID, Name: x.a.Name, Confirm: token})
			return err
		},
	} {
		if err := try(); !errors.Is(err, ErrConfirmation) {
			t.Errorf("%s: %v", name, err)
		}
		x.stays(t, x.a)
		x.stays(t, x.b)
	}
	// Using the token for another board spent it.
	if err := del(x.a, token); !errors.Is(err, ErrConfirmation) {
		t.Errorf("spent token: %v", err)
	}

	// A token is for one deletion, and expires.
	token, _, _ = x.c.ConfirmDelete(page, x.a.ID, x.a.Name)
	now := time.Now()
	x.c.now = func() time.Time { return now.Add(2 * time.Minute) }
	if err := del(x.a, token); !errors.Is(err, ErrConfirmation) {
		t.Errorf("expired: %v", err)
	}
	x.c.now = time.Now
	x.stays(t, x.a)

	token, _, _ = x.c.ConfirmDelete(page, x.a.ID, x.a.Name)
	if err := del(x.a, token); err != nil {
		t.Fatal(err)
	}
	if err := del(x.a, token); !errors.Is(err, ErrConfirmation) {
		t.Errorf("reused: %v", err)
	}
	// Its name, reused, is a new board that no confirmation of the old one fits.
	again, err := x.c.Add(ctx, "Alpha")
	if err != nil {
		t.Fatal(err)
	}
	if again.ID == x.a.ID {
		t.Fatal("the ID was reused")
	}
	token, _, _ = x.c.ConfirmDelete(page, again.ID, again.Name)
	if err := del(x.a, token); !errors.Is(err, ErrConfirmation) {
		t.Errorf("old ID: %v", err)
	}
	os.WriteFile(filepath.Join(again.Root, "marker"), []byte(again.Name), 0o600)
	x.stays(t, again)
}

func TestDeleteRefusesTheBoardInUseTheLastAndTheUnknown(t *testing.T) {
	x := threeBoards(t)
	page := x.page(t)
	if _, _, err := x.c.ConfirmDelete(page, x.def.ID, x.def.Name); !errors.Is(err, ErrActiveBoard) {
		t.Errorf("shown board: %v", err)
	}
	if _, _, err := x.c.ConfirmDelete(page, "00000000000000000000000000000000", "Ghost"); !errors.Is(err, ErrUnknownBoard) && !errors.Is(err, profile.ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
	if _, _, err := x.c.ConfirmDelete(page, x.a.ID, "Beta"); !errors.Is(err, ErrBoardChanged) {
		t.Errorf("name of another: %v", err)
	}
	// A page that has fallen behind decides nothing.
	if _, err := x.c.Activate(x.a.ID, page.Generation); err != nil {
		t.Fatal(err)
	}
	if _, _, err := x.c.ConfirmDelete(page, x.b.ID, x.b.Name); !errors.Is(err, ErrStaleProfile) {
		t.Errorf("old page: %v", err)
	}
	// Alpha is shown now, so it stays, and Default can go.
	if _, err := x.remove(t, x.a); !errors.Is(err, ErrActiveBoard) {
		t.Errorf("now shown: %v", err)
	}
	if _, err := x.remove(t, x.def); err != nil {
		t.Fatal(err)
	}
	if _, err := x.remove(t, x.b); err != nil {
		t.Fatal(err)
	}
	// Alpha is the last.
	if _, err := x.remove(t, x.a); !errors.Is(err, ErrActiveBoard) {
		t.Errorf("last board is also shown: %v", err)
	}
	x.stays(t, x.a)
}

func TestDeleteRefusesAnyLiveAgentAndNeverEndsOne(t *testing.T) {
	x := threeBoards(t)
	x.f.mu.Lock()
	x.f.live[x.a.ID] = 1
	x.f.liveErr[x.b.ID] = errors.New("the store cannot be read")
	x.f.mu.Unlock()
	if _, err := x.remove(t, x.a); !errors.Is(err, ErrBoardBusy) {
		t.Errorf("live agent: %v", err)
	}
	if _, err := x.remove(t, x.b); !errors.Is(err, ErrBoardBusy) {
		t.Errorf("uncertain count: %v", err)
	}
	x.stays(t, x.a)
	x.stays(t, x.b)
	if x.f.count(x.f.stops, x.a.ID) != 0 || x.f.count(x.f.halts, x.a.ID) != 0 {
		t.Error("a board with an agent was stopped for the check")
	}

	x.f.noLive = true
	other, err := x.c.Add(context.Background(), "Gamma")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.remove(t, other); !errors.Is(err, ErrBoardBusy) {
		t.Errorf("a board that cannot count: %v", err)
	}
	if _, err := os.Stat(other.Root); err != nil {
		t.Error(err)
	}
	if len(x.gone) != 0 {
		t.Errorf("the host heard of %v", x.gone)
	}
}

func TestProfileListSaysWhichBoardsHaveLiveAgents(t *testing.T) {
	x := threeBoards(t)
	live := func() map[string]bool {
		out := map[string]bool{}
		for _, p := range x.c.Profiles().Profiles {
			out[p.ID] = p.LiveAgents
		}
		return out
	}
	x.f.mu.Lock()
	x.f.live[x.def.ID], x.f.live[x.a.ID] = 1, 2
	x.f.liveErr[x.b.ID] = errors.New("the store cannot be read")
	x.f.mu.Unlock()
	if got := live(); !got[x.def.ID] || !got[x.a.ID] || got[x.b.ID] {
		t.Errorf("shown, other and uncountable: %v", got)
	}
	x.f.mu.Lock()
	clear(x.f.live)
	x.f.mu.Unlock()
	if got := live(); got[x.def.ID] || got[x.a.ID] {
		t.Errorf("after they ended: %v", got)
	}
	for _, st := range x.c.Status() {
		if st.Leases != 0 {
			t.Errorf("%s keeps a lease", st.Name)
		}
	}
}

func TestDeleteRefusesWhatDoesNotRunOrIsHeld(t *testing.T) {
	x := threeBoards(t)
	ctx := context.Background()
	// Held by maintenance, as an export would.
	m, err := x.c.Quiesce(ctx, x.a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.remove(t, x.a); !errors.Is(err, ErrQuiesced) {
		t.Errorf("exporting: %v", err)
	}
	m.Resume()
	x.stays(t, x.a)

	// Damaged: the folder is gone, or is a link.
	if err := os.Rename(x.b.Root, x.b.Root+".away"); err != nil {
		t.Fatal(err)
	}
	if _, err := x.remove(t, x.b); !errors.Is(err, profile.ErrUnsafe) {
		t.Errorf("missing folder: %v", err)
	}
	os.Rename(x.b.Root+".away", x.b.Root)

	// A link in place of the folder, with the real one outside.
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "keep"), []byte("x"), 0o600)
	x.f.mu.Lock()
	x.f.mu.Unlock()
	if err := os.Rename(x.a.Root, x.a.Root+".away"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, x.a.Root); err != nil {
		t.Fatal(err)
	}
	if _, err := x.remove(t, x.a); !errors.Is(err, profile.ErrUnsafe) {
		t.Errorf("link: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Errorf("the link's target was touched: %v", err)
	}
	if fi, err := os.Lstat(x.a.Root); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link was replaced: %v", err)
	}
	if got, err := x.cat.Get(x.a.ID); err != nil || got.Status != profile.StatusUnsafe {
		t.Errorf("entry: %+v %v", got, err)
	}
}

func TestDeleteOfABoardThatFailedToStartIsRefused(t *testing.T) {
	cat, _ := openCatalog(t)
	f := newFake()
	c, _ := testCoordinator(t, cat, f.factory(t))
	other, _ := cat.Create("Busy", func(string) error { return nil })
	held, err := profile.AcquireDesktop(other.Root)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	page, _ := c.Binding()
	if _, _, err := c.ConfirmDelete(page, other.ID, other.Name); !errors.Is(err, ErrNotRunning) {
		t.Errorf("busy elsewhere: %v", err)
	}
	if _, err := os.Stat(other.Root); err != nil {
		t.Error(err)
	}
}

func TestDeleteRacingASwitchOrAnotherDeleteChangesAtMostOneThing(t *testing.T) {
	x := threeBoards(t)
	ctx := context.Background()
	page := x.page(t)
	token, _, err := x.c.ConfirmDelete(page, x.a.ID, x.a.Name)
	if err != nil {
		t.Fatal(err)
	}
	// The window moves to the board between asking and confirming.
	if _, err := x.c.Activate(x.a.ID, page.Generation); err != nil {
		t.Fatal(err)
	}
	if _, err := x.c.DeleteProfile(ctx, page, DeleteRequest{ID: x.a.ID, Name: x.a.Name, Confirm: token}); !errors.Is(err, ErrStaleProfile) {
		t.Errorf("after a switch: %v", err)
	}
	x.stays(t, x.a)
	x.stays(t, x.def)

	// Two pages confirm the same deletion at once.
	page = x.page(t)
	t1, _, _ := x.c.ConfirmDelete(page, x.b.ID, x.b.Name)
	t2, _, _ := x.c.ConfirmDelete(page, x.b.ID, x.b.Name)
	var wg sync.WaitGroup
	results := make([]error, 2)
	for i, tok := range []string{t1, t2} {
		wg.Go(func() {
			_, results[i] = x.c.DeleteProfile(ctx, page, DeleteRequest{ID: x.b.ID, Name: x.b.Name, Confirm: tok})
		})
	}
	wg.Wait()
	deleted := 0
	for _, err := range results {
		if err == nil {
			deleted++
		}
	}
	if deleted != 1 {
		t.Errorf("deleted %d times: %v", deleted, results)
	}
	if got := x.f.count(x.f.stops, x.b.ID); got != 1 {
		t.Errorf("stopped %d times", got)
	}
	if _, err := x.cat.Get(x.b.ID); !errors.Is(err, profile.ErrNotFound) {
		t.Errorf("Beta: %v", err)
	}
	if _, err := os.Stat(x.b.Root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Beta's folder: %v", err)
	}
}

// A switch beside a deletion either comes first, and the deletion is refused as
// stale, or comes after, and the board is gone: never both, and the board
// switched to is never the one removed.
func TestDeleteBesideASwitchToTheSameBoardNeverRemovesTheBoardShown(t *testing.T) {
	for i := 0; i < 20; i++ {
		x := threeBoards(t)
		page := x.page(t)
		token, _, _ := x.c.ConfirmDelete(page, x.a.ID, x.a.Name)
		var wg sync.WaitGroup
		var delErr, swErr error
		wg.Go(func() {
			_, delErr = x.c.DeleteProfile(context.Background(), page, DeleteRequest{ID: x.a.ID, Name: x.a.Name, Confirm: token})
		})
		wg.Go(func() { _, swErr = x.c.Activate(x.a.ID, page.Generation) })
		wg.Wait()
		switch {
		case delErr == nil && swErr != nil: // deleted first
			if x.c.Active() == x.a.ID {
				t.Fatal("the deleted board is shown")
			}
		case delErr != nil && swErr == nil: // switched first
			if !errors.Is(delErr, ErrStaleProfile) && !errors.Is(delErr, ErrActiveBoard) {
				t.Fatalf("delete: %v", delErr)
			}
			x.stays(t, x.a)
		default:
			t.Fatalf("delete %v, switch %v", delErr, swErr)
		}
	}
}

func TestDeleteRemovesOnlyThatBoardAndTellsTheHost(t *testing.T) {
	x := threeBoards(t)
	external := t.TempDir()
	marker := filepath.Join(external, "project", "marker")
	os.MkdirAll(filepath.Dir(marker), 0o755)
	os.WriteFile(marker, []byte("mine"), 0o600)
	// A board holds a protected folder and a link to the outside.
	prot := filepath.Join(x.a.Root, "workspace", "protected")
	if err := os.MkdirAll(prot, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(prot, "f"), []byte("x"), 0o600)
	if err := os.Symlink(external, filepath.Join(x.a.Root, "workspace", "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(prot, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(x.a.Root, "workspace"), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(x.a.Root, "workspace"), 0o700); os.Chmod(prot, 0o700) })

	res, err := x.remove(t, x.a)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Deleted || res.Cleanup != "complete" || res.ID != x.a.ID {
		t.Errorf("result %+v", res)
	}
	if _, err := os.Lstat(x.a.Root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("folder: %v", err)
	}
	if left, _ := x.cat.Detached(); len(left) != 0 {
		t.Errorf("detached: %v", left)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "mine" {
		t.Errorf("an outside folder changed: %q %v", data, err)
	}
	x.stays(t, x.def)
	x.stays(t, x.b)
	if len(x.gone) != 1 || x.gone[0].ID != x.a.ID || x.gone[0].Name != "Alpha" {
		t.Errorf("host told %+v", x.gone)
	}
	if _, err := x.c.Acquire(x.a.ID); !errors.Is(err, ErrUnknownBoard) {
		t.Errorf("lease on a deleted board: %v", err)
	}
	// Its lock is free for whoever comes next.
	if l, err := profile.AcquireDesktop(x.a.Root); err != nil {
		t.Errorf("lock: %v", err)
	} else {
		l.Close()
		os.RemoveAll(x.a.Root)
	}
	for _, b := range []profile.Board{x.def, x.b} {
		if x.f.count(x.f.stops, b.ID) != 0 {
			t.Errorf("%s was stopped", b.Name)
		}
	}
	if x.f.count(x.f.stops, x.a.ID) != 1 {
		t.Errorf("Alpha stopped %d times", x.f.count(x.f.stops, x.a.ID))
	}
}

func TestDeleteStorageFailureLeavesABoardThatRuns(t *testing.T) {
	for name, fail := range map[string]func(x *deleteFixture) (restore func()){
		"the folder cannot be renamed": func(x *deleteFixture) func() {
			os.Chmod(x.layout.Profiles, 0o500)
			return func() { os.Chmod(x.layout.Profiles, 0o700) }
		},
		"the catalog cannot be written": func(x *deleteFixture) func() {
			os.Chmod(x.layout.Dir, 0o500)
			return func() { os.Chmod(x.layout.Dir, 0o700) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root ignores permissions")
			}
			x := threeBoards(t)
			restore := fail(x)
			defer restore()
			_, err := x.remove(t, x.a)
			if !errors.Is(err, errDeleteFailed) {
				t.Fatalf("got %v", err)
			}
			x.stays(t, x.a)
			if len(x.gone) != 0 {
				t.Errorf("host told %v", x.gone)
			}
			if x.f.count(x.f.starts, x.a.ID) != 2 {
				t.Errorf("not opened again: %d starts", x.f.count(x.f.starts, x.a.ID))
			}
			restore()
			// Whatever the failure, the board is intact and deletable once storage works.
			if res, err := x.remove(t, x.a); err != nil || res.Cleanup != "complete" {
				t.Errorf("after the fix: %+v %v", res, err)
			}
		})
	}
}

func TestDeleteReportsCleanupItCouldNotFinishAndNextStartFinishesIt(t *testing.T) {
	if _, err := exec.LookPath("chflags"); err != nil {
		t.Skip("no chflags")
	}
	x := threeBoards(t)
	locked := filepath.Join(x.a.Root, "workspace", "locked")
	os.MkdirAll(filepath.Dir(locked), 0o755)
	os.WriteFile(locked, []byte("x"), 0o600)
	if err := exec.Command("chflags", "uchg", locked).Run(); err != nil {
		t.Skip("cannot protect a file:", err)
	}
	det := filepath.Join(x.layout.Profiles, ".lunar-rm-"+x.a.ID, "d", "workspace", "locked")
	t.Cleanup(func() { exec.Command("chflags", "nouchg", locked).Run(); exec.Command("chflags", "nouchg", det).Run() })

	res, err := x.remove(t, x.a)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Deleted || res.Cleanup != "incomplete" {
		t.Fatalf("result %+v", res)
	}
	// The board is gone from the catalog and the app.
	if _, err := x.cat.Get(x.a.ID); !errors.Is(err, profile.ErrNotFound) {
		t.Errorf("entry: %v", err)
	}
	if _, err := x.c.Acquire(x.a.ID); err == nil {
		t.Error("the board still serves")
	}
	if left, _ := x.cat.Detached(); len(left) != 1 {
		t.Errorf("detached: %v", left)
	}
	if left := x.c.CleanupDetached(); len(left) != 1 {
		t.Errorf("still locked, yet %v", left)
	}
	exec.Command("chflags", "nouchg", det).Run()
	if left := x.c.CleanupDetached(); len(left) != 0 {
		t.Errorf("after unlocking: %v", left)
	}
	if left, _ := x.cat.Detached(); len(left) != 0 {
		t.Errorf("detached: %v", left)
	}
}

// Real boards, a real agent and a restart.
func TestDeleteDefaultAfterSwitchingSurvivesARestart(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	h := newExportHarness(t)
	cat, c := h.cat, h.c
	real := newRealBoards(t)
	ctx := context.Background()
	def, _ := cat.Get(c.Active())
	if def.Name != "Default" {
		t.Fatalf("active %q", def.Name)
	}
	sibling, err := c.Add(ctx, "Sibling")
	if err != nil {
		t.Fatal(err)
	}
	cwd, _ := filepath.EvalSymlinks(t.TempDir())
	externalMarker := filepath.Join(cwd, "marker")
	os.WriteFile(externalMarker, []byte("outside"), 0o600)
	os.WriteFile(filepath.Join(sibling.Root, "marker"), []byte("sibling"), 0o600)
	run, err := openedApp(t, c, sibling.ID).Runs.Start(ctx, runs.Spec{CardID: "c", Cwd: cwd, Runtime: "none", Mode: "auto"}, "",
		func(runs.Run) (runs.Command, error) { return runs.Command{Argv: []string{"/bin/sleep", "60"}}, nil })
	if err != nil {
		t.Fatal(err)
	}
	defer openedApp(t, c, sibling.ID).Runs.End(ctx, run.ID)

	page, _ := c.Binding()
	// Default is shown: it stays. Its sibling has an agent: it stays.
	if _, _, err := c.ConfirmDelete(page, def.ID, def.Name); !errors.Is(err, ErrActiveBoard) {
		t.Fatalf("shown Default: %v", err)
	}
	if _, _, err := c.ConfirmDelete(page, sibling.ID, sibling.Name); err != nil {
		t.Fatal(err)
	}
	token, _, _ := c.ConfirmDelete(page, sibling.ID, sibling.Name)
	if _, err := c.DeleteProfile(ctx, page, DeleteRequest{ID: sibling.ID, Name: sibling.Name, Confirm: token}); !errors.Is(err, ErrBoardBusy) {
		t.Fatalf("board with an agent: %v", err)
	}
	if live, _ := openedApp(t, c, sibling.ID).Runs.Live(ctx); len(live) != 1 {
		t.Fatalf("the agent was ended: %+v", live)
	}

	// Switch to the sibling; Default is now inactive and idle.
	if _, err := c.Activate(sibling.ID, page.Generation); err != nil {
		t.Fatal(err)
	}
	page, _ = c.Binding()
	// Export an idle profile while the shown sibling has a real tmux agent.
	// Deletion must also leave this independent copy in place.
	h.refresh()
	_, exported := h.exportOK(def.ID, t.TempDir())
	copyRoot := exported.str("path")
	copyBefore := tree(t, copyRoot)
	if live, err := openedApp(t, c, sibling.ID).Runs.Live(ctx); err != nil || len(live) != 1 ||
		live[0].Disconnected || live[0].ID != run.ID || live[0].Pane != run.Pane {
		t.Fatalf("export disturbed the other profile's agent: %+v %v", live, err)
	}
	pane, err := exec.Command("tmux", "-S", run.Socket, "display-message", "-p", "-t", run.Pane.PaneID, "#{pane_dead}").CombinedOutput()
	if err != nil || strings.TrimSpace(string(pane)) != "0" {
		t.Fatalf("agent pane after export: %q %v", pane, err)
	}

	token, _, err = c.ConfirmDelete(page, def.ID, def.Name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteProfile(ctx, page, DeleteRequest{ID: def.ID, Name: def.Name, Confirm: token}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(def.Root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Default's folder: %v", err)
	}
	if live, _ := openedApp(t, c, sibling.ID).Runs.Live(ctx); len(live) != 1 || live[0].Disconnected {
		t.Errorf("the sibling's agent: %+v", live)
	}

	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	again, _ := testCoordinator(t, cat, real.factory())
	if err := again.Start(ctx); err != nil {
		t.Fatal(err)
	}
	list, _ := cat.List()
	if len(list) != 1 || list[0].ID != sibling.ID || again.Active() != sibling.ID {
		t.Errorf("after a restart: %+v, shown %q", list, again.Active())
	}
	if len(again.Status()) != 1 {
		t.Errorf("supervised: %+v", again.Status())
	}
	if data, _ := os.ReadFile(filepath.Join(sibling.Root, "marker")); string(data) != "sibling" {
		t.Errorf("sibling file: %q", data)
	}
	if data, _ := os.ReadFile(externalMarker); string(data) != "outside" {
		t.Errorf("external marker: %q", data)
	}
	sameTree(t, copyBefore, tree(t, copyRoot))
	if live, _ := openedApp(t, again, sibling.ID).Runs.Live(ctx); len(live) != 1 {
		t.Errorf("agent after restart: %+v", live)
	}
	// Default is not recreated, and its name is free for a new board.
	reborn, err := again.Add(ctx, "Default")
	if err != nil {
		t.Fatal(err)
	}
	if reborn.ID == def.ID {
		t.Error("the ID came back")
	}
	if _, err := os.Stat(filepath.Join(reborn.Root, "marker")); err == nil {
		t.Error("the new board is not fresh")
	}
}

func TestDeleteCommandOverHTTP(t *testing.T) {
	c, first, second := twoBoards(t)
	if err := registerDelete(c); err != nil {
		t.Fatal(err)
	}
	token := shownToken(t, c)
	session := sessionOf(t, c, token)
	send := func(body string) *httptest.ResponseRecorder {
		return call(c, "POST", "/api/desktop/profiles/commands/delete", token, body, "X-Lunar-Session", session)
	}
	for name, body := range map[string]string{
		"a path":     `{"id":"` + second.ID + `","name":"Second","path":"/tmp"}`,
		"no name":    `{"id":"` + second.ID + `"}`,
		"not json":   `x`,
		"two values": `{"id":"` + second.ID + `","name":"Second"}{}`,
	} {
		if rec := send(body); rec.Code != 400 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if rec := send(`{"id":"` + first.ID + `","name":"` + first.Name + `"}`); rec.Code != 409 || errorCode(t, rec) != "profile_active" {
		t.Errorf("shown board: %d %s", rec.Code, rec.Body)
	}
	if rec := send(`{"id":"` + second.ID + `","name":"Second","confirm":"nope"}`); rec.Code != 409 || errorCode(t, rec) != "confirmation_invalid" {
		t.Errorf("bad token: %d %s", rec.Code, rec.Body)
	}
	rec := send(`{"id":"` + second.ID + `","name":"Second"}`)
	var ask struct {
		Confirm   string `json:"confirm"`
		ExpiresIn int    `json:"expires_in"`
	}
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &ask) != nil || ask.Confirm == "" || ask.ExpiresIn <= 0 {
		t.Fatalf("ask: %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(second.Root); err != nil {
		t.Fatal("asking deleted")
	}
	rec = send(`{"id":"` + second.ID + `","name":"Second","confirm":"` + ask.Confirm + `"}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"deleted":true`) || !strings.Contains(rec.Body.String(), `"complete"`) {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(second.Root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("folder: %v", err)
	}
	// The list no longer has it, and the page goes on working.
	list := call(c, "GET", "/api/desktop/profiles", token, "", "X-Lunar-Session", session)
	if list.Code != 200 || strings.Contains(list.Body.String(), second.ID) {
		t.Errorf("list: %d %s", list.Code, list.Body)
	}
	if rec := send(`{"id":"` + second.ID + `","name":"Second"}`); rec.Code != 404 {
		t.Errorf("again: %d %s", rec.Code, rec.Body)
	}
}

func TestDeleteOrphanCleanupRequiresWarnedOptIn(t *testing.T) {
	h := newExportHarness(t)
	must(t, registerDelete(h.c))
	b := h.other("Offline history")
	post := func(token string, abandon bool) reply {
		t.Helper()
		body, err := json.Marshal(DeleteRequest{ID: b.ID, Name: b.Name, Confirm: token, AbandonOrphans: abandon})
		must(t, err)
		rec := call(h.c, "POST", "/api/desktop/profiles/commands/delete", h.token, string(body), "X-Lunar-Session", h.session)
		out := reply{Code: rec.Code}
		must(t, json.Unmarshal(rec.Body.Bytes(), &out.Body))
		return out
	}
	before := post("", false)
	if before.Code != 200 || before.Body["orphan_cleanup"] != false {
		t.Fatalf("initial preview: %+v", before)
	}
	app := openedApp(t, h.c, b.ID)
	_, orphan := makeProfileOrphan(t, app, "offline-card")
	if got := post(before.str("confirm"), true); got.Code != 409 || got.str("error") != "orphan_cleanup_pending" {
		t.Fatalf("unwarned opt-in: %+v", got)
	}
	preview := post("", false)
	if preview.Code != 200 || preview.Body["orphan_cleanup"] != true {
		t.Fatalf("orphan warning: %+v", preview)
	}
	// Abandon the dialog by choosing again without using the first confirmation.
	second := post("", false)
	if second.Code != 200 || second.Body["orphan_cleanup"] != true {
		t.Fatalf("reopened warning: %+v", second)
	}
	if got := post(second.str("confirm"), false); got.Code != 409 || got.str("error") != "orphan_cleanup_pending" {
		t.Fatalf("missing opt-in: %+v", got)
	}
	still, err := app.Runs.Run(t.Context(), orphan.ID)
	must(t, err)
	if still.Remote.Stop == nil || *still.Remote.Stop != *orphan.Remote.Stop {
		t.Fatalf("cancellation or refusal altered cleanup: %+v", still.Remote)
	}
	final := post("", false)
	if got := post(final.str("confirm"), true); got.Code != 200 || got.Body["deleted"] != true {
		t.Fatalf("warned opt-in: %+v", got)
	}
}
