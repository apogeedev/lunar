package readiness

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
)

// The scripts of the fake CLIs run this test binary for what needs a server.
func TestMain(m *testing.M) {
	switch os.Getenv("LUNAR_FAKE") {
	case "codex":
		fakeCodex()
		return
	case "opencode":
		fakeOpenCode()
		return
	}
	os.Exit(m.Run())
}

func fakeCodex() {
	for in := bufio.NewScanner(os.Stdin); in.Scan(); {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		json.Unmarshal(in.Bytes(), &m)
		note(m.Method)
		switch m.Method {
		case "initialize":
			fmt.Printf(`{"id":%s,"result":{"codexHome":"/x"}}`+"\n", m.ID)
		case "model/list":
			b, _ := os.ReadFile(filepath.Join(os.Getenv("STATE"), "codex-models"))
			fmt.Printf(`{"id":%s,"result":{"data":[%s]}}`+"\n", m.ID, strings.TrimSpace(string(b)))
		}
	}
}

func fakeOpenCode() {
	var port string
	for i, a := range os.Args {
		if a == "--port" {
			port = os.Args[i+1]
		}
	}
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		note(r.Method + " " + r.URL.Path)
		switch r.URL.Path {
		case "/api/experimental/migration/v1":
			fmt.Fprint(w, `{"status":"completed"}`)
		case "/api/plugin", "/api/integration":
			fmt.Fprint(w, `{"data":[{}]}`)
		case "/api/provider":
			providers := ""
			if os.Getenv("OPENCODE_CONNECTED") != "" {
				providers = `,{"id":"openai","name":"OpenAI"}`
			}
			fmt.Fprint(w, `{"data":[{"id":"opencode","name":"OpenCode"}`+providers+`]}`)
		case "/api/model":
			fmt.Fprint(w, `{"data":[
              {"id":"free-a","providerID":"opencode","name":"Free A","enabled":true,"cost":[{"input":0,"output":0}]},
              {"id":"gpt","providerID":"openai","name":"GPT","enabled":true,"variants":[{"id":"high"},{"id":"low"}]}
            ]}`)
		default:
			http.NotFound(w, r)
		}
	})
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		os.Exit(1)
	}
	fmt.Println("server listening on http://" + ln.Addr().String())
	http.Serve(ln, nil)
}

// note records what a fake was asked.
func note(s string) {
	f, err := os.OpenFile(filepath.Join(os.Getenv("STATE"), "asked"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		fmt.Fprintln(f, s)
		f.Close()
	}
}

// host is a fake machine: a directory of commands and the environment of a pane.
type host struct {
	t   *testing.T
	dir string
	env []string
}

const (
	claudeOK = `case "$1" in
--version) echo "2.1.400 (Claude Code)";;
auth) echo '{"loggedIn":true,"email":"secret@example.com"}';;
-p) read line; printf '{"type":"control_response","response":{"subtype":"success","request_id":"models","response":{"models":[%s]}}}\n' "$(cat "$STATE/claude-models")";;
esac`
	tmuxOK = `echo "tmux 3.4"`
)

func newHost(t *testing.T) *host {
	t.Helper()
	dir := t.TempDir()
	h := &host{t: t, dir: dir}
	os.Mkdir(filepath.Join(dir, "bin"), 0o755)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h.env = []string{"HOME=" + dir, "STATE=" + dir, "SELF=" + exe, "PATH=" + dir + "/bin:/usr/bin:/bin"}
	h.cli("tmux", tmuxOK)
	h.cli("claude", claudeOK)
	h.cli("codex", `case "$1" in
--version) echo "codex-cli 0.180.0";;
login) echo "Logged in using ChatGPT";;
app-server) LUNAR_FAKE=codex exec "$SELF";;
esac`)
	h.cli("opencode", `case "$1" in
--version) echo 2.5.1;;
serve) LUNAR_FAKE=opencode OPENCODE_CONNECTED="${CONNECTED-,\"openai\"}" exec "$SELF" "$@";;
esac`)
	h.file("claude-models", `{"value":"opus","displayName":"Opus","supportedEffortLevels":["low","high"]}`)
	h.file("codex-models", `{"id":"luna","displayName":"Luna","supportedReasoningEfforts":[{"reasoningEffort":"low"}],"defaultReasoningEffort":"low"}`)
	return h
}

func (h *host) cli(name, script string) { h.file("bin/"+name, "#!/bin/sh\n"+script+"\n") }

func (h *host) file(name, text string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, name), []byte(text), 0o755); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) check(only ...string) remote.Readiness {
	h.t.Helper()
	return Check(context.Background(), Options{Env: h.env, Only: only, timeout: 5 * time.Second, slow: 15 * time.Second,
		Served: func(string) bool { return true }})
}

