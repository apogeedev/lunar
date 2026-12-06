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
	if err := reply(c, st, "zzz"); err != ErrNotExpecting {
		t.Fatalf("unoffered choice accepted: %v", err)
	}
	if err := c.Input(st.Flow, "wrong", "a"); err != ErrBadNonce {
		t.Fatalf("wrong nonce: %v", err)
	}
	if err := reply(c, st, "b"); err != nil {
		t.Fatal(err)
	}
	in := wait(t, c, st.Flow, func(s Status) bool { return s.Event.Kind == EventInput })
	if !in.Event.Masked {
		t.Fatal("secret input not masked")
	}
	if err := reply(c, st, secret); err != nil {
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
	reply(c, st, secret)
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
			if err := reply(c, st, secret); err != ErrNotExpecting {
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

// belowFloor builds a controller whose runtime is installed but below its
// floor until the upgrade driver runs; becomesSupported decides what the
// post-upgrade probe reports.
func belowFloor(t *testing.T, becomesSupported bool) (*Controller, *bool) {
	t.Helper()
	upgraded := new(bool)
	c := New(Options{
		Drivers: map[string]Driver{
			"opencode.upgrade": func(context.Context, Handle) error { *upgraded = true; return nil },
			"opencode.login":   func(context.Context, Handle) error { t.Error("login ran on an unsupported runtime"); return nil },
		},
		Ready: func(context.Context, string) Readiness {
			return Readiness{Path: "/bin/true", Supported: *upgraded && becomesSupported}
		},
	})
	t.Cleanup(c.Close)
	return c, upgraded
}

func TestUpgradeStartsForInstalledButUnsupportedRuntime(t *testing.T) {
	c, upgraded := belowFloor(t, true)
	// Other managed actions still need a supported runtime.
	st, err := c.Start(context.Background(), "opencode", "opencode.login")
	if err != nil || !st.Done || st.Event.Reason != ReasonNotReady {
		t.Fatalf("login on old runtime: %+v %v", st, err)
	}
	st, err = c.Start(context.Background(), "opencode", "opencode.upgrade")
	if err != nil {
		t.Fatal(err)
	}
	got := wait(t, c, st.Flow, func(s Status) bool { return s.Done })
	if got.Event.Kind != EventSuccess || !*upgraded {
		t.Fatalf("%+v upgraded=%v", got, *upgraded)
	}
}

func TestUpgradeFailsWhenRuntimeStaysBelowFloor(t *testing.T) {
	c, upgraded := belowFloor(t, false)
	st, err := c.Start(context.Background(), "opencode", "opencode.upgrade")
	if err != nil {
		t.Fatal(err)
	}
	got := wait(t, c, st.Flow, func(s Status) bool { return s.Done })
	if got.Event.Kind != EventFailure || got.Event.Reason != ReasonNotReady || !*upgraded {
		t.Fatalf("%+v upgraded=%v", got, *upgraded)
	}
}

func TestUpgradeNeedsAnInstalledRuntime(t *testing.T) {
	c := New(Options{
		Drivers: map[string]Driver{"opencode.upgrade": func(context.Context, Handle) error { t.Error("ran"); return nil }},
		Ready:   func(context.Context, string) Readiness { return Readiness{} },
	})
	t.Cleanup(c.Close)
	st, err := c.Start(context.Background(), "opencode", "opencode.upgrade")
	if err != nil || st.Event.Reason != ReasonNotReady {
		t.Fatalf("%+v %v", st, err)
	}
}

func TestManagedLoginSuccessIsNotSatisfiedByAggregateSignIn(t *testing.T) {
	// The driver's own verification is the completion check: a driver that
	// reports failure is a failure even when another provider keeps the
	// runtime "signed in", and a verified driver succeeds without relying on
	// the aggregate.
	for _, driverErr := range []error{&StepError{Reason: ReasonNotSigned, Detail: "log in again"}, nil} {
		c, _ := fakeCLI(t, "", func() bool { return false }, Options{Drivers: map[string]Driver{
			"opencode.login": func(context.Context, Handle) error { return driverErr },
		}})
		st, _ := c.Start(context.Background(), "opencode", "opencode.login")
		got := wait(t, c, st.Flow, func(s Status) bool { return s.Done })
		if (driverErr == nil) != (got.Event.Kind == EventSuccess) {
			t.Fatalf("driver error %v -> %+v", driverErr, got)
		}
	}
}

func reply(c *Controller, st Started, value string) error {
	cur, _ := c.Status(st.Flow)
	return c.Answer(st.Flow, st.Nonce, cur.Event.Question, value)
}

func TestManagedAnswerNeedsCurrentQuestion(t *testing.T) {
	var got []string
	drv := func(ctx context.Context, h Handle) error {
		for _, ev := range []Event{
			{Kind: EventInput, Label: "Tenant"},
			{Kind: EventInput, Label: "API key", Masked: true},
		} {
			v, err := h.Ask(ctx, ev)
			if err != nil {
				return err
			}
			got = append(got, v)
		}
		return nil
	}
	c := managedController(t, drv, func() bool { return true })
	st, _ := c.Start(context.Background(), "opencode", "opencode.login")
	first := wait(t, c, st.Flow, func(s Status) bool { return s.Event.Kind == EventInput })
	if first.Event.Question == "" {
		t.Fatal("question has no identifier")
	}
	if err := c.Answer(st.Flow, st.Nonce, "", "x"); err != ErrNotExpecting {
		t.Fatalf("missing question: %v", err)
	}
	if err := c.Answer(st.Flow, st.Nonce, "guess", "x"); err != ErrNotExpecting {
		t.Fatalf("wrong question: %v", err)
	}
	if err := c.Input(st.Flow, st.Nonce, "x"); err != ErrNotExpecting {
		t.Fatalf("nonce-only input: %v", err)
	}
	if err := c.Answer(st.Flow, st.Nonce, first.Event.Question, "acme"); err != nil {
		t.Fatal(err)
	}
	second := wait(t, c, st.Flow, func(s Status) bool { return s.Event.Masked })
	if second.Event.Question == first.Event.Question {
		t.Fatal("question identifiers repeat")
	}
	// A delayed duplicate of the Tenant submission must not become the key.
	if err := c.Answer(st.Flow, st.Nonce, first.Event.Question, "acme"); err != ErrNotExpecting {
		t.Fatalf("stale duplicate accepted: %v", err)
	}
	if err := c.Answer(st.Flow, st.Nonce, second.Event.Question, secret); err != nil {
		t.Fatal(err)
	}
	if err := c.Answer(st.Flow, st.Nonce, second.Event.Question, secret); err != ErrNotExpecting {
		t.Fatalf("second answer accepted: %v", err)
	}
	wait(t, c, st.Flow, func(s Status) bool { return s.Done })
	if len(got) != 2 || got[0] != "acme" || got[1] != secret {
		t.Fatalf("%q", got)
	}
}
