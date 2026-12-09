package tmuxtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func needTmux(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux is not installed")
	}
	return bin
}

// start starts a server at socket with one pane running argv, and returns the
// server's PID.
func start(t *testing.T, socket string, argv ...string) int {
	t.Helper()
	bin := needTmux(t)
	ctx := context.Background()
	out, err := tmux(ctx, bin, socket, append([]string{"new-session", "-d", "-P", "-F", "#{pid}", "--"}, argv...)...)
	if err != nil {
		t.Fatalf("start tmux server: %v: %s", err, out)
	}
	pid, err := strconv.Atoi(out)
	if err != nil {
		t.Fatalf("server pid %q: %v", out, err)
	}
	return pid
}

// alive tells whether pid is running, without regard to any socket file.
func alive(pid int) bool { return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

// exited waits for pid to end; a server ends some moments after kill-server
// returns.
func exited(pid int) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if !alive(pid) {
			return true
		}
	}
	return false
}

// unrelated starts a server and pane in a directory that is not a fixture's,
// with mention, such as a fixture's socket, as inert arguments of its pane's
// command, and checks when the test ends that both are still usable before
// ending them.
func unrelated(t *testing.T, mention ...string) {
	t.Helper()
	bin := needTmux(t)
	dir, err := os.MkdirTemp("/tmp", "lu")
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "other")
	pid := start(t, socket, append([]string{"/bin/sh", "-c", "exec /bin/sleep 60"}, mention...)...)
	t.Cleanup(func() {
		defer os.RemoveAll(dir)
		defer tmux(context.Background(), bin, socket, "kill-server")
		if !alive(pid) {
			t.Errorf("unrelated server %d was ended", pid)
			return
		}
		out, err := tmux(context.Background(), bin, socket, "list-panes", "-a", "-F", "#{pane_dead}")
		if err != nil || out != "0" {
			t.Errorf("unrelated server: %q, %v; want its live pane", out, err)
		}
		if out, err := tmux(context.Background(), bin, socket, "new-window", "-d", "--", "/bin/sleep", "60"); err != nil {
			t.Errorf("unrelated server refused a new pane: %v: %s", err, out)
		}
	})
}

// suspend stops pid with SIGSTOP, so that it answers nothing, and makes sure
// it is gone when the test of t ends, which should outlast the teardown under
// test.
func suspend(t *testing.T, pid int) {
	t.Helper()
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
}

// A pane left alive at teardown is ended with its server, before the socket
// directory goes, and a server that is not the fixture's is left alone.
func TestDirStopsServerBeforeRemovingSocket(t *testing.T) {
	needTmux(t)
	var pid int
	var dir string
	removedAlive := true
	defer func(was func(string) error) { removeAll = was }(removeAll)
	removeAll = func(path string) error {
		if path == dir {
			removedAlive = alive(pid)
		}
		return os.RemoveAll(path)
	}
	// The fixture's cleanups run as testing runs them; the unrelated server's
	// check runs when this test ends, after them.
	ft := &fakeT{TB: t}
	dir = Dir(ft, "lt")
	unrelated(t, filepath.Join(dir, "s"), dir+"/")
	pid = start(t, filepath.Join(dir, "s"), "/bin/sh", "-c", "trap '' HUP TERM; exec /bin/sleep 60")
	if !alive(pid) {
		t.Fatal("server is not running")
	}
	ft.fail()
	if len(ft.errors) > 0 {
		t.Errorf("teardown reported %q", ft.errors)
	}
	if !exited(pid) {
		t.Errorf("fixture server %d survived teardown", pid)
	}
	if removedAlive {
		t.Error("socket directory removed while its server was running")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("socket directory left: %v", err)
	}
}

// A server whose socket file was removed is still found and ended.
func TestStopEndsServerWithoutSocket(t *testing.T) {
	needTmux(t)
	dir := Dir(t, "lt")
	socket := filepath.Join(dir, "s")
	unrelated(t, socket)
	pid := start(t, socket, "/bin/sleep", "60")
	if err := os.Remove(socket); err != nil {
		t.Fatal(err)
	}
	if err := Stop(dir); err != nil {
		t.Fatal(err)
	}
	if !exited(pid) {
		t.Errorf("server %d survived", pid)
	}
}

