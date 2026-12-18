package desktop

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// clickRig records what following clicks did: "show" for the window and
// "open profile card run" for the page, which takes commands once ready is set.
type clickRig struct {
	*clicks
	mu     sync.Mutex
	did    []string
	ready  bool
	broken bool
	warned []string
}

func newClickRig() *clickRig {
	r := &clickRig{}
	r.clicks = newClicks(func() { r.log("show") }, func(_ context.Context, profile, card, run string) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.broken {
			return errors.New("lunarHost.open threw")
		}
		if !r.ready {
			return errNotReady
		}
		r.did = append(r.did, "open "+profile+" "+card+" "+run)
		return nil
	}, func(err error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.warned = append(r.warned, err.Error())
	})
	r.retry = time.Millisecond
	r.setTarget(func(_ context.Context, profile, card, run string) (string, string, string, bool) {
		switch {
		case card == "gone", profile == "deleted", profile == "":
			return "", "", "", false
		case run == "stale":
			return profile, card, "", true
		}
		return profile, card, run, true
	})
	return r
}

func (r *clickRig) log(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.did = append(r.did, s)
}

func (r *clickRig) set(fn func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn()
}

func (r *clickRig) done() string {
	r.pending.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.did, ", ")
}

func TestClickWaitsForTheAppAndThePage(t *testing.T) {
	r := newClickRig()
	r.click("pa", "c1", "r1")
	time.Sleep(10 * time.Millisecond)
	if got := r.done2(); got != "" {
		t.Fatalf("before the app runs: %q", got)
	}
	r.start()
	time.Sleep(10 * time.Millisecond)
	r.set(func() { r.ready = true })
	if got := r.done(); got != "show, open pa c1 r1" {
		t.Fatalf("got %q", got)
	}
}

// done2 is what was done so far, without waiting.
func (r *clickRig) done2() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.did, ", ")
}

func TestClickOnStaleTargets(t *testing.T) {
	r := newClickRig()
	r.ready = true
	r.start()
	r.click("pa", "gone", "r1")
	if got := r.done(); got != "show" {
		t.Fatalf("a card that is gone shows the window only: %q", got)
	}
	r.click("pa", "c1", "stale")
	if got := r.done(); got != "show, show, open pa c1 " {
		t.Fatalf("a run that is gone opens its card: %q", got)
	}
}

func TestALaterClickReplacesAWaitingOne(t *testing.T) {
	r := newClickRig()
	r.start()
	r.click("pa", "c1", "r1")
	time.Sleep(10 * time.Millisecond)
	r.click("pa", "c2", "r2")
	time.Sleep(10 * time.Millisecond)
	r.set(func() { r.ready = true })
	if got := r.done(); !strings.HasSuffix(got, "open pa c2 r2") || strings.Contains(got, "c1") {
		t.Fatalf("got %q", got)
	}
}

func TestClicksEndWithTheApp(t *testing.T) {
	r := newClickRig()
	r.click("pa", "c1", "r1")
	r.close()
	r.start()
	if got := r.done(); got != "" {
		t.Fatalf("a click before the app ran, after Quit: %q", got)
	}
	r = newClickRig()
	r.start()
	r.click("pa", "c1", "r1")
	time.Sleep(10 * time.Millisecond)
	r.close()
	if got := r.done(); got != "show" {
		t.Fatalf("waiting for the page at Quit: %q", got)
	}
	r.click("pa", "c2", "r2")
	if got := r.done(); got != "show" {
		t.Fatalf("a click after Quit: %q", got)
	}
}

func TestClickGivesUp(t *testing.T) {
	r := newClickRig()
	r.start()
	r.broken = true
	r.click("pa", "c1", "r1")
	if got := r.done(); got != "show" || len(r.warned) != 1 {
		t.Fatalf("a page that fails: %q %v", got, r.warned)
	}
	r = newClickRig()
	r.limit = 20 * time.Millisecond
	r.start()
	r.click("pa", "c1", "r1")
	if got := r.done(); got != "show" || len(r.warned) != 1 || !strings.Contains(r.warned[0], "not ready") {
		t.Fatalf("a page that never gets ready: %q %v", got, r.warned)
	}
}

// A click names its profile, which the page gets with the card and run: the
// page switches to it if it shows another. A deleted profile, or a notification
// that names none, only shows the window, and nothing of another profile is
// opened in its place.
func TestClickCarriesItsProfile(t *testing.T) {
	r := newClickRig()
	r.ready = true
	r.start()
	r.click("pb", "c1", "r1")
	if got := r.done(); got != "show, open pb c1 r1" {
		t.Fatalf("a click of another profile: %q", got)
	}
	r.click("deleted", "c1", "r1")
	if got := r.done(); got != "show, open pb c1 r1, show" {
		t.Fatalf("a click of a deleted profile: %q", got)
	}
	r.click("", "c1", "r1")
	if got := r.done(); got != "show, open pb c1 r1, show, show" {
		t.Fatalf("a click without a profile: %q", got)
	}
}

// A click that launched the app, for a profile other than the one the app
// shows first, waits for the app and the page and is then handed to the page
// once: a page that answers "not ready" while it switches is asked again, and
// the next page takes it.
func TestColdLaunchClickOfAnotherProfile(t *testing.T) {
	r := newClickRig()
	r.click("pb", "c1", "r1")
	time.Sleep(5 * time.Millisecond)
	r.start()
	time.Sleep(10 * time.Millisecond) // a few "not ready" answers
	r.set(func() { r.ready = true })
	if got := r.done(); got != "show, open pb c1 r1" || len(r.warned) != 0 {
		t.Fatalf("got %q %v", got, r.warned)
	}
}

// A switch that the page refuses (a dialog is open, a save failed, the profile
// became unavailable) is not tried again behind the person's back: the page
// says why, and the app only logs it.
func TestClickWhoseSwitchFailsIsNotRepeated(t *testing.T) {
	r := newClickRig()
	r.start()
	r.set(func() { r.broken = true })
	r.click("pb", "c1", "r1")
	if got := r.done(); got != "show" || len(r.warned) != 1 {
		t.Fatalf("got %q %v", got, r.warned)
	}
}
