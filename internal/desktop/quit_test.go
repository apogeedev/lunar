package desktop

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func TestSaveRunsAllInOrderAndCanBeRepeated(t *testing.T) {
	q := newQuit()
	var ran []string
	full := errors.New("disk full")
	q.saves = []func(context.Context) error{
		func(context.Context) error { ran = append(ran, "page"); return full },
		func(context.Context) error { ran = append(ran, "host"); return nil },
	}
	if err := q.save(); !errors.Is(err, full) {
		t.Errorf("save: %v", err)
	}
	full = nil
	if err := q.save(); err != nil {
		t.Errorf("second save: %v", err)
	}
	if want := []string{"page", "host", "page", "host"}; !slices.Equal(ran, want) {
		t.Errorf("ran %v, want %v", ran, want)
	}
	select {
	case <-q.done:
		t.Error("saving shut the app down")
	default:
	}
}

func TestSaveIsBounded(t *testing.T) {
	for name, tc := range map[string]struct {
		save func(context.Context) error
		want string // in the error; none if empty
		took time.Duration
	}{
		"slow":                {func(context.Context) error { time.Sleep(4 * time.Second); return nil }, "", 4 * time.Second},
		"too slow":            {func(ctx context.Context) error { <-ctx.Done(); return errors.New("drafts") }, "drafts", saveTimeout},
		"ignores the context": {func(context.Context) error { time.Sleep(time.Minute); return nil }, "too long", saveTimeout + 100*time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := newQuit()
				q.saves = []func(context.Context) error{tc.save}
				start := time.Now()
				err := q.save()
				if took := time.Since(start); took != tc.took {
					t.Errorf("took %v, want %v", took, tc.took)
				}
				if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
					t.Errorf("error %v, want %q", err, tc.want)
				}
				time.Sleep(time.Minute) // the test may not leave goroutines
			})
		})
	}
}

// A request that waits for a dialog ends with the dialog, not after the grace
// period, and the stores close after the last request.
func TestShutDownOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQuit()
		var mu sync.Mutex
		var ran []string
		step := func(name string) { mu.Lock(); defer mu.Unlock(); ran = append(ran, name) }
		dialog := make(chan struct{})
		q.cancel = func() { step("cancel"); close(dialog); time.Sleep(time.Second) }
		q.drain = func() bool { <-dialog; step("drain"); return true }
		q.stop = func() error { step("stop"); return errors.New("close board") }
		var reported error
		q.report = func(err error) { reported = err }

		start := time.Now()
		var callers sync.WaitGroup
		for range 3 {
			callers.Go(func() { <-q.shutDown() })
		}
		callers.Wait()
		if took := time.Since(start); took != 0 {
			t.Errorf("took %v", took)
		}
		if want := []string{"cancel", "drain", "stop"}; !slices.Equal(ran, want) {
			t.Errorf("ran %v, want %v", ran, want)
		}
		if reported == nil || !strings.Contains(reported.Error(), "close board") {
			t.Errorf("reported %v", reported)
		}
		time.Sleep(time.Minute)
	})
}

func TestShutDownGivesUpOnAStopThatHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := newQuit()
		q.stop = func() error { time.Sleep(time.Hour); return nil }
		var reported error
		q.report = func(err error) { reported = err }
		start := time.Now()
		<-q.shutDown()
		if took := time.Since(start); took != stopTimeout || reported == nil {
			t.Errorf("took %v, reported %v", took, reported)
		}
		time.Sleep(time.Hour)
	})
}

func TestRestartRequiresCleanShutdown(t *testing.T) {
	for _, name := range []string{"success", "signal", "stale", "cancel timeout", "drain timeout", "stop timeout", "stop error"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := newQuit()
				q.cancel = func() {
					if name == "cancel timeout" {
						time.Sleep(time.Minute)
					}
				}
				q.drain = func() bool { return name != "drain timeout" }
				q.stop = func() error {
					if name == "stop timeout" {
						time.Sleep(time.Minute)
					}
					if name == "stop error" {
						return errors.New("lock")
					}
					return nil
				}
				<-q.shutDown()
				r := Restart{Valid: func() bool { return name != "stale" }}
				if q.authorized(r, func() bool { return name == "signal" }) != (name == "success") {
					t.Fatal(name)
				}
				time.Sleep(time.Minute)
			})
		})
	}
}
