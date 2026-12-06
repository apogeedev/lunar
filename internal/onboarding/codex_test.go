package onboarding

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as a Codex app-server fixture: with LUNAR_FAKE_CODEX
// set it speaks the JSON-RPC subset onboarding uses, as the named scenario.
func TestMain(m *testing.M) {
	if sc := os.Getenv("LUNAR_FAKE_CODEX"); sc != "" {
		fakeAppServer(sc)
		return
	}
	os.Exit(m.Run())
}

func fakeAppServer(scenario string) {
	if f := os.Getenv("LUNAR_FAKE_ARGV"); f != "" {
		os.WriteFile(f, []byte(strings.Join(os.Args[1:], " ")), 0o600)
	}
	if h := os.Getenv("CODEX_HOME"); h != "" {
		if _, err := os.Stat(h); err != nil {
			os.Exit(1) // like the real CLI: exits before replying
		}
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 0, 1<<16), 1<<22)
	out := func(s string) { fmt.Println(s) }
	for in.Scan() {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if json.Unmarshal(in.Bytes(), &m) != nil || len(m.ID) == 0 {
			continue
		}
		id := string(m.ID)
		res := func(r string) { out(`{"id":` + id + `,"result":` + r + `}`) }
		switch m.Method {
		case "initialize":
			res(`{"codexHome":"/x"}`)
		case "model/list":
			if cur, _ := m.Params["cursor"].(string); cur == "" {
				res(`{"data":[{"id":"a","displayName":"A","hidden":false},{"id":"h","displayName":"H","hidden":true}],"nextCursor":"n"}`)
			} else {
				res(`{"data":[{"id":"b","displayName":"B","hidden":false}],"nextCursor":null}`)
			}
		case "account/login/cancel":
			if f := os.Getenv("LUNAR_FAKE_CANCEL_FILE"); f != "" {
				os.WriteFile(f, []byte(fmt.Sprint(m.Params["loginId"])), 0o600)
			}
			res(`{"status":"canceled"}`)
		case "account/login/start":
			typ := fmt.Sprint(m.Params["type"])
			switch typ {
			case "apiKey":
				if f := os.Getenv("LUNAR_FAKE_KEY_FILE"); f != "" {
					os.WriteFile(f, []byte(fmt.Sprint(m.Params["apiKey"])), 0o600)
				}
				if scenario == "keyfail" {
					out(`{"id":` + id + `,"error":{"code":-32000,"message":"rejected ` + fmt.Sprint(m.Params["apiKey"]) + `"}}`)
				} else {
					res(`{"type":"apiKey"}`)
				}
			case "chatgpt", "chatgptDeviceCode":
				if scenario == "portbusy" && typ == "chatgpt" {
					out(`{"id":` + id + `,"error":{"code":-32000,"message":"port 1455 in use"}}`)
					break
				}
				url := "https://auth.openai.com/oauth/authorize?x=1"
				if scenario == "badhost" {
					url = "https://evil.test/oauth/authorize"
				}
				if typ == "chatgpt" {
					res(`{"type":"chatgpt","loginId":"L1","authUrl":"` + url + `"}`)
				} else {
					res(`{"type":"chatgptDeviceCode","loginId":"L1","verificationUrl":"https://auth.openai.com/codex/device","userCode":"ABCD-12345"}`)
				}
				out(`{"method":"account/login/completed","params":{"success":true}}`)
				out(`{"method":"account/login/completed","params":{"loginId":"OTHER","success":true}}`)
				out(`not json`)
				switch scenario {
				case "complete":
					time.Sleep(150 * time.Millisecond)
					out(`{"method":"account/login/completed","params":{"loginId":"L1","success":true}}`)
				case "expired":
					out(`{"method":"account/login/completed","params":{"loginId":"L1","success":false,"error":"expired"}}`)
				}
			}
		}
	}
}

func codexController(t *testing.T, scenario string, signedIn func() bool, opts Options, env ...string) *Controller {
	t.Helper()
	exe, _ := os.Executable()
	opts.Env = append([]string{"LUNAR_FAKE_CODEX=" + scenario}, env...)
	opts.Ready = func(context.Context, string) Readiness {
		return Readiness{Path: exe, Supported: true, SignedIn: signedIn != nil && signedIn()}
	}
	c := New(opts)
	t.Cleanup(c.Close)
	return c
}

func choiceIDs(ev Event) []string {
	var ids []string
	for _, c := range ev.Choices {
		ids = append(ids, c.Action)
	}
	return ids
}

