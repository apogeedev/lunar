// Package tmuxtest gives tests a private tmux socket directory whose servers
// are stopped when the test ends.
//
// tmux keeps a server running for as long as it has a session, whether or not
// its socket file is still there. Removing a socket directory therefore does
// not end its servers: each one keeps its panes and their pseudo-terminals
// until the machine runs out of them. Stop ends them first.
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

// Timeout bounds Stop as a whole.
const Timeout = 15 * time.Second

// commandTimeout bounds each tmux or ps command Stop runs, so that one that
// hangs, as a client of a suspended server does, leaves time for the rest.
const commandTimeout = 2 * time.Second

// Replaced by tests: the bound of Stop, how a process is signaled, and the
// moment of removal.
var (
	timeout   = Timeout
	signal    = syscall.Kill
	removeAll = os.RemoveAll
)

// Dir makes a private socket directory in /tmp, named with prefix, for the
// tmux servers of one test, and registers its teardown at once, so that it runs
// however the test ends and after every cleanup registered later, such as one
// that ends the test's runs. The teardown stops every server of the directory
// and then removes it. If it cannot see every server end, it keeps the
// directory, so that what is left can still be found and ended by hand. /tmp
// keeps socket paths short: they have a length limit.
func Dir(t testing.TB, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ended, err := stop(dir)
		if err != nil {
			t.Errorf("tmuxtest: %v", err)
		}
		if !ended {
			t.Errorf("tmuxtest: kept socket directory %s, as its servers were not seen to end", dir)
			return
		}
		if err := removeAll(dir); err != nil {
			t.Errorf("tmuxtest: remove socket directory: %v", err)
		}
	})
	return dir
}

// Stop ends every tmux server of the socket directory dir, found by the socket
// it was started with (-S), whether or not that socket file is still there. It
// touches no other server, whatever its panes run. A server that is already
// gone is no error. Stop is bounded by Timeout and needs no context of the
// test's, which is canceled by the time cleanups run. It returns an error,
// naming them, if any server was not seen to end.
func Stop(dir string) error {
	_, err := stop(dir)
	return err
}

