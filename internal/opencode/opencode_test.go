package opencode

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/onboarding"
)

const synthetic = "sk-SYNTHETIC-key-424242"

func TestFreeOnlyFreshProfileIsNotSignedIn(t *testing.T) {
	p := newProfile(t)
	st, err := Inspect(context.Background(), p.e(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.SignedIn || !st.Free || len(st.Providers) != 0 || len(st.Models.Groups) != 0 {
		t.Fatalf("%+v", st)
	}
	reaped(t, p)
}

func TestEnvironmentAndPersistedCredentials(t *testing.T) {
	p := newProfile(t, "OPENROUTER_API_KEY=x")
	st, err := Inspect(context.Background(), p.e(), nil)
	if err != nil || !st.SignedIn || len(st.Providers) != 1 || st.Providers[0].ID != "openrouter" || st.Providers[0].Source != "environment" {
		t.Fatalf("env: %+v %v", st, err)
	}
	p = newProfile(t)
	p.writeAuth(t, map[string]string{"openai": "api"})
	st, err = Inspect(context.Background(), p.e(), nil)
	if err != nil || !st.SignedIn || st.Providers[0].ID != "openai" || st.Providers[0].Source != "stored" {
		t.Fatalf("stored: %+v %v", st, err)
	}
	// An OAuth credential for a provider the server reports as "custom".
	p.writeAuth(t, map[string]string{"github-copilot": "oauth"})
	if st, _ = Inspect(context.Background(), p.e(), nil); !st.SignedIn || st.Providers[0].ID != "github-copilot" {
		t.Fatalf("oauth: %+v", st)
	}
}

func TestOverlappingModelNamesStayProviderScopedAndCutoffIsShared(t *testing.T) {
	p := newProfile(t, "OPENROUTER_API_KEY=x")
	p.writeAuth(t, map[string]string{"openai": "api"})
	st, err := Inspect(context.Background(), p.e(), nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	n := 0
	for _, g := range st.Models.Groups {
		for _, m := range g.Models {
			if !strings.HasPrefix(m.Key, g.Provider+"/") || seen[m.Key] || strings.HasPrefix(m.Key, "opencode/") {
				t.Fatalf("bad pill %q in %s", m.Key, g.Provider)
			}
			seen[m.Key] = true
			n++
		}
	}
	if n != MaxModels || st.Models.Shown != MaxModels || st.Models.Total != 3+9 {
		t.Fatalf("shown=%d total=%d pills=%d", st.Models.Shown, st.Models.Total, n)
	}
	// Both providers have a "gpt-5"; ensure whichever are shown are distinct keys.
	if len(st.Models.Groups) != 2 {
		t.Fatalf("groups: %+v", st.Models.Groups)
	}
}

func TestParseAuthListIncludesEnvironmentSection(t *testing.T) {
	out := "\x1b[0m\n┌  Credentials ~/x/auth.json\n│\n●  OpenAI api\n│\n●  GitHub Copilot oauth\n│\n└  2 credentials\n\n┌  Environment\n│\n●  OpenRouter OPENROUTER_API_KEY\n│\n└  1 environment variable\n"
	got := ParseAuthList(out)
	if len(got) != 3 || got[0].Name != "OpenAI" || got[1].Name != "GitHub Copilot" || got[2].Name != "OpenRouter" || !got[2].Environment || got[0].Environment {
		t.Fatalf("%+v", got)
	}
	if len(ParseAuthList("└  0 credentials")) != 0 {
		t.Fatal("zero credentials")
	}
}

func TestPromptConditions(t *testing.T) {
	pr := Prompt{When: &When{Key: "k", Op: "eq", Value: "v"}}
	if pr.Active(map[string]string{"k": "x"}) || !pr.Active(map[string]string{"k": "v"}) {
		t.Fatal("eq")
	}
	if (Prompt{When: &When{Key: "k", Op: "weird", Value: "v"}}).Active(nil) {
		t.Fatal("unknown op must hide")
	}
	if (Prompt{When: &When{Key: "k", Op: "neq", Value: "v"}}).Active(nil) || (Prompt{When: &When{Key: "k", Op: "eq", Value: ""}}).Active(nil) {
		t.Fatal("undefined dependency must skip for both operators")
	}
	if !(Prompt{}).Active(nil) {
		t.Fatal("no condition")
	}
}

func TestServerRequiresCredentialsBindsLoopbackAndIsReaped(t *testing.T) {
	p := newProfile(t)
	srv, err := StartServer(context.Background(), p.e())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(srv.base, "http://127.0.0.1:") {
		t.Fatalf("base %q", srv.base)
	}
	other := &Server{base: srv.base, user: "lunar", pass: "wrong", client: srv.client}
	if _, err := other.Providers(context.Background()); err == nil {
		t.Fatal("wrong password accepted")
	}
	if _, err := srv.Providers(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv.Close()
	srv.Close() // idempotent
	reaped(t, p)
	if argv, _ := os.ReadFile(filepath.Join(p.state, "argv")); strings.Contains(string(argv), srv.pass) {
		t.Fatal("server password in argv")
	}
}

func TestServerDoesNotFollowRedirects(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("authenticated call followed the redirect to another server")
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()

	srv := &Server{base: redirect.URL, user: "lunar", pass: "fixture-password", client: serverClient()}
	err := srv.call(t.Context(), http.MethodPost, "/session", struct{}{}, nil)
	var api *APIError
	if !errors.As(err, &api) || api.Status != http.StatusTemporaryRedirect {
		t.Fatalf("expected redirect status, got %v", err)
	}
}

// reaped fails if any fake server recorded for the profile is still alive.
func reaped(t *testing.T, p profile) {
	t.Helper()
	ents, _ := os.ReadDir(p.state)
	n := 0
	for _, e := range ents {
		var pid int
		if _, err := fmtSscanf(e.Name(), &pid); err != nil {
			continue
		}
		n++
		for end := time.Now().Add(3 * time.Second); syscall.Kill(pid, 0) == nil && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		}
		if syscall.Kill(pid, 0) == nil {
			t.Fatalf("server %d still running", pid)
		}
	}
	if n == 0 {
		t.Fatal("no server was started")
	}
}

// ---- login flows through the onboarding controller ----

func controller(t *testing.T, p profile, opts onboarding.Options, rej ...*Rejections) *onboarding.Controller {
	t.Helper()
	var r *Rejections
	if len(rej) > 0 {
		r = rej[0]
	}
	opts.Drivers = map[string]onboarding.Driver{"opencode.login": Login(p.env, r), "opencode.upgrade": Upgrade(p.env)}
	opts.Ready = func(ctx context.Context, _ string) onboarding.Readiness {
		creds, err := AuthList(ctx, p.e())
		return onboarding.Readiness{Path: p.path, Supported: true, SignedIn: err == nil && len(creds) > 0}
	}
	c := onboarding.New(opts)
	t.Cleanup(c.Close)
	return c
}

func waitFor(t *testing.T, c *onboarding.Controller, id string, pred func(onboarding.Status) bool) onboarding.Status {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if st, err := c.Status(id); err == nil && pred(st) {
			return st
		}
	}
	st, _ := c.Status(id)
	t.Fatalf("timed out; last %+v", st)
	return st
}

func kind(k onboarding.EventKind) func(onboarding.Status) bool {
	return func(s onboarding.Status) bool { return s.Event.Kind == k }
}

func answer(t *testing.T, c *onboarding.Controller, st onboarding.Started, k onboarding.EventKind, value string) onboarding.Status {
	t.Helper()
	got := waitFor(t, c, st.Flow, kind(k))
	if err := c.Answer(st.Flow, st.Nonce, got.Event.Question, value); err != nil {
		t.Fatalf("input %q: %v (%+v)", value, err, got)
	}
	return got
}

func start(t *testing.T, c *onboarding.Controller) onboarding.Started {
	t.Helper()
	st, err := c.Start(context.Background(), "opencode", "opencode.login")
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestLoginAutoOAuth(t *testing.T) {
	p := newProfile(t)
	c := controller(t, p, onboarding.Options{})
	st := start(t, c)
	chooser := answer(t, c, st, onboarding.EventChoice, "openai")
	// Providers that advertise no method on the real build (OpenRouter,
	// Anthropic, OpenCode) are still offered, with the standard API key.
	offered := map[string]bool{}
	for _, ch := range chooser.Event.Choices {
		offered[ch.Action] = true
	}
	for _, id := range []string{"openai", "openrouter", "anthropic", FreeProvider} {
		if !offered[id] {
			t.Fatalf("%s not offered: %+v", id, chooser.Event.Choices)
		}
	}
	m := answer(t, c, st, onboarding.EventChoice, "0") // method chooser
	if len(m.Event.Choices) != 3 || m.Event.Choices[0].Label != "Browser" {
		t.Fatalf("methods: %+v", m.Event)
	}
	b := waitFor(t, c, st.Flow, kind(onboarding.EventBrowser))
	_ = b
	done := waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Done })
	if done.Event.Kind != onboarding.EventSuccess {
		t.Fatalf("%+v", done)
	}
	if obs, _ := os.ReadFile(filepath.Join(p.state, "authorize")); !strings.Contains(string(obs), "openai 0") {
		t.Fatalf("authorize: %q", obs)
	}
	reaped(t, p)
}

func TestLoginCodeOAuthUsesMaskedCodeAndRejectsWrongCode(t *testing.T) {
	for _, code := range []string{"CODE-OK", "WRONG-CODE"} {
		p := newProfile(t)
		c := controller(t, p, onboarding.Options{})
		st := start(t, c)
		answer(t, c, st, onboarding.EventChoice, "openai")
		answer(t, c, st, onboarding.EventChoice, "1")
		in := waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Event.Kind == onboarding.EventInput && s.Event.URL != "" })
		if !in.Event.Masked || in.Event.URL != "https://auth.example.test/authorize?state=abc" || in.Event.Detail == "" {
			t.Fatalf("%+v", in.Event)
		}
		reply(c, st, code)
		done := waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Done })
		if (code == "CODE-OK") != (done.Event.Kind == onboarding.EventSuccess) {
			t.Fatalf("%s: %+v", code, done)
		}
		if b, _ := jsonOf(done); strings.Contains(b, code) {
			t.Fatalf("code in status: %s", b)
		}
		reaped(t, p)
	}
}