func TestCodexOffersThreeMethods(t *testing.T) {
	var labels []string
	for _, c := range Choices("codex") {
		labels = append(labels, c.Label)
	}
	if got := strings.Join(labels, "|"); got != "Continue with ChatGPT|Use a device code|Use an API key" {
		t.Fatal(got)
	}
}

func TestCodexBrowserLoginMatchesLoginIDAndRechecksStatus(t *testing.T) {
	signed := false
	argv := filepath.Join(t.TempDir(), "argv")
	c := codexController(t, "complete", func() bool { return signed }, Options{}, "LUNAR_FAKE_ARGV="+argv)
	st, _ := c.Start(context.Background(), "codex", "codex.browser")
	got := wait(t, c, st.Flow, func(s Status) bool { return s.Event.URL != "" })
	if got.Event.Kind != EventBrowser || got.Event.URL != "https://auth.openai.com/oauth/authorize?x=1" || got.Event.Code != "" {
		t.Fatalf("%+v", got)
	}
	// Unrelated/malformed notifications arrived already; the flow is pending
	// until its own completion, then a fresh status check decides.
	signed = true
	wait(t, c, st.Flow, func(s Status) bool { return s.Done && s.Event.Kind == EventSuccess })
	if b, _ := os.ReadFile(argv); strings.TrimSpace(string(b)) != "app-server --listen stdio://" {
		t.Fatalf("argv %q", b)
	}

	// Completed by the server but still signed out per the status check.
	signed = false
	st, _ = startWhenFree(c, "codex", "codex.browser")
	got = wait(t, c, st.Flow, func(s Status) bool { return s.Done })
	if got.Event.Reason != ReasonNotSigned {
		t.Fatalf("%+v", got)
	}
}

func TestCodexUnrelatedNotificationsNeverComplete(t *testing.T) {
	c := codexController(t, "noise", func() bool { return true }, Options{})
	st, _ := c.Start(context.Background(), "codex", "codex.device")
	got := wait(t, c, st.Flow, func(s Status) bool { return s.Event.Code != "" })
	if got.Event.URL != "https://auth.openai.com/codex/device" || got.Event.Code != "ABCD-12345" {
		t.Fatalf("%+v", got)
	}
	time.Sleep(400 * time.Millisecond)
	if got, _ := c.Status(st.Flow); got.Done {
		t.Fatalf("completed by a notification for another login: %+v", got)
	}
}

func TestCodexFailedOrExpiredLoginOffersAlternatives(t *testing.T) {
	c := codexController(t, "expired", func() bool { return true }, Options{})
	st, _ := c.Start(context.Background(), "codex", "codex.browser")
	got := wait(t, c, st.Flow, func(s Status) bool { return s.Done })
	if got.Event.Kind != EventFailure || got.Event.Reason != ReasonFailed || strings.Join(choiceIDs(got.Event), ",") != "codex.device,codex.apikey" {
		t.Fatalf("%+v", got)
	}
	// The slot is free for the alternate method.
	if _, err := startWhenFree(c, "codex", "codex.device"); err != nil {
		t.Fatal(err)
	}
}

func TestCodexCallbackPortConflictOffersAlternatives(t *testing.T) {
	c := codexController(t, "portbusy", nil, Options{})
	st, _ := c.Start(context.Background(), "codex", "codex.browser")
	got := wait(t, c, st.Flow, func(s Status) bool { return s.Done })
	if got.Event.Reason != ReasonFailed || strings.Join(choiceIDs(got.Event), ",") != "codex.device,codex.apikey" {
		t.Fatalf("%+v", got)
	}
	if b, _ := marshal(got); strings.Contains(b, "1455") {
		t.Fatalf("server text leaked: %s", b)
	}
	st, _ = startWhenFree(c, "codex", "codex.device")
	wait(t, c, st.Flow, func(s Status) bool { return s.Event.Code != "" })
}

func TestCodexRejectsLinkOutsideProviderHost(t *testing.T) {
	cancelFile := filepath.Join(t.TempDir(), "cancel")
	c := codexController(t, "badhost", nil, Options{}, "LUNAR_FAKE_CANCEL_FILE="+cancelFile)
	st, _ := c.Start(context.Background(), "codex", "codex.browser")
	got := wait(t, c, st.Flow, func(s Status) bool { return s.Done })
	if got.Event.Reason != ReasonFailed || got.Event.URL != "" {
		t.Fatalf("%+v", got)
	}
	if b, _ := os.ReadFile(cancelFile); string(b) != "L1" {
		t.Fatalf("pending login not cancelled: %q", b)
	}
}

