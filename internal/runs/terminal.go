package runs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// ErrNotSent means nothing was written: the run has no live pane of its own.
var ErrNotSent = errors.New("nothing was written to the pane")

// ErrGenerationUnavailable identifies a partial pane-output-generation read.
// A pair of empty values instead means an older tmux, which uses the fallback.
var ErrGenerationUnavailable = errors.New("pane output generation unavailable")

// Terminal reads and writes the pane of one run. Every operation is checked by
// the tmux server, in one step with doing it, against the recorded identity of
// the pane and its process, so nothing reaches a reused pane or whatever follows
// the worker once it has exited.
//
// Once Frame has been called, Keys and Paste check the last visible rows before
// writing. After Solid, tmux 3.8+ also requires the same pane output generation.
// Older tmux versions recheck styling before the row guard; a redraw between
// those two checks can still change styling without changing the rows.
// The final checks and write run in tmux without an asynchronous shell command.
// A Terminal is not safe for concurrent use.
type Terminal struct {
	tmux   tmux
	socket string
	runID  string
	pane   Pane
	// screen is the rows of the last frame and height their number, 0 before
	// the first one.
	screen string
	height int
	// separator is what stands between the rows in screen.
	separator string
	// generation is the pane output generation at the styled capture inspected
	// by Solid. A subsequent redraw invalidates the observation.
	generation string
	// styled is the captured pane on tmux versions without output generation.
	styled string
}

// Terminal returns the pane of a live run.
func (m *Manager) Terminal(ctx context.Context, id string) (*Terminal, error) {
	run, err := m.store.run(ctx, id)
	if err != nil {
		return nil, err
	}
	// A remote run has no pane here, and nothing is written to it this way.
	if run.Remote != nil {
		return nil, errRemoteRun(id)
	}
	if !run.Live() || run.Disconnected || run.Pane.PaneID == "" || run.Pane.PanePID == 0 {
		return nil, ErrNotSent
	}
	return &Terminal{tmux: m.tmux, socket: run.Socket, runID: run.ID, pane: run.Pane}, nil
}

const done = "lunar-done"

// owned is a format that holds while the pane is still the run's.
func (t *Terminal) owned() string {
	return all([]string{
		equals(marker, t.runID),
		equals("pid", strconv.Itoa(t.pane.ServerPID)),
		equals("session_id", t.pane.SessionID),
		equals("pane_id", t.pane.PaneID),
		equals("pane_pid", strconv.Itoa(t.pane.PanePID)),
		equals("pane_dead", "0"),
	})
}

// readable is a format that also requires the pane to have the given height and
// to be in no mode, so that its rows can be read.
func (t *Terminal) readable(height int) string {
	return all([]string{t.owned(), equals("pane_in_mode", "0"), equals("pane_height", strconv.Itoa(height))})
}

// run executes tmux commands and returns what they printed before done. Without
// done, a condition did not hold and nothing was written.
func (t *Terminal) run(ctx context.Context, stdin string, args ...string) (string, error) {
	stdout, stderr, err := t.tmux.input(ctx, stdin, t.socket, args...)
	// done is printed after the write: a later failure, such as tidying up a
	// pane the write closed, does not undo it.
	if err != nil && !strings.HasSuffix(stdout, done+"\n") {
		if noServer(stderr) || strings.Contains(stderr, "can't find pane") || strings.Contains(stderr, "no such pane") {
			return "", ErrNotSent
		}
		return "", fmt.Errorf("write to pane: %v: %s: %w", err, stderr, ErrUncertain)
	}
	out, ok := strings.CutSuffix(stdout, done+"\n")
	if !ok {
		return "", ErrNotSent
	}
	return out, nil
}

// readRows is a tmux script that puts every visible row into a pane option, by
// position. Copy mode is the one way formats can read a given row. tmux 3.4
// escapes dollar signs before letters, underscores, or braces when it prints
// an option. That includes a dollar sign at the end of a row before our
// separator. Encode dollars and the escape prefix before storing each row so
// the snapshot can round-trip without losing any distinction between rows.
func (t *Terminal) readRows(option, separator string, height int) string {
	const row = "#{s|~|~~|;s|[$]|~d|:copy_cursor_line}"
	target := " -t " + t.pane.PaneID
	var b strings.Builder
	b.WriteString("copy-mode" + target + "\n")
	b.WriteString("send-keys" + target + " -X top-line\n")
	b.WriteString("set-option -p" + target + " -F " + option + " \"" + row + "\"\n")
	for range height - 1 {
		b.WriteString("send-keys" + target + " -X cursor-down\n")
		b.WriteString("set-option -p" + target + " -a -F " + option + " \"" + separator + row + "\"\n")
	}
	b.WriteString("send-keys" + target + " -X cancel\n")
	return b.String()
}

// token is a name that nothing on a screen can have anticipated.
func token() (string, error) {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return "", errors.Join(err, ErrNotSent)
	}
	return "lunar_" + hex.EncodeToString(raw), nil
}