func TestLoginOpenAIStandardAPIMethodUsesPutNotTerminal(t *testing.T) {
	p := newProfile(t)
	c := controller(t, p, onboarding.Options{})
	st := start(t, c)
	answer(t, c, st, onboarding.EventChoice, "openai")
	mc := waitFor(t, c, st.Flow, kind(onboarding.EventChoice))
	if len(mc.Event.Choices) != 3 || mc.Event.Choices[2].Label != "Manually enter API Key" {
		t.Fatalf("%+v", mc.Event.Choices)
	}
	answer(t, c, st, onboarding.EventChoice, "2")
	in := waitFor(t, c, st.Flow, kind(onboarding.EventInput))
	if !in.Event.Masked || !strings.Contains(in.Event.Label, "OpenAI") {
		t.Fatalf("%+v", in.Event)
	}
	reply(c, st, synthetic)
	done := waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Done })
	if done.Event.Kind != onboarding.EventSuccess {
		t.Fatalf("%+v", done)
	}
	auth, _ := os.ReadFile(filepath.Join(p.data, "opencode", "auth.json"))
	if !strings.Contains(string(auth), `"openai"`) {
		t.Fatalf("PUT did not store the key: %s", auth)
	}
	// The terminal adapter was never started.
	if obs, _ := os.ReadFile(filepath.Join(p.state, "terminal")); len(obs) != 0 {
		t.Fatalf("terminal used: %q", obs)
	}
	reaped(t, p)
}

