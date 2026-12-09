package tmuxtest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

// panes gives the PIDs of the workers in the panes of the server at socket,
// and makes sure they are gone when the test of t ends, whatever the teardown
// under test did.
func panes(t *testing.T, socket string) []int {
	t.Helper()
	out, err := tmux(context.Background(), needTmux(t), socket, "list-panes", "-a", "-F", "#{pane_pid}")
	if err != nil {
		t.Fatalf("list panes: %v: %s", err, out)
	}
	var pids []int
	for _, f := range strings.Fields(out) {
		pid, err := strconv.Atoi(f)
		if err != nil {
			t.Fatalf("pane pid %q: %v", f, err)
		}
		pids = append(pids, pid)
	}
	if len(pids) == 0 {
		t.Fatal("the server has no panes")
	}
	t.Cleanup(func() {
		for _, pid := range pids {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return pids
}

// panesExited reports, as errors of t, any of the pane workers pids that
// outlive their server's teardown and would keep its PTY.
func panesExited(t *testing.T, pids []int) {
	t.Helper()
	for _, pid := range pids {
		if !exited(pid) {
			t.Errorf("pane worker %d survived teardown", pid)
		}
	}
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
	dir, err := os.MkdirTemp("/tmp", "lu")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	unrelatedAt(t, filepath.Join(dir, "other"), nil, mention...)
}

// unrelatedAt is unrelated with the server at socket, started with the tmux
// options opts as well, and its pane's command naming mention.
func unrelatedAt(t *testing.T, socket string, opts []string, mention ...string) {
	t.Helper()
	bin := needTmux(t)
	args := append(append([]string{"-f", "/dev/null", "-S", socket}, opts...), "new-session", "-d", "-P", "-F", "#{pid}", "--", "/bin/sh", "-c", "exec /bin/sleep 60")
	cmd := exec.Command(bin, append(args, mention...)...)
	cmd.Env = os.Environ()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("start unrelated tmux server: %v: %s", err, out)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("server pid %q: %v", out, err)
	}
	t.Cleanup(func() {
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
	pid = start(t, filepath.Join(dir, "s"), "/bin/sleep", "60")
	workers := panes(t, filepath.Join(dir, "s"))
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
	panesExited(t, workers)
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
// command it runs or in the value of another option, and only for tmux.
func TestSocketOf(t *testing.T) {
	for _, c := range []struct {
		exe    string
		argv   []string
		socket string
		ok     bool
	}{
		{"/usr/bin/tmux", []string{"tmux", "-u", "-f", "/dev/null", "-S", "/tmp/a/s", "new-session", "-d"}, "/tmp/a/s", true},
		{"/opt/bin/tmux", []string{"/opt/bin/tmux", "-S/tmp/a/s", "kill-server"}, "/tmp/a/s", true},
		{"/usr/bin/tmux", []string{"tmux", "-uS", "/tmp/a/s", "attach"}, "/tmp/a/s", true},
		{"/usr/bin/tmux", []string{"tmux", "-S", "/tmp/a/s", "-S", "/tmp/b/s", "ls"}, "/tmp/b/s", true},
		{"/usr/bin/tmux", []string{"tmux", "-f", "/tmp/a/conf", "-L", "x", "ls"}, "", false},
		{"/usr/bin/tmux", []string{"tmux", "-S", "/tmp/b/s", "new-session", "-d", "--", "sh", "-c", "true", "-S", "/tmp/a/s"}, "/tmp/b/s", true},
		{"/usr/bin/tmux", []string{"tmux", "-S", "/tmp/b/s", "-T", "RGB -S /tmp/a/s", "new-session"}, "/tmp/b/s", true},
		{"/usr/bin/tmux", []string{"tmux", "-S", "/tmp/a/s other", "new-session"}, "/tmp/a/s other", true},
		{"/usr/bin/tmux", []string{"tmux", "new-session", "-d", "sh", "-S", "/tmp/a/s"}, "", false},
		{"/usr/bin/tmux", []string{"tmux", "--", "-S", "/tmp/a/s"}, "", false},
		{"/usr/bin/tmux", []string{"tmux: server (/tmp/a/s)"}, "/tmp/a/s", true},
		{"/bin/sh", []string{"tmux: server (/tmp/a/s)"}, "", false},
		{"/bin/sh", []string{"tmux", "-S", "/tmp/a/s"}, "", false},
		{"/bin/sh", []string{"sh", "-c", "tmux -S /tmp/a/s"}, "", false},
		{"/bin/sleep", []string{"sleep", "60", "/tmp/a/s"}, "", false},
		{"/usr/bin/tmux", []string{"tmux", "-S"}, "", false},
	} {
		socket, ok := socketOf(c.exe, c.argv)
		if socket != c.socket || ok != c.ok {
			t.Errorf("socketOf(%q, %q) = %q, %v; want %q, %v", c.exe, c.argv, socket, ok, c.socket, c.ok)
		}
	}
}

// The executable and arguments of a process are read whole, spaces and all.
func TestProcArgs(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "60", "a b", "", "-S /tmp/x")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer cmd.Process.Kill()
	exe, argv, err := procArgs(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(exe) != "sleep" {
		t.Errorf("executable %q, want sleep", exe)
	}
	if want := []string{"/bin/sleep", "60", "a b", "", "-S /tmp/x"}; !slices.Equal(argv, want) {
		t.Errorf("arguments %q, want %q", argv, want)
	}
}

// A server outside the directory is not the directory's when ps, joining its
// arguments with spaces, would show it so: here the value of -T reads as a
// second -S at the directory's socket.
func TestStopIgnoresOptionValueNamingDir(t *testing.T) {
	needTmux(t)
	dir := Dir(t, "lt")
	other, err := os.MkdirTemp("/tmp", "lu")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(other) })
	unrelatedAt(t, filepath.Join(other, "o"), []string{"-T", "RGB -S " + filepath.Join(dir, "s")}, filepath.Join(dir, "s"))
	if got, err := Servers(context.Background(), dir); err != nil || len(got) != 0 {
		t.Errorf("servers of %s = %+v, %v; want none", dir, got, err)
	}
	pid := start(t, filepath.Join(dir, "s"), "/bin/sleep", "60")
	if err := Stop(dir); err != nil {
		t.Fatal(err)
	}
	if !exited(pid) {
		t.Errorf("fixture server %d survived", pid)
	}
}

// StopSocket ends the server at exactly its socket in a shared directory: not
// one at a socket whose name begins with it and goes on after a space, which
// ps would show as the same.
func TestStopSocketScoped(t *testing.T) {
	needTmux(t)
	shared, err := os.MkdirTemp("/tmp", "lu")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(shared) })
	socket := filepath.Join(shared, "h")
	unrelatedAt(t, socket+" other", nil, socket)
	if err := StopSocket(socket); err != nil {
		t.Fatalf("no server at the socket: %v", err)
	}
	pid := start(t, socket, "/bin/sleep", "60")
	workers := panes(t, socket)
	if err := StopSocket(socket); err != nil {
		t.Fatal(err)
	}
	if !exited(pid) {
		t.Errorf("server %d survived", pid)
	}
	panesExited(t, workers)
}

// symlinkOut makes in dir a symbolic link, alias, to a new directory nested in
// a directory outside it, and gives that outside directory: there dir/alias/..
// leads, though it reads, cleaned, as dir.
func symlinkOut(t *testing.T, dir string) string {
	t.Helper()
	foreign, err := os.MkdirTemp("/tmp", "lu")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(foreign) })
	if err := os.Mkdir(filepath.Join(foreign, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(foreign, "nested"), filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	return foreign
}

// A server whose -S, cleaned, would be in the directory, but which the
// filesystem resolves through a symbolic link to a socket outside it, is not
// the directory's.
func TestStopIgnoresSocketThroughSymlink(t *testing.T) {
	needTmux(t)
	dir := Dir(t, "lt")
	foreign := symlinkOut(t, dir)
	unrelatedAt(t, filepath.Join(dir, "alias")+"/../s", nil)
	if _, err := os.Lstat(filepath.Join(foreign, "s")); err != nil {
		t.Fatalf("the unrelated server's socket is not outside the directory: %v", err)
	}
	if got, err := Servers(context.Background(), dir); err != nil || len(got) != 0 {
		t.Errorf("servers of %s = %+v, %v; want none", dir, got, err)
	}
	pid := start(t, filepath.Join(dir, "s"), "/bin/sleep", "60")
	if err := Stop(dir); err != nil {
		t.Fatal(err)
	}
	if !exited(pid) {
		t.Errorf("fixture server %d survived", pid)
	}
}

// StopSocket owns its socket as spelled, not a path that cleans to it through
// a symbolic link; the -T value puts the socket on the unrelated server's
// command line, so that ps offers it as a candidate.
func TestStopSocketIgnoresSocketThroughSymlink(t *testing.T) {
	needTmux(t)
	shared, err := os.MkdirTemp("/tmp", "lu")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(shared) })
	socket := filepath.Join(shared, "h")
	symlinkOut(t, shared)
	unrelatedAt(t, filepath.Join(shared, "alias")+"/../h", []string{"-T", "RGB -S " + socket}, socket)
	if err := StopSocket(socket); err != nil {
		t.Fatalf("no server at the socket: %v", err)
	}
	pid := start(t, socket, "/bin/sleep", "60")
	if err := StopSocket(socket); err != nil {
		t.Fatal(err)
	}
	if !exited(pid) {
		t.Errorf("server %d survived", pid)
	}
}

