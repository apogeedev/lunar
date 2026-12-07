// Package folderpick asks the person for a directory with the macOS chooser.
package folderpick

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

var (
	ErrCancelled   = errors.New("folder choice cancelled")
	ErrBusy        = errors.New("a folder chooser is already open")
	ErrUnsupported = errors.New("no native folder chooser on this system")
)

// The script is fixed: nothing from a request reaches it.
var args = []string{
	"-e", "activate",
	"-e", `POSIX path of (choose folder with prompt "Choose a folder for Lunar")`,
}

// Picker shows one chooser at a time.
type Picker struct {
	open   sync.Mutex // held while a chooser is showing
	ctx    context.Context
	cancel context.CancelFunc
}

// New returns a Picker that runs the osascript found on PATH.
func New() *Picker {
	ctx, cancel := context.WithCancel(context.Background())
	return &Picker{ctx: ctx, cancel: cancel}
}

// Close dismisses an open chooser, waits for it to end and refuses later ones.
func (p *Picker) Close() {
	p.cancel()
	p.open.Lock()
	defer p.open.Unlock()
}

// Pick waits for the person to choose a directory and returns its path.
// Cancelling ctx dismisses the chooser.
func (p *Picker) Pick(ctx context.Context) (string, error) {
	if !p.open.TryLock() {
		return "", ErrBusy
	}
	defer p.open.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(p.ctx, cancel)()
	if p.ctx.Err() != nil {
		return "", context.Canceled
	}

	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "osascript", args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case errors.Is(err, exec.ErrNotFound):
		return "", ErrUnsupported
	// AppleScript's "user canceled" number, whatever the system language.
	case err != nil && strings.Contains(stderr.String(), "(-128)"):
		return "", ErrCancelled
	case err != nil:
		return "", fmt.Errorf("folder chooser: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	// Only the line ending is osascript's; a name may end in a space.
	path := strings.TrimSuffix(stdout.String(), "\n")
	if path == "" {
		return "", errors.New("folder chooser returned no path")
	}
	return path, nil
}
