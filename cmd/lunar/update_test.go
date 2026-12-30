package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/fileopen"
	"github.com/apogeedev/lunar/internal/folderpick"
	"github.com/apogeedev/lunar/internal/runtimes"
)

func updateHandler(t *testing.T, scripts map[string]string) (http.Handler, string) {
	t.Helper()
	bin := t.TempDir()
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	store, err := board.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	opts := runtimes.Options{Path: bin, Env: []string{}, Timeout: 3 * time.Second}
	flows := newOnboarding(opts)
	t.Cleanup(flows.Close)
	h, err := newHandler(store, appDetect(opts), flows, opts, testRuns(t), folderpick.New(), fileopen.New(), nil, func(string) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return h, bin
}

func postUpdate(t *testing.T, h http.Handler, id string, withSession bool) *httptest.ResponseRecorder {
	t.Helper()
	if withSession {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1:7420/api/session", nil))
		var sess struct{ Token string }
		json.Unmarshal(rec.Body.Bytes(), &sess)
		req := httptest.NewRequest("POST", "http://127.0.0.1:7420/api/runtimes/"+id+"/update", nil)
		req.Header.Set(sessionHeader, sess.Token)
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		return out
	}
	out := httptest.NewRecorder()
	h.ServeHTTP(out, httptest.NewRequest("POST", "http://127.0.0.1:7420/api/runtimes/"+id+"/update", nil))
	return out
}

// A Claude update runs only claude's own updater, and readiness comes from the
// re-probed executable, not from the updater's exit.
func TestUpdateEndpointReprobesTheNamedRuntime(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "ver")
	other := filepath.Join(dir, "codex-ran")
	os.WriteFile(state, []byte("2.0.0"), 0o600)
	h, _ := updateHandler(t, map[string]string{
		"claude": `case "$1" in
--version) /bin/cat ` + state + `;;
update) echo 2.2.0 > ` + state + `;;
auth) echo '{"loggedIn":true}';;
esac`,
		"codex": "echo ran >> " + other + "\necho 'codex 0.200.0'",
	})
	if rec := postUpdate(t, h, "claude", false); rec.Code != http.StatusForbidden {
		t.Fatalf("without session: %d", rec.Code)
	}
	rec := postUpdate(t, h, "claude", true)
	var res runtimes.UpdateResult
	json.Unmarshal(rec.Body.Bytes(), &res)
	if rec.Code != 200 || res.State != runtimes.Updated || res.Row.ID != "claude" || res.Row.Version.State != runtimes.VersionSupported {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(other); err == nil {
		t.Fatal("another runtime was run")
	}
}

func TestUpdateEndpointFailureKeepsGuidanceAndOthersUsable(t *testing.T) {
	h, _ := updateHandler(t, map[string]string{
		"claude": `case "$1" in
--version) echo 2.0.0;;
update) echo "EACCES secret" >&2; exit 1;;
auth) echo '{"loggedIn":true}';;
esac`,
	})
	rec := postUpdate(t, h, "claude", true)
	var res runtimes.UpdateResult
	json.Unmarshal(rec.Body.Bytes(), &res)
	if res.State != runtimes.UpdateManual || !strings.Contains(res.Guidance, "install") || strings.Contains(rec.Body.String(), "EACCES") {
		t.Fatalf("%s", rec.Body)
	}
	if res.Row.Version.State != runtimes.VersionOutdated {
		t.Fatalf("row %+v", res.Row.Version)
	}
	if rec := postUpdate(t, h, "nope", true); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown runtime: %d", rec.Code)
	}
}

func TestUpdateEndpointOpenCode1RequiresManualMigration(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	h, bin := updateHandler(t, nil)
	real := filepath.Join(bin, ".opencode/bin")
	os.MkdirAll(real, 0o755)
	if err := os.WriteFile(filepath.Join(real, "opencode"), []byte("#!/bin/sh\ncase \"$1\" in --version) echo 1.19.6;; *) touch "+marker+";; esac"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(real, "opencode"), filepath.Join(bin, "opencode")); err != nil {
		t.Fatal(err)
	}
	rec := postUpdate(t, h, "opencode", true)
	var res runtimes.UpdateResult
	json.Unmarshal(rec.Body.Bytes(), &res)
	if rec.Code != 200 || res.State != runtimes.UpdateManual || res.Row.Version.State != runtimes.VersionOutdated ||
		!strings.Contains(res.Guidance, "opencode upgrade --major") || !strings.Contains(res.Guidance, runtimes.OpenCodeInstaller) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("OpenCode 1 ran a command other than --version: %v", err)
	}
}