func TestLoginAPIKeyIsKeyedToChosenProviderAndNeverLeaks(t *testing.T) {
	p := newProfile(t)
	c := controller(t, p, onboarding.Options{})
	st := start(t, c)
	answer(t, c, st, onboarding.EventChoice, "openrouter")
	in := waitFor(t, c, st.Flow, kind(onboarding.EventInput)) // single method: no chooser
	if !in.Event.Masked || !strings.Contains(in.Event.Label, "OpenRouter") {
		t.Fatalf("%+v", in.Event)
	}
	reply(c, st, synthetic)
	done := waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Done })
	if done.Event.Kind != onboarding.EventSuccess {
		t.Fatalf("%+v", done)
	}
	if b, _ := jsonOf(done); strings.Contains(b, synthetic) {
		t.Fatalf("key in status: %s", b)
	}
	auth, _ := os.ReadFile(filepath.Join(p.data, "opencode", "auth.json"))
	if !strings.Contains(string(auth), "openrouter") || strings.Contains(string(auth), `"openai"`) {
		t.Fatalf("auth: %s", auth)
	}
	// Nothing in argv or the fake's observations holds the key.
	ents, _ := os.ReadDir(p.state)
	for _, e := range ents {
		if b, _ := os.ReadFile(filepath.Join(p.state, e.Name())); strings.Contains(string(b), synthetic) {
			t.Fatalf("key observed in %s", e.Name())
		}
	}
	reaped(t, p)
}

func TestLoginExtraPromptsAreConditionalAndForwarded(t *testing.T) {
	for _, tc := range []struct {
		deployment string
		wantURLAsk bool
	}{{"github.com", false}, {"enterprise", true}} {
		p := newProfile(t)
		c := controller(t, p, onboarding.Options{})
		st := start(t, c)
		answer(t, c, st, onboarding.EventChoice, "github-copilot")
		answer(t, c, st, onboarding.EventChoice, tc.deployment)
		if tc.wantURLAsk {
			in := answer(t, c, st, onboarding.EventInput, "company.ghe.com")
			if in.Event.Masked || in.Event.Label != "Enterprise URL" {
				t.Fatalf("%+v", in.Event)
			}
		}
		done := waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Done })
		if done.Event.Kind != onboarding.EventSuccess {
			t.Fatalf("%s: %+v", tc.deployment, done)
		}
		obs, _ := os.ReadFile(filepath.Join(p.state, "authorize"))
		if !strings.Contains(string(obs), `"deploymentType":"`+tc.deployment+`"`) || strings.Contains(string(obs), "enterpriseUrl") != tc.wantURLAsk {
			t.Fatalf("%s: inputs %q", tc.deployment, obs)
		}
	}
}

func observed(t *testing.T, p profile, name string) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(p.state, name))
	return string(b)
}

func TestPluginAPIMethodWithPromptsCompletesThroughPrivateTerminal(t *testing.T) {
	p := newProfile(t)
	c := controller(t, p, onboarding.Options{})
	st := start(t, c)
	answer(t, c, st, onboarding.EventChoice, "acme")
	in := answer(t, c, st, onboarding.EventInput, "tenant-1")
	if in.Event.Label != "Tenant" || in.Event.Masked {
		t.Fatalf("%+v", in.Event)
	}
	answer(t, c, st, onboarding.EventChoice, "eu") // select: moves the terminal's cursor
	key := waitFor(t, c, st.Flow, kind(onboarding.EventInput))
	if !key.Event.Masked || !strings.Contains(key.Event.Label, "Acme") {
		t.Fatalf("%+v", key.Event)
	}
	reply(c, st, synthetic)
	done := waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Done })
	if done.Event.Kind != onboarding.EventSuccess {
		t.Fatalf("%+v", done)
	}
	obs := observed(t, p, "terminal")
	if !strings.Contains(obs, "argv acme Acme key") || !strings.Contains(obs, "tenant=tenant-1 region=EU") {
		t.Fatalf("terminal saw %q", obs)
	}
	if b, _ := jsonOf(done); strings.Contains(b, synthetic) {
		t.Fatalf("key in status: %s", b)
	}
	ents, _ := os.ReadDir(p.state)
	for _, e := range ents {
		if b, _ := os.ReadFile(filepath.Join(p.state, e.Name())); strings.Contains(string(b), synthetic) {
			t.Fatalf("key observed in %s", e.Name())
		}
	}
	reaped(t, p)
}

func TestTerminalPublishesOnlyVerificationLinksNotEchoedAnswers(t *testing.T) {
	for _, tenant := range []string{"https://tenant.example.test", "Visit https://tenant.example.test", "example", "a"} {
		t.Run(tenant, func(t *testing.T) { verificationLinksCase(t, tenant) })
	}
}

func TestVerificationURLIgnoresPromptHeadingsAndEchoes(t *testing.T) {
	for name, in := range map[string]string{
		"active heading": "◆  Open https://docs.example.test/tenant to find your tenant ID\n│  _\n└\n",
		"echo":           "◇  Tenant\n│  Visit https://tenant.example.test\n│\n",
	} {
		if u := verificationURL(in); u != "" {
			t.Errorf("%s: published %q", name, u)
		}
	}
	for name, in := range map[string]string{
		"same line":      "◇  Key\n│  ▪▪▪▪\n│\n│  Verify at https://a.example.test/v\n",
		"following line": "◇  Key\n│  ▪▪▪▪\n│\n│  Open this link to verify:\n│  https://a.example.test/v\n",
	} {
		if u := verificationURL(in); u != "https://a.example.test/v" {
			t.Errorf("%s: got %q", name, u)
		}
	}
}

func TestVerificationURLEchoNeedsWholeLineMatch(t *testing.T) {
	in := "◇  Key\n│  ▪▪▪▪\n│\n│  Verify at https://auth.example.test/verify?s=2\n"
	for _, typed := range []string{"example", "a", "Verify"} {
		if u := verificationURL(in, typed); u != "https://auth.example.test/verify?s=2" {
			t.Errorf("typed %q: got %q", typed, u)
		}
	}
	echo := "Verify at https://x.example.test/v\n"
	if u := verificationURL(echo, "Verify at https://x.example.test/v"); u != "" {
		t.Errorf("standalone echo published %q", u)
	}
}

