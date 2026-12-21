package onboarding

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestHeadlessOffersOnlyWhatWorksFromAfar(t *testing.T) {
	c, _ := fakeCLI(t, "", nil, Options{Headless: true})
	for runtime, want := range map[string]string{"claude": "claude.subscription,claude.console", "codex": "codex.device,codex.apikey", "opencode": "opencode.login"} {
		st, err := c.Start(context.Background(), runtime, "")
		if got := strings.Join(choiceIDs(st.Event), ","); err != nil || got != want {
			t.Errorf("%s: %s %v, want %s", runtime, got, err, want)
		}
	}
	for _, a := range [][2]string{{"codex", "codex.browser"}, {"opencode", "opencode.upgrade"}, {"claude", "codex.device"}} {
		if _, err := c.Start(context.Background(), a[0], a[1]); err != ErrUnknownAction {
			t.Errorf("%v: %v", a, err)
		}
	}
}

func TestHeadlessUnknownPromptEnds(t *testing.T) {
	c, _ := fakeCLI(t, "echo 'Choose an organization:'\nread x\nsleep 60\n", nil, Options{Headless: true, PromptWait: 200 * time.Millisecond})
	st, err := c.Start(context.Background(), "claude", "claude.console")
	if err != nil {
		t.Fatal(err)
	}
	got := wait(t, c, st.Flow, func(s Status) bool { return s.Done })
	if got.Event.Reason != ReasonStep || got.Event.Command != "claude auth login --console" {
		t.Errorf("%+v", got)
	}
	select {
	case <-c.Released(st.Flow):
	case <-time.After(5 * time.Second):
		t.Error("the CLI is still there")
	}
}

// A page that has shown up is waited for until the flow expires.
func TestHeadlessKnownPromptGoesOn(t *testing.T) {
	c, _ := fakeCLI(t, "echo 'visit: https://example.test/oauth/authorize'\nread x\n", nil, Options{Headless: true, PromptWait: 500 * time.Millisecond})
	st, _ := c.Start(context.Background(), "claude", "claude.console")
	wait(t, c, st.Flow, func(s Status) bool { return s.Event.URL != "" })
	time.Sleep(700 * time.Millisecond)
	if got, _ := c.Status(st.Flow); got.Done {
		t.Errorf("%+v", got)
	}
}

func TestStepCommandIsTextOnlyOnTheUsersOwnMachine(t *testing.T) {
	drv := func(context.Context, Handle) error {
		return &StepError{Reason: ReasonStep, Detail: "Not known.", Command: "opencode auth login", Port: 7}
	}
	for _, headless := range []bool{false, true} {
		c, _ := fakeCLI(t, "", nil, Options{Headless: headless, Drivers: map[string]Driver{"opencode.login": drv}})
		st, _ := c.Start(context.Background(), "opencode", "opencode.login")
		ev := wait(t, c, st.Flow, func(s Status) bool { return s.Done }).Event
		want := Event{Kind: EventFailure, Reason: ReasonStep, Detail: "Not known. In a terminal, run: opencode auth login"}
		if headless {
			want.Detail, want.Command, want.Port = "Not known.", "opencode auth login", 7
		}
		if ev.Detail != want.Detail || ev.Command != want.Command || ev.Port != want.Port {
			t.Errorf("headless %v: %+v", headless, ev)
		}
	}
}

// A page on the loopback of the CLI's machine is never shown, whatever its scheme.
func TestHeadlessRefusesLoopbackPages(t *testing.T) {
	for _, page := range []string{"http://localhost:1455/authorize", "https://localhost:1455/authorize", "https://a.test/x?redirect_uri=http%3A%2F%2Flocalhost%3A1455%2F"} {
		var refused error
		drv := func(_ context.Context, h Handle) error {
			refused = h.Publish(Event{Kind: EventBrowser, URL: page})
			return refused
		}
		c, _ := fakeCLI(t, "", nil, Options{Headless: true, Drivers: map[string]Driver{"opencode.login": drv}})
		st, _ := c.Start(context.Background(), "opencode", "opencode.login")
		ev := wait(t, c, st.Flow, func(s Status) bool { return s.Done }).Event
		if refused == nil || ev.Reason != ReasonCallback || ev.Port != 1455 || ev.URL != "" {
			t.Errorf("%s: %v, %+v", page, refused, ev)
		}
	}
}

func TestCallback(t *testing.T) {
	for raw, want := range map[string]int{
		"https://a.test/x?redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth": 1455,
		"https://a.test/x?redirect_uri=http://127.0.0.1/":                    80,
		"https://a.test/x?Redirect_URI=http://[::1]:9/":                      9,
		"https://localhost/x":                                    443,
		"http://localhost:1455/authorize":                        1455,
		"http://127.0.0.1/authorize":                             80,
		"http://a.test/x":                                        -1,
		"javascript://localhost/%0aalert()":                      -1,
		"https://a.test/x?redirect_uri=https://a.test/localhost": -1,
		"https://a.test/localhost?q=localhost":                   -1,
	} {
		if port, ok := callback(raw); ok != (want >= 0) || ok && port != want {
			t.Errorf("%s: %d %v", raw, port, ok)
		}
	}
}
