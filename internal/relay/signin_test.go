package relay

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/signin/signinfixture"
)

func init() { signinfixture.RunIfOpenCode() }

// signInLab is a relay on a machine with the fixture CLIs.
type signInLab struct {
	t       *testing.T
	l       Layout
	s       *Supervisor
	done    <-chan error
	fixture string
}

func newSignInLab(t *testing.T) *signInLab {
	t.Helper()
	h := home(t)
	bin := filepath.Join(h, "bin")
	must(t, signinfixture.Install(bin, h))
	t.Setenv("HOME", h)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("DISPLAY", ":0") // on which no page may open
	lab := &signInLab{t: t, l: layout(t, idA, h), fixture: filepath.Join(h, "fixture")}
	lab.s, lab.done = running(t, Options{Layout: lab.l})
	return lab
}

func (l *signInLab) write(name, text string) {
	l.t.Helper()
	must(l.t, os.WriteFile(filepath.Join(l.fixture, name), []byte(text), 0o600))
}

func (l *signInLab) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(l.fixture, name))
	return strings.TrimSpace(string(b))
}

func (l *signInLab) start(c *remote.Conn, flow, runtime, action string) remote.SignIn {
	l.t.Helper()
	st, err := remote.StartSignIn(l.t.Context(), c, remote.SignInArgs{Flow: flow, Runtime: runtime, Action: action})
	must(l.t, err)
	return st
}

func (l *signInLab) until(c *remote.Conn, flow, what string, ok func(remote.SignIn) bool) remote.SignIn {
	l.t.Helper()
	var st remote.SignIn
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var err error
		st, err = remote.SignInStatus(l.t.Context(), c, flow)
		must(l.t, err)
		if ok(st) {
			return st
		}
		if st.Done || time.Now().After(deadline) {
			l.t.Fatalf("no %s: %+v", what, st)
		}
	}
}

func (l *signInLab) answer(c *remote.Conn, flow string, ev remote.SignInEvent, value string) {
	l.t.Helper()
	must(l.t, remote.AnswerSignIn(l.t.Context(), c, remote.SignInInput{Flow: flow, Question: ev.Question, Value: value}))
}

// ended waits until the last login's process is gone.
func (l *signInLab) ended() {
	l.t.Helper()
	lines := strings.Fields(l.read("started"))
	pid, err := strconv.Atoi(lines[len(lines)-1])
	must(l.t, err)
	waitFor(l.t, "the CLI to end", func() bool { return syscall.Kill(pid, 0) != nil })
}

func over(st remote.SignIn) bool { return st.Done }

func kind(k string) func(remote.SignIn) bool {
	return func(st remote.SignIn) bool { return st.Event.Kind == k && (k != "browser" || st.Event.URL != "") }
}

func code(t *testing.T, err error, want string) {
	t.Helper()
	var e *remote.Error
	if !errors.As(err, &e) || e.Code != want {
		t.Errorf("error %v, want %s", err, want)
	}
}

// TestSignIn goes through the sign-in of each runtime. Nothing of it is left in
// the relay's files, and no model is asked anything.
func TestSignIn(t *testing.T) {
	l := newSignInLab(t)
	c := controller(t, l.l)
	if !c.Peer().Has(remote.CapabilitySignIn) {
		t.Error("the capability is not advertised")
	}
	l.start(c, "f1", "claude", "claude.subscription")
	st := l.until(c, "f1", "page", kind("input"))
	if st.Event.URL != signinfixture.ClaudePage || !st.Event.Masked {
		t.Errorf("claude: %+v", st)
	}
	l.answer(c, "f1", st.Event, signinfixture.Code)
	if st = l.until(c, "f1", "end", over); st.Event.Kind != "success" || l.read("claude.account") != signinfixture.Code {
		t.Errorf("claude: %+v", st)
	}

	l.start(c, "f2", "codex", "codex.device")
	st = l.until(c, "f2", "page", kind("browser"))
	if st.Event.URL != signinfixture.CodexPage || st.Event.Code != signinfixture.CodexCode {
		t.Errorf("codex: %+v", st)
	}
	l.write("approved", "")
	if st = l.until(c, "f2", "end", over); st.Event.Kind != "success" {
		t.Errorf("codex: %+v", st)
	}

	const key = "sk-SYNTHETIC-key"
	l.start(c, "f3", "opencode", "opencode.login")
	l.answer(c, "f3", l.until(c, "f3", "providers", kind("choice")).Event, "openai")
	l.answer(c, "f3", l.until(c, "f3", "methods", func(st remote.SignIn) bool { return len(st.Event.Choices) == 3 }).Event, "2")
	l.answer(c, "f3", l.until(c, "f3", "key", kind("input")).Event, key)
	if st = l.until(c, "f3", "end", over); st.Event.Kind != "success" || l.read("opencode.account") != "openai "+key {
		t.Errorf("opencode: %+v", st)
	}
	if turns := l.read("turns"); turns != "" {
		t.Errorf("more than a sign-in: %s", turns)
	}

	err := filepath.WalkDir(l.l.Root, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(path)
		for _, s := range []string{"SYNTHETIC", "oauth", "codex/device", signinfixture.CodexCode} {
			if strings.Contains(string(b), s) {
				t.Errorf("%s has %q", path, s)
			}
		}
		return err
	})
	must(t, err)
}