// A server that is gone, or that never started, is a successful teardown, as
// is a pane whose worker has exited.
func TestStopAfterExit(t *testing.T) {
	bin := needTmux(t)
	for name, prepare := range map[string]func(t *testing.T, socket string) int{
		"no server": func(*testing.T, string) int { return 0 },
		"server exited": func(t *testing.T, socket string) int {
			pid := start(t, socket, "/bin/sleep", "60")
			tmux(context.Background(), bin, socket, "kill-server")
			if !exited(pid) {
				t.Fatal("server did not exit")
			}
			return pid
		},
		"worker exited": func(t *testing.T, socket string) int {
			pid := start(t, socket, "/bin/sh", "-c", "read x; exit 3")
			tmux(context.Background(), bin, socket, "set-option", "-g", "remain-on-exit", "on")
			tmux(context.Background(), bin, socket, "send-keys", "Enter")
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				if out, _ := tmux(context.Background(), bin, socket, "list-panes", "-a", "-F", "#{pane_dead}"); out == "1" {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("worker did not exit")
				}
			}
			return pid
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := Dir(t, "lt")
			pid := prepare(t, filepath.Join(dir, "s"))
			if err := Stop(dir); err != nil {
				t.Fatal(err)
			}
			if pid != 0 && !exited(pid) {
				t.Errorf("server %d survived", pid)
			}
		})
	}
	if err := Stop(filepath.Join(t.TempDir(), "missing")); err != nil {
		t.Errorf("missing directory: %v", err)
	}
}

// Teardown needs nothing of the test's context, which is canceled before
// cleanups run, and runs however the test ends.
func TestDirAfterCancelOrFailure(t *testing.T) {
	needTmux(t)
	unrelated(t)
	var pids []int
	t.Run("canceled", func(t *testing.T) {
		dir := Dir(t, "lt")
		ctx := t.Context()
		t.Cleanup(func() {
			if ctx.Err() == nil {
				t.Error("test context not canceled before cleanup")
			}
		})
		pids = append(pids, start(t, filepath.Join(dir, "s"), "/bin/sleep", "60"))
	})
	// A fixture that fails part way: the cleanups run as testing runs them.
	ft := &fakeT{TB: t}
	dir := Dir(ft, "lt")
	pids = append(pids, start(t, filepath.Join(dir, "s"), "/bin/sleep", "60"))
	ft.fail()
	if len(ft.errors) > 0 {
		t.Errorf("teardown reported %q", ft.errors)
	}
	for _, pid := range pids {
		if !exited(pid) {
			t.Errorf("server %d survived", pid)
		}
	}
}

// fakeT records cleanups and errors so that a failure can be staged without
// failing the test that stages it.
type fakeT struct {
	testing.TB
	cleanups []func()
	errors   []string
}

func (f *fakeT) Helper()           {}
func (f *fakeT) Cleanup(fn func()) { f.cleanups = append(f.cleanups, fn) }
func (f *fakeT) Errorf(format string, a ...any) {
	f.errors = append(f.errors, fmt.Sprintf(format, a...))
}

func (f *fakeT) fail() {
	for i := len(f.cleanups) - 1; i >= 0; i-- {
		f.cleanups[i]()
	}
}

// Servers names only the processes of the directory asked about.
func TestServersScoped(t *testing.T) {
	needTmux(t)
	a, b := Dir(t, "lt"), Dir(t, "lt")
	pa := start(t, filepath.Join(a, "s"), "/bin/sleep", "60")
	start(t, filepath.Join(b, "s"), "/bin/sleep", "60")
	got, err := Servers(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].PID != pa || !strings.Contains(got[0].Command, a+"/") {
		t.Errorf("servers of %s = %+v, want only %d", a, got, pa)
	}
}

