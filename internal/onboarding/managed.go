package onboarding

import (
	"context"
	"errors"
	"net/url"
	"strings"
)

// launchManagedLocked starts the action's driver. The runtime slot is held
// until the driver returns, which by contract is after its children are
// reaped; callbacks check f.done under the lock.
func (c *Controller) launchManagedLocked(f *flow) {
	f.started = true
	drv := c.opts.Drivers[f.action.ID]
	if drv == nil {
		c.finishLocked(f, Event{Kind: EventFailure, Reason: ReasonFailed})
		c.releaseLocked(f)
		return
	}
	f.answers = make(chan string, 1)
	go func() {
		err := drv(f.ctx, &handle{c: c, f: f})
		switch {
		case err == nil:
			c.complete(f, true)
		default:
			ev := Event{Kind: EventFailure, Reason: ReasonFailed}
			var se *StepError
			if errors.As(err, &se) {
				ev.Reason, ev.Detail = se.Reason, se.Detail
				if c.opts.Headless {
					ev.Command, ev.Port = se.Command, se.Port
				} else if se.Command != "" {
					ev.Detail += " In a terminal, run: " + se.Command
				}
			}
			c.end(f, ev)
		}
		c.mu.Lock()
		c.releaseLocked(f)
		c.mu.Unlock()
	}()
}

// answerLocked hands a user answer to the waiting driver.
func (c *Controller) answerLocked(f *flow, value string) error {
	switch f.event.Kind {
	case EventInput:
		if f.event.Masked {
			f.secrets = append(f.secrets, value)
		}
	case EventChoice:
		ok := false
		for _, ch := range f.event.Choices {
			if ch.Action == value {
				ok = true
			}
		}
		if !ok {
			return ErrNotExpecting
		}
	default:
		return ErrNotExpecting
	}
	select {
	case f.answers <- value:
		f.pending = ""
		f.event = Event{Kind: EventBrowser} // waiting on the driver
		return nil
	default:
		return ErrNotExpecting
	}
}

type handle struct {
	c *Controller
	f *flow
}

func (h *handle) Path() string { return h.f.path }

func (h *handle) Publish(ev Event) error {
	// First, as a page on the loopback itself is often plain http.
	if port, ok := callback(ev.URL); ok && h.c.opts.Headless {
		return &StepError{Reason: ReasonCallback, Port: port,
			Detail: "This sign-in method sends your browser back to the machine it runs on, which your browser cannot reach."}
	}
	if ev.Kind == EventBrowser && ev.URL != "" && !safeLink(ev.URL) {
		return errors.New("onboarding: unsafe link")
	}
	h.c.mu.Lock()
	defer h.c.mu.Unlock()
	if h.f.done {
		return context.Canceled
	}
	ev.Question = ""
	h.f.pending = ""
	h.f.event = h.redactLocked(ev)
	return nil
}

func (h *handle) Ask(ctx context.Context, ev Event) (string, error) {
	if ev.Kind != EventChoice && ev.Kind != EventInput {
		return "", errors.New("onboarding: not a question")
	}
	h.c.mu.Lock()
	if h.f.done {
		h.c.mu.Unlock()
		return "", context.Canceled
	}
	select { // drop any stale answer
	case <-h.f.answers:
	default:
	}
	ev.Question = newToken()
	h.f.pending = ev.Question
	h.f.event = h.redactLocked(ev)
	h.c.mu.Unlock()
	select {
	case v := <-h.f.answers:
		return v, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (h *handle) redactLocked(ev Event) Event {
	ev.URL, ev.Code = redact(ev.URL, h.f.secrets), redact(ev.Code, h.f.secrets)
	ev.Label, ev.Detail = redact(ev.Label, h.f.secrets), redact(ev.Detail, h.f.secrets)
	return ev
}

// safeLink accepts only https URLs without credentials or control characters.
func safeLink(raw string) bool {
	if strings.ContainsFunc(raw, func(r rune) bool { return r < 0x20 || r == 0x7f || r == ' ' }) {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.User == nil && u.Hostname() != ""
}
