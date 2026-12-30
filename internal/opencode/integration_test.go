//go:build integration

package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func expectedOpenCodeVersion() string {
	if version := os.Getenv("LUNAR_QA_OPENCODE_VERSION"); version != "" {
		return version
	}
	return "2.5.1"
}

func requireOpenCodeVersion(t *testing.T, version *exec.Cmd, want string) {
	t.Helper()
	out, err := version.Output()
	if got := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(string(out)), "opencode "), "v"); err != nil || got != want {
		t.Fatalf("put a private OpenCode %s on PATH, version output %q, error %v", want, out, err)
	}
}

func isolatedOpenCode(t *testing.T) (string, string, []string, context.Context) {
	t.Helper()
	return isolatedOpenCodeVersion(t, expectedOpenCodeVersion())
}

func isolatedOpenCodeVersion(t *testing.T, want string) (string, string, []string, context.Context) {
	t.Helper()
	path, err := exec.LookPath("opencode")
	if err != nil {
		t.Fatal(err)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	env := []string{
		"HOME=" + home, "PATH=" + os.Getenv("PATH"), "TMPDIR=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, "config"),
		"XDG_DATA_HOME=" + filepath.Join(home, "data"),
		"XDG_STATE_HOME=" + filepath.Join(home, "state"),
		"XDG_CACHE_HOME=" + filepath.Join(home, "cache"),
		"CI=1", "NO_COLOR=1", "OPENCODE_DISABLE_AUTOUPDATE=1", "OPENCODE_DISABLE_MODELS_FETCH=1",
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)

	version := exec.CommandContext(ctx, path, "--version")
	version.Dir, version.Env = home, env
	requireOpenCodeVersion(t, version, want)

	return path, home, env, ctx
}

func TestIntegrationRealOpenCode(t *testing.T) {
	path, home, env, ctx := isolatedOpenCode(t)

	wrapper := filepath.Join(home, "record-serve")
	const script = `#!/bin/sh
[ "$1" = serve ] || exit 2
printf '%s\n%s\n' "$$" "$PWD" > "${LUNAR_CHILD_RECORD:-$HOME/child}"
exec "$REAL_OPENCODE" "$@"
`
	writeFixture(t, wrapper, script, 0o700)
	e := Env{Path: wrapper, Env: append(env, "REAL_OPENCODE="+path)}

	t.Run("fresh profile", func(t *testing.T) {
		st, err := Inspect(ctx, e, nil)
		assertChildCleanedUp(t, filepath.Join(home, "child"))
		if err != nil {
			t.Fatal(err)
		}
		if st.SignedIn || len(st.Providers) != 0 || !st.Free || len(st.Models.Free) == 0 ||
			len(st.Models.Groups) != 0 || len(st.Models.More) != 0 || st.Models.Total != 0 {
			t.Fatalf("fresh profile: %+v", st)
		}
		for _, m := range st.Models.Free {
			if !strings.HasPrefix(m.Key, "opencode/") {
				t.Errorf("unexpected free model %s", m.Key)
			}
		}
	})

	t.Run("custom providers", func(t *testing.T) {
		var modelRequests atomic.Int32
		stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			modelRequests.Add(1)
			http.Error(w, "unexpected model request", http.StatusTeapot)
		}))
		defer stub.Close()
		plugin := filepath.Join(home, "fixture-plugin")
		writeFixture(t, filepath.Join(plugin, "index.ts"), fmt.Sprintf(`export default {
  id: "lunar-test-plugin",
  async setup(ctx) {
    await ctx.provider.transform((editor) => editor.add({
      info: {
        id: "plugin-local", name: "Plugin Display Name", activation: "enabled",
        package: "aisdk:@ai-sdk/openai-compatible", settings: { baseURL: %q },
      },
      models: [{
        id: "plugin/chat", modelID: "plugin/chat", name: "Plugin Chat", providerID: "plugin-local",
        capabilities: { tools: true, input: ["text"], output: ["text"] },
        cost: [], time: { released: 0 }, status: "active", enabled: true,
        limit: { context: 4096, output: 1024 }, variants: [],
      }],
    }))
  },
}`, stub.URL), 0o600)
		config := fmt.Sprintf(`{
  "plugins": [%q],
  "providers": {
    "config-keyed": {
      "name": "Display Name With Key",
      "package": "aisdk:@ai-sdk/openai-compatible",
      "settings": {"baseURL": %q, "apiKey": "fixture-key"},
      "models": {"org/keyed": {"name": "Keyed Chat", "variants": [{"id": "low"}]}}
    },
    "config-keyless": {
      "name": "Display Name Without Key",
      "package": "aisdk:@ai-sdk/openai-compatible",
      "settings": {"baseURL": %q},
      "models": {"org/keyless": {"name": "Keyless Chat"}}
    }
  }
}`, plugin, stub.URL, stub.URL)
		writeFixture(t, filepath.Join(home, "config", "opencode", "opencode.json"), config, 0o600)
		start := time.Now()
		st, err := Inspect(ctx, e, nil)
		t.Logf("inspection took %s", time.Since(start))
		assertChildCleanedUp(t, filepath.Join(home, "child"))
		if err != nil {
			t.Fatal(err)
		}
		want := []ProviderRef{
			{ID: "config-keyed", Name: "Display Name With Key", Source: "config"},
			{ID: "config-keyless", Name: "Display Name Without Key", Source: "config"},
			{ID: "plugin-local", Name: "Plugin Display Name", Source: "config"},
		}
		if !st.SignedIn || !slices.Equal(st.Providers, want) {
			t.Fatalf("custom providers: %+v", st)
		}
		var keys []string
		for _, group := range st.Models.Groups {
			for _, model := range group.Models {
				keys = append(keys, model.Key)
			}
		}
		if !slices.Equal(keys, []string{"config-keyed/org/keyed", "config-keyless/org/keyless", "plugin-local/plugin/chat"}) {
			t.Errorf("model keys: %v", keys)
		}
		if b, _ := json.Marshal(st); strings.Contains(string(b), "fixture-key") {
			t.Error("inspection returned the fixture credential")
		}
		if n := modelRequests.Load(); n != 0 {
			t.Errorf("unexpected model requests: %d", n)
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		observation := filepath.Join(home, "cancelled-child")
		e := e
		e.Env = append(slices.Clone(e.Env), "LUNAR_CHILD_RECORD="+observation)
		cancelCtx, stop := context.WithCancel(ctx)
		defer stop()
		result := make(chan error, 1)
		go func() {
			_, err := Inspect(cancelCtx, e, nil)
			result <- err
		}()
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case err := <-result:
				t.Fatalf("inspection ended before cancellation: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-tick.C:
				if b, err := os.ReadFile(observation); err != nil || strings.Count(string(b), "\n") < 2 {
					continue
				}
			}
			break
		}
		stop()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Errorf("inspection cancellation: %v", err)
		}
		assertChildCleanedUp(t, observation)
	})

	t.Run("timed out", func(t *testing.T) {
		// Keep initial plugin activation pending beyond the inspection deadline.
		writeFixture(t, filepath.Join(home, "fixture-plugin", "index.ts"), `export default {
  id: "slow-plugin",
  async setup() { await new Promise((resolve) => setTimeout(resolve, 10000)) },
}`, 0o600)
		observation := filepath.Join(home, "timed-out-child")
		e := e
		e.Env = append(slices.Clone(e.Env), "LUNAR_CHILD_RECORD="+observation)
		deadline, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		_, err := Inspect(deadline, e, nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("inspection deadline: %v", err)
		}
		assertChildCleanedUp(t, observation)
	})

	if err := filepath.WalkDir(home, func(_ string, entry os.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(entry.Name(), "service") && strings.HasSuffix(entry.Name(), ".json") {
			return errors.New("OpenCode wrote a shared service registration")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func writeFixture(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}