func verificationLinksCase(t *testing.T, tenant string) {
	p := newProfile(t)
	c := controller(t, p, onboarding.Options{})
	st := start(t, c)
	var mu sync.Mutex
	urls := map[string]bool{}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
			if s, err := c.Status(st.Flow); err == nil && s.Event.URL != "" {
				mu.Lock()
				urls[s.Event.URL] = true
				mu.Unlock()
			}
		}
	}()
	answer(t, c, st, onboarding.EventChoice, "acme")
	answer(t, c, st, onboarding.EventInput, tenant)
	answer(t, c, st, onboarding.EventChoice, "us")
	key := waitFor(t, c, st.Flow, kind(onboarding.EventInput))
	time.Sleep(300 * time.Millisecond) // the echoed URL stays on screen while the CLI pauses
	reply(c, st, synthetic)
	waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Event.URL == "https://auth.example.test/verify?s=2" })
	if done := waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Done }); done.Event.Kind != onboarding.EventSuccess || !key.Event.Masked {
		t.Fatalf("%+v", done)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(urls) != 1 || !urls["https://auth.example.test/verify?s=2"] {
		t.Fatalf("published links: %v", urls)
	}
}

func TestPluginAPIMethodWithExchangeButNoPromptsUsesTerminalNotPutAuth(t *testing.T) {
	p := newProfile(t)
	c := controller(t, p, onboarding.Options{})
	st := start(t, c)
	answer(t, c, st, onboarding.EventChoice, "exch")
	key := waitFor(t, c, st.Flow, kind(onboarding.EventInput))
	if !key.Event.Masked {
		t.Fatalf("%+v", key.Event)
	}
	reply(c, st, synthetic)
	b := waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Event.URL != "" })
	if b.Event.URL != "https://auth.example.test/verify?s=1" {
		t.Fatalf("%+v", b.Event)
	}
	done := waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Done })
	if done.Event.Kind != onboarding.EventSuccess || !strings.Contains(observed(t, p, "terminal"), "argv exch Exchange key") {
		t.Fatalf("%+v", done)
	}
}

// A page on the loopback of the CLI's machine cannot be reached from the
// browser of a headless flow, so the user is told how to do it in a terminal.
func TestHeadlessPluginMethodWithLoopbackPageGivesTerminalInstructions(t *testing.T) {
	for _, page := range []string{
		"http://localhost:1455/authorize",
		"http://127.0.0.1:1455/authorize",
		"http://[::1]:1455/authorize",
		"https://localhost:1455/authorize",
		"https://auth.example.test/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fcb",
	} {
		t.Run(page, func(t *testing.T) {
			p := newProfile(t, "FAKE_NO_BROWSER=1", "FAKE_VERIFY_URL="+page)
			c := controller(t, p, onboarding.Options{Headless: true})
			st := start(t, c)
			answer(t, c, st, onboarding.EventChoice, "exch")
			waitFor(t, c, st.Flow, kind(onboarding.EventInput))
			reply(c, st, synthetic)
			done := waitFor(t, c, st.Flow, func(s onboarding.Status) bool {
				if s.Event.URL != "" {
					t.Fatalf("published %q", s.Event.URL)
				}
				return s.Done
			})
			if ev := done.Event; ev.Reason != onboarding.ReasonCallback || ev.Port != 1455 || ev.Command != "opencode auth login --provider exch" {
				t.Fatalf("%+v", ev)
			}
			reaped(t, p)
			if _, err := os.Stat(filepath.Join(p.data, "opencode", "auth.json")); err == nil {
				t.Fatal("a credential was stored")
			}
		})
	}
}

// On the user's own computer such a page works, and the CLI is left to it.
func TestLocalPluginMethodWithLoopbackPageIsLeftToTheCLI(t *testing.T) {
	p := newProfile(t, "FAKE_VERIFY_URL=http://localhost:1455/authorize")
	c := controller(t, p, onboarding.Options{})
	st := start(t, c)
	answer(t, c, st, onboarding.EventChoice, "exch")
	waitFor(t, c, st.Flow, kind(onboarding.EventInput))
	reply(c, st, synthetic)
	done := waitFor(t, c, st.Flow, func(s onboarding.Status) bool {
		if s.Event.URL != "" {
			t.Fatalf("published %q", s.Event.URL)
		}
		return s.Done
	})
	if done.Event.Kind != onboarding.EventSuccess {
		t.Fatalf("%+v", done)
	}
}

func TestLoopbackURLNeedsAnInstructionAndALoopbackAddress(t *testing.T) {
	const page = "http://localhost:1455/authorize"
	for in, want := range map[string]string{
		"Verify at " + page + ".\n":                                page,
		"Open this link to verify:\n" + page + "\n":                page,
		"Listening on " + page + "\n":                              "",
		"Verify at http://auth.example.test/authorize\n":           "",
		"◆  Visit " + page + " for your key\n│  _\n└\n":            "",
		"◇  Tenant\n│  Visit " + page + "\n│\n":                    "",
		"Visit http://docs.example.test\nVerify at " + page + "\n": page,
	} {
		if u := loopbackURL(in); u != want {
			t.Errorf("%q: got %q", in, u)
		}
	}
	if u := loopbackURL("Verify at "+page+"\n", "Verify at "+page); u != "" {
		t.Errorf("standalone echo gave %q", u)
	}
}

func TestPluginAPIMethodUnknownStepStopsCleanlyAndReapsChild(t *testing.T) {
	p := newProfile(t)
	c := controller(t, p, onboarding.Options{})
	st := start(t, c)
	answer(t, c, st, onboarding.EventChoice, "weird")
	done := waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Done })
	if done.Event.Reason != "unsupported_step" || !strings.Contains(done.Event.Detail, "opencode auth login --provider weird") {
		t.Fatalf("%+v", done)
	}
	var pid int
	fmtSscan(strings.TrimSpace(observed(t, p, "pid")), &pid)
	for end := time.Now().Add(3 * time.Second); syscall.Kill(pid, 0) == nil && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
	}
	if pid == 0 || syscall.Kill(pid, 0) == nil {
		t.Fatalf("terminal child %d still running", pid)
	}
	if _, err := os.Stat(filepath.Join(p.data, "opencode", "auth.json")); err == nil {
		t.Fatal("a credential was stored")
	}
}

