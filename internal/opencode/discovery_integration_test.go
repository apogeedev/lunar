//go:build integration

package opencode

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestIntegrationOpenCodeDiscovery(t *testing.T) {
	version := os.Getenv("LUNAR_OPENCODE_DISCOVERY_VERSION")
	if version == "" {
		version = expectedOpenCodeVersion()
	}
	path, home, env, ctx := isolatedOpenCodeVersion(t, version)
	var requests atomic.Int32
	var stalled atomic.Bool
	release := make(chan struct{})
	mux := http.NewServeMux()
	delayed := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			select {
			case <-time.After(time.Second):
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, body)
		}
	}
	mux.HandleFunc("GET /api/tags", delayed(`{"models":[{"name":"fixture-model","model":"fixture-model","modified_at":"","size":1,"digest":"fixture","details":{"format":"gguf","family":"fixture","parameter_size":"1B","quantization_level":"Q4"}}]}`))
	mux.HandleFunc("POST /api/show", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"capabilities":["completion","tools"],"model_info":{"fixture.context_length":8192}}`)
	})
	mux.HandleFunc("GET /v1/models", delayed(`{"data":[{"id":"fixture-model"}]}`))
	mux.HandleFunc("GET /stalled/api/tags", func(_ http.ResponseWriter, r *http.Request) {
		stalled.Store(true)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	chat := &stubModel{}
	mux.Handle("POST /v1/chat/completions", chat)
	stub := httptest.NewServer(mux)
	defer stub.Close()
	defer close(release)

	provider, config := "ollama", fmt.Sprintf(`{"providers":{"ollama":{"settings":{"baseURL":%q}}}}`, stub.URL+"/v1")
	if version == "2.7.0" {
		provider = "fixture"
		config = fmt.Sprintf(`{"providers":{"fixture":{"package":"aisdk:@ai-sdk/openai-compatible","settings":{"baseURL":%q,"apiKey":"fixture-key"},"discovery":{"format":"openai"}}}}`, stub.URL+"/v1")
	}
	writeFixture(t, filepath.Join(home, "config", "opencode", "opencode.json"), config, 0o600)
	start := time.Now()
	st, err := Inspect(ctx, Env{Path: path, Env: env}, nil)
	t.Logf("inspection took %s, discovery requests started: %d", time.Since(start), requests.Load())
	if err != nil {
		t.Fatal(err)
	}
	if !st.Has(provider) || len(st.Providers) != 1 || st.Models.Total != 1 ||
		len(st.Models.Groups) != 1 || st.Models.Groups[0].Models[0].Key != provider+"/fixture-model" {
		t.Fatalf("discovered catalog: %+v", st)
	}
	if requests.Load() == 0 {
		t.Fatal("OpenCode did not request the model list")
	}

	if version == "2.5.1" {
		t.Run("stalled endpoint", func(t *testing.T) {
			config := fmt.Sprintf(`{"providers":{
				"ollama":{"settings":{"baseURL":%q}},
				"static":{"package":"aisdk:@ai-sdk/openai-compatible","settings":{"baseURL":%q},
					"models":{"existing":{"name":"Existing Model"}}}
			}}`, stub.URL+"/stalled/v1", stub.URL+"/v1")
			writeFixture(t, filepath.Join(home, "config", "opencode", "opencode.json"), config, 0o600)
			check, cancel := context.WithTimeout(ctx, 9*time.Second)
			defer cancel()
			start := time.Now()
			st, err := Inspect(check, Env{Path: path, Env: env}, nil)
			t.Logf("inspection with a stalled endpoint took %s", time.Since(start))
			if err != nil {
				t.Fatal(err)
			}
			if !stalled.Load() || !st.Has("static") || st.Models.Total != 1 {
				t.Fatalf("catalog with a stalled endpoint: %+v", st)
			}
		})
		t.Run("run", func(t *testing.T) {
			t.Setenv("LUNAR_QA_OPENCODE_VERSION", version)
			w := newWorld(t)
			writeFixture(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "opencode", "opencode.json"), config, 0o600)
			run := w.launchModel("Hello", provider+"/fixture-model", "")
			w.until(run.ID, "reply from discovered model", has("Hello world", idle))
			if !strings.Contains(chat.seen(), `"model":"fixture-model"`) || requests.Load() < 2 {
				t.Fatalf("run did not discover and use the fixture model: %s", chat.seen())
			}
		})
	}
}
