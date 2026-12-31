//go:build integration

package opencode

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/apogeedev/lunar/internal/onboarding"
)

func TestIntegrationOpenCodeLogin(t *testing.T) {
	path, home, base, ctx := isolatedOpenCode(t)
	var requests atomic.Int32
	stub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected model request", http.StatusTeapot)
	}))
	defer stub.Close()
	plugin := filepath.Join(home, "login-plugin")
	writeFixture(t, filepath.Join(home, "config", "opencode", "opencode.json"), fmt.Sprintf(`{"plugins":[%q]}`, plugin), 0o600)
	writeFixture(t, filepath.Join(plugin, "index.ts"), fmt.Sprintf(`
const integrationID = "fixture-auth"
const providerID = "fixture-models"

export default {
  id: "lunar-login-fixture",
  async setup(ctx) {
    await ctx.integration.transform((editor) => {
      editor.update(integrationID, (entry) => { entry.name = "Fixture Sign-in" })
      editor.method.update({ integrationID, method: {
        type: "key", label: "Fixture API key", form: [
          { type: "string", key: "region", title: "Region", required: true,
            options: [{ value: "local", label: "Local" }] },
          { type: "integer", key: "port", hidden: true, default: 42 },
          { type: "boolean", key: "confirm", title: "Confirm fixture", required: true,
            when: [{ key: "region", op: "eq", value: "local" }, { key: "port", op: "eq", value: 42 }] },
        ],
      } })
      editor.method.update({ integrationID, method: {
        type: "command", id: "fixture-command", label: "Fixture command",
        command: ["/bin/sh", "-c", "echo local-command-value"],
      } })
      editor.method.update({ integrationID, method: {
        type: "external", id: "fixture-external", label: "Fixture external",
      } })
      for (const mode of ["auto", "code", "cancel", "expired", "failed", "paste", "form"]) {
        const methodID = "fixture-" + mode
        const credential = () => ({
          type: "oauth", methodID, refresh: "fixture-refresh", access: "fixture-access",
          expires: Date.now() + 60_000,
        })
        editor.method.update({
          integrationID, method: { type: "oauth", id: methodID, label: methodID,
            ...(mode === "form" ? { form: [{ type: "multiselect", key: "scopes", required: true,
              options: [{ value: "local", label: "Local" }] }] } : {}) },
          async authorize(answer) {
            if (mode === "form" && answer.scopes?.[0] !== "local") throw new Error("Fixture rejected scope")
            const browser = { url: %q + "/authorize", instructions: "Fixture instructions" }
            if (mode === "code") return { ...browser, mode, callback: async (code) => {
              if (code !== %q) throw new Error("Fixture rejected code")
              return credential()
            } }
            if (mode === "paste") {
              let finish
              const callback = new Promise((resolve) => { finish = resolve })
              return { ...browser, mode: "auto", callback, submit: async (code) => {
                if (code !== %q) throw new Error("Fixture rejected redirect")
                finish(credential())
              } }
            }
            const callback = new Promise((resolve, reject) => {
              if (mode === "auto" || mode === "form") setTimeout(() => resolve(credential()), 600)
              if (mode === "failed") setTimeout(() => reject(new Error("Fixture OAuth failed")), 300)
            })
            return { ...browser, mode: "auto", callback,
              ...(mode === "expired" ? { expiresAt: Date.now() + 350 } : {}) }
          },
        })
      }
    })
    const connection = await ctx.integration.connection.active(integrationID)
    if (!connection) return
    const credential = await ctx.integration.connection.resolve(connection)
    if (credential?.type === "key" &&
        (credential.key !== %q || credential.metadata?.region !== "local" ||
         credential.metadata?.port !== 42 || credential.metadata?.confirm !== true)) return
    if (credential?.type !== "key" && credential?.type !== "oauth") return
    await ctx.provider.transform((editor) => editor.add({
      info: { id: providerID, name: "Fixture Models", integrationID, activation: "enabled",
        package: "aisdk:@ai-sdk/openai-compatible", settings: { baseURL: %q } },
      models: [{ id: "fixture/chat", modelID: "fixture/chat", name: "Fixture Chat", providerID,
        capabilities: { tools: true, input: ["text"], output: ["text"] },
        cost: [], time: { released: 0 }, status: "active", enabled: true,
        limit: { context: 4096, output: 1024 }, variants: [] }],
    }))
  },
}
`, stub.URL, fixtureCode, fixtureCode, fixtureKey, stub.URL), 0o600)

	env := Env{Path: path, Env: base}
	before, err := Inspect(ctx, env, nil)
	if err != nil || before.Has("fixture-models") {
		t.Fatalf("fixture should be signed out: %v", err)
	}

	type savedCredential struct {
		ID            string `json:"id"`
		IntegrationID string `json:"integrationID"`
		Active        bool   `json:"active"`
		Value         struct {
			Type     string `json:"type"`
			MethodID string `json:"methodID"`
		} `json:"value"`
	}
	// Project only credential IDs, types and activation. The store also
	// returns secret values, which the test never reads or prints.
	credentials := func(t *testing.T) []savedCredential {
		t.Helper()
		srv, err := StartServer(ctx, env)
		if err != nil {
			t.Fatal(err)
		}
		defer srv.Close()
		all, err := list[savedCredential](ctx, srv, "/credential")
		if err != nil {
			t.Fatal(err)
		}
		return slices.DeleteFunc(all, func(c savedCredential) bool { return c.IntegrationID != "fixture-auth" })
	}

	for _, tc := range []struct {
		name, method, reason string
	}{
		{name: "key", method: "Fixture API key"},
		{name: "polling", method: "fixture-auto"},
		{name: "pasted code", method: "fixture-code"},
		{name: "pasted redirect", method: "fixture-paste"},
		{name: "cancelled", method: "fixture-cancel", reason: onboarding.ReasonCancelled},
		{name: "expired", method: "fixture-expired", reason: "login_failed"},
		{name: "failed", method: "fixture-failed", reason: "login_failed"},
		{name: "command", method: "Fixture command", reason: onboarding.ReasonStep},
		{name: "external", method: "Fixture external", reason: onboarding.ReasonStep},
		{name: "unsupported form", method: "fixture-form", reason: onboarding.ReasonStep},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := credentials(t)
			flow, cancel := context.WithCancel(ctx)
			defer cancel()
			h := &loginHandle{path: path}
			h.ask = func(ctx context.Context, event onboarding.Event) (string, error) {
				switch event.Label {
				case "Choose a provider":
					if !slices.ContainsFunc(event.Choices, func(c onboarding.Choice) bool { return c.Action == "fixture-auth" }) {
						t.Fatal("plugin integration missing from provider chooser")
					}
					return "fixture-auth", nil
				case "How do you want to sign in to Fixture Sign-in?":
					for _, choice := range event.Choices {
						if choice.Label == tc.method {
							return choice.Action, nil
						}
					}
				case "Region", "Confirm fixture":
					return "0", nil
				case "Fixture Sign-in API key":
					return fixtureKey, nil
				case "Authorization code", "Authorization redirect URL":
					return fixtureCode, nil
				}
				t.Fatalf("unexpected login question %q", event.Label)
				return "", nil
			}
			var handle onboarding.Handle = h
			if tc.reason == onboarding.ReasonCancelled {
				handle = cancelOnBrowser{loginHandle: h, cancel: cancel}
			}
			err := Login(base, nil)(flow, handle)
			switch tc.reason {
			case "":
				if err != nil {
					t.Fatal(err)
				}
				after := credentials(t)
				if len(after) != len(before)+1 || !slices.ContainsFunc(after, func(c savedCredential) bool {
					return c.Active && (tc.name == "key" && c.Value.Type == "key" ||
						c.Value.Type == "oauth" && c.Value.MethodID == tc.method)
				}) {
					t.Fatal("OpenCode did not store the expected credential")
				}
				if tc.name == "key" {
					if _, available, err := OneShot(ctx, env, "fixture-models/fixture/chat", "", ""); err != nil || !available {
						t.Fatalf("one-shot server did not find the signed-in plugin model: %v", err)
					}
				}
				st, err := Inspect(ctx, env, nil)
				if err != nil || !slices.Contains(st.Providers, ProviderRef{ID: "fixture-models", Name: "Fixture Models", Source: "stored"}) {
					t.Fatalf("fresh inspection did not find the signed-in plugin provider: %v", err)
				}
			case onboarding.ReasonCancelled:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected cancellation, got %v", err)
				}
			default:
				var step *onboarding.StepError
				if !errors.As(err, &step) || step.Reason != tc.reason {
					t.Fatalf("expected %s, got %v", tc.reason, err)
				}
				if tc.reason == onboarding.ReasonStep {
					flags := " --standalone"
					if tc.name == "unsupported form" {
						// Supply the fixture's multiselect answer without a TTY.
						flags += ` --answer 'scopes=["local"]'`
					}
					command := strings.Replace(step.Command, "opencode auth login ", "opencode auth login"+flags+" ", 1)
					cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
					cmd.Env, cmd.Dir = base, home
					if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "Connected to Fixture Sign-in") {
						t.Fatalf("2.5.1 terminal command failed: %v\n%s", err, out)
					}
				}
			}
			if tc.reason != "" && tc.reason != onboarding.ReasonStep && !slices.Equal(before, credentials(t)) {
				t.Error("unsuccessful OAuth attempt changed the stored credentials")
			}
		})
	}
	if requests.Load() != 0 {
		t.Error("sign-in contacted the model stub")
	}
}
