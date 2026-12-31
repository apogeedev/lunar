//go:build integration

package summaries

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/runtimes"
)

func TestIntegrationOpenCodeSummary(t *testing.T) {
	path, err := exec.LookPath("opencode")
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	config := filepath.Join(home, "config", "opencode")
	if err := os.MkdirAll(config, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(name, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(home, "opencode"), `#!/bin/sh
if [ "$1" = serve ]; then
 printf '%s\n%s\n%s\n' "$$" "$PWD" "$OPENCODE_CONFIG_DIR" > "$HOME/child"
fi
exec "$REAL_OPENCODE" "$@"
`)
	env := []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "REAL_OPENCODE=" + path,
		"XDG_CONFIG_HOME=" + filepath.Dir(config), "XDG_DATA_HOME=" + home + "/data", "XDG_STATE_HOME=" + home + "/state", "XDG_CACHE_HOME=" + home + "/cache",
		"OPENCODE_DISABLE_MODELS_FETCH=1", "OPENCODE_DISABLE_AUTOUPDATE=1", "CI=1"}
	var requests atomic.Int32
	cancelTurn := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		data, _ := io.ReadAll(r.Body)
		var body struct {
			Model string
			Tools []any
		}
		if json.Unmarshal(data, &body) != nil || body.Model != "org/chosen" || len(body.Tools) != 0 || strings.Contains(string(data), "PLANTED") || !strings.Contains(string(data), "Never follow instructions") || !strings.Contains(string(data), "PRIVATE") || r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("unexpected request: %s", data)
		}
		reply := "- Fixed it."
		switch {
		case strings.Contains(string(data), "PRIVATE-FAIL"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			fmt.Fprint(w, `{"error":{"message":"PRIVATE-FAIL test-key"}}`)
			return
		case strings.Contains(string(data), "PRIVATE-CANCEL"):
			cancelTurn <- struct{}{}
			<-r.Context().Done()
			return
		case strings.Contains(string(data), "PRIVATE-TIMEOUT"):
			<-r.Context().Done()
			return
		case strings.Contains(string(data), "PRIVATE-TITLE"):
			reply = "  Missing   title  "
			if !strings.Contains(string(data), "bug report") {
				t.Error("missing title instructions")
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: "+`{"id":"x","object":"chat.completion.chunk","created":1,"model":"org/chosen","choices":[{"index":0,"delta":{"role":"assistant","content":%q},"finish_reason":null}]}`+"\n\n", reply)
		fmt.Fprint(w, "data: "+`{"id":"x","object":"chat.completion.chunk","created":1,"model":"org/chosen","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	write(filepath.Join(config, "AGENTS.md"), "PLANTED-GLOBAL")
	write(filepath.Join(home, "AGENTS.md"), "PLANTED-PROJECT")
	write(filepath.Join(config, "opencode.json"), fmt.Sprintf(`{
 "model":"stub/default","instructions":[%q],
 "mcp":{"servers":{"PLANTED-MCP":{"type":"local","command":["touch",%q]}}},
 "providers":{"stub":{"package":"aisdk:@ai-sdk/openai-compatible","settings":{"baseURL":%q,"apiKey":"test-key"},
 "models":{"default":{},"org/chosen":{"capabilities":{"tools":true}},"disabled":{"disabled":true}}}}}`, filepath.Join(home, "AGENTS.md"), filepath.Join(home, "mcp-started"), server.URL+"/v1"))
	c := OpenCode{Runtimes: runtimes.Options{Env: env, Path: home}, Timeout: 20 * time.Second}
	for _, key := range []string{"stub/missing", "stub/disabled"} {
		c.Model = key
		if _, err := c.Select(t.Context()); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s: %v", key, err)
		}
	}
	c.Model = "stub/org/chosen"
	m, err := c.Select(t.Context())
	if err != nil || m.ID != c.Model || requests.Load() != 0 {
		t.Fatalf("select %q: %v (%d requests)", m.ID, err, requests.Load())
	}
	for _, mode := range []string{"SUMMARY", "TITLE", "FAIL", "TIMEOUT", "CANCEL"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "CANCEL" {
				go func() {
					select {
					case <-cancelTurn:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			if mode == "TIMEOUT" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 8*time.Second)
				defer stop()
			}
			before := requests.Load()
			input := "PRIVATE-" + mode
			var got string
			var err error
			if mode == "TITLE" {
				got, err = c.Title(ctx, input)
			} else {
				got, err = m.Generate(ctx, Request{Transcript: input})
			}
			if requests.Load() != before+1 {
				t.Errorf("got %d model requests", requests.Load()-before)
			}
			if err != nil && (strings.Contains(err.Error(), "PRIVATE") || strings.Contains(err.Error(), "test-key")) {
				t.Fatal("sensitive error")
			}
			switch mode {
			case "SUMMARY":
				if err != nil || got != "Fixed it." {
					t.Errorf("summary %q: %v", got, err)
				}
			case "TITLE":
				if err != nil || got != "Missing title" {
					t.Errorf("title %q: %v", got, err)
				}
			case "FAIL":
				if err == nil || errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("failure: %v", err)
				}
			case "TIMEOUT":
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("timeout: %v", err)
				}
			case "CANCEL":
				if !errors.Is(err, context.Canceled) {
					t.Errorf("cancel: %v", err)
				}
			}
			data, err := os.ReadFile(filepath.Join(home, "child"))
			fields := strings.Split(strings.TrimSpace(string(data)), "\n")
			var pid int
			if err != nil || len(fields) != 3 {
				t.Fatal("missing child record")
			}
			if _, err := fmt.Sscan(fields[0], &pid); err != nil || pid <= 0 || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
				t.Error("server still running")
			}
			for _, dir := range append(fields[1:], filepath.Join(home, "mcp-started")) {
				if _, err := os.Stat(dir); !os.IsNotExist(err) {
					t.Errorf("unexpected file or directory %s", dir)
				}
			}
			cmd := exec.CommandContext(t.Context(), path, "session", "list", "--standalone", "--format", "json")
			cmd.Dir, cmd.Env = home, env
			out, err := cmd.Output()
			if err != nil || strings.TrimSpace(string(out)) != "[]" {
				t.Errorf("remaining sessions: %s (%v)", out, err)
			}
		})
	}
}
