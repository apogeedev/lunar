package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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

	"github.com/apogeedev/lunar/internal/relay"
	"github.com/apogeedev/lunar/internal/relayfixture"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/tmuxtest"
	"golang.org/x/sys/unix"
)

// TestMain lets the test binary be lunar-relay: with LUNAR_RELAY_TEST_MAIN set
// it runs the command line it was given, so attach spawns this binary as the
// supervisor exactly as the real one spawns itself. Each test gives the
// processes a disposable home directory, which holds all their state.
//
// With LUNAR_RELAY_TEST_AGENTS set as well, that relay runs the scripted runtime,
// whose agents are this binary too.
func TestMain(m *testing.M) {
	relayfixture.RunIfAgent()
	switch os.Getenv("LUNAR_RELAY_TEST_AGENTS") {
	case "1":
		adapters = relayfixture.Adapters
	case "forwarding":
		adapters = forwardingTestAdapters
	}
	if os.Getenv("LUNAR_RELAY_TEST_MAIN") == "1" {
		main()
	}
	os.Exit(m.Run())
}

var (
	profileP = remote.Identity{Installation: "i0123456789abcdef0123456789abcdef", Machine: "m00000000000000000000000000000001"}
	profileQ = remote.Identity{Installation: "ifedcba9876543210fedcba9876543210", Machine: "m00000000000000000000000000000001"}
)

func tempHome(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "lrc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// relayOf is the layout the relay of id uses under home, and registers the
// teardown of its supervisor and tmux server.
func relayOf(t *testing.T, id remote.Identity, home string) relay.Layout {
	t.Helper()
	l, err := relay.NewLayout(id, home, tmpDir, os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stopSupervisor(t, l)
		if err := tmuxtest.StopSocket(l.TmuxSocket); err != nil {
			t.Error(err)
		}
	})
	return l
}

// attached is one "lunar-relay attach" process, as SSH would run it.
type attached struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr *bytes.Buffer
}

func (a *attached) Read(p []byte) (int, error)  { return a.stdout.Read(p) }
func (a *attached) Write(p []byte) (int, error) { return a.stdin.Write(p) }
func (a *attached) Close() error                { return a.stdin.Close() }

// Supervisors a test starts stay a minute idle, unless the test watches idle
// exits.

const (
	longIdle  = time.Minute
	shortIdle = time.Second
)

func attach1(t *testing.T, home string, id remote.Identity, hint string, idle time.Duration, env ...string) *attached {
	t.Helper()
	args := []string{"attach", "--installation", id.Installation, "--machine", id.Machine, "--idle", idle.String()}
	if hint != "" {
		args = append(args, "--hint", hint)
	}
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(append(os.Environ(), "LUNAR_RELAY_TEST_MAIN=1", "HOME="+home, "SSH_AUTH_SOCK="), env...)
	a := &attached{cmd: cmd, stderr: &bytes.Buffer{}}
	var err error
	if a.stdin, err = cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if a.stdout, err = cmd.StdoutPipe(); err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = a.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	return a
}

// dial opens a controller connection through an attach process.
func dial(t *testing.T, a *attached, id remote.Identity) (*remote.Conn, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return remote.Dial(ctx, a, remote.Config{Identity: id, Software: "lunar-test"})
}

func status(t *testing.T, c *remote.Conn) remote.Status {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, err := c.Call(ctx, remote.Call{Op: remote.OpStatus})
	if err != nil {
		t.Fatal(err)
	}
	var s remote.Status
	if err := json.Unmarshal(r.Result, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// attachStatus attaches, asks the relay's status and detaches.
func attachStatus(t *testing.T, home string, id remote.Identity, hint string, idle time.Duration) remote.Status {
	t.Helper()
	a := attach1(t, home, id, hint, idle)
	c, err := dial(t, a, id)
	if err != nil {
		t.Fatalf("dial: %v (attach: %s)", err, a.stderr)
	}
	s := status(t, c)
	c.Close()
	waitExit(t, a, 0)
	return s
}

func waitExit(t *testing.T, a *attached, want int) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- a.cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("attach did not exit")
	}
	if got := a.cmd.ProcessState.ExitCode(); got != want {
		t.Fatalf("attach exited %d, want %d; stderr: %s", got, want, a.stderr)
	}
}