// A socket is the directory's only as a direct entry of it, spelled as such,
// whatever is at that name now: a removed one, or one replaced by a symbolic
// link, still is.
func TestInDirOwns(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink("/tmp", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	o := inDir(dir)
	for s, want := range map[string]bool{
		dir + "/s":         true,
		dir + "/gone":      true,
		dir + "/link":      true,
		dir + "/link/../s": false,
		dir + "/./s":       false,
		dir + "//s":        false,
		dir + "/x/s":       false,
		dir + "/..":        false,
		dir + "/":          false,
		dir:                false,
		dir + "x/s":        false,
		"/elsewhere/s":     false,
	} {
		if got := o.owns(s); got != want {
			t.Errorf("owns(%q) = %v, want %v", s, got, want)
		}
	}
	a := atSocket(dir + "/s")
	if !a.owns(dir+"/s") || a.owns(dir+"/link/../s") || a.owns(dir+"/./s") {
		t.Error("atSocket owns other than its socket as spelled")
	}
}

// A server whose socket was replaced by a symbolic link, here to an unrelated
// server's socket, is still the directory's and ends before the directory goes;
// the unrelated server, whose arguments name its own socket, is left alone.
func TestDirEndsServerWhoseSocketIsNowSymlink(t *testing.T) {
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
	foreign, err := os.MkdirTemp("/tmp", "lu")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(foreign) })
	ft := &fakeT{TB: t}
	dir = Dir(ft, "lt")
	socket := filepath.Join(dir, "s")
	unrelatedAt(t, filepath.Join(foreign, "sock"), nil, socket)
	pid = start(t, socket, "/bin/sleep", "60")
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	workers := panes(t, socket)
	if err := os.Remove(socket); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(foreign, "sock"), socket); err != nil {
		t.Fatal(err)
	}
	ft.fail()
	if len(ft.errors) > 0 {
		t.Errorf("teardown reported %q", ft.errors)
	}
	if !exited(pid) {
		t.Errorf("fixture server %d survived teardown", pid)
	}
	panesExited(t, workers)
	if removedAlive {
		t.Error("socket directory removed while its server was running")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("socket directory left: %v", err)
	}
}

