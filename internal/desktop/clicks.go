package desktop

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	clickRetry = 200 * time.Millisecond
	// clickLimit bounds following a click, which includes waiting for the page
	// of an app that the click has just started.
	clickLimit = 30 * time.Second
)

// errNotReady is a page that cannot take a command yet: not loaded, or loaded
// without its scripts.
var errNotReady = errors.New("the window is not ready")

// Target says what a click on the notification about run of card of the profile
// opens: the profile, which may be another than the one shown, and in it a run
// of a card, the card's conversation with run empty, or nothing (ok false), as
// for a card or a profile that is gone. profile is empty for a notification
// that named none. It is set by the host's user and reads the stores.
type Target func(ctx context.Context, profile, card, run string) (string, string, string, bool)

// clicks follows clicks on notifications: it shows the window and, once the page
// can take it, has it open what was clicked, switching to its profile first if
// another is shown. A later click replaces one still waiting. Clicks wait for
// start, which comes once the app runs, and end with close.
type clicks struct {
	activate func()
	open     func(ctx context.Context, profile, card, run string) error // errNotReady to try again
	warn     func(error)
	retry    time.Duration
	limit    time.Duration

	mu      sync.Mutex
	target  Target
	latest  int
	started chan struct{}
	start   func()
	closed  chan struct{}
	close   func()
	pending sync.WaitGroup
}

func newClicks(activate func(), open func(context.Context, string, string, string) error, warn func(error)) *clicks {
	c := &clicks{activate: activate, open: open, warn: warn, retry: clickRetry, limit: clickLimit,
		started: make(chan struct{}), closed: make(chan struct{})}
	c.start = sync.OnceFunc(func() { close(c.started) })
	c.close = sync.OnceFunc(func() { close(c.closed) })
	return c
}

func (c *clicks) setTarget(t Target) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.target = t
}

// click takes a click on the notification about run of card of profile. Any
// goroutine.
func (c *clicks) click(profile, card, run string) {
	c.mu.Lock()
	c.latest++
	n := c.latest
	c.mu.Unlock()
	c.pending.Go(func() { c.follow(n, profile, card, run) })
}

// current says whether the click numbered n is the latest, and the app goes on.
func (c *clicks) current(n int) bool {
	select {
	case <-c.closed:
		return false
	default:
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return n == c.latest
}

func (c *clicks) follow(n int, profile, card, run string) {
	select {
	case <-c.started:
	case <-c.closed:
		return
	}
	if !c.current(n) {
		return
	}
	c.activate()
	c.mu.Lock()
	target := c.target
	c.mu.Unlock()
	if target == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.limit)
	defer cancel()
	profile, card, run, ok := target(ctx, profile, card, run)
	if !ok {
		return
	}
	for c.current(n) {
		err := c.open(ctx, profile, card, run)
		if err == nil {
			return
		}
		if !errors.Is(err, errNotReady) {
			c.warn(fmt.Errorf("open a notification: %w", err))
			return
		}
		select {
		case <-ctx.Done():
			c.warn(fmt.Errorf("open a notification: %w", err))
			return
		case <-c.closed:
			return
		case <-time.After(c.retry):
		}
	}
}
