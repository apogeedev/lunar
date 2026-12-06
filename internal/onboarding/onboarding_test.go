package onboarding

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const secret = "sk-SYNTHETIC-secret-123"

// fakeCLI writes an executable script and returns a Controller using it.
func fakeCLI(t *testing.T, script string, signedIn func() bool, opts Options) (*Controller, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "cli")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	if opts.Hosts == nil {
		opts.Hosts = map[string][]string{"claude": {"example.test"}, "codex": {"example.test"}}
	}
	opts.Ready = func(context.Context, string) Readiness {
		return Readiness{Path: path, Supported: true, SignedIn: signedIn != nil && signedIn()}
	}
	c := New(opts)
	t.Cleanup(c.Close)
	return c, dir
}

func wait(t *testing.T, c *Controller, id string, pred func(Status) bool) Status {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if st, err := c.Status(id); err == nil && pred(st) {
			return st
		}
	}
	st, _ := c.Status(id)
	t.Fatalf("timed out; last status %+v", st)
	return st
}

func TestChoiceOffersOnlyAllowlistedActions(t *testing.T) {
	c, _ := fakeCLI(t, "", nil, Options{})
	st, err := c.Start(context.Background(), "codex", "")
	if err != nil || st.Event.Kind != EventChoice || len(st.Event.Choices) != 3 {
		t.Fatalf("%+v %v", st, err)
	}
	if _, err := c.Start(context.Background(), "codex", "claude.console"); err != ErrUnknownAction {
		t.Fatalf("cross-runtime action: %v", err)
	}
	if _, err := c.Start(context.Background(), "bash", ""); err != ErrUnknownAction {
		t.Fatalf("unknown runtime: %v", err)
	}
}

func TestBrowserFlowSucceedsOnlyWhenSignedIn(t *testing.T) {
	signed := false
	c, _ := fakeCLI(t, "echo 'Open https://example.test/auth?x=1 and enter ABCD-1234'\nsleep 0.2\n", func() bool { return signed }, Options{})
	st, _ := c.Start(context.Background(), "claude", "claude.subscription")
	got := wait(t, c, st.Flow, func(s Status) bool { return s.Event.URL != "" })
	if got.Event.Kind != EventBrowser || got.Event.URL != "https://example.test/auth?x=1" || got.Event.Code != "ABCD-1234" {
		t.Fatalf("%+v", got)
	}
	signed = true
	wait(t, c, st.Flow, func(s Status) bool { return s.Done && s.Event.Kind == EventSuccess })

	// A clean exit that left the CLI signed out is a recoverable failure.
	signed = false
	st, _ = c.Start(context.Background(), "claude", "claude.subscription")
	got = wait(t, c, st.Flow, func(s Status) bool { return s.Done })
	if got.Event.Kind != EventFailure || got.Event.Reason != ReasonNotSigned {
		t.Fatalf("%+v", got)
	}
}

func TestSecretTravelsOnStdinOnly(t *testing.T) {
	dir := t.TempDir()
	argvFile := filepath.Join(dir, "argv")
	c, _ := fakeCLI(t, `echo "$@" > `+argvFile+`
read key
echo "got $key"
echo "echo of "$key" https://example.test/"$key
`, func() bool { return true }, Options{})
	st, _ := c.Start(context.Background(), "codex", "codex.apikey")
	if st.Event.Kind != EventInput || st.Event.Label == "" {
		t.Fatalf("%+v", st)
	}
	if err := c.Input(st.Flow, "wrong", secret); err != ErrBadNonce {
		t.Fatalf("wrong nonce: %v", err)
	}
	if err := c.Input(st.Flow, st.Nonce, secret); err != nil {
		t.Fatal(err)
	}
	if err := c.Input(st.Flow, st.Nonce, secret); err != ErrNotExpecting {
		t.Fatalf("second input: %v", err)
	}
	done := wait(t, c, st.Flow, func(s Status) bool { return s.Done })
	if done.Event.Kind != EventSuccess {
		t.Fatalf("%+v", done)
	}
	argv, _ := os.ReadFile(argvFile)
	if strings.Contains(string(argv), secret) || strings.TrimSpace(string(argv)) != "login --with-api-key" {
		t.Fatalf("argv %q", argv)
	}
	if b, _ := marshal(done); strings.Contains(b, secret) {
		t.Fatalf("status leaks secret: %s", b)
	}
}

