package runs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/runtimes"
)

// marker is the tmux session option naming the run that owns a session.
// Ownership rests on it, never on a session name.
const marker = "@lunar_run"

const tmuxTimeout = 10 * time.Second

// paneRow is a pane as tmux lists it.
type paneRow struct {
	Pane
	dead  bool
	owner string
}

const paneFormat = "#{pid}|#{session_id}|#{pane_id}|#{pane_pid}|#{pane_dead}|#{" + marker + "}"

type tmux struct{ bin string }

// command runs tmux against one server socket. The user's configuration is not
// read, so it cannot change how sessions behave.
func (t tmux) command(ctx context.Context, socket string, args ...string) (string, string, error) {
	return t.input(ctx, "", socket, args...)
}

// input is command with stdin, from which "source-file -" reads a script of any
// length.
func (t tmux) input(ctx context.Context, stdin, socket string, args ...string) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, tmuxTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, t.bin, append([]string{"-u", "-f", "/dev/null", "-S", socket}, args...)...)
	cmd.Env = OwnEnv()
	cmd.WaitDelay = time.Second
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return stdout.String(), strings.TrimSpace(stderr.String()), err
}

// panes lists every pane of the server at socket. No server there is an empty
// list; any answer that leaves that in doubt is ErrUncertain.
func (t tmux) panes(ctx context.Context, socket string) ([]paneRow, error) {
	stdout, stderr, err := t.command(ctx, socket, "list-panes", "-a", "-F", paneFormat)
	if err != nil {
		if noServer(stderr) {
			return nil, nil
		}
		return nil, fmt.Errorf("list tmux panes: %v: %s: %w", err, stderr, ErrUncertain)
	}
	var rows []paneRow
	for line := range strings.Lines(stdout) {
		row, err := parsePane(strings.TrimSuffix(line, "\n"))
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func noServer(stderr string) bool {
	return strings.HasPrefix(stderr, "no server running on ") ||
		strings.HasPrefix(stderr, "error connecting to ") &&
			(strings.HasSuffix(stderr, "(No such file or directory)") || strings.HasSuffix(stderr, "(Connection refused)"))
}

func parsePane(line string) (paneRow, error) {
	f := strings.SplitN(line, "|", 6)
	if len(f) == 6 {
		server, err1 := strconv.Atoi(f[0])
		var pid int
		var err2 error
		// tmux may report no PID for a dead pane; it is then 0 here.
		if f[3] != "" || f[4] != "1" {
			pid, err2 = strconv.Atoi(f[3])
		}
		if errors.Join(err1, err2) == nil {
			return paneRow{
				Pane:  Pane{ServerPID: server, SessionID: f[1], PaneID: f[2], PanePID: pid},
				dead:  f[4] == "1",
				owner: f[5],
			}, nil
		}
	}
	return paneRow{}, fmt.Errorf("unrecognized tmux pane %q: %w", line, ErrUncertain)
}

// refreshed are the variables a new session takes from Lunar rather than from
// the tmux server, which outlives Lunar and keeps the environment it was started
// with. They are where tools are found and where the runtimes keep their
// sessions and sign-ins: Lunar reads those places by its own environment, so a
// worker must use the same. One that Lunar does not have is unset. They add to
// tmux's own update-environment, which has SSH_AUTH_SOCK and the like.
var refreshed = []string{"PATH", "HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME"}

// spawn starts argv in a new detached session marked as runID's, in one tmux
// command sequence so that no session of ours is ever left unmarked.
func (t tmux) spawn(ctx context.Context, socket, runID, cwd string, env, argv []string) (Pane, error) {
	name := "lunar-" + runID
	var args []string
	for i, v := range refreshed {
		// Indexes clear of tmux's own entries, the same each time.
		args = append(args, "set-option", "-g", fmt.Sprintf("update-environment[%d]", 100+i), v, ";")
	}
	args = append(args, "new-session", "-d", "-P", "-F", paneFormat, "-s", name, "-x", "200", "-y", "50",
		// tmux expands formats in the start directory.
		"-c", argument(strings.ReplaceAll(cwd, "#", "##")))
	for _, v := range env {
		args = append(args, "-e", argument(v))
	}
	// A lone command argument would be run through a shell; env keeps there
	// being at least two.
	args = append(args, "--", "/usr/bin/env")
	for _, v := range env {
		// tmux gives a pane the PATH of its client, whatever -e says.
		if strings.HasPrefix(v, "PATH=") {
			args = append(args, argument(v))
		}
	}
	for _, v := range argv {
		args = append(args, argument(v))
	}
	args = append(args, ";", "set-option", "-t", "="+name+":", marker, runID,
		// What a worker printed stays to be read, however it exits; see
		// lastWords. The gate undoes this for a pane that runs no worker.
		";", "set-option", "-p", "-t", "="+name+":", "remain-on-exit", "on")
	stdout, stderr, err := t.command(ctx, socket, args...)
	if err != nil {
		return Pane{}, fmt.Errorf("start tmux session: %v: %s", err, stderr)
	}
	row, err := parsePane(strings.TrimSuffix(stdout, "\n"))
	return row.Pane, err
}

// argument keeps tmux from reading a trailing ';' as a command separator.
func argument(v string) string {
	if rest, ok := strings.CutSuffix(v, ";"); ok {
		return rest + `\;`
	}
	return v
}

// kill removes the pane p if it is still runID's and still the process that was
// observed. The server checks and kills in one step, so a pane respawned or an
// ID reused since the observation is left alone. That is not an error: the
// caller looks again to learn what happened. Only that pane goes, not any other
// moved into its session; tmux closes a session with its last pane.
func (t tmux) kill(ctx context.Context, socket, runID string, p Pane) error {
	// A dead pane without a PID has no process to compare: require it to still
	// be dead, which a respawned one is not.
	process := equals("pane_pid", strconv.Itoa(p.PanePID))
	if p.PanePID == 0 {
		process = equals("pane_dead", "1")
	}
	owned := equals(marker, runID)
	for _, c := range []string{
		equals("pid", strconv.Itoa(p.ServerPID)),
		equals("session_id", p.SessionID),
		equals("pane_id", p.PaneID),
		process,
	} {
		owned = "#{&&:" + owned + "," + c + "}"
	}
	_, stderr, err := t.command(ctx, socket, "if-shell", "-F", "-t", p.PaneID, owned, "kill-pane -t "+p.PaneID)
	if err != nil && !noServer(stderr) {
		return fmt.Errorf("end tmux pane: %v: %s: %w", err, stderr, ErrUncertain)
	}
	return nil
}

// lastLines returns the end of what runID's dead pane printed. The server checks
// and captures in one step, so the output of a process respawned there is not
// read. tmux forgets the PID of a dead pane, so a replacement that has died too
// is told by its command: only the run's own names the run, in its claim path.
func (t tmux) lastLines(ctx context.Context, socket, runID string, p Pane) string {
	own := all([]string{
		equals(marker, runID),
		equals("pid", strconv.Itoa(p.ServerPID)),
		equals("session_id", p.SessionID),
		equals("pane_id", p.PaneID),
		equals("pane_dead", "1"),
		"#{m:*/" + runID + "*,#{pane_start_command}}",
	})
	out, _, err := t.command(ctx, socket, "if-shell", "-F", "-t", p.PaneID, own, "capture-pane -p -J -S -200 -t "+p.PaneID)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	// tmux adds a line of its own, at the bottom of the screen.
	if strings.HasPrefix(lines[len(lines)-1], "Pane is dead") {
		lines = lines[:len(lines)-1]
	}
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \r")
	}
	lines = strings.Split(strings.TrimSpace(strings.Join(lines, "\n")), "\n")
	return strings.Join(lines[max(0, len(lines)-20):], "\n")
}

// equals is a tmux format that is true when the variable name has value.
func equals(name, value string) string { return "#{==:#{" + name + "}," + value + "}" }

// processStarted identifies the process holding pid, or returns "" if there is
// none. An error means that could not be established.
func processStarted(ctx context.Context, pid int) (string, error) {
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return "", nil
	}
	cmd := exec.CommandContext(ctx, runtimes.PSPath, "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("identify process %d: %v: %w", pid, err, ErrUncertain)
	}
	return strings.TrimSpace(string(out)), nil
}

