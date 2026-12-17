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
// "open card run" for the page, which takes commands once ready is set.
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
	r.clicks = newClicks(func() { r.log("show") }, func(_ context.Context, card, run string) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.broken {
			return errors.New("lunarHost.open threw")
		}
		if !r.ready {
			return errNotReady
		}
		r.did = append(r.did, "open "+card+" "+run)
		return nil
	}, func(err error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.warned = append(r.warned, err.Error())
	})
	r.retry = time.Millisecond
	r.setTarget(func(_ context.Context, card, run string) (string, string, bool) {
		switch {
		case card == "gone":
			return "", "", false
		case run == "stale":
			return card, "", true
		}
		return card, run, true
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
	r.click("c1", "r1")
	time.Sleep(10 * time.Millisecond)
	if got := r.done2(); got != "" {
		t.Fatalf("before the app runs: %q", got)
	}
	r.start()
	time.Sleep(10 * time.Millisecond)
	r.set(func() { r.ready = true })
	if got := r.done(); got != "show, open c1 r1" {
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
	r.click("gone", "r1")
	if got := r.done(); got != "show" {
		t.Fatalf("a card that is gone shows the window only: %q", got)
	}
	r.click("c1", "stale")
	if got := r.done(); got != "show, show, open c1 " {
		t.Fatalf("a run that is gone opens its card: %q", got)
	}
}

func TestALaterClickReplacesAWaitingOne(t *testing.T) {
	r := newClickRig()
	r.start()
	r.click("c1", "r1")
	time.Sleep(10 * time.Millisecond)
	r.click("c2", "r2")
	time.Sleep(10 * time.Millisecond)
	r.set(func() { r.ready = true })
	if got := r.done(); !strings.HasSuffix(got, "open c2 r2") || strings.Contains(got, "c1") {
		t.Fatalf("got %q", got)
	}
}

func TestClicksEndWithTheApp(t *testing.T) {
	r := newClickRig()
	r.click("c1", "r1")
	r.close()
	r.start()
	if got := r.done(); got != "" {
		t.Fatalf("a click before the app ran, after Quit: %q", got)
	}
	r = newClickRig()
	r.start()
	r.click("c1", "r1")
	time.Sleep(10 * time.Millisecond)
	r.close()
	if got := r.done(); got != "show" {
		t.Fatalf("waiting for the page at Quit: %q", got)
	}
	r.click("c2", "r2")
	if got := r.done(); got != "show" {
		t.Fatalf("a click after Quit: %q", got)
	}
}

func TestClickGivesUp(t *testing.T) {
	r := newClickRig()
	r.start()
	r.broken = true
	r.click("c1", "r1")
	if got := r.done(); got != "show" || len(r.warned) != 1 {
		t.Fatalf("a page that fails: %q %v", got, r.warned)
	}
	r = newClickRig()
	r.limit = 20 * time.Millisecond
	r.start()
	r.click("c1", "r1")
	if got := r.done(); got != "show" || len(r.warned) != 1 || !strings.Contains(r.warned[0], "not ready") {
		t.Fatalf("a page that never gets ready: %q %v", got, r.warned)
	}
}
