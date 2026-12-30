package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/onboarding"
)

const fixtureKey = "fixture-secret-key"
const fixtureCode = "fixture-secret-code"

func TestInstallMethod(t *testing.T) {
	for _, tc := range []struct {
		name, path, want string
	}{
		{"native", ".opencode/bin/opencode", "curl"},
		{"pnpm", "share/pnpm/opencode", "pnpm"},
		{"Bun", ".bun/bin/opencode", "bun"},
		{"Homebrew core uses manual guidance", "Cellar/opencode/2.5.0/bin/opencode", ""},
		{"Homebrew tap uses manual guidance", "Cellar/opencode-v2/2.5.0/bin/opencode", ""},
		{"unknown", "custom/opencode", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, tc.path)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, nil, 0o755); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(dir, "opencode")
			if err := os.Symlink(path, link); err != nil {
				t.Fatal(err)
			}
			for _, candidate := range []string{path, link} {
				if got := InstallMethod(candidate); got != tc.want {
					t.Errorf("InstallMethod(%q) = %q, want %q", candidate, got, tc.want)
				}
			}
		})
	}
}

func fakeLoginRoutes(mux *http.ServeMux, mode, observation string) {
	dir := filepath.Dir(observation)
	marker := filepath.Join(dir, "stored")
	cancelled := filepath.Join(dir, "cancelled")
	stored := func() bool { _, err := os.Stat(marker); return err == nil }
	var wrote atomic.Bool
	save := func() {
		wrote.Store(true)
		os.WriteFile(marker, []byte("new fixture connection"), 0o600)
	}
	emitSecret := func(value string) {
		fmt.Fprintln(os.Stdout, value)
		fmt.Fprintln(os.Stderr, value)
	}
	var pluginChecks, providerReads, polls atomic.Int32
	modelsAvailable := func() bool {
		// The successful key flow publishes its provider after the first read
		// by the fresh verification server.
		return stored() && mode != "key-unavailable" && (mode != "key" || providerReads.Load() >= 2)
	}
	mux.HandleFunc("GET /api/plugin", func(w http.ResponseWriter, _ *http.Request) {
		if pluginChecks.Add(1) == 1 {
			fmt.Fprint(w, `{"data":[]}`)
			return
		}
		fmt.Fprint(w, `{"data":[{}]}`)
	})
	mux.HandleFunc("GET /api/provider", func(w http.ResponseWriter, _ *http.Request) {
		if wrote.Load() {
			http.Error(w, "verification must use a fresh server", http.StatusConflict)
			return
		}
		providerReads.Add(1)
		providers := []provider{{ID: "unrelated"}}
		if modelsAvailable() {
			providers = append(providers, provider{ID: "plugin-models", IntegrationID: "fixture-integration"})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": providers})
	})
	mux.HandleFunc("GET /api/model", func(w http.ResponseWriter, _ *http.Request) {
		models := []model{{ProviderID: "unrelated", ID: "existing", Enabled: true}}
		if modelsAvailable() {
			models = append(models, model{ProviderID: "plugin-models", ID: "discovered", Enabled: true})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": models})
	})
	mux.HandleFunc("GET /api/integration", func(w http.ResponseWriter, _ *http.Request) {
		if pluginChecks.Load() < 2 {
			http.Error(w, "plugins still loading", http.StatusConflict)
			return
		}
		methods := `{"type":"key","form":[
			{"key":"mode","title":"Mode","type":"string","options":[{"value":"hosted","label":"Hosted"},{"value":"local","label":"Local"}],"required":true},
			{"key":"enabled","type":"boolean","hidden":true,"default":true},
			{"key":"skip","type":"integer","when":[{"key":"missing","op":"neq","value":"anything"}]},
			{"key":"zone","title":"Zone","type":"string","required":true,"when":[{"key":"mode","op":"eq","value":"hosted"},{"key":"enabled","op":"neq","value":false}]}
		]}`
		switch {
		case strings.HasPrefix(mode, "oauth-"):
			methods = `{"type":"key"},{"type":"oauth","id":"fixture-oauth","label":"Browser","form":[{"key":"account","title":"Account","type":"string","required":true}]}`
		case mode == "command":
			methods = `{"type":"command","id":"fixture-command","label":"Terminal","command":["false"]}`
		case mode == "external":
			methods = `{"type":"external","id":"fixture-external","label":"Outside"}`
		case mode == "unsupported":
			methods = `{"type":"key","form":[{"type":"multiselect","key":"scopes","required":true}]}`
		}
		connection := ""
		if stored() && mode != "key-no-connection" {
			connection = `{"type":"credential"}`
		}
		fmt.Fprintf(w, `{"data":[{"id":"env-only","methods":[{"type":"env"}]},{"id":"fixture-integration","name":"Fixture Integration","methods":[%s],"connections":[%s]}]}`, methods, connection)
	})
	const connect = "/api/integration/fixture-integration/connect"
	mux.HandleFunc("POST "+connect+"/key", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Key    string         `json:"key"`
			Answer map[string]any `json:"answer"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil ||
			body.Key != fixtureKey || !reflect.DeepEqual(body.Answer, map[string]any{"mode": "hosted", "enabled": true, "zone": "local-zone"}) {
			http.Error(w, "unexpected key payload", http.StatusBadRequest)
			return
		}
		emitSecret(body.Key)
		if mode == "key-rejected" {
			http.Error(w, body.Key, http.StatusBadRequest)
			return
		}
		save()
		w.WriteHeader(http.StatusNoContent)
	})
	const attempt = connect + "/oauth/con_fixture"
	mux.HandleFunc("POST "+connect+"/oauth", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			MethodID string         `json:"methodID"`
			Answer   map[string]any `json:"answer"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.MethodID != "fixture-oauth" ||
			!reflect.DeepEqual(body.Answer, map[string]any{"account": "local-account"}) {
			http.Error(w, "unexpected OAuth payload", http.StatusBadRequest)
			return
		}
		kind := "auto"
		if mode == "oauth-code" || mode == "oauth-code-rejected" || mode == "oauth-deadline" {
			kind = "code"
		}
		expires := time.Now().Add(time.Minute)
		if mode == "oauth-deadline" {
			expires = time.Now().Add(time.Second)
		}
		fmt.Fprintf(w, `{"data":{"attemptID":"con_fixture","mode":%q,"paste":%t,"url":"https://example.invalid/login","instructions":"Fixture instructions","time":{"expires":%d}}}`,
			kind, strings.HasPrefix(mode, "oauth-paste"), expires.UnixMilli())
	})
	mux.HandleFunc("GET "+attempt, func(w http.ResponseWriter, _ *http.Request) {
		status := "pending"
		switch mode {
		case "oauth-failed":
			status = "failed"
		case "oauth-expired":
			status = "expired"
		case "oauth-auto", "oauth-paste-poll":
			if polls.Add(1) >= 2 {
				save()
			}
		}
		if stored() {
			status = "complete"
		}
		fmt.Fprintf(w, `{"data":{"status":%q,"message":%q}}`, status, fixtureCode)
	})
	mux.HandleFunc("POST "+attempt+"/complete", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Code string }
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.Code != fixtureCode {
			http.Error(w, "unexpected code payload", http.StatusBadRequest)
			return
		}
		emitSecret(body.Code)
		if mode == "oauth-code-rejected" {
			http.Error(w, body.Code, http.StatusBadRequest)
			return
		}
		save()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE "+attempt, func(w http.ResponseWriter, _ *http.Request) {
		os.WriteFile(cancelled, nil, 0o600)
		w.WriteHeader(http.StatusNoContent)
	})
}