// Peek returns the visible screen without binding later writes to it.
// Polling avoids if-shell because tmux before 3.8 leaks its command list on
// each use, fixed upstream in tmux commit 1459c90a.
func (t *Terminal) Peek(ctx context.Context) (string, error) {
	verdict := all([]string{t.owned(), equals("pane_in_mode", "0")})
	// display-message applies strftime to formats. Take the percent prefix
	// from pane_id during format expansion, and compare against our own digits.
	verdict = strings.ReplaceAll(verdict, "%", "#{s|[0-9]+$||:pane_id}")
	out, err := t.run(ctx, "",
		"display-message", "-p", "-t", t.pane.PaneID, verdict, ";",
		"capture-pane", "-p", "-J", "-t", t.pane.PaneID, ";",
		"display-message", "-p", done)
	if err != nil {
		return "", err
	}
	frame, ok := strings.CutPrefix(out, "1\n")
	if !ok {
		return "", ErrNotSent
	}
	return frame, nil
}

// Frame returns the visible screen, without scrollback, with wrapped lines
// joined. Later writes require it to be unchanged.
func (t *Terminal) Frame(ctx context.Context) (string, error) {
	name, err := token()
	if err != nil {
		return "", err
	}
	target := " -t " + t.pane.PaneID
	out, err := t.run(ctx, "", "if-shell", "-F", "-t", t.pane.PaneID, t.owned(),
		"display-message -p"+target+" '#{pane_height}' ; display-message -p "+done)
	if err != nil {
		return "", err
	}
	height, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || height < 1 {
		return "", fmt.Errorf("pane height %q: %w", out, ErrUncertain)
	}
	option := "@" + name
	// One step captures the screen both as returned and as it is compared.
	script := "if-shell -F" + target + " '" + t.readable(height) + "' {\n" +
		"capture-pane -p -J" + target + "\n" +
		"display-message -p " + name + "\n" +
		t.readRows(option, name, height) +
		"display-message -p" + target + " \"#{" + option + "}\"\n" +
		"set-option -p -u" + target + " " + option + "\n" +
		"display-message -p " + done + "\n}\n"
	out, err = t.run(ctx, script, "source-file", "-")
	if err != nil {
		return "", err
	}
	frame, screen, ok := strings.Cut(out, name+"\n")
	if !ok {
		return "", fmt.Errorf("unrecognized capture: %w", ErrUncertain)
	}
	t.screen, t.height, t.separator = strings.TrimSuffix(screen, "\n"), height, name
	t.generation, t.styled = "", ""
	return frame, nil
}

// write runs a command that writes to the pane, only while it still shows the
// last frame read, if any. The server reads the rows, compares them and writes
// without taking more output from the program in between.
func (t *Terminal) write(ctx context.Context, command string) error {
	if t.height == 0 {
		_, err := t.run(ctx, "", "if-shell", "-F", "-t", t.pane.PaneID, t.owned(),
			command+" ; display-message -p "+done)
		return err
	}
	if t.styled != "" {
		// Older tmux cannot compare style in the final server-side format. This
		// catches changes before this read, but cannot close the following gap.
		current, err := t.unchanged(ctx, "capture-pane -p -e -J -t "+t.pane.PaneID)
		if err != nil {
			return err
		}
		if current != t.styled {
			return ErrNotSent
		}
	}
	_, err := t.unchanged(ctx, command)
	return err
}

// unchanged runs a command only while the pane still shows the last frame read,
// and returns what it printed.
func (t *Terminal) unchanged(ctx context.Context, command string) (string, error) {
	name, err := token()
	if err != nil {
		return "", err
	}
	target := " -t " + t.pane.PaneID
	seen, now := "@"+name+"_seen", "@"+name+"_now"
	script := "set-option -p" + target + " " + seen + " " + quoted(t.screen) + "\n" +
		"if-shell -F" + target + " '" + t.readable(t.height) + "' {\n" +
		t.readRows(now, t.separator, t.height) +
		"if-shell -F" + target + " '" + t.writeGuard(now, seen) + "' {\n" +
		command + "\ndisplay-message -p " + done + "\n}\n}\n" +
		"set-option -p -u" + target + " " + seen + "\n" +
		"set-option -p -u" + target + " " + now + "\n"
	return t.run(ctx, script, "source-file", "-")
}

// writeGuard is evaluated by the tmux server directly before the pane write.
// Comparing the generation catches both text and style redraws, including a
// redraw that happens while the row-reading commands execute.
func (t *Terminal) writeGuard(now, seen string) string {
	checks := []string{equals(now, "#{"+seen+"}")}
	if t.generation != "" {
		checks = append(checks, equals("pane_output_generation", t.generation))
	}
	return all(checks)
}

