//go:build desktop

package desktop

import (
	"context"
	"errors"
	"sync"
	"testing"
)

// Exercise the actual ShouldQuit callback without creating a window, showing
// a prompt, or asking AppKit to terminate the test process.
func TestRestartScope(t *testing.T) {
	for _, name := range []string{"success", "refused", "save failed", "switched", "signal", "stop failed"} {
		t.Run(name, func(t *testing.T) {
			h := newHost(Options{})
			var ordinary, stops int
			h.quit.saves[0] = func(context.Context) error { ordinary++; return nil }
			h.quit.stop = func() error {
				stops++
				if name == "stop failed" {
					return errors.New("close")
				}
				return nil
			}
			valid := true
			var once sync.Once
			var decided, approved bool
			r := &restartAttempt{Restart: Restart{
				Valid:  func() bool { return valid },
				Finish: func(ok bool) { once.Do(func() { decided = true; approved = ok }) },
			}, save: func(context.Context) error {
				switch name {
				case "save failed":
					return errors.New("draft")
				case "switched":
					valid = false
				case "signal":
					h.signaled.Store(true)
				}
				return nil
			}}
			h.terminateForRestart(r, func() {
				if name == "refused" {
					return
				}
				if h.shouldQuit() != (name == "success" || name == "stop failed") {
					t.Error("unexpected termination decision")
				}
			})
			if !decided || approved != (name == "success") || h.restart != nil || ordinary != 0 {
				t.Fatal(decided, approved, h.restart, ordinary)
			}
			if stops == 0 {
				if !h.shouldQuit() || ordinary != 1 || approved {
					t.Fatal("ordinary Quit inherited restart")
				}
			}
			if stops != 1 {
				t.Fatal(stops)
			}
		})
	}
}