// lockHeld reports whether a supervisor holds l's lock, which is how a live
// supervisor is told from a dead one, zombie or not.
func lockHeld(t *testing.T, l relay.Layout) bool {
	t.Helper()
	if fi, err := os.Lstat(l.Lock); err == nil && !fi.Mode().IsRegular() {
		return false // a test put something else there; nothing can hold it
	}
	f, err := os.Open(l.Lock)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return true
	}
	unix.Flock(int(f.Fd()), unix.LOCK_UN)
	return false
}

func supervisorPID(t *testing.T, l relay.Layout) int {
	t.Helper()
	data, err := os.ReadFile(l.Lock)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("lock records %q", data)
	}
	return pid
}

func waitFor(t *testing.T, what string, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func stopSupervisor(t *testing.T, l relay.Layout) {
	if !lockHeld(t, l) {
		return
	}
	pid := supervisorPID(t, l)
	syscall.Kill(pid, syscall.SIGTERM)
	deadline := time.Now().Add(5 * time.Second)
	for lockHeld(t, l) {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func tmuxCmd(t *testing.T, sock string, args ...string) error {
	t.Helper()
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	return exec.Command(tmux, append([]string{"-S", sock, "-f", "/dev/null"}, args...)...).Run()
}

// TestDetachReattachAndRecovery attaches, detaches and attaches again to the
// same supervisor, including after the attach process is killed as when an
// SSH connection drops, then kills the supervisor and checks that the next
// attach replaces it and its stale socket.
func TestDetachReattachAndRecovery(t *testing.T) {
	home := tempHome(t)
	l := relayOf(t, profileP, home)

	first := attachStatus(t, home, profileP, "work-laptop", longIdle)
	if first.Software != "lunar-relay/dev" || len(first.Runs) != 0 {
		t.Fatalf("status %+v", first)
	}
	if !lockHeld(t, l) {
		t.Fatal("supervisor ended with its attach")
	}
	pid := supervisorPID(t, l)
	if args, err := exec.Command("ps", "-o", "args=", "-p", strconv.Itoa(pid)).Output(); err != nil ||
		!strings.Contains(string(args), "lunar-relay: work-laptop-"+l.Key+" serve") {
		t.Errorf("supervisor shows as %q (%v)", args, err)
	}
	for _, p := range []string{l.Root, l.Dir, l.TmuxDir} {
		if fi, err := os.Lstat(p); err != nil || fi.Mode() != fs.ModeDir|0o700 {
			t.Errorf("%s: %v %v", p, fi.Mode(), err)
		}
	}
	if fi, err := os.Lstat(l.Socket); err != nil || fi.Mode() != fs.ModeSocket|0o600 {
		t.Errorf("socket: %v", err)
	}

	// Reattach to the same supervisor.
	if again := attachStatus(t, home, profileP, "work-laptop", longIdle); again.Instance != first.Instance {
		t.Fatalf("reattach reached instance %s, want %s", again.Instance, first.Instance)
	}

	// The SSH connection drops: the attach process dies mid-connection.
	a := attach1(t, home, profileP, "", longIdle)
	c, err := dial(t, a, profileP)
	if err != nil {
		t.Fatal(err)
	}
	if s := status(t, c); s.Instance != first.Instance {
		t.Fatalf("instance %s", s.Instance)
	}
	a.cmd.Process.Kill()
	a.cmd.Wait()
	<-c.Done()
	if again := attachStatus(t, home, profileP, "", longIdle); again.Instance != first.Instance {
		t.Fatalf("after a dropped attach, instance %s, want %s", again.Instance, first.Instance)
	}
	if got := supervisorPID(t, l); got != pid {
		t.Fatalf("supervisor pid %d, want %d", got, pid)
	}

	// The supervisor dies without cleaning up.
	syscall.Kill(pid, syscall.SIGKILL)
	waitFor(t, "lock released", 10*time.Second, func() bool { return !lockHeld(t, l) })
	if _, err := os.Lstat(l.Socket); err != nil {
		t.Fatalf("expected a stale socket: %v", err)
	}
	next := attachStatus(t, home, profileP, "", longIdle)
	if next.Instance == first.Instance {
		t.Fatal("dead supervisor's instance reused")
	}
	if supervisorPID(t, l) == pid {
		t.Fatal("dead supervisor's pid recorded")
	}
}

// TestTwoProfilesConcurrently starts two profiles' relays on one machine at
// once, each by several attaches racing, and checks they share nothing: not
// the supervisor, the state, the sockets or the tmux namespace. It then
// checks idle exit: a relay with a live tmux session stays, one without exits,
// and stopping a supervisor leaves its tmux session running.
func TestTwoProfilesConcurrently(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	home := tempHome(t)
	lp := relayOf(t, profileP, home)
	lq := relayOf(t, profileQ, home)
	if lp.Dir == lq.Dir || lp.Socket == lq.Socket || lp.TmuxSocket == lq.TmuxSocket || lp.TmuxDir == lq.TmuxDir {
		t.Fatalf("layouts overlap: %+v %+v", lp, lq)
	}

	const each = 4
	type result struct {
		id   remote.Identity
		inst string
		err  error
	}
	results := make(chan result, 2*each)
	var wg sync.WaitGroup
	var conns sync.Map
	for i := range 2 * each {
		id, hint := profileP, "work"
		if i%2 == 1 {
			id, hint = profileQ, "personal"
		}
		a := attach1(t, home, id, hint, shortIdle)
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := dial(t, a, id)
			if err != nil {
				results <- result{id: id, err: errors.New(err.Error() + "; attach: " + a.stderr.String())}
				return
			}
			conns.Store(c, a)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			r, err := c.Call(ctx, remote.Call{Op: remote.OpStatus})
			var s remote.Status
			if err == nil {
				err = json.Unmarshal(r.Result, &s)
			}
			results <- result{id: id, inst: s.Instance, err: err}
		}()
	}
	wg.Wait()
	close(results)
	inst := map[remote.Identity]map[string]bool{profileP: {}, profileQ: {}}
	for r := range results {
		if r.err != nil {
			t.Fatalf("%s: %v", r.id.Installation, r.err)
		}
		inst[r.id][r.inst] = true
	}
	if len(inst[profileP]) != 1 || len(inst[profileQ]) != 1 {
		t.Fatalf("instances per profile: %v", inst)
	}
	for i := range inst[profileP] {
		if inst[profileQ][i] {
			t.Fatal("two profiles reached one supervisor")
		}
	}
	if supervisorPID(t, lp) == supervisorPID(t, lq) {
		t.Fatal("two profiles share a supervisor process")
	}

	// No cross-talk: a controller of Q attached as P is refused by P's
	// relay, and the other way round.
	for _, tc := range []struct{ cmd, hello remote.Identity }{{profileP, profileQ}, {profileQ, profileP}} {
		a := attach1(t, home, tc.cmd, "", shortIdle)
		if _, err := dial(t, a, tc.hello); !errors.Is(err, remote.ErrWrongProfile) {
			t.Fatalf("hello for another profile: %v", err)
		}
		waitExit(t, a, 0)
	}

	// Work in P's tmux namespace is P's alone.
	if err := tmuxCmd(t, lp.TmuxSocket, "new-session", "-d", "-s", "run-1", "sleep 300"); err != nil {
		t.Fatal(err)
	}
	if err := tmuxCmd(t, lp.TmuxSocket, "has-session", "-t", "=run-1"); err != nil {
		t.Fatal(err)
	}
	if err := tmuxCmd(t, lq.TmuxSocket, "has-session", "-t", "=run-1"); err == nil {
		t.Fatal("P's session is visible in Q's namespace")
	}

	// Everyone detaches. Q has no live work and exits once idle; P stays.
	conns.Range(func(k, v any) bool {
		k.(*remote.Conn).Close()
		waitExit(t, v.(*attached), 0)
		return true
	})
	waitFor(t, "Q's idle exit", 15*time.Second, func() bool { return !lockHeld(t, lq) })
	if _, err := os.Lstat(lq.Socket); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Q left its socket: %v", err)
	}
	time.Sleep(2 * time.Second)
	if !lockHeld(t, lp) {
		t.Fatal("P exited with a live tmux session")
	}

	// Stopping P's supervisor leaves its session running, and the next
	// supervisor sees it as live work too.
	pid := supervisorPID(t, lp)
	syscall.Kill(pid, syscall.SIGTERM)
	waitFor(t, "P's supervisor to stop", 10*time.Second, func() bool { return !lockHeld(t, lp) })
	if err := tmuxCmd(t, lp.TmuxSocket, "has-session", "-t", "=run-1"); err != nil {
		t.Fatalf("stopping the supervisor ended the session: %v", err)
	}
	attachStatus(t, home, profileP, "work", shortIdle)
	time.Sleep(2 * time.Second)
	if !lockHeld(t, lp) {
		t.Fatal("new supervisor exited with a live tmux session")
	}
	if err := tmuxCmd(t, lp.TmuxSocket, "kill-server"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "P's idle exit", 15*time.Second, func() bool { return !lockHeld(t, lp) })
}

func TestAttachRefusesUnsafeOrForeignState(t *testing.T) {
	run := func(t *testing.T, home string, id remote.Identity) (*attached, []byte) {
		a := attach1(t, home, id, "", longIdle)
		a.stdin.Close()
		out, _ := io.ReadAll(a.stdout)
		waitExit(t, a, exitRefused)
		return a, out
	}
	t.Run("open state directory", func(t *testing.T) {
		home := tempHome(t)
		l := relayOf(t, profileP, home)
		if err := os.MkdirAll(l.Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		os.Chmod(l.Dir, 0o755)
		a, out := run(t, home, profileP)
		if len(out) != 0 || !strings.Contains(a.stderr.String(), l.Dir) {
			t.Fatalf("stdout %q, stderr %q", out, a.stderr)
		}
		if lockHeld(t, l) {
			t.Fatal("a supervisor started")
		}
	})
	t.Run("state of another identity", func(t *testing.T) {
		home := tempHome(t)
		l := relayOf(t, profileP, home)
		attachStatus(t, home, profileP, "", longIdle)
		stopSupervisor(t, l)
		rec, _ := json.Marshal(map[string]string{"installation": profileQ.Installation, "machine": profileQ.Machine, "key": l.Key})
		if err := os.WriteFile(l.IDFile, rec, 0o600); err != nil {
			t.Fatal(err)
		}
		a, out := run(t, home, profileP)
		if len(out) != 0 || !strings.Contains(a.stderr.String(), "another profile or machine") {
			t.Fatalf("stdout %q, stderr %q", out, a.stderr)
		}
	})
}

// TestAttachRefusesRelayFilesThatAreNotRegular puts a link, directory or
// named pipe at the lock, identity or log path: attach exits 3 at once,
// naming the path, well within --start-timeout, and starts no supervisor.
func TestAttachRefusesRelayFilesThatAreNotRegular(t *testing.T) {
	files := map[string]func(relay.Layout) string{
		"lock":     func(l relay.Layout) string { return l.Lock },
		"identity": func(l relay.Layout) string { return l.IDFile },
		"log":      func(l relay.Layout) string { return l.Log },
	}
	kinds := map[string]func(path string) error{
		"symbolic link": func(path string) error { return os.Symlink(path+".target", path) },
		"directory":     func(path string) error { return os.Mkdir(path, 0o700) },
		"named pipe":    func(path string) error { return syscall.Mkfifo(path, 0o600) },
	}
	for file, pathOf := range files {
		for kind, setup := range kinds {
			t.Run(file+"/"+kind, func(t *testing.T) {
				home := tempHome(t)
				l := relayOf(t, profileP, home)
				for _, d := range []string{l.Root, l.Dir, l.TmuxDir} {
					if err := os.MkdirAll(d, 0o700); err != nil {
						t.Fatal(err)
					}
				}
				path := pathOf(l)
				if err := setup(path); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command(os.Args[0], "attach", "--installation", profileP.Installation,
					"--machine", profileP.Machine, "--start-timeout", "3s")
				cmd.Env = append(os.Environ(), "LUNAR_RELAY_TEST_MAIN=1", "HOME="+home)
				var stdout, stderr bytes.Buffer
				cmd.Stdout, cmd.Stderr = &stdout, &stderr
				start := time.Now()
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				done := make(chan struct{})
				go func() { cmd.Wait(); close(done) }()
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					cmd.Process.Kill()
					<-done
					t.Fatalf("attach did not exit; stderr: %s", &stderr)
				}
				took := time.Since(start)
				if got := cmd.ProcessState.ExitCode(); got != exitRefused {
					t.Fatalf("attach exited %d, want %d; stderr: %s", got, exitRefused, &stderr)
				}
				if took > 2*time.Second {
					t.Fatalf("attach took %v to refuse", took)
				}
				if stdout.Len() != 0 || !strings.Contains(stderr.String(), path) {
					t.Fatalf("stdout %q, stderr %q", &stdout, &stderr)
				}
				if _, err := os.Lstat(l.Socket); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("a supervisor listened: %v", err)
				}
			})
		}
	}
}