// Solid returns the last frame with its faint characters blanked, which is how a
// program draws a hint in an empty input box and never what was typed there. It
// returns ErrNotSent before a first Frame or once the screen has changed.
func (t *Terminal) Solid(ctx context.Context) (string, error) {
	if t.height == 0 {
		return "", ErrNotSent
	}
	name, err := token()
	if err != nil {
		return "", err
	}
	out, err := t.unchanged(ctx, "display-message -p -t "+t.pane.PaneID+" '#{pane_output_generation}'"+
		"\ndisplay-message -p "+name+
		"\ncapture-pane -p -e -J -t "+t.pane.PaneID+
		"\ndisplay-message -p "+name+
		"\ndisplay-message -p -t "+t.pane.PaneID+" '#{pane_output_generation}'")
	if err != nil {
		return "", err
	}
	before, rest, ok := strings.Cut(out, "\n"+name+"\n")
	if !ok {
		return "", fmt.Errorf("pane output generation unavailable: %w", ErrUncertain)
	}
	styled, after, ok := strings.Cut(rest, name+"\n")
	if !ok {
		return "", fmt.Errorf("unrecognized styled capture: %w", ErrUncertain)
	}
	generation, legacy, err := pairedGeneration(before, after)
	if err != nil {
		return "", err
	}
	if legacy {
		// pane_output_generation was introduced in tmux 3.8. Retain the
		// styled frame so older versions can make a best-effort prewrite check.
		t.generation, t.styled = "", styled
		return solid(styled), nil
	}
	t.generation, t.styled = generation, ""
	return solid(styled), nil
}

func pairedGeneration(before, after string) (string, bool, error) {
	before, after = strings.TrimSpace(before), strings.TrimSpace(after)
	if before == "" && after == "" {
		return "", true, nil
	}
	if before == "" || after == "" {
		return "", false, ErrGenerationUnavailable
	}
	if before != after {
		return "", false, fmt.Errorf("pane changed during styled capture: %w", ErrNotSent)
	}
	return after, false, nil
}

// sequence is an escape sequence of capture-pane -e; its first group holds the
// parameters of one that sets attributes.
var sequence = regexp.MustCompile("\x1b(?:\\[([0-9;:]*)m|\\[[0-?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)|[()].|.)|[\x0e\x0f]")

// solid drops the escape sequences of a styled capture and blanks what is faint.
func solid(styled string) string {
	var b strings.Builder
	faint := false
	text := func(s string) {
		for _, r := range s {
			if faint && r != '\n' {
				r = ' '
			}
			b.WriteRune(r)
		}
	}
	last := 0
	for _, m := range sequence.FindAllStringSubmatchIndex(styled, -1) {
		text(styled[last:m[0]])
		last = m[1]
		if m[2] < 0 {
			continue
		}
		params := strings.Split(styled[m[2]:m[3]], ";")
		for i := 0; i < len(params); i++ {
			switch params[i] {
			case "", "0", "22":
				faint = false
			case "2":
				faint = true
			case "38", "48", "58":
				// A color's own numbers are not attributes.
				if i+1 < len(params) && params[i+1] == "5" {
					i += 2
				} else if i+1 < len(params) && params[i+1] == "2" {
					i += 4
				}
			}
		}
	}
	text(styled[last:])
	return b.String()
}

// close ends the pane, only while it still shows the last frame read.
func (t *Terminal) close(ctx context.Context) error {
	return t.write(ctx, "kill-pane -t "+t.pane.PaneID)
}

// quoted makes any one line a literal argument in a tmux script.
func quoted(v string) string { return "'" + strings.ReplaceAll(v, "'", `'"'"'`) + "'" }

// all joins formats with "and".
func all(formats []string) string {
	joined := formats[0]
	for _, f := range formats[1:] {
		joined = "#{&&:" + joined + "," + f + "}"
	}
	return joined
}

// Keys presses keys named as tmux send-keys does, such as "Enter", "Up" and
// "Escape". They are never user text.
func (t *Terminal) Keys(ctx context.Context, keys ...string) error {
	for _, key := range keys {
		if key == "" || strings.Trim(key, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-") != "" {
			return fmt.Errorf("key %q: %w", key, ErrInvalid)
		}
	}
	return t.write(ctx, "send-keys -t "+t.pane.PaneID+" -- "+strings.Join(keys, " "))
}

// Paste inserts text as one paste, bracketed if the program asked for that. It
// passes through a tmux buffer, so it is never read as a command or key names.
func (t *Terminal) Paste(ctx context.Context, text string) error {
	buffer, err := token()
	if err != nil {
		return err
	}
	load := exec.CommandContext(ctx, t.tmux.bin, "-u", "-f", "/dev/null", "-S", t.socket, "load-buffer", "-b", buffer, "-")
	load.Stdin = strings.NewReader(text)
	if out, err := load.CombinedOutput(); err != nil {
		return fmt.Errorf("load paste: %v: %s: %w", err, out, ErrNotSent)
	}
	// -r keeps line feeds from becoming carriage returns, which would submit.
	err = t.write(ctx, "paste-buffer -p -r -d -b "+buffer+" -t "+t.pane.PaneID)
	if err != nil {
		// Best effort; the buffer is gone already if the paste happened.
		_, _, _ = t.tmux.command(ctx, t.socket, "delete-buffer", "-b", buffer)
	}
	return err
}
