package runs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// ErrNotSent means nothing was written: the run has no live pane of its own.
var ErrNotSent = errors.New("nothing was written to the pane")

// Terminal reads and writes the pane of one run. Every operation is checked by
// the tmux server, in one step with doing it, against the recorded identity of
// the pane and its process, so nothing reaches a reused pane or whatever follows
// the worker once it has exited.
type Terminal struct {
	tmux   tmux
	socket string
	runID  string
	pane   Pane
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
	return &Terminal{m.tmux, run.Socket, run.ID, run.Pane}, nil
}

const done = "lunar-done"

// guarded runs a tmux command only while the pane is still the run's.
func (t *Terminal) guarded(ctx context.Context, command string) (string, error) {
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

// Frame returns the visible screen, without scrollback.
func (t *Terminal) Frame(ctx context.Context) (string, error) {
	return t.guarded(ctx, "capture-pane -p -J -t "+t.pane.PaneID)
}

// Keys presses keys named as tmux send-keys does, such as "Enter", "Up" and
// "Escape". They are never user text.
func (t *Terminal) Keys(ctx context.Context, keys ...string) error {
	for _, key := range keys {
		if key == "" || strings.Trim(key, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-") != "" {
			return fmt.Errorf("key %q: %w", key, ErrInvalid)
		}
	}
	_, err := t.guarded(ctx, "send-keys -t "+t.pane.PaneID+" -- "+strings.Join(keys, " "))
	return err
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
	_, err := t.guarded(ctx, "paste-buffer -p -r -d -b "+buffer+" -t "+t.pane.PaneID)
	if err != nil {
		// Best effort; the buffer is gone already if the paste happened.
		_, _, _ = t.tmux.command(ctx, t.socket, "delete-buffer", "-b", buffer)
	}
	return err
}
