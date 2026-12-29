package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/runtimes"
	"github.com/apogeedev/lunar/internal/tmuxtest"
)

// fixture is a data root with its own tmux server.
type fixture struct {
	t    *testing.T
	root string
	cwd  string
	opts Options
	m    *Manager
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	bin, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux is not installed")
	}
	// The temporary directories go after the tmux server stops, as their
	// panes may still write to them: testing removes them in a cleanup
	// registered when the first is made.
	root, cwd := t.TempDir(), t.TempDir()
	// A run's directory is a resolved one.
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		t.Fatal(err)
	}
	// Its teardown stops the fixture's tmux server once the cleanups below
	// have run, whatever the test left in it.
	sockets := tmuxtest.Dir(t, "lr")
	f := &fixture{t: t, root: root, cwd: cwd, opts: Options{Tmux: bin, SocketDir: sockets}}
	t.Cleanup(func() {
		if f.m != nil {
			f.m.Close()
		}
	})
	f.open()
	return f
}

// inode is that of the fixture's directory, for launching without Start.
func (f *fixture) inode() uint64 {
	f.t.Helper()
	info, err := directory(f.cwd)
	if err != nil {
		f.t.Fatal(err)
	}
	return uint64(info.Sys().(*syscall.Stat_t).Ino)
}

// open starts a Manager as a restarted Lunar would.
func (f *fixture) open() {
	f.t.Helper()
	if f.m != nil {
		f.m.Close()
	}
	m, err := Open(context.Background(), f.root, f.opts)
	if err != nil {
		f.t.Fatal(err)
	}
	f.m = m
}

func (f *fixture) spec(card string) Spec {
	return Spec{CardID: card, Cwd: f.cwd, Runtime: "fixture", Model: "m", Effort: "high", Mode: "auto"}
}

func sleeper(Run) (Command, error) { return Command{Argv: []string{"/bin/sleep", "60"}}, nil }

func (f *fixture) start(card string) Run {
	f.t.Helper()
	run, err := f.m.Start(context.Background(), f.spec(card), "", sleeper)
	if err != nil || run.State != Starting {
		f.t.Fatalf("start = %+v, %v", run, err)
	}
	return run
}

func (f *fixture) tmux(args ...string) string {
	out, _, _ := tmux{f.opts.Tmux}.command(context.Background(), f.m.socket, args...)
	return strings.TrimSpace(out)
}

func (f *fixture) sessions() int {
	return len(strings.Fields(f.tmux("list-sessions", "-F", "#{session_id}")))
}

