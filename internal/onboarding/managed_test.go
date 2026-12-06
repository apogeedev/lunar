package onboarding

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func managedController(t *testing.T, drv Driver, signedIn func() bool) *Controller {
	t.Helper()
	c, _ := fakeCLI(t, "", signedIn, Options{Drivers: map[string]Driver{"opencode.login": drv}})
	return c
}

func TestManagedFlowChoiceInputBrowserSuccess(t *testing.T) {
	var got struct{ choice, key string }
	drv := func(ctx context.Context, h Handle) error {
		v, err := h.Ask(ctx, Event{Kind: EventChoice, Label: "Provider", Choices: []Choice{{"a", "A"}, {"b", "B"}}})
		if err != nil {
			return err
		}
		got.choice = v
		k, err := h.Ask(ctx, Event{Kind: EventInput, Label: "API key", Masked: true})
		if err != nil {
			return err
		}
		got.key = k
		// A driver echoing the secret must not leak it.
		return h.Publish(Event{Kind: EventBrowser, URL: "https://example.test/x?k=" + k, Detail: "key " + k})
	}
	c := managedController(t, drv, func() bool { return true })
	st, err := c.Start(context.Background(), "opencode", "opencode.login")
	if err != nil {
		t.Fatal(err)
	}
	wait(t, c, st.Flow, func(s Status) bool { return s.Event.Kind == EventChoice })
	if err := c.Input(st.Flow, st.Nonce, "zzz"); err != ErrNotExpecting {
		t.Fatalf("unoffered choice accepted: %v", err)
	}
	if err := c.Input(st.Flow, "wrong", "a"); err != ErrBadNonce {
		t.Fatalf("wrong nonce: %v", err)
	}
	if err := c.Input(st.Flow, st.Nonce, "b"); err != nil {
		t.Fatal(err)
	}
	in := wait(t, c, st.Flow, func(s Status) bool { return s.Event.Kind == EventInput })
	if !in.Event.Masked {
		t.Fatal("secret input not masked")
	}
	if err := c.Input(st.Flow, st.Nonce, secret); err != nil {
		t.Fatal(err)
	}
	done := wait(t, c, st.Flow, func(s Status) bool { return s.Done })
	if done.Event.Kind != EventSuccess || got.choice != "b" || got.key != secret {
		t.Fatalf("%+v %+v", done, got)
	}
	if b, _ := marshal(done); strings.Contains(b, secret) {
		t.Fatalf("secret in status: %s", b)
	}
}

func TestManagedRedactsPublishedSecretAndRejectsUnsafeLinks(t *testing.T) {
	published := make(chan error, 1)
	drv := func(ctx context.Context, h Handle) error {
		k, _ := h.Ask(ctx, Event{Kind: EventInput, Label: "key", Masked: true})
		if err := h.Publish(Event{Kind: EventBrowser, URL: "http://example.test/"}); err == nil {
			published <- errors.New("http link accepted")
			return nil
		}
		if err := h.Publish(Event{Kind: EventBrowser, URL: "https://user:pw@example.test/"}); err == nil {
			published <- errors.New("credential link accepted")
			return nil
		}
		h.Publish(Event{Kind: EventBrowser, URL: "https://example.test/?c=" + k, Detail: "echo " + k})
		published <- nil
		<-ctx.Done()
		return ctx.Err()
	}
	c := managedController(t, drv, nil)
	st, _ := c.Start(context.Background(), "opencode", "opencode.login")
	wait(t, c, st.Flow, func(s Status) bool { return s.Event.Kind == EventInput })
	c.Input(st.Flow, st.Nonce, secret)
	if err := <-published; err != nil {
		t.Fatal(err)
	}
	got := wait(t, c, st.Flow, func(s Status) bool { return s.Event.URL != "" })
	if b, _ := marshal(got); strings.Contains(b, secret) || !strings.Contains(b, "[redacted]") {
		t.Fatalf("not redacted: %s", b)
	}
	c.Cancel(st.Flow, st.Nonce)
}

func TestManagedCancelExpiryAndCloseReleaseDriver(t *testing.T) {
	for _, how := range []string{"cancel", "expiry", "close"} {
		t.Run(how, func(t *testing.T) {
			exited := make(chan struct{})
			drv := func(ctx context.Context, h Handle) error {
				defer close(exited)
				_, err := h.Ask(ctx, Event{Kind: EventInput, Label: "x", Masked: true})
				return err
			}
			opts := Options{Drivers: map[string]Driver{"opencode.login": drv}}
			if how == "expiry" {
				opts.Expiry = 100 * time.Millisecond
			}
			c, _ := fakeCLI(t, "", nil, opts)
			st, _ := c.Start(context.Background(), "opencode", "opencode.login")
			wait(t, c, st.Flow, func(s Status) bool { return s.Event.Kind == EventInput })
			switch how {
			case "cancel":
				c.Cancel(st.Flow, st.Nonce)
			case "close":
				c.Close()
			}
			select {
			case <-exited:
			case <-time.After(3 * time.Second):
				t.Fatal("driver not released")
			}
			want := map[string]string{"cancel": ReasonCancelled, "expiry": ReasonTimeout, "close": ReasonShutdown}[how]
			got := wait(t, c, st.Flow, func(s Status) bool { return s.Done })
			if got.Event.Reason != want {
				t.Fatalf("%+v", got)
			}
			// Late answers are ignored.
			if err := c.Input(st.Flow, st.Nonce, secret); err != ErrNotExpecting {
				t.Fatalf("late input: %v", err)
			}
		})
	}
}

func TestManagedStepErrorAndSecondFlowBusy(t *testing.T) {
	release := make(chan struct{})
	drv := func(ctx context.Context, h Handle) error {
		<-release
		return &StepError{Reason: "unsupported_step", Detail: "run it in a terminal"}
	}
	c := managedController(t, drv, nil)
	st, _ := c.Start(context.Background(), "opencode", "opencode.login")
	if _, err := c.Start(context.Background(), "opencode", "opencode.login"); err != ErrBusy {
		t.Fatalf("second flow: %v", err)
	}
	close(release)
	got := wait(t, c, st.Flow, func(s Status) bool { return s.Done })
	if got.Event.Reason != "unsupported_step" || got.Event.Detail != "run it in a terminal" {
		t.Fatalf("%+v", got)
	}
}

func TestManagedUpgradeSuccessNeedsNoSignIn(t *testing.T) {
	c, _ := fakeCLI(t, "", nil, Options{Drivers: map[string]Driver{"opencode.upgrade": func(context.Context, Handle) error { return nil }}})
	st, _ := c.Start(context.Background(), "opencode", "opencode.upgrade")
	if got := wait(t, c, st.Flow, func(s Status) bool { return s.Done }); got.Event.Kind != EventSuccess {
		t.Fatalf("%+v", got)
	}
}