func runtimeOf(t *testing.T, r remote.Readiness, id string) remote.RuntimeStatus {
	t.Helper()
	for _, s := range r.Runtimes {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no %s in %+v", id, r)
	return remote.RuntimeStatus{}
}

func TestReady(t *testing.T) {
	h := newHost(t)
	r := h.check()
	if len(r.Tools) != 2 || r.Tools[0].ID != "tmux" || r.Tools[0].State != remote.StateReady || r.Tools[0].Version != "3.4" {
		t.Errorf("tools %+v", r.Tools)
	}
	for id, model := range map[string]string{"claude": "opus", "codex": "luna", "opencode": "openai/gpt"} {
		s := runtimeOf(t, r, id)
		if s.State != remote.StateReady || s.Path != filepath.Join(h.dir, "bin", id) || s.Models.State != remote.ModelsReady ||
			len(s.Models.Items) == 0 || s.Models.Items[0].ID != model || len(s.Models.Items[0].Efforts) == 0 {
			t.Errorf("%s: %+v", id, s)
		}
	}
	if m := runtimeOf(t, r, "opencode").Models.Items; len(m) != 2 || !m[1].Free || m[0].Free {
		t.Errorf("free models: %+v", m)
	}
	if b, _ := json.Marshal(r); strings.Contains(string(b), "secret") {
		t.Errorf("an account leaked: %s", b)
	}

	// Another account offers other models: the next check says so.
	h.file("claude-models", `{"value":"sonnet","displayName":"Sonnet"}`)
	h.file("codex-models", `{"id":"nova","displayName":"Nova"}`)
	r = h.check("claude", "codex")
	if a, b := runtimeOf(t, r, "claude").Models.Items, runtimeOf(t, r, "codex").Models.Items; len(r.Runtimes) != 2 ||
		a[0].ID != "sonnet" || b[0].ID != "nova" {
		t.Errorf("changed models: %+v %+v", a, b)
	}

	// Nothing asked for a turn.
	asked, _ := os.ReadFile(filepath.Join(h.dir, "asked"))
	for _, line := range strings.Fields(strings.ReplaceAll(string(asked), " ", "_")) {
		switch line {
		case "initialize", "initialized", "model/list", "GET_/api/experimental/migration/v1", "GET_/api/plugin", "GET_/api/provider", "GET_/api/model", "GET_/api/integration":
		default:
			t.Errorf("a runtime was asked %q", line)
		}
	}
}

// TestStatesAreIndependent has one thing wrong at a time, with the rest ready.
func TestStatesAreIndependent(t *testing.T) {
	for _, tc := range []struct {
		name, id, script string
		state            remote.ReadyState
		reason           string
	}{
		{"outdated", "claude", `[ "$1" = --version ] && echo 2.0.0 || echo '{"loggedIn":true}'`, remote.StateOutdated, ""},
		{"signed out", "claude", `[ "$1" = --version ] && echo 2.1.400 || { echo '{"loggedIn":false}'; exit 1; }`, remote.StateSignedOut, ""},
		{"unreadable version", "codex", `echo nonsense`, remote.StateUnknown, remote.ReasonVersion},
		{"unreadable sign-in", "codex", `[ "$1" = --version ] && echo 0.180.0 || echo nonsense`, remote.StateUnknown, remote.ReasonAuth},
		{"crash", "opencode", `[ "$1" = --version ] && echo 2.5.1 || exit 3`, remote.StateUnknown, remote.ReasonAuth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHost(t)
			h.cli(tc.id, tc.script)
			r := h.check()
			for _, s := range r.Runtimes {
				want, reason := remote.StateReady, ""
				if s.ID == tc.id {
					want, reason = tc.state, tc.reason
				}
				if s.State != want || s.Reason != reason {
					t.Errorf("%s is %s (%s), want %s (%s)", s.ID, s.State, s.Reason, want, reason)
				}
			}
		})
	}
}

func TestTimeouts(t *testing.T) {
	h := newHost(t)
	h.cli("claude", `sleep 60`)
	h.cli("codex", `[ "$1" = --version ] && { echo 0.180.0; exit; }; sleep 60`)
	h.cli("opencode", `case "$1" in --version) echo 2.5.1;; *) sleep 60;; esac`)
	h.cli("tmux", `sleep 60`)
	began := time.Now()
	r := Check(context.Background(), Options{Env: h.env, timeout: 2 * time.Second, slow: 2 * time.Second})
	if time.Since(began) > 20*time.Second {
		t.Errorf("took %s", time.Since(began))
	}
	if r.Tools[0].State != remote.StateTimeout || r.Tools[1].State != remote.StateReady {
		t.Errorf("tools %+v", r.Tools)
	}
	for id, reason := range map[string]string{"claude": remote.ReasonVersion, "codex": remote.ReasonAuth, "opencode": remote.ReasonAuth} {
		if s := runtimeOf(t, r, id); s.State != remote.StateTimeout || s.Reason != reason {
			t.Errorf("%s: %+v", id, s)
		}
	}
}