// settle reconciles until the run is in state; a dying tmux server can leave
// one look unclear.
func (f *fixture) settle(id string, state State) Run {
	f.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := f.m.Reconcile(context.Background()); err != nil {
			f.t.Fatal(err)
		}
		run, err := f.m.Run(context.Background(), id)
		if err != nil {
			f.t.Fatal(err)
		}
		if run.State == state && !run.Disconnected {
			return run
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("run stayed %+v, want %s", run, state)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestShadowingPS has a ps first on the PATH that cannot tell when a process
// started. Runs are identified all the same, by the ps that readiness checks.
func TestShadowingPS(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte("#!/bin/sh\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	if got := runtimes.DetectPS(t.Context(), runtimes.Options{}); got.State != runtimes.VersionSupported {
		t.Fatalf("ps is %+v", got)
	}
	if started, err := processStarted(t.Context(), os.Getpid()); err != nil || started == "" {
		t.Errorf("this process started %q, %v", started, err)
	}
	run := f.start("card")
	if run.Pane.ServerStarted == "" {
		t.Errorf("the tmux server of %+v is not identified", run)
	}
}

func TestConcurrentStartsReserveOnce(t *testing.T) {
	f := newFixture(t)
	other, err := Open(context.Background(), f.root, f.opts) // a second process
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()

	var wg sync.WaitGroup
	var mu sync.Mutex
	builds, winners, ids := 0, 0, map[string]bool{}
	for i := range 8 {
		m := f.m
		if i%2 == 1 {
			m = other
		}
		wg.Go(func() {
			run, err := m.Start(context.Background(), f.spec("card"), fmt.Sprint("key", i), func(r Run) (Command, error) {
				mu.Lock()
				builds++
				mu.Unlock()
				time.Sleep(50 * time.Millisecond) // slow spawn
				return sleeper(r)
			})
			mu.Lock()
			defer mu.Unlock()
			ids[run.ID] = true
			if err == nil {
				winners++
			} else if !errors.Is(err, ErrCardBusy) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if builds != 1 || winners != 1 || len(ids) != 1 || f.sessions() != 1 {
		t.Fatalf("builds %d, winners %d, runs %d, sessions %d", builds, winners, len(ids), f.sessions())
	}
}

func TestRetryWithSameKeySpawnsNothing(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	first, err := f.m.Start(ctx, f.spec("card"), "k", sleeper)
	if err != nil {
		t.Fatal(err)
	}
	never := func(Run) (Command, error) { t.Fatal("spawned again"); return Command{}, nil }
	again, err := f.m.Start(ctx, f.spec("card"), "k", never)
	if err != nil || again.ID != first.ID {
		t.Fatalf("retry = %+v, %v", again, err)
	}
	changed := f.spec("card")
	changed.Model = "other"
	if _, err := f.m.Start(ctx, changed, "k", never); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed retry: %v", err)
	}
	if _, err := f.m.End(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	again, err = f.m.Start(ctx, f.spec("card"), "k", never)
	if err != nil || again.ID != first.ID || again.State != Ended {
		t.Fatalf("retry after end = %+v, %v", again, err)
	}
	fresh := f.start("card")
	if fresh.ID == first.ID {
		t.Fatal("run ID reused")
	}
}

func TestRestartAdoptsLiveSession(t *testing.T) {
	f := newFixture(t)
	run := f.start("card")
	lost := []Run{f.start("one"), f.start("two")}
	for _, run := range lost {
		f.tmux("kill-session", "-t", run.Pane.PaneID)
	}
	if err := f.m.MarkReady(context.Background(), run.ID); err != nil {
		t.Fatal(err)
	}
	f.open()
	got := f.settle(run.ID, Ready)
	if got.Pane != run.Pane || got.Spec != run.Spec {
		t.Fatalf("identity changed: %+v, was %+v", got, run)
	}
	for _, run := range lost {
		f.settle(run.ID, Ended)
	}
	f.open()
	f.wantInterrupted(lost...)
	live, err := f.m.Live(t.Context())
	if err != nil || len(live) != 1 || live[0].ID != run.ID {
		t.Fatalf("live = %+v, %v", live, err)
	}
	other := newFixture(t)
	other.wantInterrupted()
}

func TestCrashAroundSpawn(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// After the reservation, before tmux exists.
	lost, _, err := f.m.store.reserve(ctx, f.spec("lost"), "", f.m.socket, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// After tmux appears, before its identity is recorded.
	if err := privateDir(f.opts.SocketDir); err != nil {
		t.Fatal(err)
	}
	made, _, err := f.m.store.reserve(ctx, f.spec("made"), "", f.m.socket, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	pane, err := f.m.launch(ctx, made, command(sleeper), f.inode())
	if err != nil {
		t.Fatal(err)
	}

	f.open()
	if got := f.settle(lost.ID, Ended); got.EndReason != SpawnFailed {
		t.Fatalf("lost = %+v", got)
	}
	if got := f.settle(made.ID, Starting); got.Pane.PaneID != pane.PaneID || got.Pane.PanePID != pane.PanePID {
		t.Fatalf("adopted %+v, spawned %+v", got.Pane, pane)
	}

}

func command(build func(Run) (Command, error)) Command {
	c, _ := build(Run{})
	return c
}

// eventually waits for something a pane's process does on its own.
func (f *fixture) eventually(what string, ok func() bool) {
	f.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			f.t.Fatal("timed out waiting for " + what)
		}
	}
}

// A create that completes after its run was given up must start no worker, even
// before anything reconciles.
func TestLateSpawnCannotOverlapReplacement(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := privateDir(f.opts.SocketDir); err != nil {
		t.Fatal(err)
	}
	old, _, err := f.m.store.reserve(ctx, f.spec("card"), "", f.m.socket, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.open()
	f.start("card")
	ran := filepath.Join(t.TempDir(), "ran")
	if _, err := f.m.launch(ctx, old, Command{Argv: []string{"/bin/sh", "-c", `: >"$0"; sleep 60`, ran}}, f.inode()); err != nil {
		t.Fatal(err)
	}
	f.eventually("the late session to exit", func() bool { return f.sessions() == 1 })
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the late worker ran", err)
	}
}

// A worker that started before its pane was recorded holds the card while its
// server cannot be reached.
func TestUnreachableUnrecordedWorkerKeepsReservation(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := privateDir(f.opts.SocketDir); err != nil {
		t.Fatal(err)
	}
	run, _, err := f.m.store.reserve(ctx, f.spec("card"), "", f.m.socket, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.launch(ctx, run, command(sleeper), f.inode()); err != nil {
		t.Fatal(err)
	}
	f.eventually("the worker to claim", func() bool {
		_, err := os.Stat(filepath.Join(f.m.claims, run.ID))
		return err == nil
	})
	moved := f.m.socket + ".moved"
	if err := os.Rename(f.m.socket, moved); err != nil {
		t.Fatal(err)
	}
	f.open()
	got, err := f.m.Start(ctx, f.spec("card"), "", sleeper)
	if !errors.Is(err, ErrCardBusy) || got.ID != run.ID || got.State != Reserved || !got.Disconnected {
		t.Fatalf("second start = %+v, %v", got, err)
	}
	if err := os.Rename(moved, f.m.socket); err != nil {
		t.Fatal(err)
	}
	f.settle(run.ID, Starting)
}

// stubborn starts a worker that ignores hangup and termination.
func (f *fixture) stubborn(card string) Run {
	f.t.Helper()
	run, err := f.m.Start(context.Background(), f.spec(card), "", func(Run) (Command, error) {
		return Command{Argv: []string{"/bin/sh", "-c", `trap '' HUP TERM; exec /bin/sleep 60`}}, nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	// It outlives its server, keeping a PTY, unless something kills it.
	f.t.Cleanup(func() { syscall.Kill(run.Pane.PanePID, syscall.SIGKILL) })
	f.eventually("the worker to ignore signals", func() bool {
		out, _ := exec.Command("ps", "-o", "command=", "-p", fmt.Sprint(run.Pane.PanePID)).Output()
		return strings.TrimSpace(string(out)) == "/bin/sleep 60"
	})
	return run
}

func running(pid int) bool { return syscall.Kill(pid, 0) == nil }

func TestEndWaitsForStubbornWorker(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a, b := f.stubborn("a"), f.start("b")
	got, err := f.m.End(ctx, a.ID)
	if err != nil || got.EndReason != Stopped {
		t.Fatalf("end = %+v, %v", got, err)
	}
	f.eventually("the worker to be reaped", func() bool { return !running(a.Pane.PanePID) })
	f.settle(b.ID, Starting)
	if !running(b.Pane.PanePID) {
		t.Fatal("the other card's worker was killed")
	}
}

func TestWorkerOutlivingItsPaneHoldsCard(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a, b := f.stubborn("a"), f.start("b")
	f.tmux("kill-session", "-t", a.Pane.PaneID)
	got, err := f.m.Start(ctx, f.spec("a"), "", sleeper)
	if !errors.Is(err, ErrCardBusy) || !got.Disconnected || !running(a.Pane.PanePID) {
		t.Fatalf("second start = %+v, %v", got, err)
	}
	f.wantInterrupted()
	if got, err = f.m.End(ctx, a.ID); err != nil || got.State != Ended {
		t.Fatalf("end = %+v, %v", got, err)
	}
	f.eventually("the worker to be reaped", func() bool { return !running(a.Pane.PanePID) })
	f.start("a")
	f.settle(b.ID, Starting)
}

func TestMissingPaneEndsOnlyItsRun(t *testing.T) {
	f := newFixture(t)
	a, b := f.start("a"), f.start("b")
	f.tmux("kill-session", "-t", a.Pane.PaneID)
	if got := f.settle(a.ID, Ended); got.EndReason != Exited || got.EndedAt == nil {
		t.Fatalf("a = %+v", got)
	}
	f.settle(b.ID, Starting)
	f.wantInterrupted(a)
	ctx := t.Context()

	// A replacement that starts, but exits before it accepts input, must
	// leave the original visible even though it is no longer Latest.
	failed := f.start(a.CardID)
	f.tmux("kill-session", "-t", failed.Pane.PaneID)
	f.settle(failed.ID, Ended)
	f.wantInterrupted(a)
	next := f.start(a.CardID)
	if err := f.m.MarkReady(ctx, next.ID); err != nil {
		t.Fatal(err)
	}
	f.wantInterrupted()
	f.tmux("kill-session", "-t", next.Pane.PaneID)
	f.settle(next.ID, Ended)
	if _, err := f.m.End(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	f.wantInterrupted(next)
	if _, err := f.m.End(ctx, next.ID); err != nil {
		t.Fatal(err)
	}
	f.open()
	f.wantInterrupted()
}

func (f *fixture) wantInterrupted(want ...Run) {
	f.t.Helper()
	got, err := f.m.Interrupted(context.Background())
	if err != nil || len(got) != len(want) {
		f.t.Fatalf("interrupted = %+v, want %+v: %v", got, want, err)
	}
	for i, run := range got {
		if run.ID != want[i].ID || run.State != Ended || run.EndReason != Exited {
			f.t.Fatalf("interrupted[%d] = %+v, want %s ended after exit", i, run, want[i].ID)
		}
	}
}

func TestEndChecksExitWithoutLeavingInterruption(t *testing.T) {
	f := newFixture(t)
	src, other := f.start("a"), f.start("b")
	f.tmux("kill-session", "-t", src.Pane.PaneID)
	f.eventually("the worker to exit", func() bool { return !running(src.Pane.PanePID) })
	got, err := f.m.End(t.Context(), src.ID)
	if err != nil || got.State != Ended || got.Interrupted {
		t.Fatalf("end = %+v, %v", got, err)
	}
	f.wantInterrupted()
	f.settle(other.ID, Starting)
}

func TestEndLeavesOtherPaneLive(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a, b := f.start("a"), f.start("b")
	for range 2 {
		got, err := f.m.End(ctx, a.ID)
		if err != nil || got.State != Ended || got.EndReason != Stopped {
			t.Fatalf("end = %+v, %v", got, err)
		}
	}
	f.settle(b.ID, Starting)
	if f.sessions() != 1 {
		t.Fatal("wrong number of sessions")
	}
}

func TestReusedNamesAndIDsAreNotAdopted(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	run := f.start("card")
	// A new server hands out the same session and pane IDs, under our name.
	f.tmux("kill-server")
	time.Sleep(200 * time.Millisecond)
	f.tmux("new-session", "-d", "-s", "lunar-"+run.ID, "/bin/sleep", "60")
	if got := f.settle(run.ID, Ended); got.EndReason != Exited {
		t.Fatalf("got %+v", got)
	}
	if _, err := f.m.End(ctx, run.ID); err != nil || f.sessions() != 1 {
		t.Fatal("the unrelated session was touched", err)
	}
	// Nor is a reservation matched by name alone.
	reserved, _, err := f.m.store.reserve(ctx, f.spec("other"), "", f.m.socket, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.tmux("new-session", "-d", "-s", "lunar-"+reserved.ID, "/bin/sleep", "60")
	f.settle(reserved.ID, Ended)
	if f.sessions() != 2 {
		t.Fatal("an unrelated session was killed")
	}
}

func TestRespawnedPaneIsNotAdopted(t *testing.T) {
	f := newFixture(t)
	run := f.start("card")
	f.tmux("respawn-pane", "-k", "-t", run.Pane.PaneID, "/bin/sleep 60")
	f.settle(run.ID, Ended)
	if f.sessions() != 1 {
		t.Fatal("another process was killed")
	}
}

// A pane that no run owns any more, being a replacement, outlives ending the
// run; the fixture's teardown still stops its server, and leaves alone another.
func TestFixtureTeardownStopsReplacedPane(t *testing.T) {
	bin, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux is not installed")
	}
	ctx := context.Background()
	elsewhere, err := os.MkdirTemp("/tmp", "lu")
	if err != nil {
		t.Fatal(err)
	}
	other := tmux{bin}
	otherSocket := filepath.Join(elsewhere, "s")
	defer os.RemoveAll(elsewhere)
	defer other.command(ctx, otherSocket, "kill-server")
	otherPane, err := other.spawn(ctx, otherSocket, "unrelated", t.TempDir(), nil, []string{"/bin/sleep", "60"})
	if err != nil {
		t.Fatal(err)
	}

	var server, replacement int
	var sockets string
	t.Run("fixture", func(t *testing.T) {
		f := newFixture(t)
		sockets = f.opts.SocketDir
		run := f.start("card")
		replacement = f.respawn(run.Pane.PaneID)
		if got := f.settle(run.ID, Ended); got.Pane.ServerPID == 0 {
			t.Fatalf("got %+v", got)
		} else {
			server = got.Pane.ServerPID
		}
		if _, err := f.m.End(ctx, run.ID); err != nil || f.sessions() != 1 || !running(replacement) {
			t.Fatal("the replacement should outlive the run", err)
		}
	})
	// The server's exit is seen in the process table, not in the socket file.
	for deadline := time.Now().Add(5 * time.Second); running(server) || running(replacement); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("server %d or pane %d survived the fixture", server, replacement)
		}
	}
	if _, err := os.Stat(sockets); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("socket directory left: %v", err)
	}
	rows, err := other.panes(ctx, otherSocket)
	if err != nil || len(rows) != 1 || rows[0].Pane != otherPane || rows[0].dead {
		t.Fatalf("unrelated server: %+v, %v", rows, err)
	}
	if _, err := other.spawn(ctx, otherSocket, "unrelated2", t.TempDir(), nil, []string{"/bin/sleep", "60"}); err != nil {
		t.Fatal("unrelated server refused a pane:", err)
	}
}

// launchUnrecorded leaves a run as a crash after the create does: its worker
// has claimed it, but no pane identity is saved.
func (f *fixture) launchUnrecorded(card string, c Command) (Run, Pane) {
	f.t.Helper()
	if err := privateDir(f.opts.SocketDir); err != nil {
		f.t.Fatal(err)
	}
	run, _, err := f.m.store.reserve(context.Background(), f.spec(card), "", f.m.socket, nil, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	pane, err := f.m.launch(context.Background(), run, c, f.inode())
	if err != nil {
		f.t.Fatal(err)
	}
	f.eventually("the worker to claim", func() bool {
		_, claimed, err := f.m.claim(run.ID)
		return claimed && err == nil
	})
	return run, pane
}

// respawn replaces a pane's process, keeping its marker and IDs.
func (f *fixture) respawn(paneID string) int {
	f.t.Helper()
	f.tmux("respawn-pane", "-k", "-t", paneID, "/bin/sleep 61")
	pid, err := strconv.Atoi(f.tmux("display-message", "-p", "-t", paneID, "#{pane_pid}"))
	if err != nil {
		f.t.Fatal(err)
	}
	return pid
}

func TestRespawnedUnrecordedPaneIsNotAdopted(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	run, pane := f.launchUnrecorded("card", command(sleeper))
	other := f.respawn(pane.PaneID)
	f.open()
	if got := f.settle(run.ID, Ended); got.EndReason != SpawnFailed || got.Pane.PanePID != 0 {
		t.Fatalf("got %+v", got)
	}
	if _, err := f.m.End(ctx, run.ID); err != nil || !running(other) {
		t.Fatal("the replacement was touched", err)
	}
}

// While the original worker survives the respawn it holds the card, and ending
// the run terminates it and not the replacement.
func TestRespawnedUnrecordedPaneLeavesWorkerHoldingCard(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	run, pane := f.launchUnrecorded("card",
		Command{Argv: []string{"/bin/sh", "-c", `trap '' HUP TERM; exec /bin/sleep 60`}})
	// It outlives its server, keeping a PTY, unless something kills it.
	t.Cleanup(func() { syscall.Kill(pane.PanePID, syscall.SIGKILL) })
	f.eventually("the worker to ignore signals", func() bool {
		out, _ := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(pane.PanePID)).Output()
		return strings.TrimSpace(string(out)) == "/bin/sleep 60"
	})
	other := f.respawn(pane.PaneID)
	f.open()
	got, err := f.m.Start(ctx, f.spec("card"), "", sleeper)
	if !errors.Is(err, ErrCardBusy) || got.ID != run.ID || got.State != Reserved || !got.Disconnected {
		t.Fatalf("second start = %+v, %v", got, err)
	}
	if got, err = f.m.End(ctx, run.ID); err != nil || got.State != Ended {
		t.Fatalf("end = %+v, %v", got, err)
	}
	f.eventually("the worker to be reaped", func() bool { return !running(pane.PanePID) })
	if !running(other) {
		t.Fatal("the replacement was killed")
	}
}

// respawnBeforeKill makes the manager's next destructive tmux command find the
// pane respawned since it was observed. It returns a reader of the new PID.
func (f *fixture) respawnBeforeKill(paneID string) func() int {
	f.t.Helper()
	dir := f.t.TempDir()
	wrapper, pid := filepath.Join(dir, "tmux"), filepath.Join(dir, "pid")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$6" = if-shell ] && [ ! -e '%[2]s' ]; then
	'%[1]s' -S "$5" respawn-pane -k -t '%[3]s' '/bin/sleep 61'
	'%[1]s' -S "$5" display-message -p -t '%[3]s' '#{pane_pid}' >'%[2]s'
fi
exec '%[1]s' "$@"
`, f.opts.Tmux, pid, paneID)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		f.t.Fatal(err)
	}
	f.m.tmux.bin = wrapper
	return func() int {
		f.t.Helper()
		out, err := os.ReadFile(pid)
		if err != nil {
			f.t.Fatal("pane was not respawned: ", err)
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(out)))
		if err != nil {
			f.t.Fatal(err)
		}
		return n
	}
}

func TestEndSparesPaneRespawnedBeforeKill(t *testing.T) {
	for name, start := range map[string]func(*fixture) Run{
		"worker gone":     func(f *fixture) Run { return f.start("card") },
		"worker survives": func(f *fixture) Run { return f.stubborn("card") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			run := start(f)
			f.eventually("claim", func() bool { _, ok, _ := f.m.claim(run.ID); return ok })
			replacement := f.respawnBeforeKill(run.Pane.PaneID)
			ended, err := f.m.End(context.Background(), run.ID)
			if err != nil || ended.State != Ended {
				t.Fatalf("end = %+v, %v", ended, err)
			}
			if !running(replacement()) {
				t.Fatal("replacement was killed")
			}
			if running(run.Pane.PanePID) {
				t.Fatal("original worker is still running")
			}
		})
	}
}

func TestCleanupSparesDeadPaneRespawnedBeforeKill(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		t.Run(fmt.Sprint("recorded=", recorded), func(t *testing.T) {
			f := newFixture(t)
			// Keeps the server up, so that remain-on-exit can be set first.
			f.start("other")
			f.tmux("set-option", "-g", "remain-on-exit", "on")
			var run Run
			var pane Pane
			if recorded {
				run = f.start("card")
				pane = run.Pane
			} else {
				run, pane = f.launchUnrecorded("card", command(sleeper))
			}
			f.eventually("claim", func() bool { _, ok, _ := f.m.claim(run.ID); return ok })
			if err := syscall.Kill(pane.PanePID, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			f.eventually("dead pane", func() bool {
				return f.tmux("display-message", "-p", "-t", pane.PaneID, "#{pane_dead}") == "1"
			})
			replacement := f.respawnBeforeKill(pane.PaneID)
			f.settle(run.ID, Ended)
			if !running(replacement()) {
				t.Fatal("replacement was killed")
			}
		})
	}
}

// A marked pane is not adopted before a process claims the run. It keeps the
// card until then, and ending the run fences it without touching the pane.
func TestUnclaimedPaneWaits(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if err := privateDir(f.opts.SocketDir); err != nil {
		t.Fatal(err)
	}
	run, _, err := f.m.store.reserve(ctx, f.spec("card"), "", f.m.socket, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	pane, err := f.m.tmux.spawn(ctx, f.m.socket, run.ID, f.cwd, nil, []string{"/bin/sleep", "60"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.m.Start(ctx, f.spec("card"), "", sleeper)
	if !errors.Is(err, ErrCardBusy) || got.ID != run.ID || got.State != Reserved || got.Disconnected {
		t.Fatalf("second start = %+v, %v", got, err)
	}
	if got, err = f.m.End(ctx, run.ID); err != nil || got.State != Ended || !running(pane.PanePID) {
		t.Fatalf("end = %+v, %v", got, err)
	}
	if w, claimed, err := f.m.claim(run.ID); !claimed || w.pid != 0 || err != nil {
		t.Fatal("not fenced", w, claimed, err)
	}
}

// A pane left dead by remain-on-exit ends its run and is removed, without
// making the server's other panes unreadable.
func TestDeadPaneIsRemoved(t *testing.T) {
	f := newFixture(t)
	other := f.start("other")
	f.tmux("set-option", "-g", "remain-on-exit", "on")
	run := f.start("card")
	f.eventually("claim", func() bool { _, ok, _ := f.m.claim(run.ID); return ok })
	if err := syscall.Kill(run.Pane.PanePID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if got := f.settle(run.ID, Ended); got.EndReason != Exited {
		t.Fatalf("got %+v", got)
	}
	f.settle(other.ID, Starting)
	if n := f.sessions(); n != 1 {
		t.Fatalf("%d sessions remain, want 1", n)
	}
}

// Another card's pane moved into a run's session survives that run's pane being
// removed, whether by End or as a dead pane.
func TestRemovingPaneSparesPaneJoinedToItsSession(t *testing.T) {
	for _, dead := range []bool{false, true} {
		t.Run(fmt.Sprintf("dead=%t", dead), func(t *testing.T) {
			f := newFixture(t)
			b := f.start("b")
			f.tmux("set-option", "-g", "remain-on-exit", "on")
			a := f.start("a")
			for _, id := range []string{a.ID, b.ID} {
				f.eventually("claim", func() bool { _, ok, _ := f.m.claim(id); return ok })
			}
			f.tmux("join-pane", "-s", b.Pane.PaneID, "-t", a.Pane.PaneID)
			joined := func() string {
				return f.tmux("display-message", "-p", "-t", b.Pane.PaneID, "#{session_id} #{pane_pid} #{pane_dead}")
			}
			want := fmt.Sprintf("%s %d 0", a.Pane.SessionID, b.Pane.PanePID)
			if got := joined(); got != want {
				t.Fatalf("join = %q, want %q", got, want)
			}
			if dead {
				if err := syscall.Kill(a.Pane.PanePID, syscall.SIGKILL); err != nil {
					t.Fatal(err)
				}
				f.settle(a.ID, Ended)
			} else if got, err := f.m.End(context.Background(), a.ID); err != nil || got.State != Ended {
				t.Fatalf("end = %+v, %v", got, err)
			}
			if got := joined(); got != want || !running(b.Pane.PanePID) {
				t.Fatalf("other pane = %q, want %q", got, want)
			}
			if got := f.tmux("list-panes", "-a", "-F", "#{pane_id}"); got != b.Pane.PaneID {
				t.Fatalf("panes = %q, want only %s", got, b.Pane.PaneID)
			}
		})
	}
}

// A tmux server that exits with its last pane may answer oddly just then. The end
// that closed the pane still knows that it did.
func TestEndSurvivesAnExitingServer(t *testing.T) {
	f := newFixture(t)
	run := f.start("card")
	real, mark := f.m.tmux.bin, filepath.Join(t.TempDir(), "killed")
	f.m.tmux.bin = filepath.Join(t.TempDir(), "tmux")
	script := fmt.Sprintf(`#!/bin/sh
case " $* " in
*" kill-pane "*) : >'%[1]s' ;;
*" list-panes "*) if [ -e '%[1]s' ]; then rm '%[1]s'; echo 'no current target' >&2; exit 1; fi ;;
esac
exec '%[2]s' "$@"
`, mark, real)
	if err := os.WriteFile(f.m.tmux.bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ended, err := f.m.End(context.Background(), run.ID)
	if err != nil || ended.EndReason != Stopped {
		t.Fatalf("got %+v, %v", ended, err)
	}
	if _, err := os.Stat(mark); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the odd answer was not given: %v", err)
	}
}

func TestUncertainConnectionKeepsRun(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	run := f.start("card")

	broken := filepath.Join(t.TempDir(), "tmux")
	if err := os.WriteFile(broken, []byte("#!/bin/sh\necho 'lost server' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	check := func(why string) {
		t.Helper()
		if err := f.m.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := f.m.End(ctx, run.ID)
		if !errors.Is(err, ErrUncertain) || !got.Live() || !got.Disconnected {
			t.Fatalf("%s: %+v, %v", why, got, err)
		}
		if _, err := f.m.Start(ctx, f.spec("card"), "", sleeper); !errors.Is(err, ErrCardBusy) {
			t.Fatalf("%s: second start: %v", why, err)
		}
		f.wantInterrupted()
	}
	for _, bin := range []string{broken, filepath.Join(t.TempDir(), "absent")} {
		f.m.tmux.bin = bin
		check(bin)
	}
	f.m.tmux.bin = f.opts.Tmux

	// A running server whose socket file has been removed.
	moved := f.m.socket + ".moved"
	if err := os.Rename(f.m.socket, moved); err != nil {
		t.Fatal(err)
	}
	check("socket removed")
	// Even once another card has started a new server on that path.
	other := f.start("other")
	check("socket replaced")
	if _, err := f.m.End(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if err := os.Rename(moved, f.m.socket); err != nil {
		t.Fatal(err)
	}
	f.settle(run.ID, Starting)
}

func TestFailedSpawnFreesCard(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	run, err := f.m.Start(ctx, f.spec("card"), "", func(Run) (Command, error) { return Command{}, errors.New("no adapter") })
	if err == nil || run.State != Ended || run.EndReason != SpawnFailed {
		t.Fatalf("got %+v, %v", run, err)
	}
	if events := f.events(run.ID); len(events) != 1 || !strings.Contains(string(events[0].Payload), "could not start the runtime: no adapter") {
		t.Fatalf("events = %+v", events)
	}
	run, err = f.m.Start(ctx, f.spec("card"), "", func(Run) (Command, error) { return Command{}, fmt.Errorf("%w: gone", ErrNoRuntime) })
	if events := f.events(run.ID); !errors.Is(err, ErrNoRuntime) || run.EndReason != SpawnFailed || len(events) != 1 ||
		!strings.Contains(string(events[0].Payload), "could not find a working “"+run.Runtime+"” command") {
		t.Fatalf("got %+v, %v, events %+v", run, err, events)
	}
	// tmux itself refuses.
	real := f.m.tmux.bin
	f.m.tmux.bin = filepath.Join(t.TempDir(), "tmux")
	script := fmt.Sprintf("#!/bin/sh\ncase \" $* \" in *\" new-session \"*) echo refused >&2; exit 1 ;; esac\nexec '%s' \"$@\"\n", real)
	if err := os.WriteFile(f.m.tmux.bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	run, err = f.m.Start(ctx, f.spec("card"), "", sleeper)
	f.m.tmux.bin = real
	if events := f.events(run.ID); err == nil || run.EndReason != SpawnFailed || len(events) != 1 ||
		!strings.Contains(string(events[0].Payload), "refused") {
		t.Fatalf("got %+v, %v, events %+v", run, err, events)
	}
	gone := f.spec("card")
	gone.Cwd = filepath.Join(f.cwd, "gone")
	if _, err := f.m.Start(ctx, gone, "", sleeper); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	f.start("card")
}

// A directory lost after Start checked it must not run the worker elsewhere, and
// the run says what happened.
func TestDirectoryRemovedBeforeSpawnRunsNothing(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprint("late=", late), func(t *testing.T) {
			f := newFixture(t)
			f.start("other") // keeps the server up
			spec := f.spec("card")
			spec.Cwd = filepath.Join(f.cwd, "selected")
			if err := os.Mkdir(spec.Cwd, 0o700); err != nil {
				t.Fatal(err)
			}
			real := f.m.tmux.bin
			if late {
				// Only the gate can notice.
				wrapper := filepath.Join(t.TempDir(), "tmux")
				script := fmt.Sprintf("#!/bin/sh\ncase \" $* \" in *\" new-session \"*) /bin/rmdir '%s' ;; esac\nexec '%s' \"$@\"\n", spec.Cwd, real)
				if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
				f.m.tmux.bin = wrapper
			}
			marker := filepath.Join(t.TempDir(), "ran")
			run, err := f.m.Start(context.Background(), spec, "", func(Run) (Command, error) {
				c := Command{Argv: []string{"/bin/sh", "-c", `pwd -P >"$0"; exec sleep 60`, marker}}
				if late {
					return c, nil
				}
				return c, os.Remove(spec.Cwd)
			})
			f.m.tmux.bin = real
			if late && err != nil || !late && (!errors.Is(err, ErrNoDirectory) || run.EndReason != SpawnFailed) {
				t.Fatalf("start = %+v, %v", run, err)
			}
			f.settle(run.ID, Ended)
			if got, err := os.ReadFile(marker); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("worker ran in %q, %v", got, err)
			}
			events := f.events(run.ID)
			if len(events) != 1 || !strings.Contains(string(events[0].Payload), "could not open the folder "+spec.Cwd+", so") {
				t.Fatalf("events = %+v", events)
			}
			if n := f.sessions(); n != 1 {
				t.Fatalf("%d sessions left", n)
			}
			f.start("card")
		})
	}
}

// The command gets its directory, environment and arguments verbatim, with no
// shell in between.
func TestSpawnPassesArgumentsVerbatim(t *testing.T) {
	f := newFixture(t)
	f.cwd = filepath.Join(f.cwd, "a #{pid} dir;")
	if err := os.Mkdir(f.cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out")
	path := "/first #{pid}:/usr/bin:/bin:/last;"
	args := []string{"-lead", "two\nlines", "$HOME `x` 'q' \"d\"", "semi;", ";", `\;`, "ünï #{pid}"}
	_, err := f.m.Start(context.Background(), f.spec("card"), "", func(Run) (Command, error) {
		script := `{ pwd -P; printf '[%s]' "$X" "$PATH" "$@"; } > "$0.tmp"; mv "$0.tmp" "$0"; sleep 60`
		return Command{Argv: append([]string{"/bin/sh", "-c", script, out}, args...), Env: []string{"X=v #{pid};", "PATH=" + path}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := filepath.EvalSymlinks(f.cwd)
	if err != nil {
		t.Fatal(err)
	}
	want := cwd + "\n[v #{pid};][" + path + "][" + strings.Join(args, "][") + "]"
	var got []byte
	for range 250 {
		if got, err = os.ReadFile(out); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if string(got) != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestEvents(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a, b := f.start("a"), f.start("b")
	add := func(id, key string, wantSeq int64, wantAdded bool) {
		t.Helper()
		ev, added, err := f.m.Append(ctx, id, key, "text", json.RawMessage(`{"k":"`+key+`"}`))
		if err != nil || ev.Seq != wantSeq || added != wantAdded {
			t.Fatalf("append %s = %+v, %v, %v", key, ev, added, err)
		}
	}
	add(a.ID, "x", 1, true)
	add(a.ID, "y", 2, true)
	add(a.ID, "x", 1, false)
	add(b.ID, "x", 1, true)
	if _, err := f.m.End(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	f.open()
	add(a.ID, "z", 3, true)

	seqs := func(p Page) string {
		t.Helper()
		events, err := f.m.Events(ctx, a.ID, p)
		if err != nil {
			t.Fatal(err)
		}
		var s []int64
		for _, ev := range events {
			s = append(s, ev.Seq)
		}
		return fmt.Sprint(s)
	}
	zero, one := int64(0), int64(1)
	for _, c := range []struct {
		page Page
		want string
	}{
		{Page{}, "[1 2 3]"}, {Page{Limit: 2}, "[2 3]"}, {Page{Before: 2}, "[1]"},
		{Page{After: &zero, Limit: 2}, "[1 2]"}, {Page{After: &one}, "[2 3]"},
	} {
		if got := seqs(c.page); got != c.want {
			t.Errorf("%+v = %s, want %s", c.page, got, c.want)
		}
	}
	if _, _, err := f.m.Append(ctx, "nope", "k", "text", json.RawMessage(`{}`)); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

// What a worker says as it fails to start is kept with the run.
func TestWorkerLeavesItsLastWords(t *testing.T) {
	for _, status := range []string{"0", "2"} {
		for _, ready := range []bool{false, true} {
			t.Run(fmt.Sprint("status=", status, " ready=", ready), func(t *testing.T) {
				f := newFixture(t)
				proceed := filepath.Join(t.TempDir(), "go")
				run, err := f.m.Start(context.Background(), f.spec("card"), "", func(Run) (Command, error) {
					return Command{Argv: []string{"/bin/sh", "-c", `while [ ! -e "$1" ]; do sleep 0.02; done; echo "bad config: line 3"; exit "$2"`, "sh", proceed, status}}, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				if ready {
					if err := f.m.MarkReady(context.Background(), run.ID); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(proceed, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				f.settle(run.ID, Ended)
				events := f.events(run.ID)
				if ready && len(events) != 0 {
					t.Fatalf("a run that was ready got %s", events[0].Payload)
				}
				if !ready && (len(events) != 1 || events[0].Kind != "notice" || !strings.HasSuffix(string(events[0].Payload), `bad config: line 3"}`)) {
					t.Fatalf("events = %+v", events)
				}
				if n := f.sessions(); n != 0 {
					t.Fatalf("%d sessions left", n)
				}
			})
		}
	}
}