func TestFreeOnlyVersusConfiguredOpenCodeCredential(t *testing.T) {
	p := newProfile(t)
	st, _ := Inspect(context.Background(), p.e(), nil)
	if st.SignedIn || !st.Free {
		t.Fatalf("free only: %+v", st)
	}
	p.writeAuth(t, map[string]string{"opencode": "api"})
	st, err := Inspect(context.Background(), p.e(), nil)
	if err != nil || !st.SignedIn || !st.Free || len(st.Providers) != 1 || st.Providers[0].ID != FreeProvider || st.Providers[0].Source != "stored" {
		t.Fatalf("configured: %+v %v", st, err)
	}
	// Login to it through the chooser stores the key and counts.
	p = newProfile(t)
	c := controller(t, p, onboarding.Options{})
	fl := start(t, c)
	answer(t, c, fl, onboarding.EventChoice, FreeProvider)
	answer(t, c, fl, onboarding.EventInput, synthetic)
	if done := waitFor(t, c, fl.Flow, func(s onboarding.Status) bool { return s.Done }); done.Event.Kind != onboarding.EventSuccess {
		t.Fatalf("%+v", done)
	}
}

func TestExistingProviderCannotSatisfyAnotherProvidersLogin(t *testing.T) {
	// Provider A (openai) is signed in; provider B's (openrouter) key is saved
	// but B is absent from the fresh connected list.
	p := newProfile(t, "FAKE_NOT_CONNECTED=openrouter")
	p.writeAuth(t, map[string]string{"openai": "api"})
	rej := &Rejections{}
	c := controller(t, p, onboarding.Options{}, rej)
	st := start(t, c)
	answer(t, c, st, onboarding.EventChoice, "openrouter")
	answer(t, c, st, onboarding.EventInput, synthetic)
	done := waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Done })
	if done.Event.Kind != onboarding.EventFailure || done.Event.Reason != onboarding.ReasonNotSigned {
		t.Fatalf("A satisfied B's login: %+v", done)
	}
	s, err := Inspect(context.Background(), p.e(), rej)
	if err != nil || !s.Has("openai") || s.Has("openrouter") || len(s.Rejected) != 1 || s.Rejected[0].ID != "openrouter" || s.Rejected[0].Reason != ReasonNotConnected {
		t.Fatalf("%+v %v", s, err)
	}
	// Existing credentials survive, and a later successful login clears it.
	auth, _ := os.ReadFile(filepath.Join(p.data, "opencode", "auth.json"))
	if !strings.Contains(string(auth), "openai") {
		t.Fatalf("existing credential lost: %s", auth)
	}
	rej.Clear("openrouter")
	if s, _ = Inspect(context.Background(), p.e(), rej); len(s.Rejected) != 0 {
		t.Fatalf("%+v", s)
	}
}

func TestRejectedStoredProviderIsReportedForLogInAgain(t *testing.T) {
	p := newProfile(t)
	p.writeAuth(t, map[string]string{"openai": "api", "openrouter": "api"})
	rej := &Rejections{}
	rej.Set("openai", ReasonRejected)
	s, err := Inspect(context.Background(), p.e(), rej)
	if err != nil || s.Has("openai") || !s.Has("openrouter") || !s.SignedIn || len(s.Rejected) != 1 || s.Rejected[0].Name != "OpenAI" {
		t.Fatalf("%+v %v", s, err)
	}
	for _, g := range s.Models.Groups {
		if g.Provider == "openai" {
			t.Fatal("rejected provider's models offered")
		}
	}
}

func TestModelsBeyondCutoffAreExposedGroupedByProvider(t *testing.T) {
	mk := func(id string, n int) Provider {
		p := Provider{ID: id, Name: id, Models: map[string]Model{}}
		for i := 0; i < n; i++ {
			k := string(rune('a' + i))
			p.Models[k] = Model{ID: k, Name: "shared-" + k, ReleaseDate: "2026-01-01"}
		}
		return p
	}
	ms := BuildModels([]Provider{mk("p1", 9), mk("p2", 3)}, []string{"p1", "p2"})
	// p1 fills the cutoff, so p2's group starts after it.
	if ms.Shown != 9 || ms.Total != 12 || len(ms.Groups) != 1 || ms.Groups[0].Provider != "p1" {
		t.Fatalf("%+v", ms)
	}
	if len(ms.More) != 1 || ms.More[0].Provider != "p2" || len(ms.More[0].Models) != 3 {
		t.Fatalf("more: %+v", ms.More)
	}
	// Overlapping display names keep distinct provider-scoped keys.
	if ms.Groups[0].Models[0].Name != ms.More[0].Models[0].Name || ms.Groups[0].Models[0].Key == ms.More[0].Models[0].Key {
		t.Fatalf("keys %q %q", ms.Groups[0].Models[0].Key, ms.More[0].Models[0].Key)
	}
	// A group split by the cutoff continues in More.
	ms = BuildModels([]Provider{mk("p1", 6), mk("p2", 6)}, []string{"p1", "p2"})
	if len(ms.Groups) != 2 || len(ms.Groups[1].Models) != 3 || len(ms.More) != 1 || len(ms.More[0].Models) != 3 {
		t.Fatalf("%+v", ms)
	}
}

func TestUnsafeAuthorizationLinkFailsTheFlow(t *testing.T) {
	p := newProfile(t, "FAKE_BAD_URL=1")
	c := controller(t, p, onboarding.Options{})
	st := start(t, c)
	answer(t, c, st, onboarding.EventChoice, "github-copilot")
	answer(t, c, st, onboarding.EventChoice, "github.com")
	done := waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Done })
	if done.Event.Kind != onboarding.EventFailure || done.Event.URL != "" {
		t.Fatalf("%+v", done)
	}
	reaped(t, p)
}

