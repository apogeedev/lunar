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

// Terminal reads and writes the pane of one run. Every operation is checked by
// the tmux server, in one step with doing it, against the recorded identity of
// the pane and its process, so nothing reaches a reused pane or whatever follows
// the worker once it has exited.
//
// Once Frame has been called, Keys and Paste are checked in the same step against
// the screen it last returned, and write nothing if that has changed: what was
// recognized in a frame is still what receives the input. Rows are compared by
// content and by where each first appears, so text added only on rows that
// repeat an earlier one, such as blank rows, goes unnoticed. A Terminal is not
// safe for concurrent use.
type Terminal struct {
	tmux   tmux
	socket string
	runID  string
	pane   Pane
	// rows is the screen of the last frame, nil before the first one.
	rows []string
}

// Terminal returns the pane of a live run.
func (m *Manager) Terminal(ctx context.Context, id string) (*Terminal, error) {
	run, err := m.store.run(ctx, id)
	if err != nil {
		return nil, err
	}
	if !run.Live() || run.Disconnected || run.Pane.PaneID == "" || run.Pane.PanePID == 0 {
		return nil, ErrNotSent
	}
	return &Terminal{tmux: m.tmux, socket: run.Socket, runID: run.ID, pane: run.Pane}, nil
}

const done = "lunar-done"

// guarded runs a tmux command only while the pane is still the run's and, if
// screen is a format, while that holds.
func (t *Terminal) guarded(ctx context.Context, screen, command string) (string, error) {
	owned := equals(marker, t.runID)
	for _, c := range []string{
		equals("pid", strconv.Itoa(t.pane.ServerPID)),
		equals("session_id", t.pane.SessionID),
		equals("pane_id", t.pane.PaneID),
		equals("pane_pid", strconv.Itoa(t.pane.PanePID)),
		equals("pane_dead", "0"),
	} {
		owned = "#{&&:" + owned + "," + c + "}"
	}
	if screen != "" {
		owned = "#{&&:" + owned + "," + screen + "}"
	}
	stdout, stderr, err := t.tmux.command(ctx, t.socket, "if-shell", "-F", "-t", t.pane.PaneID, owned,
		command+" ; display-message -p "+done)
	if err != nil {
		if noServer(stderr) || strings.HasPrefix(stderr, "can't find pane") {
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

// Frame returns the visible screen, without scrollback. Later writes require it
// to be unchanged.
func (t *Terminal) Frame(ctx context.Context) (string, error) {
	// One step captures the screen both as returned, with wrapped lines joined,
	// and row by row as it is compared.
	const split = "lunar-rows"
	target := " -t " + t.pane.PaneID
	out, err := t.guarded(ctx, "", "capture-pane -p -J"+target+
		" ; display-message -p "+split+" ; capture-pane -p"+target)
	if err != nil {
		return "", err
	}
	i := strings.LastIndex(out, split+"\n")
	if i < 0 {
		return "", fmt.Errorf("unrecognized capture: %w", ErrUncertain)
	}
	t.rows = strings.Split(strings.TrimSuffix(out[i+len(split)+1:], "\n"), "\n")
	return out[:i], nil
}

// write runs a command that writes to the pane, only while it still shows the
// last frame read, if any.
//
// The check searches the screen for each distinct row and requires it to be
// first found where it was. The patterns go through pane options, so that
// nothing on screen is read as part of the format; they are named apart for each
// write and removed after it.
func (t *Terminal) write(ctx context.Context, command string) error {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return errors.Join(err, ErrNotSent)
	}
	var checks, set, unset []string
	size := 0
	flush := func() error {
		if len(set) == 0 {
			return nil
		}
		_, stderr, err := t.tmux.command(ctx, t.socket, set...)
		set, size = nil, 0
		if err != nil {
			return fmt.Errorf("remember screen: %v: %s: %w", err, stderr, ErrNotSent)
		}
		return nil
	}
	defer func() {
		if len(unset) > 0 {
			// Best effort: the options go with the pane at the latest.
			_, _, _ = t.tmux.command(context.WithoutCancel(ctx), t.socket, unset...)
		}
	}()
	seen := map[string]bool{}
	for i, row := range t.rows {
		row = strings.TrimRight(row, " ")
		if seen[row] {
			continue
		}
		seen[row] = true
		option := "@lunar_" + hex.EncodeToString(raw) + "_" + strconv.Itoa(i)
		pattern := "^" + regexp.QuoteMeta(row) + " *$"
		// A tmux client message is limited to about 16 KiB.
		if size+len(pattern) > 8<<10 {
			if err := flush(); err != nil {
				return err
			}
		}
		if len(set) > 0 {
			set = append(set, ";")
		}
		set = append(set, "set-option", "-p", "-t", t.pane.PaneID, option, argument(pattern))
		size += len(pattern) + 128
		if len(unset) > 0 {
			unset = append(unset, ";")
		}
		unset = append(unset, "set-option", "-p", "-u", "-t", t.pane.PaneID, option)
		checks = append(checks, equals("C/r:#{"+option+"}", strconv.Itoa(i+1)))
	}
	if err := flush(); err != nil {
		return err
	}
	screen := ""
	if len(checks) > 0 {
		screen = all(checks)
	}
	_, err := t.guarded(ctx, screen, command)
	return err
}

// all joins formats with "and", as a shallow tree: tmux limits nesting.
func all(formats []string) string {
	if len(formats) == 1 {
		return formats[0]
	}
	half := len(formats) / 2
	return "#{&&:" + all(formats[:half]) + "," + all(formats[half:]) + "}"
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
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return errors.Join(err, ErrNotSent)
	}
	buffer := "lunar-" + hex.EncodeToString(raw)
	load := exec.CommandContext(ctx, t.tmux.bin, "-u", "-f", "/dev/null", "-S", t.socket, "load-buffer", "-b", buffer, "-")
	load.Stdin = strings.NewReader(text)
	if out, err := load.CombinedOutput(); err != nil {
		return fmt.Errorf("load paste: %v: %s: %w", err, out, ErrNotSent)
	}
	// -r keeps line feeds from becoming carriage returns, which would submit.
	err := t.write(ctx, "paste-buffer -p -r -d -b "+buffer+" -t "+t.pane.PaneID)
	if err != nil {
		// Best effort; the buffer is gone already if the paste happened.
		_, _, _ = t.tmux.command(ctx, t.socket, "delete-buffer", "-b", buffer)
	}
	return err
}