func TestSignInFailures(t *testing.T) {
	l := newSignInLab(t)
	c := controller(t, l.l)
	fail := func(flow, reason, command string, port int) {
		t.Helper()
		st := l.until(c, flow, "end", over)
		if ev := st.Event; ev.Kind != "failure" || ev.Reason != reason || ev.Command != command || ev.Port != port {
			t.Errorf("%s: %+v", flow, st)
		}
		if b, _ := json.Marshal(st); strings.Contains(string(b), "bad-") || strings.Contains(string(b), "expired") {
			t.Errorf("%s tells what the CLI said: %s", flow, b)
		}
	}
	l.start(c, "claude-denied", "claude", "claude.console")
	l.answer(c, "claude-denied", l.until(c, "claude-denied", "page", kind("input")).Event, "bad-code")
	fail("claude-denied", "failed", "claude auth login --console", 0)

	for _, mode := range []string{"denied", "expired", "evil"} {
		l.write("codex.mode", mode)
		l.start(c, "codex-"+mode, "codex", "codex.device")
		fail("codex-"+mode, "failed", "codex login --device-auth", 0)
		if st, _ := remote.SignInStatus(t.Context(), c, "codex-"+mode); len(st.Event.Choices) != 1 || st.Event.Choices[0].Action != "codex.apikey" {
			t.Errorf("%s offers %+v", mode, st.Event.Choices)
		}
	}

	l.start(c, "openai", "opencode", "opencode.login")
	l.answer(c, "openai", l.until(c, "openai", "providers", kind("choice")).Event, "openai")
	l.answer(c, "openai", l.until(c, "openai", "methods", func(st remote.SignIn) bool { return len(st.Event.Choices) == 3 }).Event, "0")
	fail("openai", "unsupported_callback", "opencode auth login --method browser -- openai", 1455)

	l.write("opencode.mode", "unknown")
	l.start(c, "acme", "opencode", "opencode.login")
	l.answer(c, "acme", l.until(c, "acme", "providers", kind("choice")).Event, "acme")
	fail("acme", "unsupported_step", "opencode auth login --method acme-oauth -- acme", 0)

	for _, args := range []remote.SignInArgs{{Flow: "x", Runtime: "codex", Action: "codex.browser"}, {Flow: "x", Runtime: "opencode", Action: "opencode.upgrade"},
		{Flow: "x", Runtime: "claude", Action: "codex.device"}, {Flow: "", Runtime: "codex", Action: "codex.device"}, {Flow: "x", Runtime: "sh", Action: "sh"}} {
		_, err := remote.StartSignIn(t.Context(), c, args)
		code(t, err, remote.CodeInvalidArgs)
	}
	if l.read("claude.account")+l.read("codex.account")+l.read("opencode.account") != "" {
		t.Error("an account was stored")
	}
}

// TestSignInEnds ends sign-ins in each way but their own. The CLI is always gone
// after it, and another sign-in can start.
func TestSignInEnds(t *testing.T) {
	l := newSignInLab(t)
	c, other := controller(t, l.l), controller(t, l.l)
	args := remote.SignInArgs{Flow: "one", Runtime: "codex", Action: "codex.device"}
	l.start(c, args.Flow, args.Runtime, args.Action)
	l.until(c, "one", "page", kind("browser"))

	// It belongs to its connection.
	_, err := remote.SignInStatus(t.Context(), other, "one")
	code(t, err, remote.CodeNotFound)
	code(t, remote.AnswerSignIn(t.Context(), other, remote.SignInInput{Flow: "one", Value: "x"}), remote.CodeNotFound)
	code(t, remote.CancelSignIn(t.Context(), other, "one"), remote.CodeNotFound)
	args.Flow = "two"
	_, err = remote.StartSignIn(t.Context(), other, args)
	code(t, err, remote.CodeBusy)
	code(t, remote.AnswerSignIn(t.Context(), c, remote.SignInInput{Flow: "one", Value: "x"}), remote.CodeNotExpecting)

	must(t, remote.CancelSignIn(t.Context(), c, "one"))
	l.ended()
	if l.read("codex.cancelled") == "" {
		t.Error("the provider was not told")
	}
	// The provider's answer comes too late.
	l.write("approved", "")
	time.Sleep(200 * time.Millisecond)
	if st, err := remote.SignInStatus(t.Context(), c, "one"); err != nil || st.Event.Reason != "cancelled" || l.read("codex.account") != "" {
		t.Errorf("after the cancellation: %+v %v", st, err)
	}
	must(t, os.Remove(filepath.Join(l.fixture, "approved")))

	l.start(other, "two", "codex", "codex.device")
	l.until(other, "two", "page", kind("browser"))
	other.Close()
	l.ended()

	waitFor(t, "the runtime to be free", func() bool {
		l.s.signIns.mu.Lock()
		defer l.s.signIns.mu.Unlock()
		return len(l.s.signIns.active) == 0
	})
	l.s.signIns.silence = 300 * time.Millisecond
	l.start(c, "three", "codex", "codex.device")
	l.until(c, "three", "page", kind("browser"))
	time.Sleep(time.Second)
	if st, err := remote.SignInStatus(t.Context(), c, "three"); err != nil || !st.Done {
		t.Errorf("unattended: %+v %v", st, err)
	}
	l.ended()

	// A start that is given up leaves nothing.
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(5*time.Millisecond, cancel)
	args.Flow = "four"
	_, _ = remote.StartSignIn(ctx, c, args)
	_ = remote.CancelSignIn(t.Context(), c, "four")
	l.s.signIns.mu.Lock()
	if len(l.s.signIns.active) != 0 {
		t.Error("given up, and still under way")
	}
	l.s.signIns.mu.Unlock()
}

// TestSignInEndsWithTheRelay leaves no CLI behind.
func TestSignInEndsWithTheRelay(t *testing.T) {
	l := newSignInLab(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	s, err := Start(Options{Layout: layout(t, idB, os.Getenv("HOME"))})
	must(t, err)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	c := controller(t, s.opts.Layout)
	l.start(c, "one", "claude", "claude.subscription")
	l.until(c, "one", "page", kind("input"))
	stop()
	must(t, <-done)
	l.ended()
}