func TestExpiredAndCancelledFlowsReapServerAndKeepCredentials(t *testing.T) {
	for _, how := range []string{"expiry", "cancel"} {
		t.Run(how, func(t *testing.T) {
			p := newProfile(t, "FAKE_HOLD_CALLBACK=1")
			p.writeAuth(t, map[string]string{"openrouter": "api"}) // existing credential
			opts := onboarding.Options{}
			if how == "expiry" {
				opts.Expiry = 600 * time.Millisecond
			}
			c := controller(t, p, opts)
			st := start(t, c)
			answer(t, c, st, onboarding.EventChoice, "openai")
			answer(t, c, st, onboarding.EventChoice, "0")
			waitFor(t, c, st.Flow, kind(onboarding.EventBrowser))
			time.Sleep(100 * time.Millisecond)
			if how == "cancel" {
				c.Cancel(st.Flow, st.Nonce)
			}
			done := waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Done })
			want := map[string]string{"expiry": onboarding.ReasonTimeout, "cancel": onboarding.ReasonCancelled}[how]
			if done.Event.Reason != want {
				t.Fatalf("%+v", done)
			}
			// Late input is ignored and the slot frees only after the child is gone.
			if err := c.Answer(st.Flow, st.Nonce, "late", "late"); err == nil {
				t.Fatal("late input accepted")
			}
			for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
				if s2, err := c.Start(context.Background(), "opencode", ""); err == nil && s2.Event.Kind == onboarding.EventChoice {
					break
				}
			}
			reaped(t, p)
			auth, _ := os.ReadFile(filepath.Join(p.data, "opencode", "auth.json"))
			if !strings.Contains(string(auth), "openrouter") {
				t.Fatalf("existing credential lost: %s", auth)
			}
		})
	}
}

func TestInstallMethodAndUpgradeStaysOnMajor(t *testing.T) {
	for path, want := range map[string]string{
		"/opt/homebrew/Cellar/opencode/1.19.6/bin/opencode": "brew",
		"/home/u/.bun/bin/opencode":                         "bun",
		"/usr/lib/node_modules/opencode-ai/bin/opencode":    "npm",
		"/home/u/.opencode/bin/opencode":                    "curl",
		"/usr/local/bin/mystery":                            "",
	} {
		if got := InstallMethod(path); got != want {
			t.Errorf("%s: %q want %q", path, got, want)
		}
	}
	// The detected method is passed; --major never is.
	dir := t.TempDir()
	cellar := filepath.Join(dir, "Cellar", "opencode", "1.19.6", "bin")
	os.MkdirAll(cellar, 0o755)
	p := newProfile(t)
	link := filepath.Join(cellar, "opencode")
	os.Symlink(p.path, link)
	p2 := p
	p2.path = link
	c := controller(t, p2, onboarding.Options{})
	st, err := c.Start(context.Background(), "opencode", "opencode.upgrade")
	if err != nil {
		t.Fatal(err)
	}
	done := waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Done })
	if done.Event.Kind != onboarding.EventSuccess {
		t.Fatalf("%+v", done)
	}
	if obs, _ := os.ReadFile(filepath.Join(p.state, "upgrade")); strings.TrimSpace(string(obs)) != "upgrade --method brew" {
		t.Fatalf("argv %q", obs)
	}
}

func fmtSscanf(name string, pid *int) (int, error) {
	if !strings.HasPrefix(name, "pid-") {
		return 0, os.ErrInvalid
	}
	return fmtSscan(strings.TrimPrefix(name, "pid-"), pid)
}

func reply(c *onboarding.Controller, st onboarding.Started, value string) error {
	cur, _ := c.Status(st.Flow)
	return c.Answer(st.Flow, st.Nonce, cur.Event.Question, value)
}

type stubHandle struct {
	path string
	ask  func(context.Context, onboarding.Event) (string, error)
}

func (h stubHandle) Path() string                   { return h.path }
func (h stubHandle) Publish(onboarding.Event) error { return nil }
func (h stubHandle) Ask(ctx context.Context, ev onboarding.Event) (string, error) {
	return h.ask(ctx, ev)
}

func regionMethod() Method {
	return Method{Type: "api", Label: "x", Prompts: []Prompt{{Type: "select", Key: "region", Message: "Region",
		Options: []Option{{Label: "US", Value: "us"}, {Label: "US Government", Value: "gov", Hint: "federal"}}}}}
}

func TestTerminalSelectNeedsOneExactLabelMatch(t *testing.T) {
	// "US" must not pick "US Government" (or the other way round), even though
	// each label contains the other's text or a hint is attached.
	p := newProfile(t)
	for _, tc := range []struct {
		value string
		downs string
	}{{"us", "downs=0"}, {"gov", "downs=1"}} {
		m := regionMethod()
		h := stubHandle{path: p.path}
		err := terminalLogin(context.Background(), h, p.env, "overlap", m, map[string]string{"region": tc.value}, "Overlap")
		if err != nil {
			t.Fatalf("%s: %v", tc.value, err)
		}
	}
	got := observed(t, p, "terminal")
	if !strings.Contains(got, "downs=0\n") || !strings.Contains(got, "downs=1\n") {
		t.Fatalf("terminal saw %q", got)
	}
}

func TestTerminalAmbiguousSelectStops(t *testing.T) {
	m := regionMethod()
	pr := &screenPrompt{message: "Region", options: []screenOption{{"US", true}, {"US", false}}}
	_, err := answerPrompt(context.Background(), stubHandle{}, "acme", m, map[string]string{"region": "us"}, map[string]bool{}, new(bool), pr, "Acme")
	var se *onboarding.StepError
	if !errors.As(err, &se) || se.Reason != "unsupported_step" {
		t.Fatalf("ambiguous select: %v", err)
	}
}

func TestTerminalSelectKeepsLiteralParentheses(t *testing.T) {
	m := Method{Type: "api", Label: "x", Prompts: []Prompt{{Type: "select", Key: "region", Message: "Region",
		Options: []Option{{Label: "US", Value: "us"}, {Label: "US (Government)", Value: "gov"}, {Label: "EU", Value: "eu", Hint: "Frankfurt"}}}}}
	pr := &screenPrompt{message: "Region", options: []screenOption{{"US", true}, {"US (Government)", false}, {"EU", false}}}
	for value, want := range map[string]string{"us": "\r", "gov": keyDown + "\r", "eu": keyDown + keyDown + "\r"} {
		got, err := answerPrompt(context.Background(), stubHandle{}, "acme", m, map[string]string{"region": value}, map[string]bool{}, new(bool), pr, "Acme")
		if err != nil || got != want {
			t.Fatalf("%s: %q %v", value, got, err)
		}
	}
	// A declared "US" with hint "Government" renders exactly like the
	// parenthesized label, so the two cannot be told apart.
	amb := Method{Type: "api", Label: "x", Prompts: []Prompt{{Type: "select", Key: "region", Message: "Region",
		Options: []Option{{Label: "US", Value: "a", Hint: "Government"}, {Label: "US (Government)", Value: "b"}}}}}
	_, err := answerPrompt(context.Background(), stubHandle{}, "acme", amb, map[string]string{"region": "a"}, map[string]bool{}, new(bool),
		&screenPrompt{message: "Region", options: []screenOption{{"US (Government)", true}}}, "Acme")
	var se *onboarding.StepError
	if !errors.As(err, &se) || se.Reason != "unsupported_step" {
		t.Fatalf("identical rendering: %v", err)
	}
}