func TestCommandLine(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"version"}, nil, &out, &errb); code != exitOK {
		t.Fatalf("version: %d", code)
	}
	var info Info
	if err := json.Unmarshal(out.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if info.Name != "lunar-relay" || info.Version != Version || info.Protocol.Min != remote.MinProtocol ||
		info.Protocol.Max != remote.MaxProtocol || info.OS == "" || info.Arch == "" {
		t.Fatalf("version %+v", info)
	}
	home := tempHome(t)
	t.Setenv("HOME", home)
	for _, args := range [][]string{
		nil,
		{"exec", "id"},
		{"attach"},
		{"attach", "--installation", "i1"},
		{"attach", "--installation", "i1", "--machine", "m 1"},
		{"attach", "--installation", "i1", "--machine", "../m"},
		{"attach", "--installation", "i1", "--machine", "m1", "extra"},
		{"attach", "--installation", "i1", "--machine", "m1", "--idle", "0s"},
		{"attach", "--installation", "i1", "--machine", "m1", "--hint", "Work Laptop"},
		{"attach", "--installation", "i1", "--machine", "m1", "--hint", "work;id"},
		{"attach", "--installation", "i1", "--machine", "m1", "--hint", "-work"},
		{"serve", "--installation", "i1", "--machine", "m1", "--ready-fd", "1"},
	} {
		errb.Reset()
		out.Reset()
		if code := run(args, strings.NewReader(""), &out, &errb); code != exitUsage {
			t.Errorf("%q: exit %d, stderr %s", args, code, errb.String())
		}
		if out.Len() != 0 {
			t.Errorf("%q wrote %q to stdout", args, out.String())
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(home, ".local")); len(entries) != 0 {
		t.Errorf("refused command lines created state: %v", entries)
	}
}