func TestUpdateEndpointOpenCodeGuidance(t *testing.T) {
	for _, tc := range []struct {
		name, layout, command string
	}{
		{"Homebrew core", "Cellar/opencode/2.5.0/bin", "brew upgrade homebrew/core/opencode"},
		{"Homebrew tap", "Cellar/opencode-v2/2.5.0/bin", "brew upgrade anomalyco/tap/opencode-v2"},
		{"pnpm", "share/pnpm", "pnpm add -g --allow-build=@opencode/cli @opencode/cli@latest"},
		{"Bun", ".bun/bin", "bun add -g --trust @opencode/cli@latest"},
		{"installer", ".opencode/bin", "curl -fsSL https://opencode.ai/v2/install | bash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, bin := updateHandler(t, nil)
			real := filepath.Join(t.TempDir(), tc.layout)
			if err := os.MkdirAll(real, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(real, "opencode"), []byte("#!/bin/sh\n[ \"$1\" = --version ] && echo 2.5.0"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(real, "opencode"), filepath.Join(bin, "opencode")); err != nil {
				t.Fatal(err)
			}
			rec := postUpdate(t, h, "opencode", true)
			var res runtimes.UpdateResult
			json.Unmarshal(rec.Body.Bytes(), &res)
			if rec.Code != http.StatusOK || res.State != runtimes.UpdateManual ||
				!strings.Contains(res.Guidance, "`"+tc.command+"`") || res.Row.Version.State != runtimes.VersionOutdated {
				t.Fatalf("%s", rec.Body)
			}
		})
	}
}

// An npm global, under a Homebrew prefix or a custom npm prefix, is npm's: the
// upgrade runs with --method npm and the guidance names npm, never brew.
func TestUpdateEndpointOpenCodeNPMLayouts(t *testing.T) {
	for name, layout := range map[string]string{
		"homebrew prefix": "opt/homebrew/lib/node_modules/@opencode/cli/bin",
		"custom prefix":   "npm/bin",
	} {
		t.Run(name, func(t *testing.T) { checkOpenCodeNPMUpdate(t, layout) })
	}
}

func checkOpenCodeNPMUpdate(t *testing.T, layout string) {
	root := t.TempDir()
	real := filepath.Join(root, layout)
	os.MkdirAll(real, 0o755)
	argsFile := filepath.Join(t.TempDir(), "args")
	script := "#!/bin/sh\ncase \"$1\" in --version) echo 2.5.0;; upgrade) echo \"$@\" > " + argsFile + "; exit 1;; esac\n"
	os.WriteFile(filepath.Join(real, "opencode"), []byte(script), 0o755)
	h, bin := updateHandler(t, map[string]string{
		"codex": `case "$1" in --version) echo "codex 0.200.0";; login) echo "Logged in using ChatGPT";; esac`,
	})
	link := filepath.Join(root, "opt/homebrew/bin")
	os.MkdirAll(link, 0o755)
	if err := os.Symlink(filepath.Join(real, "opencode"), filepath.Join(link, "opencode")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(link, "opencode"), filepath.Join(bin, "opencode")); err != nil {
		t.Fatal(err)
	}
	rec := postUpdate(t, h, "opencode", true)
	var res runtimes.UpdateResult
	json.Unmarshal(rec.Body.Bytes(), &res)
	args, err := os.ReadFile(argsFile)
	if err != nil || !strings.Contains(string(args), "upgrade --method npm") {
		t.Fatalf("upgrade command: %q %v", args, err)
	}
	if res.State != runtimes.UpdateManual || !strings.Contains(res.Guidance, "`npm install -g --allow-scripts=@opencode/cli @opencode/cli@latest`") || strings.Contains(res.Guidance, "brew") {
		t.Fatalf("%s", rec.Body)
	}
}

// A package-manager failure for one runtime leaves a ready one usable, and the
// guidance names the manager that owns the failing install.
func TestUpdateEndpointManagedFailureWithAnotherReadyRuntime(t *testing.T) {
	h, _ := updateHandler(t, map[string]string{
		"claude": `case "$1" in --version) echo 2.0.0;; update) exit 1;; auth) echo '{"loggedIn":true}';; esac`,
		"codex":  `case "$1" in --version) echo "codex 0.200.0";; login) echo "Logged in using ChatGPT";; esac`,
	})
	rec := postUpdate(t, h, "claude", true)
	var res runtimes.UpdateResult
	json.Unmarshal(rec.Body.Bytes(), &res)
	if res.State != runtimes.UpdateManual || res.Row.Version.State != runtimes.VersionOutdated {
		t.Fatalf("%s", rec.Body)
	}
	get := httptest.NewRecorder()
	h.ServeHTTP(get, httptest.NewRequest("GET", "http://127.0.0.1:7420/api/runtimes", nil))
	var snap runtimes.Snapshot
	json.Unmarshal(get.Body.Bytes(), &snap)
	for _, r := range snap.Runtimes {
		if r.ID == "codex" && (r.Version.State != runtimes.VersionSupported || r.Auth.State != runtimes.AuthSignedIn) {
			t.Fatalf("codex not usable: %+v", r)
		}
	}
}