type loginHandle struct {
	path   string
	ask    func(context.Context, onboarding.Event) (string, error)
	events []onboarding.Event
}

func (h *loginHandle) Path() string { return h.path }
func (h *loginHandle) Publish(event onboarding.Event) error {
	h.events = append(h.events, event)
	return nil
}
func (h *loginHandle) Ask(ctx context.Context, event onboarding.Event) (string, error) {
	h.Publish(event)
	return h.ask(ctx, event)
}

func TestLogin(t *testing.T) {
	for _, tc := range []struct {
		mode, reason, terminalMethod string
	}{
		{mode: "key"},
		{mode: "key-rejected", reason: "login_failed"},
		{mode: "key-unavailable", reason: onboarding.ReasonNotSigned},
		{mode: "key-no-connection", reason: onboarding.ReasonNotSigned},
		{mode: "oauth-auto"},
		{mode: "oauth-code"},
		{mode: "oauth-paste"},
		{mode: "oauth-paste-poll"},
		{mode: "oauth-failed", reason: "login_failed"},
		{mode: "oauth-expired", reason: "login_failed"},
		{mode: "oauth-deadline", reason: "login_failed"},
		{mode: "oauth-cancel", reason: "cancelled"},
		{mode: "oauth-code-rejected", reason: "login_failed"},
		{mode: "command", reason: onboarding.ReasonStep, terminalMethod: "fixture-command"},
		{mode: "external", reason: onboarding.ReasonStep, terminalMethod: "fixture-external"},
		{mode: "unsupported", reason: onboarding.ReasonStep, terminalMethod: "key"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			env, child := fakeEnv(t, "login-"+tc.mode)
			dir := filepath.Dir(child)
			existing := filepath.Join(dir, "existing")
			if err := os.WriteFile(existing, []byte("existing credential"), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			h := &loginHandle{path: env.Path}
			h.ask = func(ctx context.Context, event onboarding.Event) (string, error) {
				switch event.Label {
				case "Choose a provider":
					want := []onboarding.Choice{{Action: "fixture-integration", Label: "Fixture Integration"}}
					if !slices.Equal(event.Choices, want) {
						t.Errorf("provider choices: %v", event.Choices)
					}
					return "fixture-integration", nil
				case "How do you want to sign in to Fixture Integration?":
					return "1", nil
				case "Mode":
					return "0", nil
				case "Zone":
					return "local-zone", nil
				case "Account":
					return "local-account", nil
				case "Fixture Integration API key":
					if !event.Masked {
						t.Error("key was not masked")
					}
					return fixtureKey, nil
				case "Authorization code", "Authorization redirect URL":
					if !event.Masked {
						t.Error("code was not masked")
					}
					if tc.mode == "oauth-deadline" || tc.mode == "oauth-paste-poll" {
						<-ctx.Done()
						return "", ctx.Err()
					}
					return fixtureCode, nil
				default:
					t.Fatalf("unexpected question: %+v", event)
					return "", nil
				}
			}
			rejections := &Rejections{}
			if tc.mode == "key" {
				rejections.setIntegration("fixture-integration", "Fixture Integration", ReasonRejected)
			}
			var handle onboarding.Handle = h
			if tc.mode == "oauth-cancel" {
				handle = cancelOnBrowser{loginHandle: h, cancel: cancel}
			}
			err := Login(env.Env, rejections)(ctx, handle)
			assertChildCleanedUp(t, child)
			switch tc.reason {
			case "":
				if err != nil {
					t.Fatal(err)
				}
			case "cancelled":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected cancellation, got %v", err)
				}
			default:
				var step *onboarding.StepError
				if !errors.As(err, &step) || step.Reason != tc.reason {
					t.Fatalf("expected %s, got %v", tc.reason, err)
				}
				if tc.terminalMethod != "" && step.Command != "opencode auth login --method "+tc.terminalMethod+" -- fixture-integration" {
					t.Errorf("terminal command: %s", step.Command)
				}
			}
			if strings.HasPrefix(tc.mode, "oauth-") {
				browser := onboarding.Event{Kind: onboarding.EventBrowser, URL: "https://example.invalid/login", Detail: "Fixture instructions"}
				if !slices.ContainsFunc(h.events, func(e onboarding.Event) bool { return reflect.DeepEqual(e, browser) }) {
					t.Error("missing browser instructions")
				}
				_, deleteErr := os.Stat(filepath.Join(dir, "cancelled"))
				if (deleteErr == nil) != (tc.reason != "") {
					t.Errorf("unexpected OAuth cleanup result: %v", deleteErr)
				}
			}
			if tc.mode == "key" {
				var labels []string
				for _, e := range h.events {
					labels = append(labels, e.Label)
				}
				if !slices.Equal(labels, []string{"Choose a provider", "Mode", "Zone", "Fixture Integration API key"}) {
					t.Errorf("key questions: %v", labels)
				}
			}
			if tc.reason != "cancelled" {
				st, err := Inspect(ctx, env, rejections)
				if err != nil {
					t.Fatal(err)
				}
				switch tc.reason {
				case "":
					if !st.Has("plugin-models") || len(st.Rejected) != 0 {
						t.Errorf("expected signed-in provider: %+v", st)
					}
				case onboarding.ReasonNotSigned:
					if len(st.Rejected) != 1 || st.Rejected[0].Reason != ReasonNotConnected || !st.Has("unrelated") {
						t.Errorf("expected remembered rejection: %+v", st)
					}
				}
			}
			if b, err := os.ReadFile(existing); err != nil || string(b) != "existing credential" {
				t.Error("existing fixture credential was changed")
			}
			events, _ := json.Marshal(h.events)
			for _, secret := range []string{fixtureKey, fixtureCode} {
				if strings.Contains(string(events), secret) || strings.Contains(fmt.Sprint(err), secret) {
					t.Error("event or error exposed a credential")
				}
			}
		})
	}
}

func TestLoginDoesNotLogSecrets(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLogin$/^(key-rejected|oauth-code-rejected)$", "-test.v")
	out, err := cmd.CombinedOutput()
	if strings.Contains(string(out), fixtureKey) || strings.Contains(string(out), fixtureCode) {
		t.Fatal("login output exposed a credential")
	}
	if err != nil {
		t.Fatalf("login test failed: %v\n%s", err, out)
	}
}

type cancelOnBrowser struct {
	*loginHandle
	cancel context.CancelFunc
}

func (h cancelOnBrowser) Publish(event onboarding.Event) error {
	if event.Kind == onboarding.EventBrowser {
		h.cancel()
	}
	return h.loginHandle.Publish(event)
}