func TestSecretActionOutputIsNeverPublished(t *testing.T) {
	// The child normalizes (trims) the key and echoes it in a URL, so exact-match
	// redaction alone would miss it.
	c, _ := fakeCLI(t, "read key\necho \"https://example.test/$key\"\necho \"ABCD-1234\"\nsleep 0.5\n", nil, Options{})
	st, _ := c.Start(context.Background(), "codex", "codex.apikey")
	if err := c.Input(st.Flow, st.Nonce, "  "+secret+"  "); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		got, _ := c.Status(st.Flow)
		if b, _ := marshal(got); strings.Contains(b, "SYNTHETIC") || got.Event.URL != "" || got.Event.Code != "" {
			t.Fatalf("leaked: %s", b)
		}
	}
}

func TestBrowserURLsMustBeProviderHosts(t *testing.T) {
	script := "echo https://evil.test/a\necho https://user:pw@claude.ai/x\necho http://claude.ai/x\necho https://claude.ai.evil.test/x\nsleep 0.3\necho https://console.anthropic.com/ok\nsleep 5\n"
	c, _ := fakeCLI(t, script, nil, Options{Hosts: defaultHosts})
	st, _ := c.Start(context.Background(), "claude", "claude.console")
	got := wait(t, c, st.Flow, func(s Status) bool { return s.Event.URL != "" })
	if got.Event.URL != "https://console.anthropic.com/ok" {
		t.Fatalf("%+v", got)
	}
}

func TestOpenCodeIsNotOfferedOrLaunchable(t *testing.T) {
	c, _ := fakeCLI(t, "", nil, Options{})
	if _, err := c.Start(context.Background(), "opencode", ""); err != ErrUnknownAction {
		t.Fatalf("offered: %v", err)
	}
	if _, err := c.Start(context.Background(), "opencode", "opencode.login"); err != ErrUnknownAction {
		t.Fatalf("launched: %v", err)
	}
	for _, a := range Actions() {
		if a.Runtime == "opencode" {
			t.Fatalf("allowlisted: %+v", a)
		}
	}
}

func TestSlotHeldUntilTeardownCompletes(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	dir := t.TempDir()
	path := filepath.Join(dir, "cli")
	os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	c := New(Options{Ready: func(context.Context, string) Readiness {
		if calls.Add(1) == 2 { // the post-login check ignores its context
			<-release
		}
		return Readiness{Path: path, Supported: true}
	}})
	st, _ := c.Start(context.Background(), "claude", "claude.subscription")
	for calls.Load() < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	c.Cancel(st.Flow, st.Nonce)
	if _, err := c.Start(context.Background(), "claude", "claude.subscription"); err != ErrBusy {
		t.Fatalf("replacement during teardown: %v", err)
	}
	close(release)
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		_, err := c.Start(context.Background(), "claude", "claude.subscription")
		if err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("slot never released: %v", err)
		}
	}
	c.Close()
}

func TestCloseCancelsPostLoginCheck(t *testing.T) {
	var calls atomic.Int32
	path := filepath.Join(t.TempDir(), "cli")
	os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	c := New(Options{Ready: func(ctx context.Context, _ string) Readiness {
		if calls.Add(1) > 1 {
			<-ctx.Done()
		}
		return Readiness{Path: path, Supported: true}
	}})
	c.Start(context.Background(), "claude", "claude.subscription")
	for calls.Load() < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	done := make(chan struct{})
	go func() { c.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not cancel the readiness check")
	}
}

