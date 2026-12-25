// Package tmuxtest gives tests a private tmux socket directory whose servers
// are stopped when the test ends.
//
// tmux keeps a server running for as long as it has a session, whether or not
// its socket file is still there. Removing a socket directory therefore does
// not end its servers: each one keeps its panes and their pseudo-terminals
// until the machine runs out of them. Stop ends them first.
//
// Stop never reaches a server through a socket path, as kill-server would: a
// path can lead to a server that is not the test's, through a hard link or,
// on a case-insensitive volume, another spelling of the same name. It signals
// only the processes whose own arguments, read from the kernel, name a socket
// it owns. A tmux server ends on SIGTERM as on kill-server, with its panes.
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

// Timeout bounds Stop as a whole.
const Timeout = 15 * time.Second

// commandTimeout bounds each look at the process table, so that one that hangs
// leaves time for the rest.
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
		ended, _, err := stop(inDir(dir))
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
	_, _, err := stop(inDir(dir))
	return err
}

// StopSocket is Stop for the one socket socket, in a directory others share:
// it ends only the servers started at exactly that socket, as spelled.
func StopSocket(socket string) error {
	_, err := StopSocketWithResult(socket)
	return err
}

// StopSocketWithResult also reports whether teardown sent SIGKILL. A caller
// can reject a forced stop even when the server and its panes are gone.
func StopSocketWithResult(socket string) (forced bool, err error) {
	_, forced, err = stop(atSocket(socket))
	return forced, err
}

// owner says which tmux processes a teardown owns: those whose socket is one it
// owns. needle is text that the command line of each of them contains, by which
// the process table is first narrowed.
type owner struct {
	name   string
	needle string
	owns   func(socket string) bool
}

// inDir owns the sockets of the directory dir: those a server names, as it was
// started with them, as a direct entry of dir. The name is taken literally,
// never cleaned: in dir/link/../s the filesystem resolves .. from wherever link
// points, so cleaning it to dir/s would claim a socket that may be outside dir.
// What is at that name now does not matter: a server started there is dir's
// even if its socket was removed or replaced, say by a symbolic link to another
// server's socket, since teardown signals the server it finds in the process
// table and never connects through the name; the other server's own arguments
// name its own socket.
func inDir(dir string) owner {
	dir = filepath.Clean(dir)
	prefix := dir + string(filepath.Separator)
	return owner{
		name:   dir,
		needle: prefix,
		owns: func(s string) bool {
			name, ok := strings.CutPrefix(s, prefix)
			return ok && name != "" && name != "." && name != ".." && !strings.ContainsRune(name, filepath.Separator)
		},
	}
}

// atSocket owns exactly the socket socket, as it is spelled: a server is its
// only if started with that very path, as the caller starts its own, not one
// that cleans to it, which could lead elsewhere through a symbolic link.
func atSocket(socket string) owner {
	return owner{
		name:   socket,
		needle: socket,
		owns:   func(s string) bool { return s == socket },
	}
}

// stop is Stop, and tells whether every server was seen to end. It signals
// the processes o owns, SIGTERM first, on which a tmux server ends its panes
// and exits, then SIGKILL, which ends even a suspended server, and looks at
// the process table until none is left or Timeout passes; the last look has a
// bound of its own. It never connects to a socket: see the package comment.
func stop(o owner) (ended, forced bool, err error) {
	deadline := time.Now().Add(timeout)
	phase := timeout / 5
	var errs, notes []error
	sig, signaled := syscall.SIGTERM, time.Time{}
	var left []Process
	for {
		left, err = servers(o)
		if err != nil {
			// Nothing can be said of the servers: keep their directory.
			return false, forced, errors.Join(append(append(errs, err), notes...)...)
		}
		if len(left) == 0 {
			return true, forced, errors.Join(errs...)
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
			if err := signal(p.PID, sig); err == nil {
				forced = forced || sig == syscall.SIGKILL
			} else if !errors.Is(err, syscall.ESRCH) {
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
		o.name, timeout, o.name, strings.Join(lines, "\n")))
	return false, forced, errors.Join(append(errs, notes...)...)
}

// servers is processes with a bound of its own, which holds after Stop's.
func servers(o owner) ([]Process, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	return processes(ctx, o)
}

// Process is a running tmux process.
type Process struct {
	PID     int
	Command string
}

// Servers lists the running tmux processes whose socket is in the socket
// directory dir: its servers, and clients talking to them. Their presence does
// not depend on the socket files.
func Servers(ctx context.Context, dir string) ([]Process, error) {
	return processes(ctx, inDir(dir))
}

// processes lists the running tmux processes that o owns. ps only narrows the
// search, as its text joins arguments with spaces and so cannot tell where one
// ends: each candidate's own executable and arguments, read from the kernel
// with their bounds, decide. A process is matched by the socket it was started
// with (-S), or, on Linux, by the server title naming that socket, never by a
// path elsewhere on its command line, such as in the command of a pane or the
// value of another option. The socket is compared as the process spelled it,
// without cleaning (see inDir). A candidate of this user whose arguments cannot be
// read is an error, as it may be a server that would be left running.
func processes(ctx context.Context, o owner) ([]Process, error) {
	cmd := exec.CommandContext(ctx, "ps", "-axww", "-o", "pid=,uid=,args=")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("list processes to find tmux servers of %s: %w", o.name, err)
	}
	uid := os.Getuid()
	var found []Process
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil || pid == os.Getpid() {
			continue
		}
		text := strings.Join(f[2:], " ")
		if !strings.Contains(text, "tmux") || !strings.Contains(text, o.needle) {
			continue
		}
		exe, argv, err := procArgs(pid)
		if err != nil {
			if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) || f[1] != strconv.Itoa(uid) {
				continue // gone, or not this user's, so none of a test's
			}
			return nil, fmt.Errorf("read the arguments of process %d (%s) to tell whether it is a tmux server of %s: %w", pid, text, o.name, err)
		}
		socket, ok := socketOf(exe, argv)
		if ok && filepath.IsAbs(socket) && o.owns(socket) {
			found = append(found, Process{PID: pid, Command: text})
		}
	}
	return found, nil
}

// socketOf gives the socket of a tmux process from its executable and its
// arguments: the last -S among tmux's own options, before its command, or the
// socket a Linux server names in its title, "tmux: server (<socket>)". It
// tells false for any other process, or for tmux without -S.
func socketOf(exe string, argv []string) (string, bool) {
	if len(argv) == 0 || !strings.HasPrefix(filepath.Base(exe), "tmux") {
		return "", false
	}
	if s, ok := strings.CutPrefix(argv[0], "tmux: server ("); ok {
		return strings.CutSuffix(s, ")")
	}
	socket, found := "", false
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" || len(a) < 2 || a[0] != '-' {
			break // tmux's options end here; what follows is its command
		}
		for j := 1; j < len(a); j++ {
			if !strings.ContainsRune("cfLST", rune(a[j])) {
				continue // a flag without a value
			}
			value := a[j+1:]
			if value == "" {
				if i++; i >= len(argv) {
					return socket, found
				}
				value = argv[i]
			}
			if a[j] == 'S' {
				socket, found = value, true
			}
			break
		}
	}
	return socket, found
}