func TestCodexAPIKeyCompletesImmediatelyOverPrivateRPC(t *testing.T) {
	dir := t.TempDir()
	keyFile, argv := filepath.Join(dir, "key"), filepath.Join(dir, "argv")
	c := codexController(t, "key", func() bool { return true }, Options{}, "LUNAR_FAKE_KEY_FILE="+keyFile, "LUNAR_FAKE_ARGV="+argv)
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
	if b, _ := os.ReadFile(keyFile); string(b) != secret {
		t.Fatalf("server received %q", b)
	}
	if b, _ := os.ReadFile(argv); strings.Contains(string(b), secret) {
		t.Fatalf("argv has the key: %q", b)
	}
	if b, _ := marshal(done); strings.Contains(b, secret) {
		t.Fatalf("status leaks the key: %s", b)
	}
}

func TestCodexRejectedKeyFailsWithoutEchoingIt(t *testing.T) {
	c := codexController(t, "keyfail", func() bool { return true }, Options{})
	st, _ := c.Start(context.Background(), "codex", "codex.apikey")
	c.Input(st.Flow, st.Nonce, secret)
	done := wait(t, c, st.Flow, func(s Status) bool { return s.Done })
	if b, _ := marshal(done); done.Event.Reason != ReasonFailed || strings.Contains(b, "SYNTHETIC") || strings.Join(choiceIDs(done.Event), ",") != "codex.browser,codex.device" {
		t.Fatalf("%s", b)
	}
}

func TestCodexCancelAndExpiryCancelPendingLoginAndReapServer(t *testing.T) {
	for _, mode := range []string{"cancel", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			cancelFile := filepath.Join(t.TempDir(), "cancel")
			opts := Options{}
			if mode == "timeout" {
				opts.Expiry = 400 * time.Millisecond
			}
			c := codexController(t, "noise", func() bool { return true }, opts, "LUNAR_FAKE_CANCEL_FILE="+cancelFile)
			st, _ := c.Start(context.Background(), "codex", "codex.browser")
			wait(t, c, st.Flow, func(s Status) bool { return s.Event.URL != "" })
			want := ReasonTimeout
			if mode == "cancel" {
				c.Cancel(st.Flow, st.Nonce)
				want = ReasonCancelled
			}
			got := wait(t, c, st.Flow, func(s Status) bool { return s.Done })
			if got.Event.Reason != want {
				t.Fatalf("%+v", got)
			}
			// The slot frees only after the server was told and reaped.
			if _, err := startWhenFree(c, "codex", "codex.browser"); err != nil {
				t.Fatal(err)
			}
			if b, _ := os.ReadFile(cancelFile); string(b) != "L1" {
				t.Fatalf("account/login/cancel not sent for L1: %q", b)
			}
		})
	}
}

func TestCodexModelsArePagedAndNeedSignedInAccount(t *testing.T) {
	c := codexController(t, "x", func() bool { return true }, Options{})
	ms, err := c.Models(context.Background(), "codex")
	if err != nil || len(ms) != 2 || ms[0].ID != "a" || ms[1].Name != "B" {
		t.Fatalf("%+v %v", ms, err)
	}
	out := codexController(t, "x", func() bool { return false }, Options{})
	if _, err := out.Models(context.Background(), "codex"); err != ErrNoModels {
		t.Fatalf("signed out: %v", err)
	}
	if _, err := c.Models(context.Background(), "claude"); err != ErrNoModels {
		t.Fatalf("other runtime: %v", err)
	}
}

func TestCodexMissingConfiguredProfileIsInitialized(t *testing.T) {
	home := filepath.Join(t.TempDir(), "fresh", "codex")
	signed := false
	c := codexController(t, "complete", func() bool { return signed }, Options{}, "CODEX_HOME="+home)
	st, _ := c.Start(context.Background(), "codex", "codex.browser")
	wait(t, c, st.Flow, func(s Status) bool { return s.Event.URL != "" })
	fi, err := os.Stat(home)
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("%v %v", fi, err)
	}
	signed = true
	wait(t, c, st.Flow, func(s Status) bool { return s.Done && s.Event.Kind == EventSuccess })
}

func TestCodexRelativeProfileIsRefused(t *testing.T) {
	c := codexController(t, "complete", nil, Options{}, "CODEX_HOME=rel/dir")
	st, _ := c.Start(context.Background(), "codex", "codex.browser")
	got := wait(t, c, st.Flow, func(s Status) bool { return s.Done })
	if got.Event.Kind != EventFailure {
		t.Fatalf("%+v", got)
	}
	if _, err := os.Stat("rel"); err == nil {
		t.Fatal("created relative dir")
	}
}