func (f *fixture) events(id string) []Event {
	f.t.Helper()
	events, err := f.m.Events(context.Background(), id, Page{})
	if err != nil {
		f.t.Fatal(err)
	}
	return events
}

// A process respawned in a dead worker's pane after that was observed is not
// quoted as the worker, whether it is still running or has exited as well.
func TestLastWordsAreNotAReplacements(t *testing.T) {
	for name, then := range map[string]string{"running": "exec /bin/sleep 61", "dead": "exit 3"} {
		for _, recorded := range []bool{true, false} {
			t.Run(fmt.Sprint(name, " recorded=", recorded), func(t *testing.T) {
				f := newFixture(t)
				f.start("other") // keeps the server up
				c := Command{Argv: []string{"/bin/sh", "-c", "sleep 0.5; echo original; exit 2"}}
				var run Run
				var pane Pane
				if recorded {
					var err error
					if run, err = f.m.Start(context.Background(), f.spec("card"), "", func(Run) (Command, error) { return c, nil }); err != nil {
						t.Fatal(err)
					}
					pane = run.Pane
				} else {
					run, pane = f.launchUnrecorded("card", c)
				}
				dead := func() bool { return f.tmux("display-message", "-p", "-t", pane.PaneID, "#{pane_dead}") == "1" }
				f.eventually("dead pane", dead)
				real, dir := f.opts.Tmux, t.TempDir()
				wrapper, did := filepath.Join(dir, "tmux"), filepath.Join(dir, "did")
				// The first command after the listing is the capture.
				script := fmt.Sprintf(`#!/bin/sh
if [ "$6" != list-panes ] && [ ! -e '%[2]s' ]; then
	: >'%[2]s'
	'%[1]s' -S "$5" respawn-pane -k -t '%[3]s' 'echo replacement; %[4]s'
	sleep 0.5
fi
exec '%[1]s' "$@"
`, real, did, pane.PaneID, then)
				if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
				f.m.tmux.bin = wrapper
				f.settle(run.ID, Ended)
				if _, err := os.Stat(did); err != nil {
					t.Fatal("pane was not respawned: ", err)
				}
				for _, e := range f.events(run.ID) {
					if strings.Contains(string(e.Payload), "replacement") {
						t.Fatalf("got %s", e.Payload)
					}
				}
			})
		}
	}
}

