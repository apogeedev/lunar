package codexrpc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func start(t *testing.T, scenario string, extra ...string) *Client {
	t.Helper()
	exe, _ := os.Executable()
	env := append([]string{"LUNAR_FAKE_CODEX=" + scenario}, extra...)
	c, err := Start(exe, env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return c
}

func ready(t *testing.T, scenario string, extra ...string) *Client {
	c := start(t, scenario, extra...)
	if err := c.Initialize(ctx(t)); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestInitializeToleratesNoiseAndAccountIsWhitelisted(t *testing.T) {
	c := ready(t, "x")
	a, err := c.Account(ctx(t))
	if err != nil || a.SignedIn || a.Method != "" {
		t.Fatalf("%+v %v", a, err)
	}
	c = ready(t, "signedin")
	if a, err = c.Account(ctx(t)); err != nil || !a.SignedIn || a.Method != "chatgpt" {
		t.Fatalf("%+v %v", a, err)
	}
}

func TestLoginCompletionMatchesLoginID(t *testing.T) {
	c := ready(t, "complete")
	st, err := c.StartLogin(ctx(t), LoginBrowser, "")
	if err != nil || st.LoginID != "L1" || st.URL != "https://auth.openai.com/oauth/authorize?x=1" {
		t.Fatalf("%+v %v", st, err)
	}
	if ok, err := c.WaitLogin(ctx(t), "L1"); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
	// A completion for another login does not satisfy this wait.
	short, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := c.WaitLogin(short, "unrelated"); err == nil {
		t.Fatal("wait for an unrelated ID returned")
	}
}

func TestMalformedAndUnrelatedNotificationsNeverComplete(t *testing.T) {
	for _, kind := range []LoginKind{LoginBrowser, LoginDevice} {
		c := ready(t, "noise")
		st, err := c.StartLogin(ctx(t), kind, "")
		if err != nil {
			t.Fatal(err)
		}
		short, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		ok, err := c.WaitLogin(short, st.LoginID)
		cancel()
		if err == nil || ok {
			t.Fatalf("%s completed from noise: %v %v", kind, ok, err)
		}
		// The server request in the noise was answered, not left hanging.
		if _, err := c.Account(ctx(t)); err != nil {
			t.Fatalf("connection unusable after noise: %v", err)
		}
	}
}

func TestDeviceCodeAndFailedCompletion(t *testing.T) {
	c := ready(t, "complete")
	st, err := c.StartLogin(ctx(t), LoginDevice, "")
	if err != nil || st.LoginID != "L2" || st.Code != "ABCD-12345" || st.URL != "https://auth.openai.com/codex/device" {
		t.Fatalf("%+v %v", st, err)
	}
	c = ready(t, "completefail")
	st, _ = c.StartLogin(ctx(t), LoginBrowser, "")
	if ok, err := c.WaitLogin(ctx(t), st.LoginID); err != nil || ok {
		t.Fatalf("failed completion: %v %v", ok, err)
	}
}

func TestAPIKeyCompletesImmediatelyAndErrorsDropServerText(t *testing.T) {
	c := ready(t, "x")
	st, err := c.StartLogin(ctx(t), LoginAPIKey, "sk-SYN")
	if err != nil || st.LoginID != "" {
		t.Fatalf("%+v %v", st, err)
	}
	c = ready(t, "keyecho")
	_, err = c.StartLogin(ctx(t), LoginAPIKey, "sk-SYNTHETIC")
	if err == nil || strings.Contains(err.Error(), "sk-SYNTHETIC") {
		t.Fatalf("error %v", err)
	}
}

func TestProtocolMismatchesAreErrors(t *testing.T) {
	if _, err := ready(t, "wrongtype").StartLogin(ctx(t), LoginAPIKey, "k"); err != ErrProtocol {
		t.Fatalf("wrong type: %v", err)
	}
	if _, err := ready(t, "badresp").StartLogin(ctx(t), LoginDevice, ""); err != ErrProtocol {
		t.Fatalf("missing fields: %v", err)
	}
}

func TestCancelLoginSendsLoginID(t *testing.T) {
	f := filepath.Join(t.TempDir(), "cancel")
	c := ready(t, "noise", "LUNAR_FAKE_CANCEL_FILE="+f)
	st, _ := c.StartLogin(ctx(t), LoginBrowser, "")
	if err := c.CancelLogin(ctx(t), st.LoginID); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(f); string(b) != "L1" {
		t.Fatalf("cancelled %q", b)
	}
}

func TestModelsArePagedAndHiddenOmitted(t *testing.T) {
	ms, err := ready(t, "x").Models(ctx(t))
	if err != nil || len(ms) != 2 || ms[0].ID != "a" || ms[0].Name != "Model A" || ms[1].ID != "b" || ms[1].Name != "b" {
		t.Fatalf("%+v %v", ms, err)
	}
	if !slices.Equal(ms[0].Efforts, []string{"low", "high"}) || ms[0].DefaultEffort != "high" || ms[1].Efforts != nil || ms[1].DefaultEffort != "" {
		t.Fatalf("efforts %+v", ms)
	}
	if _, err := ready(t, "cursorloop").Models(ctx(t)); err != ErrProtocol {
		t.Fatalf("cursor loop: %v", err)
	}
}

func TestCloseReapsServerAndFailsCalls(t *testing.T) {
	c := ready(t, "x")
	pid := c.cmd.Process.Pid
	c.Close()
	if syscall.Kill(pid, 0) == nil {
		t.Fatal("server still alive")
	}
	if _, err := c.Account(ctx(t)); err == nil {
		t.Fatal("call on closed client succeeded")
	}
	if _, err := c.WaitLogin(ctx(t), "L"); err != ErrClosed {
		t.Fatalf("wait on closed: %v", err)
	}
}

func TestDecodeCatalog(t *testing.T) {
	ms, err := DecodeCatalog([]byte(`{"models":[{"slug":"a","display_name":"A","visibility":"list"},{"slug":"h","display_name":"H","visibility":"hide"},{"slug":"b","display_name":"","visibility":"list"},{"slug":"a","visibility":"list"},{"slug":"","visibility":"list"}]}`))
	if err != nil || len(ms) != 2 || ms[0].Name != "A" || ms[1].Name != "b" {
		t.Fatalf("%+v %v", ms, err)
	}
	for _, bad := range []string{``, `[]`, `{}`, `{"models":"x"}`} {
		if _, err := DecodeCatalog([]byte(bad)); err == nil {
			t.Fatalf("%q decoded", bad)
		}
	}
}

func TestMalformedCompletionForCurrentIDIsIgnored(t *testing.T) {
	c := ready(t, "malformederr")
	st, err := c.StartLogin(ctx(t), LoginBrowser, "")
	if err != nil {
		t.Fatal(err)
	}
	// The first two notifications carry a non-string error and would have
	// reported success; only the later valid one counts.
	if ok, err := c.WaitLogin(ctx(t), st.LoginID); err != nil || ok {
		t.Fatalf("malformed completion was honored: %v %v", ok, err)
	}
}

func TestStuckStdinIsBoundedAndTearsDownChild(t *testing.T) {
	c := start(t, "stuck")
	big := strings.Repeat("x", 4<<20) // far beyond the pipe buffer
	short, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	began := time.Now()
	err := c.Call(short, "initialize", map[string]any{"pad": big}, nil)
	if err == nil || time.Since(began) > 3*time.Second {
		t.Fatalf("stalled write not bounded: %v after %v", err, time.Since(began))
	}
	select {
	case <-c.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("child not torn down after the stalled write")
	}
	c.Close() // must not hang
	// The mutation slot is free: a fresh server starts and works.
	if _, err := ready(t, "x").Account(ctx(t)); err != nil {
		t.Fatalf("start after teardown: %v", err)
	}
}

func TestEarlyCompletionSurvivesUnrelatedFlood(t *testing.T) {
	c := ready(t, "flood")
	st, err := c.StartLogin(ctx(t), LoginBrowser, "")
	if err != nil || st.LoginID != "L1" {
		t.Fatalf("%+v %v", st, err)
	}
	if ok, err := c.WaitLogin(ctx(t), "L1"); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
}

func TestEarlyCompletionPinnedAcrossLaterFlood(t *testing.T) {
	c := ready(t, "floodboth")
	st, err := c.StartLogin(ctx(t), LoginBrowser, "")
	if err != nil || st.LoginID != "L1" {
		t.Fatalf("%+v %v", st, err)
	}
	// account/read is a barrier: its reply follows every flood notification.
	if _, err := c.Account(ctx(t)); err != nil {
		t.Fatal(err)
	}
	if ok, err := c.WaitLogin(ctx(t), "L1"); err != nil || !ok {
		t.Fatalf("%v %v", ok, err)
	}
}

func TestOverflowBeforeStartReplyIsExplicitProtocolFailure(t *testing.T) {
	c := ready(t, "overflow")
	if _, err := c.StartLogin(ctx(t), LoginBrowser, ""); !errors.Is(err, ErrProtocol) {
		t.Fatalf("overflow not reported as a protocol failure: %v", err)
	}
}