func TestMissingThings(t *testing.T) {
	h := newHost(t)
	h.file("bin/claude", "#!/usr/bin/env lunar-no-such-node\n")
	h.file("bin/codex", "#!/opt/lunar-none/bin/node\n")
	for _, name := range []string{"opencode", "tmux"} {
		os.Remove(filepath.Join(h.dir, "bin", name))
	}
	// Only the pane's own search path counts.
	h.env[len(h.env)-1] = "PATH=" + h.dir + "/bin"
	r := h.check()
	if r.Tools[0].State != remote.StateMissing {
		t.Errorf("tmux %+v", r.Tools[0])
	}
	for id, name := range map[string]string{"claude": "lunar-no-such-node", "codex": "node"} {
		if s := runtimeOf(t, r, id); s.State != remote.StateUnknown || s.Reason != remote.ReasonInterpreter || s.Interpreter != name {
			t.Errorf("%s: %+v", id, s)
		}
	}
	if s := runtimeOf(t, r, "opencode"); s.State != remote.StateMissing || s.Path != "" {
		t.Errorf("opencode: %+v", s)
	}
	for _, s := range Check(context.Background(), Options{}).Runtimes {
		if s.State != remote.StateMissing {
			t.Errorf("without an environment: %+v", s)
		}
	}
}

// TestFreeAccessIsNoAccount and a relay that cannot run a runtime.
func TestFreeAccessAndUnserved(t *testing.T) {
	h := newHost(t)
	h.cli("opencode", `case "$1" in --version) echo 2.5.1;; serve) LUNAR_FAKE=opencode exec "$SELF" "$@";; esac`)
	r := Check(context.Background(), Options{Env: h.env, Only: []string{"claude", "opencode"}})
	if s := runtimeOf(t, r, "opencode"); s.State != remote.StateSignedOut || len(s.Models.Items) != 1 || !s.Models.Items[0].Free {
		t.Errorf("free access: %+v", s)
	}
	if s := runtimeOf(t, r, "claude"); s.State != remote.StateUnsupported || s.Reason != remote.ReasonNotServed || s.Served || s.Auth.State != remote.AuthSignedIn {
		t.Errorf("not served: %+v", s)
	}
}

func TestBounds(t *testing.T) {
	var out remote.RuntimeModels
	add(&out, remote.RuntimeModel{ID: strings.Repeat("x", maxText+1)})
	add(&out, remote.RuntimeModel{ID: "a\nb"})
	if len(out.Items) != 0 || !out.Truncated {
		t.Errorf("kept %+v", out)
	}
	for i := range maxModels + 5 {
		add(&out, remote.RuntimeModel{ID: fmt.Sprint(i), Name: strings.Repeat("é", 500), Efforts: make([]string, 50)})
	}
	if len(out.Items) != maxModels || len(out.Items[0].Name) > maxText || len(out.Items[0].Efforts) != 0 || !out.Items[0].EffortsTruncated {
		t.Errorf("%d models, the first %+v", len(out.Items), out.Items[0])
	}
}

// TestUnknownEnvironment asks no runtime in an environment that may not be the
// agents'.
func TestUnknownEnvironment(t *testing.T) {
	h := newHost(t)
	for _, id := range []string{"claude", "codex", "opencode"} {
		h.cli(id, `echo "$0" >>"$STATE/asked"`)
	}
	r := Check(t.Context(), Options{Env: h.env, EnvUnknown: true, Served: func(string) bool { return true }})
	if len(r.Runtimes) != 3 || r.Tools[0].State != remote.StateReady {
		t.Errorf("%+v", r)
	}
	for _, s := range r.Runtimes {
		if s.State != remote.StateUnknown || s.Reason != remote.ReasonEnvironment || s.Name == "" || s.Floor == "" || !s.Served {
			t.Errorf("%+v", s)
		}
	}
	if b, err := os.ReadFile(filepath.Join(h.dir, "asked")); err == nil {
		t.Errorf("ran %s", b)
	}
}

func TestSearchPath(t *testing.T) {
	home := t.TempDir()
	for _, v := range []string{"v9.1.0", "v22.3.0", "v22.11.1", "system"} {
		os.MkdirAll(filepath.Join(home, ".nvm/versions/node", v, "bin"), 0o755)
	}
	dirs := filepath.SplitList(SearchPath("/first", "/own:relative:/usr/local/bin:/usr/bin:/bin", home))
	at := func(dir string) int {
		for i, d := range dirs {
			if d == dir {
				return i
			}
		}
		t.Fatalf("no %s in %v", dir, dirs)
		return -1
	}
	order := []string{"/first", "/own", home + "/.local/bin", home + "/.nvm/versions/node/v22.11.1/bin",
		home + "/.nvm/versions/node/v22.3.0/bin", home + "/.nvm/versions/node/v9.1.0/bin", "/usr/local/bin", "/usr/bin", "/bin", "/snap/bin"}
	for i := 1; i < len(order); i++ {
		if at(order[i-1]) >= at(order[i]) {
			t.Errorf("%s is not before %s in %v", order[i-1], order[i], dirs)
		}
	}
	if strings.Contains(strings.Join(dirs, ":"), "relative") || strings.Contains(strings.Join(dirs, ":"), "node/system") {
		t.Errorf("lists %v", dirs)
	}
}