// The pane of a fenced run's late worker, or of a second one, is not kept.
func TestGateThatGivesUpLeavesNoPane(t *testing.T) {
	f := newFixture(t)
	f.start("other") // keeps the server up
	run, _, err := f.m.store.reserve(context.Background(), f.spec("card"), "", f.m.socket, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.fence(run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.launch(context.Background(), run, command(sleeper), f.inode()); err != nil {
		t.Fatal(err)
	}
	f.eventually("the fenced pane to close", func() bool { return f.sessions() == 1 })

	second := f.start("second")
	f.eventually("claim", func() bool { _, ok, _ := f.m.claim(second.ID); return ok })
	f.tmux("respawn-pane", "-k", "-t", second.Pane.PaneID) // the gate again
	f.eventually("the second worker's pane to close", func() bool { return f.sessions() == 1 })
}

func TestMissingTmuxReservesNothing(t *testing.T) {
	m, err := Open(context.Background(), t.TempDir(), Options{Tmux: "no-such-tmux", SocketDir: filepath.Join(t.TempDir(), "sockets")})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	run, err := m.Start(context.Background(), Spec{CardID: "card", Cwd: t.TempDir(), Runtime: "fixture"}, "k", sleeper)
	if !errors.Is(err, ErrNoTmux) || run.ID != "" {
		t.Fatalf("got %+v, %v", run, err)
	}
	if _, err := m.ByKey(context.Background(), "card", "k"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

// An input that was refused before anything was written starts no turn, so the
// next one does not wait for the end of it.
func TestRefusedInputHoldsUpNothing(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	run, err := f.m.StartWithKickoff(ctx, f.spec("card"), "", Kickstart{Input: Input{Text: "a", Wire: "a"}}, sleeper)
	if err != nil {
		t.Fatal(err)
	}
	in, err := f.m.Input(ctx, run.ID, Kickoff)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []Delivery{Queued, Failed} {
		if ok, err := f.m.ClaimInput(ctx, run.ID, in.ID); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if over, err := f.m.TurnOver(ctx, run.ID); err != nil || over {
			t.Fatal("while sending:", over, err)
		}
		if err := f.m.SettleInput(ctx, run.ID, in.ID, state, "x"); err != nil {
			t.Fatal(err)
		}
		if over, err := f.m.TurnOver(ctx, run.ID); err != nil || !over {
			t.Fatal(state, over, err)
		}
	}
}

// The folder can be swapped after the last check, up to the moment the pane
// enters it: here, as tmux is about to be run.
func TestGateRefusesAReplacedDirectory(t *testing.T) {
	for name, replace := range map[string]string{"link": `/bin/ln -s "$other" "$dir"`, "directory": `/bin/mkdir "$dir"`} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			spec := f.spec("x-1")
			real, err := exec.LookPath(f.m.tmux.bin)
			if err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(t.TempDir(), "started")
			wrapper := filepath.Join(t.TempDir(), "tmux")
			script := "#!/bin/sh\ndir='" + spec.Cwd + "' other='" + t.TempDir() + "'\n" +
				`case " $* " in *" new-session "*) /bin/mv "$dir" "$dir.moved" && ` + replace + ` ;; esac` +
				"\nexec '" + real + "' \"$@\"\n"
			if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			f.m.tmux.bin = wrapper
			run, _ := f.m.Start(context.Background(), spec, "", func(Run) (Command, error) {
				return Command{Argv: []string{"/usr/bin/touch", marker}}, nil
			})
			f.settle(run.ID, Ended)
			if _, err := os.Stat(spec.Cwd + ".moved"); err != nil {
				t.Fatal("the folder was not swapped:", err)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatal("the runtime was started", err)
			}
		})
	}
}

// The tmux server outlives Lunar, so a restarted Lunar may have other places for
// tools and sessions than the server was started with.
func TestRestartRefreshesWorkerEnvironment(t *testing.T) {
	f := newFixture(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("CODEX_HOME", "/old codex")
	t.Setenv("XDG_DATA_HOME", "/old data")
	t.Setenv("CLAUDE_CONFIG_DIR", "/old claude")
	t.Setenv("LUNAR_TEST_OTHER", "old")
	first := f.start("first")

	t.Setenv("PATH", "/new tools;:/usr/bin:/bin")
	t.Setenv("CODEX_HOME", "/new codex")
	t.Setenv("CLAUDE_CONFIG_DIR", "/new claude")
	t.Setenv("LUNAR_TEST_OTHER", "new")
	os.Unsetenv("XDG_DATA_HOME") // restored by the Setenv above
	f.open()
	out := filepath.Join(f.root, "environment")
	run, err := f.m.Start(context.Background(), f.spec("second"), "", func(Run) (Command, error) {
		return Command{
			Argv: []string{"/bin/sh", "-c", `printf '%s\n' "$PATH" "$CODEX_HOME" "$CLAUDE_CONFIG_DIR" "${XDG_DATA_HOME-unset}" "$LUNAR_TEST_OTHER" >"$0.new" && mv "$0.new" "$0"; exec sleep 60`, out},
			// What an adapter sets is still the last word.
			Env: []string{"CLAUDE_CONFIG_DIR=/adapter"},
		}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if run.Pane.ServerPID != first.Pane.ServerPID {
		t.Fatal("the tmux server was not reused")
	}
	var got []byte
	for deadline := time.Now().Add(5 * time.Second); got == nil && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		got, _ = os.ReadFile(out)
	}
	if want := "/new tools;:/usr/bin:/bin\n/new codex\n/adapter\nunset\nold\n"; string(got) != want {
		t.Errorf("worker environment:\n%swant:\n%s", got, want)
	}
}