func TestTerminalAnswersRejectControlCharacters(t *testing.T) {
	m := Method{Type: "api", Label: "x", Prompts: []Prompt{{Type: "text", Key: "tenant", Message: "Tenant"}}}
	for _, bad := range []string{"a\nb", "a\rb", "\x1b[B", "a\x03", "a\u0085b"} {
		_, err := answerPrompt(context.Background(), stubHandle{}, "acme", m, map[string]string{"tenant": bad}, map[string]bool{}, new(bool),
			&screenPrompt{message: "Tenant"}, "Acme")
		var se *onboarding.StepError
		if !errors.As(err, &se) || se.Reason != "invalid_input" {
			t.Fatalf("%q accepted: %v", bad, err)
		}
	}
	key := Method{Type: "api", Label: "x"}
	h := stubHandle{ask: func(context.Context, onboarding.Event) (string, error) { return synthetic + "\r2nd", nil }}
	_, err := answerPrompt(context.Background(), h, "acme", key, nil, map[string]bool{}, new(bool), &screenPrompt{message: "Enter your API key"}, "Acme")
	var se *onboarding.StepError
	if !errors.As(err, &se) || se.Reason != "invalid_input" || strings.Contains(se.Detail, synthetic) {
		t.Fatalf("key with line break: %v", err)
	}
	ok, err := answerPrompt(context.Background(), stubHandle{}, "acme", m, map[string]string{"tenant": "tenant 1"}, map[string]bool{}, new(bool), &screenPrompt{message: "Tenant"}, "Acme")
	if err != nil || ok != "tenant 1\r" {
		t.Fatalf("%q %v", ok, err)
	}
}

func TestTerminalEarlyReturnWithBufferedOutputReleasesRunner(t *testing.T) {
	p := newProfile(t)
	h := stubHandle{path: p.path, ask: func(ctx context.Context, _ onboarding.Event) (string, error) {
		// Hold the key question while the child floods the terminal and the
		// reader fills its buffer, then fail.
		time.Sleep(1500 * time.Millisecond)
		return "", errors.New("stop")
	}}
	done := make(chan error, 1)
	go func() {
		done <- terminalLogin(context.Background(), h, p.env, "flood", Method{Type: "api", Label: "x"}, nil, "Flood")
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected the driver's error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("terminalLogin did not return; the runtime slot would stay held")
	}
	var pid int
	fmtSscan(strings.TrimSpace(observed(t, p, "pid")), &pid)
	for end := time.Now().Add(3 * time.Second); syscall.Kill(pid, 0) == nil && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
	}
	if pid == 0 || syscall.Kill(pid, 0) == nil {
		t.Fatalf("terminal child %d still running", pid)
	}
}

func TestConfiguredOpenCodeKeepsFreeModelsSeparateFromKeyScopedChoices(t *testing.T) {
	p := newProfile(t)
	// Free-only: free models are listed apart and nothing is grouped.
	st, err := Inspect(context.Background(), p.e(), nil)
	if err != nil || st.SignedIn || len(st.Models.Groups) != 0 || len(st.Models.Free) != 2 {
		t.Fatalf("free only: %+v %v", st, err)
	}
	// Configured: the provider is signed in and exposes free and paid models.
	p.writeAuth(t, map[string]string{"opencode": "api"})
	st, err = Inspect(context.Background(), p.e(), nil)
	if err != nil || !st.SignedIn {
		t.Fatalf("configured: %+v %v", st, err)
	}
	if len(st.Models.Groups) != 1 || st.Models.Groups[0].Provider != FreeProvider ||
		len(st.Models.Groups[0].Models) != 1 || st.Models.Groups[0].Models[0].Key != "opencode/pro-a" ||
		st.Models.Total != 1 || st.Models.Shown != 1 {
		t.Fatalf("groups: %+v total=%d", st.Models.Groups, st.Models.Total)
	}
	keys := map[string]bool{}
	for _, m := range st.Models.Free {
		keys[m.Key] = true
	}
	if len(keys) != 2 || !keys["opencode/free-a"] || !keys["opencode/free-b"] {
		t.Fatalf("free: %+v", st.Models.Free)
	}
	// Free entries do not count against the shared nine-model cutoff.
	all := []Provider{{ID: FreeProvider, Name: "OpenCode", Models: map[string]Model{}}, {ID: "x", Name: "X", Models: map[string]Model{}}}
	for i := 0; i < 12; i++ {
		id := string(rune('a'+i)) + "-free"
		all[0].Models[id] = Model{ID: id, Cost: &struct {
			Input  float64 `json:"input"`
			Output float64 `json:"output"`
		}{}}
	}
	for i := 0; i < 9; i++ {
		id := "m" + string(rune('a'+i))
		all[1].Models[id] = Model{ID: id}
	}
	m := BuildModels(all, []string{FreeProvider, "x"})
	if m.Shown != 9 || len(m.Free) != 12 || len(m.More) != 0 {
		t.Fatalf("%+v", m)
	}
}

