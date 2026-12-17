package folderpick

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fake puts a scripted osascript alone on PATH.
func fake(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "osascript"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func TestPick(t *testing.T) {
	p := New()
	defer p.Close()

	argsFile := filepath.Join(t.TempDir(), "args")
	fake(t, `printf '%s\n' "$@" > '`+argsFile+`'; printf '/Users/x/my project /\n'`)
	if got, err := p.Pick(context.Background()); err != nil || got != "/Users/x/my project /" {
		t.Errorf("choice: %q, %v", got, err)
	}
	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if slices.Contains(got, "activate") {
		t.Errorf("osascript args include activate: %q", got)
	}
	if !slices.Contains(got, `POSIX path of (choose folder with prompt "Choose a folder for Lunar")`) {
		t.Errorf("osascript args lack the choose-folder script: %q", got)
	}
	fake(t, `echo 'execution error: User canceled. (-128)' >&2; exit 1`)
	if _, err := p.Pick(context.Background()); !errors.Is(err, ErrCancelled) {
		t.Errorf("cancel: %v", err)
	}
	fake(t, `echo 'execution error: no (-1713)' >&2; exit 1`)
	if _, err := p.Pick(context.Background()); err == nil || errors.Is(err, ErrCancelled) {
		t.Errorf("failure: %v", err)
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := p.Pick(context.Background()); !errors.Is(err, ErrUnsupported) {
		t.Errorf("no osascript: %v", err)
	}
}

func TestCloseDismissesOpenChooser(t *testing.T) {
	started := filepath.Join(t.TempDir(), "started")
	fake(t, ": > '"+started+"'; exec /bin/sleep 60")
	p := New()
	done := make(chan error, 1)
	go func() {
		_, err := p.Pick(context.Background())
		done <- err
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("chooser did not start")
		}
	}
	if _, err := p.Pick(context.Background()); !errors.Is(err, ErrBusy) {
		t.Errorf("second chooser: %v", err)
	}
	p.Close()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("dismissed chooser: %v", err)
	}
	if _, err := p.Pick(context.Background()); !errors.Is(err, context.Canceled) {
		t.Errorf("after close: %v", err)
	}
}

func TestPickWithAHostsChooser(t *testing.T) {
	var answer string
	var failure error
	p := NewWith(func(context.Context) (string, error) { return answer, failure })
	answer = "/a b"
	if got, err := p.Pick(context.Background()); got != "/a b" || err != nil {
		t.Errorf("choice: %q, %v", got, err)
	}
	answer = ""
	if _, err := p.Pick(context.Background()); err == nil {
		t.Error("no path was accepted")
	}
	failure = ErrCancelled
	if _, err := p.Pick(context.Background()); !errors.Is(err, ErrCancelled) {
		t.Errorf("cancel: %v", err)
	}
	p.Close()
	failure = errors.New("shown after close")
	if _, err := p.Pick(context.Background()); !errors.Is(err, context.Canceled) {
		t.Errorf("after close: %v", err)
	}
}