// OwnEnv is this process's environment, as a tmux server started from it gets it.
// Lunar may itself run inside tmux.
func OwnEnv() []string {
	return slices.DeleteFunc(os.Environ(), func(v string) bool {
		return strings.HasPrefix(v, "TMUX=") || strings.HasPrefix(v, "TMUX_PANE=")
	})
}

// PaneEnv is the environment that a session started now on the tmux server at
// socket would have, but for what tmux and the runtime's Command add. A server
// keeps the environment it was started with, which need not be this process's:
// new-session brings up to date only what the server's update-environment names,
// to which spawn adds the refreshed variables. Without a server it is this
// process's own, as the server would be started from it. Any other failure to
// read the server's is ErrUncertain.
func PaneEnv(ctx context.Context, socket string) ([]string, error) {
	bin, err := exec.LookPath("tmux")
	if err != nil {
		return nil, errors.Join(ErrNoTmux, err)
	}
	t := tmux{bin}
	// tmux's own entries differ between versions.
	updated, stderr, err := t.command(ctx, socket, "show-options", "-g", "-v", "update-environment")
	var stdout string
	if err == nil {
		stdout, stderr, err = t.command(ctx, socket, "show-environment", "-g", "-s")
	}
	if err != nil {
		if noServer(stderr) {
			return OwnEnv(), nil
		}
		// What tmux says could hold a value.
		return nil, fmt.Errorf("read the tmux environment: %v: %w", err, ErrUncertain)
	}
	env, err := parseEnv(stdout)
	if err != nil {
		return nil, err
	}
	return updateEnv(env, OwnEnv(), append(strings.Fields(updated), refreshed...))
}