func TestTerminalSelectHintShownOnlyOnActiveRow(t *testing.T) {
	m := regionMethod() // "US", and "US Government" with hint "federal"
	// Real renderer: the hint appears on the active row only.
	inactive := &screenPrompt{message: "Region", options: []screenOption{{"US", true}, {"US Government", false}}}
	got, err := answerPrompt(context.Background(), stubHandle{}, "acme", m, map[string]string{"region": "gov"}, map[string]bool{}, new(bool), inactive, "Acme")
	if err != nil || got != keyDown+"\r" {
		t.Fatalf("hinted option while inactive: %q %v", got, err)
	}
	active := &screenPrompt{message: "Region", options: []screenOption{{"US", false}, {"US Government (federal)", true}}}
	got, err = answerPrompt(context.Background(), stubHandle{}, "acme", m, map[string]string{"region": "us"}, map[string]bool{}, new(bool), active, "Acme")
	if err != nil || got != keyUp+"\r" {
		t.Fatalf("hinted option while active: %q %v", got, err)
	}
	// Two inactive rows with the same label cannot be told apart.
	dup := &screenPrompt{message: "Region", options: []screenOption{{"EU", true}, {"US", false}, {"US", false}}}
	_, err = answerPrompt(context.Background(), stubHandle{}, "acme", m, map[string]string{"region": "us"}, map[string]bool{}, new(bool), dup, "Acme")
	var se *onboarding.StepError
	if !errors.As(err, &se) || se.Reason != "unsupported_step" {
		t.Fatalf("duplicate rows: %v", err)
	}
}

func TestPluginExchangeFailureWithZeroExitKeepsExistingCredential(t *testing.T) {
	p := newProfile(t)
	p.writeAuth(t, map[string]string{"exch": "api"}) // already connected
	os.WriteFile(filepath.Join(p.state, "refuse"), nil, 0o644)
	before, _ := os.ReadFile(filepath.Join(p.data, "opencode", "auth.json"))
	rej := &Rejections{}
	c := controller(t, p, onboarding.Options{}, rej)
	st := start(t, c)
	answer(t, c, st, onboarding.EventChoice, "exch")
	waitFor(t, c, st.Flow, kind(onboarding.EventInput))
	reply(c, st, synthetic)
	done := waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Done })
	if done.Event.Kind == onboarding.EventSuccess || done.Event.Reason != "login_failed" {
		t.Fatalf("%+v", done)
	}
	after, _ := os.ReadFile(filepath.Join(p.data, "opencode", "auth.json"))
	if string(before) != string(after) {
		t.Fatal("existing credential changed")
	}
	stt, err := Inspect(context.Background(), p.e(), rej)
	if err != nil || len(stt.Rejected) != 1 || stt.Rejected[0].ID != "exch" {
		t.Fatalf("rejection not recorded: %+v %v", stt.Rejected, err)
	}
}

func TestSkippedDependencyHidesDownstreamPromptAndIsNotSent(t *testing.T) {
	p := newProfile(t)
	c := controller(t, p, onboarding.Options{})
	st := start(t, c)
	answer(t, c, st, onboarding.EventChoice, "chain")
	answer(t, c, st, onboarding.EventChoice, "public")
	done := waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Done || s.Event.Kind == onboarding.EventInput })
	if done.Event.Kind == onboarding.EventInput {
		t.Fatalf("asked for a field the CLI skips: %+v", done.Event)
	}
	done = waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Done })
	obs := observed(t, p, "authorize")
	if done.Event.Kind != onboarding.EventSuccess || strings.Contains(obs, "tenant") || strings.Contains(obs, "sub") {
		t.Fatalf("%+v inputs %q", done, obs)
	}
}

func TestDuplicateMethodLabelsStopBeforeKeyOrChild(t *testing.T) {
	p := newProfile(t)
	c := controller(t, p, onboarding.Options{})
	st := start(t, c)
	answer(t, c, st, onboarding.EventChoice, "dup")
	next := answer(t, c, st, onboarding.EventChoice, "1")
	done := next
	if !done.Done {
		done = waitFor(t, c, st.Flow, func(s onboarding.Status) bool { return s.Done || s.Event.Kind == onboarding.EventInput })
	}
	if done.Event.Reason != "unsupported_step" || observed(t, p, "terminal") != "" || observed(t, p, "pid") != "" {
		t.Fatalf("%+v", done)
	}
}

func TestTerminalKeyPromptMatchesOnlyTheKnownQuestion(t *testing.T) {
	asked := false
	h := stubHandle{ask: func(context.Context, onboarding.Event) (string, error) { asked = true; return synthetic, nil }}
	key := Method{Type: "api", Label: "Weird key"}
	for _, msg := range []string{"Enter your organization recovery token", "Paste secret", "Enter your API key for staging"} {
		reply, err := answerPrompt(context.Background(), h, "weird", key, nil, map[string]bool{}, new(bool), &screenPrompt{message: msg}, "Weird Co")
		if reply != "" || err != nil || asked {
			t.Fatalf("%q was treated as the API-key question: %q %v asked=%v", msg, reply, err, asked)
		}
	}
	reply, err := answerPrompt(context.Background(), h, "weird", key, nil, map[string]bool{}, new(bool), &screenPrompt{message: " Enter your API key "}, "Weird Co")
	if err != nil || reply != synthetic+"\r" || !asked {
		t.Fatalf("known API-key prompt: %q %v", reply, err)
	}
}

func TestTerminalDeclaredFieldMustMatchRenderedPromptType(t *testing.T) {
	h := stubHandle{}
	text := Method{Type: "api", Label: "x", Prompts: []Prompt{{Type: "text", Key: "tenant", Message: "Tenant"}}}
	sel := &screenPrompt{message: "Tenant", options: []screenOption{{"US", true}, {"EU", false}}}
	reply, err := answerPrompt(context.Background(), h, "acme", text, map[string]string{"tenant": "t1"}, map[string]bool{}, new(bool), sel, "Acme")
	var se *onboarding.StepError
	if reply != "" || !errors.As(err, &se) || se.Reason != "unsupported_step" {
		t.Fatalf("text field answered a select prompt: %q %v", reply, err)
	}
	pick := Method{Type: "api", Label: "x", Prompts: []Prompt{{Type: "select", Key: "tenant", Message: "Tenant", Options: []Option{{Label: "US", Value: "us"}, {Label: "EU", Value: "eu"}}}}}
	reply, err = answerPrompt(context.Background(), h, "acme", pick, map[string]string{"tenant": "eu"}, map[string]bool{}, new(bool), &screenPrompt{message: "Tenant"}, "Acme")
	if reply != "" || !errors.As(err, &se) {
		t.Fatalf("select field answered a text prompt: %q %v", reply, err)
	}
}