// stop is Stop, and tells whether every server was seen to end. Each step has
// its own bound, within Timeout: kill-server at each socket, then SIGTERM, then
// SIGKILL, which ends even a suspended server, and a last look at the process
// table that has time of its own.
func stop(dir string) (ended bool, err error) {
	begin := time.Now()
	deadline := begin.Add(timeout)
	phase := timeout / 5
	dir = filepath.Clean(dir)
	var errs, notes []error
	sockets, err := socketsIn(dir)
	if err != nil {
		errs = append(errs, err)
	}
	if bin, _ := exec.LookPath("tmux"); bin != "" {
		for _, socket := range sockets {
			left := time.Until(begin.Add(phase))
			if left <= 0 {
				notes = append(notes, fmt.Errorf("no time left to run kill-server at %s", socket))
				continue
			}
			// kill-server ends the server and, with it, its panes. It hangs
			// against a server that does not answer; a signal ends that one.
			ctx, cancel := context.WithTimeout(context.Background(), min(commandTimeout, left))
			out, err := tmux(ctx, bin, socket, "kill-server")
			cancel()
			if err != nil && !noServer(out) {
				notes = append(notes, fmt.Errorf("kill tmux server at %s: %v: %s", socket, err, out))
			}
		}
	}
	// What kill-server did not end, a signal does: a server it could not reach,
	// or one whose socket is gone.
	sig, signaled := syscall.SIGTERM, time.Time{}
	var left []Process
	for {
		left, err = servers(dir)
		if err != nil {
			// Nothing can be said of the servers: keep their directory.
			return false, errors.Join(append(append(errs, err), notes...)...)
		}
		if len(left) == 0 {
			return true, errors.Join(errs...)
		}
		if time.Now().After(deadline) {
			break
		}
		if !signaled.IsZero() && time.Since(signaled) > phase {
			sig = syscall.SIGKILL
		}
		if signaled.IsZero() {
			signaled = time.Now()
		}
		for _, p := range left {
			if err := signal(p.PID, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
				notes = append(notes, fmt.Errorf("signal tmux process %d: %w", p.PID, err))
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	var lines []string
	for _, p := range left {
		lines = append(lines, fmt.Sprintf("pid %d: %s", p.PID, p.Command))
	}
	errs = append(errs, fmt.Errorf("tmux servers of %s still running after %v, even after SIGKILL; end them with kill -9, then remove %s:\n%s",
		dir, timeout, dir, strings.Join(lines, "\n")))
	return false, errors.Join(append(errs, notes...)...)
}

// servers is Servers with a bound of its own, which holds after Stop's.
func servers(dir string) ([]Process, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	return Servers(ctx, dir)
}

// Process is a running tmux process.
type Process struct {
	PID     int
	Command string
}

// Servers lists the running tmux processes whose socket is in the socket
// directory dir: its servers, and clients talking to them. A process is
// matched by the socket it was started with (-S), or, on Linux, by the server
// title naming that socket, never by a path elsewhere on its command line,
// such as in the command of a pane. Their presence does not depend on the
// socket files.
func Servers(ctx context.Context, dir string) ([]Process, error) {
	prefix := filepath.Clean(dir) + string(filepath.Separator)
	cmd := exec.CommandContext(ctx, "ps", "-axww", "-o", "pid=,args=")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list processes to find tmux servers of %s: %w", dir, err)
	}
	var found []Process
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil || pid == os.Getpid() {
			continue
		}
		socket, ok := socketOf(f[1:])
		if ok && filepath.IsAbs(socket) && strings.HasPrefix(filepath.Clean(socket), prefix) {
			found = append(found, Process{PID: pid, Command: strings.Join(f[1:], " ")})
		}
	}
	return found, nil
}

// socketOf gives the socket of a tmux process from its command line, split at
// spaces: the last -S among tmux's own options, before its command, or the
// socket a Linux server names in its title, "tmux: server (<socket>)". It
// tells false for any other process, or for tmux without -S.
func socketOf(args []string) (string, bool) {
	if len(args) == 0 {
		return "", false
	}
	if s, ok := strings.CutPrefix(strings.Join(args, " "), "tmux: server ("); ok {
		return strings.CutSuffix(s, ")")
	}
	// The command name ps gives may be cut short, so argv[0] tells tmux.
	if !strings.HasPrefix(filepath.Base(args[0]), "tmux") {
		return "", false
	}
	socket, found := "", false
	for i := 1; i < len(args); i++ {
		a := args[i]
		if a == "--" || len(a) < 2 || a[0] != '-' {
			break // tmux's options end here; what follows is its command
		}
		for j := 1; j < len(a); j++ {
			if !strings.ContainsRune("cfLST", rune(a[j])) {
				continue // a flag without a value
			}
			value := a[j+1:]
			if value == "" {
				if i++; i >= len(args) {
					return socket, found
				}
				value = args[i]
			}
			if a[j] == 'S' {
				socket, found = value, true
			}
			break
		}
	}
	return socket, found
}

// socketsIn lists the sockets in dir. A missing directory has none.
func socketsIn(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read socket directory: %w", err)
	}
	var sockets []string
	for _, e := range entries {
		if e.Type()&os.ModeSocket != 0 {
			sockets = append(sockets, filepath.Join(dir, e.Name()))
		}
	}
	return sockets, nil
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

// noServer tells that nothing answered at the socket.
func noServer(out string) bool {
	return strings.HasPrefix(out, "no server running on ") ||
		strings.HasPrefix(out, "error connecting to ") &&
			(strings.HasSuffix(out, "(No such file or directory)") || strings.HasSuffix(out, "(Connection refused)"))
}
