package runs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A run's claim file settles, once and for good, whether its worker may start.
// It is created by linking, so exactly one side gets there first: either the
// pane, recording the identity of the process about to become the worker, or
// Lunar, fencing the run so that a session tmux creates late runs nothing.

// gate is the shell script a pane runs, with the claim path, the run's
// directory and then the worker's command as its arguments. exec keeps the
// recorded PID. It enters the directory itself, before claiming, because tmux
// starts a pane elsewhere without complaint when it cannot. Giving up exits with
// 0: the pane of a failed command is kept, and nobody would remove that of a run
// already given up.
const gate = `cd -P -- "$2" || exit 0
lunar_started=$(LC_ALL=C TZ=UTC /bin/ps -o lstart= -p $$) &&
printf '%s\n%s\n' $$ "$lunar_started" >"$1.$$" &&
/bin/ln "$1.$$" "$1" 2>/dev/null
lunar_status=$?
/bin/rm -f "$1.$$"
[ $lunar_status -eq 0 ] || exit 0
shift 2
exec "$@"`

const fenced = "fenced\n"

// launch starts run's command in its session, behind the gate.
func (m *Manager) launch(ctx context.Context, run Run, command Command) (Pane, error) {
	argv := append([]string{"/bin/sh", "-c", gate, "lunar", filepath.Join(m.claims, run.ID), run.Cwd}, command.Argv...)
	return m.tmux.spawn(ctx, run.Socket, run.ID, run.Cwd, command.Env, argv)
}

// worker identifies a run's process. The zero value is no process.
type worker struct {
	pid     int
	started string
}

// fence stops the run's worker from starting if it has not already, and returns
// the worker that did start, if any.
func (m *Manager) fence(id string) (worker, error) {
	path := filepath.Join(m.claims, id)
	tmp := path + ".fence"
	if err := os.WriteFile(tmp, []byte(fenced), 0o600); err != nil {
		return worker{}, fmt.Errorf("fence run: %w", err)
	}
	defer os.Remove(tmp)
	if err := os.Link(tmp, path); err == nil {
		return worker{}, nil
	} else if !errors.Is(err, fs.ErrExist) {
		return worker{}, fmt.Errorf("fence run: %w", err)
	}
	w, _, err := m.claim(id)
	return w, err
}

// claim reads the run's claim without settling it: claimed is false while the
// run's worker may still start. A fenced run has no worker.
func (m *Manager) claim(id string) (w worker, claimed bool, err error) {
	claim, err := os.ReadFile(filepath.Join(m.claims, id))
	if errors.Is(err, fs.ErrNotExist) {
		return worker{}, false, nil
	}
	if err != nil {
		return worker{}, false, fmt.Errorf("read run claim: %w", err)
	}
	if string(claim) == fenced {
		return worker{}, true, nil
	}
	pid, started, _ := strings.Cut(string(claim), "\n")
	n, err := strconv.Atoi(pid)
	if started = strings.TrimSpace(started); err != nil || n <= 1 || started == "" {
		return worker{}, false, fmt.Errorf("unrecognized run claim %q", claim)
	}
	return worker{n, started}, true, nil
}

// alive reports whether the worker, or anything left in its process group, may
// still be running.
func (w worker) alive(ctx context.Context) bool {
	if w.pid == 0 {
		return false
	}
	started, err := processStarted(ctx, w.pid)
	if err != nil || started == w.started {
		return true
	}
	// A PID is not reused while its group has members, so a group without its
	// leader is still the worker's, and another process there means it is not.
	return started == "" && !errors.Is(syscall.Kill(-w.pid, 0), syscall.ESRCH)
}

// killGrace is how long a worker gets after each signal.
const killGrace = time.Second

// terminate waits for a hung-up worker to exit, insisting if it does not.
func (w worker) terminate(ctx context.Context) error {
	for _, signal := range []syscall.Signal{0, syscall.SIGTERM, syscall.SIGKILL} {
		if signal != 0 && w.alive(ctx) {
			// A failure shows as the worker staying alive.
			_ = syscall.Kill(-w.pid, signal)
		}
		for deadline := time.Now().Add(killGrace); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if !w.alive(ctx) {
				return nil
			}
		}
	}
	return fmt.Errorf("worker %d survived: %w", w.pid, ErrUncertain)
}