// tmux runs tmux against the server at socket, without the user's
// configuration or any tmux the test itself runs in.
func tmux(ctx context.Context, bin, socket string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, append([]string{"-f", "/dev/null", "-S", socket}, args...)...)
	cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool {
		return strings.HasPrefix(v, "TMUX=") || strings.HasPrefix(v, "TMUX_PANE=")
	})
	cmd.WaitDelay = time.Second
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

// hardLink starts an unrelated server at <foreign>/sock, in a new directory
// outside dir, with the tmux options opts, and gives dir a hard link to its
// socket at name: a path in dir that leads to a server that is not dir's.
func hardLink(t *testing.T, dir, name string, opts ...string) {
	t.Helper()
	foreign, err := os.MkdirTemp("/tmp", "lu")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(foreign) })
	unrelatedAt(t, filepath.Join(foreign, "sock"), opts, filepath.Join(dir, name))
	if err := os.Link(filepath.Join(foreign, "sock"), filepath.Join(dir, name)); err != nil {
		t.Skipf("cannot hard-link a socket here: %v", err)
	}
}

// A hard link in the directory to the socket of a server outside it does not
// make that server the directory's: teardown never reaches a server through a
// path in the directory.
func TestStopIgnoresHardLinkToForeignSocket(t *testing.T) {
	needTmux(t)
	dir := Dir(t, "lt")
	hardLink(t, dir, "alias")
	pid := start(t, filepath.Join(dir, "s"), "/bin/sleep", "60")
	if err := Stop(dir); err != nil {
		t.Fatal(err)
	}
	if !exited(pid) {
		t.Errorf("fixture server %d survived", pid)
	}
}

// StopSocket does not reach a server through its socket path either: here the
// path is a hard link to the socket of an unrelated server, whose -T value puts
// the socket on its command line, so that ps offers it as a candidate.
func TestStopSocketIgnoresHardLinkToForeignSocket(t *testing.T) {
	needTmux(t)
	shared, err := os.MkdirTemp("/tmp", "lu")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(shared) })
	socket := filepath.Join(shared, "h")
	hardLink(t, shared, "h", "-T", "RGB -S "+socket)
	if err := StopSocket(socket); err != nil {
		t.Fatalf("no server of the socket: %v", err)
	}
	os.Remove(socket)
	pid := start(t, socket, "/bin/sleep", "60")
	if err := StopSocket(socket); err != nil {
		t.Fatal(err)
	}
	if !exited(pid) {
		t.Errorf("server %d survived", pid)
	}
}

// On a case-insensitive volume, a server at another spelling of the socket's
// name in the same directory is reached by the socket's path, but is not the
// socket's: StopSocket leaves it alone.
func TestStopSocketIgnoresOtherSpelling(t *testing.T) {
	needTmux(t)
	shared, err := os.MkdirTemp("/tmp", "lu")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(shared) })
	if err := os.WriteFile(filepath.Join(shared, "probe"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(shared, "PROBE")); err != nil {
		t.Skip("the volume of /tmp is case-sensitive")
	}
	socket := filepath.Join(shared, "h")
	unrelatedAt(t, filepath.Join(shared, "H"), []string{"-T", "RGB -S " + socket}, socket)
	if info, err := os.Lstat(socket); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("the socket's path does not lead to the other server's socket: %v", err)
	}
	if err := StopSocket(socket); err != nil {
		t.Fatalf("no server of the socket: %v", err)
	}
}