// A server that answers nothing, as one suspended does, is still ended within
// the bound, by SIGKILL, before its directory goes.
func TestDirEndsSuspendedServer(t *testing.T) {
	needTmux(t)
	defer func(was time.Duration) { timeout = was }(timeout)
	timeout = 6 * time.Second
	var pid int
	var dir string
	removedAlive := true
	defer func(was func(string) error) { removeAll = was }(removeAll)
	removeAll = func(path string) error {
		if path == dir {
			removedAlive = alive(pid)
		}
		return os.RemoveAll(path)
	}
	ft := &fakeT{TB: t}
	dir = Dir(ft, "lt")
	unrelated(t, filepath.Join(dir, "s"))
	pid = start(t, filepath.Join(dir, "s"), "/bin/sleep", "60")
	suspend(t, pid)
	began := time.Now()
	ft.fail()
	if len(ft.errors) > 0 {
		t.Errorf("teardown reported %q", ft.errors)
	}
	if took := time.Since(began); took > timeout+3*time.Second {
		t.Errorf("teardown took %v, bound %v", took, timeout)
	}
	if alive(pid) {
		t.Errorf("suspended server %d survived teardown", pid)
	}
	if removedAlive {
		t.Error("socket directory removed while its server was running")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("socket directory left: %v", err)
	}
}

// A server that cannot be seen to end keeps its socket directory, and the
// teardown says which process is left and how to end it.
func TestDirKeepsDirectoryOfSurvivor(t *testing.T) {
	needTmux(t)
	defer func(was time.Duration) { timeout = was }(timeout)
	timeout = 2 * time.Second
	defer func(was func(int, syscall.Signal) error) { signal = was }(signal)
	signal = func(int, syscall.Signal) error { return nil } // signals go nowhere
	ft := &fakeT{TB: t}
	dir := Dir(ft, "lt")
	t.Cleanup(func() { os.RemoveAll(dir) })
	pid := start(t, filepath.Join(dir, "s"), "/bin/sleep", "60")
	suspend(t, pid)
	began := time.Now()
	ft.fail()
	if took := time.Since(began); took > timeout+3*time.Second {
		t.Errorf("teardown took %v, bound %v", took, timeout)
	}
	if !alive(pid) {
		t.Fatal("server ended; the survivor was not staged")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("socket directory of a running server removed: %v", err)
	}
	all := strings.Join(ft.errors, "\n")
	for _, want := range []string{"pid " + strconv.Itoa(pid), "kill -9", "kept socket directory " + dir} {
		if !strings.Contains(all, want) {
			t.Errorf("teardown errors %q lack %q", all, want)
		}
	}
}

// Only tmux's own -S option names a process's socket, not a path in the
// command it runs.
func TestSocketOf(t *testing.T) {
	for _, c := range []struct {
		args   string
		socket string
		ok     bool
	}{
		{"tmux -u -f /dev/null -S /tmp/a/s new-session -d", "/tmp/a/s", true},
		{"/opt/bin/tmux -S/tmp/a/s kill-server", "/tmp/a/s", true},
		{"tmux -uS /tmp/a/s attach", "/tmp/a/s", true},
		{"tmux -S /tmp/a/s -S /tmp/b/s ls", "/tmp/b/s", true},
		{"tmux -f /tmp/a/conf -L x ls", "", false},
		{"tmux -S /tmp/b/s new-session -d -- sh -c true -S /tmp/a/s", "/tmp/b/s", true},
		{"tmux new-session -d sh -S /tmp/a/s", "", false},
		{"tmux -- -S /tmp/a/s", "", false},
		{"tmux: server (/tmp/a/s)", "/tmp/a/s", true},
		{"sh -c tmux -S /tmp/a/s", "", false},
		{"sleep 60 /tmp/a/s", "", false},
		{"tmux -S", "", false},
	} {
		socket, ok := socketOf(strings.Fields(c.args))
		if socket != c.socket || ok != c.ok {
			t.Errorf("socketOf(%q) = %q, %v; want %q, %v", c.args, socket, ok, c.socket, c.ok)
		}
	}
}