// updateEnv brings env up to date with client as new-session does. Each entry of
// update-environment is an fnmatch(3) pattern: the client's variables that match
// it are taken, and if there are none, the one with the entry itself as its name
// is removed. So a wildcard never removes what only the server has.
func updateEnv(env, client, entries []string) ([]string, error) {
	// With no flags, fnmatch lets a wildcard match a slash; path.Match does not.
	slash := strings.NewReplacer("/", "\x01")
	take := map[string]bool{}
	remove := map[string]bool{}
	for _, entry := range entries {
		pattern := strings.ReplaceAll(slash.Replace(entry), "[!", "[^")
		found := false
		for _, v := range client {
			name, _, _ := strings.Cut(v, "=")
			ok, err := path.Match(pattern, slash.Replace(name))
			if err != nil {
				return nil, fmt.Errorf("unrecognized tmux update-environment: %w", ErrUncertain)
			}
			if ok {
				take[name], found = true, true
			}
		}
		if !found {
			remove[entry] = true
		}
	}
	env = slices.DeleteFunc(env, func(v string) bool {
		name, _, _ := strings.Cut(v, "=")
		return take[name] || remove[name]
	})
	for _, v := range client {
		if name, _, _ := strings.Cut(v, "="); take[name] {
			env = append(env, v)
		}
	}
	return env, nil
}

// parseEnv reads what "show-environment -s" prints: for each variable
//
//	NAME="value"; export NAME;
//
// with a backslash before each of $ ` " \ in the value, or "unset NAME;" for one
// that sessions do not get. Unlike the plain form, it tells a line of a value
// from the next variable.
//
// Some versions, such as 3.4, then encode that text as vis(3) does: a control
// character or a byte that is not UTF-8 becomes \r or \033, and a $ before a name
// gets another backslash. Neither can be mistaken for the plain text, where a
// backslash comes only before those four, and a $ only after an odd number.
func parseEnv(out string) ([]string, error) {
	// Without the text, which could hold a value.
	bad := fmt.Errorf("unrecognized tmux environment: %w", ErrUncertain)
	var env []string
	for out != "" {
		line, rest, _ := strings.Cut(out, "\n")
		if strings.HasPrefix(line, "unset ") && strings.HasSuffix(line, ";") && !strings.Contains(line, "=") {
			out = rest
			continue
		}
		name, rest, ok := strings.Cut(out, `="`)
		if !ok || name == "" {
			return nil, bad
		}
		var value []byte
		i := 0
		for i < len(rest) && rest[i] != '"' {
			c := rest[i]
			i++
			switch {
			case c == '$':
				if !bytes.HasSuffix(value, []byte{'\\'}) {
					return nil, bad
				}
				value = value[:len(value)-1]
			case c == '\\' && i < len(rest) && strings.IndexByte("$`\"\\", rest[i]) >= 0:
				c = rest[i]
				i++
			case c == '\\':
				var n int
				if c, n = unvis(rest[i:]); n == 0 {
					return nil, bad
				}
				i += n
			}
			value = append(value, c)
		}
		if out, ok = strings.CutPrefix(rest[i:], `"; export `+name+";\n"); !ok {
			return nil, bad
		}
		env = append(env, name+"="+string(value))
	}
	return env, nil
}

// unvis decodes what follows a backslash of vis(3), and returns its length, or 0.
func unvis(s string) (byte, int) {
	if len(s) >= 3 {
		if n, err := strconv.ParseUint(s[:3], 8, 8); err == nil {
			return byte(n), 3
		}
	}
	if s != "" {
		if i := strings.IndexByte("abtnvfrs", s[0]); i >= 0 {
			return "\a\b\t\n\v\f\r "[i], 1
		}
	}
	return 0, 0
}