func TestTwoAttemptsCannotCross(t *testing.T) {
	c, _ := fakeCLI(t, "sleep 30\n", nil, Options{})
	a, err := c.Start(context.Background(), "claude", "claude.subscription")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Start(context.Background(), "claude", "claude.console"); err != ErrBusy {
		t.Fatalf("second mutation on a runtime: %v", err)
	}
	if err := c.Cancel(a.Flow, "not-the-nonce"); err != ErrBadNonce {
		t.Fatalf("cancel with other nonce: %v", err)
	}
	if st, _ := c.Status(a.Flow); st.Done {
		t.Fatal("wrong nonce ended the flow")
	}
	if err := c.Cancel(a.Flow, a.Nonce); err != nil {
		t.Fatal(err)
	}
	b, err := startWhenFree(c, "claude", "claude.console")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Cancel(a.Flow, b.Nonce); err != ErrBadNonce {
		t.Fatalf("nonce of another flow: %v", err)
	}
}

// startWhenFree retries while a previous flow is still being reaped.
func startWhenFree(c *Controller, runtime, action string) (Started, error) {
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		st, err := c.Start(context.Background(), runtime, action)
		if err != ErrBusy || time.Now().After(end) {
			return st, err
		}
	}
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func pidFrom(t *testing.T, file string) int {
	t.Helper()
	var pid int
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if b, _ := os.ReadFile(file); len(b) > 0 {
			if _, err := fmtSscan(string(b), &pid); err == nil && pid > 0 {
				return pid
			}
		}
	}
	t.Fatal("no pid")
	return 0
}

func gone(t *testing.T, pid int) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if !alive(pid) {
			return
		}
	}
	t.Fatalf("process %d still alive", pid)
}

func TestCancelTimeoutAndCloseReleaseDescendants(t *testing.T) {
	for _, mode := range []string{"cancel", "timeout", "close"} {
		t.Run(mode, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "pid")
			opts := Options{}
			if mode == "timeout" {
				opts.Expiry = 200 * time.Millisecond
			}
			// A grandchild that would outlive its parent.
			c, _ := fakeCLI(t, "sleep 60 &\necho $! > "+pidFile+"\nwait\n", nil, opts)
			st, _ := c.Start(context.Background(), "claude", "claude.subscription")
			pid := pidFromFile(t, pidFile)
			switch mode {
			case "cancel":
				c.Cancel(st.Flow, st.Nonce)
			case "close":
				c.Close()
			}
			gone(t, pid)
			want := map[string]string{"cancel": ReasonCancelled, "timeout": ReasonTimeout, "close": ReasonShutdown}[mode]
			got := wait(t, c, st.Flow, func(s Status) bool { return s.Done })
			if got.Event.Reason != want {
				t.Fatalf("%+v", got)
			}
			// The runtime is free again unless the controller is closed.
			if _, err := startWhenFree(c, "claude", "claude.subscription"); (mode == "close") != (err == ErrClosed) {
				t.Fatalf("restart: %v", err)
			}
		})
	}
}

func TestNotReadyRuntimeStartsNothing(t *testing.T) {
	c := New(Options{Ready: func(context.Context, string) Readiness { return Readiness{} }})
	st, err := c.Start(context.Background(), "claude", "claude.subscription")
	if err != nil || !st.Done || st.Event.Reason != ReasonNotReady {
		t.Fatalf("%+v %v", st, err)
	}
}

func TestLateCallbackAfterCancelIsIgnored(t *testing.T) {
	c, _ := fakeCLI(t, "sleep 0.3\n", func() bool { return true }, Options{})
	st, _ := c.Start(context.Background(), "claude", "claude.subscription")
	c.Cancel(st.Flow, st.Nonce)
	time.Sleep(600 * time.Millisecond)
	if got, _ := c.Status(st.Flow); got.Event.Reason != ReasonCancelled {
		t.Fatalf("%+v", got)
	}
}
