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

// removeAll is replaced by tests to look at the moment of removal.
var removeAll = os.RemoveAll

// Dir makes a private socket directory in /tmp, named with prefix, for the
// tmux servers of one test, and registers its teardown at once, so that it runs
// however the test ends and after every cleanup registered later, such as one
// that ends the test's runs. The teardown stops every server with a socket in
// the directory, or one that was started with such a socket, and then removes
// the directory. /tmp keeps socket paths short: they have a length limit.
func Dir(t testing.TB, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := Stop(dir); err != nil {
			t.Errorf("tmuxtest: %v", err)
		}
		if err := removeAll(dir); err != nil {
			t.Errorf("tmuxtest: remove socket directory: %v", err)
		}
	})
	return dir
}

// Stop ends every tmux server of the socket directory dir: those that answer
// at a socket in it, and those whose command line names a path in it, which
// finds a server whose socket file was removed. It touches no other server.
// A server that is already gone is no error. Stop is bounded by Timeout and
// needs no context of the test's, which is canceled by the time cleanups run.
func Stop(dir string) error {
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	dir = filepath.Clean(dir)
	var errs []error
	sockets, err := socketsIn(dir)
	if err != nil {
		errs = append(errs, err)
	}
	bin, _ := exec.LookPath("tmux")
	for _, socket := range sockets {
		if bin == "" {
			break
		}
		// kill-server ends the server and, with it, its panes.
		if out, err := tmux(ctx, bin, socket, "kill-server"); err != nil && !noServer(out) {
			errs = append(errs, fmt.Errorf("kill tmux server at %s: %v: %s", socket, err, out))
		}
	}
	// What kill-server did not end, a signal does: a server it could not reach,
	// or one whose socket is gone.
	signal := syscall.SIGTERM
	escalate := time.Now().Add(Timeout / 3)
	for {
		left, err := Servers(ctx, dir)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		if len(left) == 0 {
			return errors.Join(errs...)
		}
		if ctx.Err() != nil {
			var lines []string
			for _, p := range left {
				lines = append(lines, fmt.Sprintf("pid %d: %s", p.PID, p.Command))
			}
			return errors.Join(append(errs, fmt.Errorf("tmux servers of %s still running after %v; end them with kill -9:\n%s",
				dir, Timeout, strings.Join(lines, "\n")))...)
		}
		if time.Now().After(escalate) {
			signal = syscall.SIGKILL
		}
		for _, p := range left {
			if err := syscall.Kill(p.PID, signal); err != nil && !errors.Is(err, syscall.ESRCH) {
				errs = append(errs, fmt.Errorf("signal tmux process %d: %w", p.PID, err))
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Process is a running tmux process.
type Process struct {
	PID     int
	Command string
}

// Servers lists the running tmux processes that name a path in the socket
// directory dir: its servers, and clients talking to them. A server keeps the
// command line it was started with, or, on Linux, takes one naming its
// socket. Their presence does not depend on the socket files.
func Servers(ctx context.Context, dir string) ([]Process, error) {
	prefix := filepath.Clean(dir) + string(filepath.Separator)
	cmd := exec.CommandContext(ctx, "ps", "-axww", "-o", "pid=,args=")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list processes to find tmux servers of %s: %w", dir, err)
	}
	var found []Process
	for line := range strings.Lines(string(out)) {
		// The command name ps gives may be cut short, so argv[0] tells tmux.
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil || pid == os.Getpid() {
			continue
		}
		args := strings.Join(f[1:], " ")
		if strings.HasPrefix(filepath.Base(f[1]), "tmux") && strings.Contains(args, prefix) {
			found = append(found, Process{PID: pid, Command: args})
		}
	}
	return found, nil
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