// A Homebrew (formula or cask) install is updated with brew, not the runtime's
// own updater; the guidance names brew and a Ready runtime stays usable.
func TestUpdateEndpointManagedChannelSkipsUpdater(t *testing.T) {
	for _, layout := range []string{"Cellar/claude-code/2.0.0/bin", "Caskroom/claude-code/2.0.0"} {
		t.Run(layout, func(t *testing.T) {
			ran := filepath.Join(t.TempDir(), "ran")
			real := filepath.Join(t.TempDir(), layout)
			os.MkdirAll(real, 0o755)
			script := "#!/bin/sh\ncase \"$1\" in --version) echo 2.0.0;; update) echo x > " + ran + ";; auth) echo '{\"loggedIn\":true}';; esac\n"
			os.WriteFile(filepath.Join(real, "claude"), []byte(script), 0o755)
			h, bin := updateHandler(t, map[string]string{
				"codex": `case "$1" in --version) echo "codex 0.200.0";; login) echo "Logged in using ChatGPT";; esac`,
			})
			if err := os.Symlink(filepath.Join(real, "claude"), filepath.Join(bin, "claude")); err != nil {
				t.Fatal(err)
			}
			rec := postUpdate(t, h, "claude", true)
			var res runtimes.UpdateResult
			json.Unmarshal(rec.Body.Bytes(), &res)
			if res.State != runtimes.UpdateManual || !strings.Contains(res.Guidance, "brew upgrade claude-code") {
				t.Fatalf("%s", rec.Body)
			}
			if _, err := os.Stat(ran); err == nil {
				t.Fatal("the runtime's own updater ran for a managed install")
			}
			get := httptest.NewRecorder()
			h.ServeHTTP(get, httptest.NewRequest("GET", "http://127.0.0.1:7420/api/runtimes", nil))
			var snap runtimes.Snapshot
			json.Unmarshal(get.Body.Bytes(), &snap)
			for _, r := range snap.Runtimes {
				if r.ID == "codex" && (r.Version.State != runtimes.VersionSupported || r.Auth.State != runtimes.AuthSignedIn) {
					t.Fatalf("codex not usable: %+v", r)
				}
			}
		})
	}
}

// The runtime endpoint tells a failed or expired sign-in check apart from a
// signed-out answer, including one that arrives on a nonzero exit.
func TestRuntimesEndpointAuthProbeOutcomes(t *testing.T) {
	for name, tc := range map[string]struct {
		claude, codex         string
		wantClaude, wantCodex runtimes.AuthState
	}{
		"failure and timeout": {
			"echo boom >&2; exit 2", "exec /bin/sleep 30",
			runtimes.AuthFailed, runtimes.AuthTimeout,
		},
		"signed out on nonzero exit": {
			`echo '{"loggedIn":false}'; exit 1`, "echo 'Not logged in'; exit 1",
			runtimes.AuthSignedOut, runtimes.AuthSignedOut,
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := updateHandler(t, map[string]string{
				"claude": `case "$1" in --version) echo 2.2.0;; auth) ` + tc.claude + `;; esac`,
				"codex":  `case "$1" in --version) echo "codex 0.200.0";; login) ` + tc.codex + `;; esac`,
			})
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1:7420/api/runtimes", nil))
			var snap runtimes.Snapshot
			if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
				t.Fatal(err)
			}
			got := map[string]runtimes.AuthState{}
			for _, r := range snap.Runtimes {
				got[r.ID] = r.Auth.State
			}
			if got["claude"] != tc.wantClaude || got["codex"] != tc.wantCodex {
				t.Fatalf("%s", rec.Body)
			}
		})
	}
}

// The provider-aware sign-in check answers a deadline with its own code.
func TestSignInEndpointReportsTimeoutDistinctly(t *testing.T) {
	provider := func(h http.HandlerFunc) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/experimental/migration/v1":
				w.Write([]byte(`{"status":"completed"}`))
			case "/api/plugin":
				w.Write([]byte(`{"data":[{}]}`))
			case "/api/provider":
				h(w, r)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)
		return `echo "server listening on ` + srv.URL + `"; exec /bin/sleep 30`
	}
	stalled := func(partial string) string {
		return provider(func(w http.ResponseWriter, r *http.Request) {
			if partial != "" {
				w.Write([]byte(partial))
				w.(http.Flusher).Flush()
			}
			<-r.Context().Done()
		})
	}
	noHeaders, noBody := stalled(""), stalled(`{`)
	refused := provider(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	for name, tc := range map[string]struct {
		serve, code string
		status      int
	}{
		"server startup failure": {"exit 1", "internal", http.StatusInternalServerError},
		"stalled provider":       {noHeaders, "timeout", http.StatusGatewayTimeout},
		"stalled body":           {noBody, "timeout", http.StatusGatewayTimeout},
		"refused provider":       {refused, "internal", http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := updateHandler(t, map[string]string{
				"opencode": `case "$1" in --version) echo 2.5.1;; serve) ` + tc.serve + `;; esac`,
			})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			req := httptest.NewRequest("GET", "http://127.0.0.1:7420/api/runtimes/opencode/signin", nil).WithContext(ctx)
			req.Header.Set(sessionHeader, sessionToken(t, h))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), `"`+tc.code+`"`) {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
		})
	}
}
