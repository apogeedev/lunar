package runtimes

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fake writes an executable shell script named name into dir.
func fake(t *testing.T, dir, name, script string) {
	t.Helper()
	body := "#!/bin/sh\n" + script + "\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// versionScript prints v for --version and signed-in answers otherwise.
func versionScript(v string) string {
	return `case "$1" in
--version) echo "` + v + `" ;;
auth) if [ "$2" = status ]; then echo '{"loggedIn": true}'; else echo "└  2 credentials"; fi ;;
login) echo "Logged in using ChatGPT" ;;
esac`
}

func row(t *testing.T, s Snapshot, id string) Row {
	t.Helper()
	for _, r := range s.Runtimes {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("no row %q", id)
	return Row{}
}

func TestDetectReturnsAllRowsForMissingExecutables(t *testing.T) {
	snap := Detect(context.Background(), Options{Path: t.TempDir(), Timeout: time.Second})
	if len(snap.Runtimes) != 3 {
		t.Fatalf("rows = %d, want 3", len(snap.Runtimes))
	}
	for _, r := range snap.Runtimes {
		if r.Install.State != NotInstalled || r.Version.State != VersionUnavailable || r.Auth.State != AuthUnknown {
			t.Errorf("%s: %+v", r.ID, r)
		}
		if r.Version.Floor == "" || r.Executable == "" {
			t.Errorf("%s lost registry fields: %+v", r.ID, r)
		}
	}
}

func TestDetectVersionFloors(t *testing.T) {
	for _, tc := range []struct {
		output string
		want   VersionState
		value  string
	}{
		{"2.1.337 (Claude Code)", VersionSupported, "2.1.337"},
		{"2.1.338", VersionSupported, "2.1.338"},
		{"3.0.0", VersionSupported, "3.0.0"},
		{"2.1.336", VersionOutdated, "2.1.336"},
		{"1.99.99", VersionOutdated, "1.99.99"},
		{"2.1.337-rc.1", VersionOutdated, "2.1.337-rc.1"},
		{"2.1.337-beta+build5", VersionOutdated, "2.1.337-beta"},
		{"2.1.338-rc.1", VersionSupported, "2.1.338-rc.1"},
		{"v2.1.337", VersionSupported, "2.1.337"},
		{"garbage", VersionUnknown, ""},
		{"2.1.337.9", VersionUnknown, ""},
		{"2.1.337.9 (Claude Code)", VersionUnknown, ""},
		{"01.19.6", VersionUnknown, ""},
		{"2.01.337", VersionUnknown, ""},
		{"2.1.337-01", VersionUnknown, ""},
		{"2.1.337-rc..1", VersionUnknown, ""},
		{"2.1.337-rc_1", VersionUnknown, ""},
		{"2.1.337-", VersionUnknown, ""},
		{"2.1.337+", VersionUnknown, ""},
		{"2.1.337+b!d", VersionUnknown, ""},
		{"claude-wrapper 2.1.338", VersionSupported, "2.1.338"},
		{"2.1", VersionUnknown, ""},
		{"", VersionUnknown, ""},
	} {
		dir := t.TempDir()
		fake(t, dir, "claude", "echo '"+tc.output+"'")
		r := row(t, Detect(context.Background(), Options{Path: dir, Timeout: 2 * time.Second}), "claude")
		if r.Install.State != Installed || r.Version.State != tc.want || r.Version.Value != tc.value {
			t.Errorf("%q: install %s version %s %q, want %s %q", tc.output, r.Install.State, r.Version.State, r.Version.Value, tc.want, tc.value)
		}
	}
}

func TestDetectFailedVersionCommandIsUnknown(t *testing.T) {
	dir := t.TempDir()
	fake(t, dir, "codex", "echo 0.174.0; exit 1")
	r := row(t, Detect(context.Background(), Options{Path: dir, Timeout: 2 * time.Second}), "codex")
	if r.Install.State != Installed || r.Version.State != VersionUnknown || r.Version.Value != "" {
		t.Errorf("codex: %+v", r)
	}
}

func TestDetectPrereleaseOrdering(t *testing.T) {
	order := []string{"1.0.0-alpha", "1.0.0-alpha.1", "1.0.0-alpha.beta", "1.0.0-beta", "1.0.0-beta.2", "1.0.0-beta.11", "1.0.0-rc.1", "1.0.0"}
	for i := range order {
		for j := range order {
			got := mustVersion(order[i]).compare(mustVersion(order[j]))
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			if got != want {
				t.Errorf("compare(%s, %s) = %d, want %d", order[i], order[j], got, want)
			}
		}
	}
}

func TestDetectFieldsAreIndependent(t *testing.T) {
	dir := t.TempDir()
	// Old version but signed in; version output unreadable but signed out.
	fake(t, dir, "claude", versionScript("2.0.0"))
	fake(t, dir, "codex", `case "$1" in --version) echo nope ;; login) echo "Not logged in"; exit 1 ;; esac`)
	r := Detect(context.Background(), Options{Path: dir, Timeout: 2 * time.Second})
	if c := row(t, r, "claude"); c.Version.State != VersionOutdated || c.Auth.State != AuthSignedIn {
		t.Errorf("claude: %+v", c)
	}
	if c := row(t, r, "codex"); c.Version.State != VersionUnknown || c.Auth.State != AuthSignedOut {
		t.Errorf("codex: %+v", c)
	}
	if c := row(t, r, "opencode"); c.Install.State != NotInstalled {
		t.Errorf("opencode: %+v", c)
	}
}

func TestDetectHangingProbeDoesNotBlock(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep binary")
	}
	dir, state := t.TempDir(), t.TempDir()
	// The child spawns a grandchild that inherits stdout; both must be killed.
	fake(t, dir, "claude", "echo $$ > "+state+"/child\n"+sleep+" 30 &\necho $! > "+state+"/grandchild\nwait")
	fake(t, dir, "codex", versionScript("0.174.0"))
	fake(t, dir, "opencode", versionScript("1.19.6"))
	start := time.Now()
	snap := Detect(context.Background(), Options{Path: dir, Timeout: 300 * time.Millisecond})
	elapsed := time.Since(start)
	if elapsed < 250*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("Detect took %v, want about the 300ms deadline", elapsed)
	}
	c := row(t, snap, "claude")
	if c.Install.State != Installed || c.Version.State != VersionUnknown || c.Auth.State != AuthUnknown {
		t.Errorf("claude: %+v", c)
	}
	for _, id := range []string{"codex", "opencode"} {
		if r := row(t, snap, id); r.Version.State != VersionSupported || r.Auth.State != AuthSignedIn {
			t.Errorf("%s: %+v", id, r)
		}
	}
	for _, name := range []string{"child", "grandchild"} {
		b, err := os.ReadFile(filepath.Join(state, name))
		if err != nil {
			t.Fatalf("hanging fixture never ran (%s pid missing): %v", name, err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil {
			t.Fatal(err)
		}
		dead := false
		for i := 0; i < 50 && !dead; i++ {
			dead = syscall.Kill(pid, 0) != nil
			if !dead {
				time.Sleep(20 * time.Millisecond)
			}
		}
		if !dead {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Errorf("%s process %d survived the deadline", name, pid)
		}
	}
}

func TestDetectSkipAuth(t *testing.T) {
	dir := t.TempDir()
	fake(t, dir, "claude", `case "$1" in --version) echo 2.1.337 ;; *) : > `+dir+`/authcalled ;; esac`)
	r := row(t, Detect(context.Background(), Options{Path: dir, Timeout: 2 * time.Second, SkipAuth: true}), "claude")
	if r.Version.State != VersionSupported || r.Auth.State != AuthUnknown {
		t.Errorf("claude: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(dir, "authcalled")); err == nil {
		t.Error("auth probe ran despite SkipAuth")
	}
	// The same fixture must write the marker when auth is not skipped.
	Detect(context.Background(), Options{Path: dir, Timeout: 2 * time.Second})
	if _, err := os.Stat(filepath.Join(dir, "authcalled")); err != nil {
		t.Error("fixture does not record auth runs; SkipAuth check is vacuous")
	}
}

func TestResolveSkipsUnexecutableEntry(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can execute anything with an x bit")
	}
	first, second := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(first, "claude"), []byte("x"), 0o001); err != nil {
		t.Fatal(err)
	}
	fake(t, second, "claude", "echo 2.1.337")
	got, err := resolve("claude", first+":"+second)
	if err != nil || got != filepath.Join(second, "claude") {
		t.Errorf("resolved %q, %v; want the runnable later entry", got, err)
	}
}

func TestDetectKillsDescendantHoldingPipe(t *testing.T) {
	dir := t.TempDir()
	pidfile := filepath.Join(dir, "pid")
	fake(t, dir, "opencode", `case "$1" in --version) /bin/sleep 30 & echo $! > `+pidfile+`; exit 0 ;; esac`)
	r := row(t, Detect(context.Background(), Options{Path: dir, Timeout: 2 * time.Second, SkipAuth: true}), "opencode")
	if r.Version.State != VersionUnknown {
		t.Errorf("version: %+v", r.Version)
	}
	b, err := os.ReadFile(pidfile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	for i := 0; i < 50; i++ {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	syscall.Kill(pid, syscall.SIGKILL)
	t.Errorf("descendant %d survived", pid)
}

func TestResolveIgnoresRelativeAndNonExecutable(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := resolve("claude", dir); err == nil {
		t.Error("resolved a non-executable file")
	}
	if _, err := resolve("claude", ".:"+dir+":"); err == nil {
		t.Error("resolved through a relative or empty entry")
	}
}

func TestAuthParsers(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  AuthState
		want AuthState
	}{
		{"claude out", parseClaudeAuth(`{"loggedIn": false}`, true), AuthSignedOut},
		{"claude junk", parseClaudeAuth("hello", true), AuthUnknown},
		{"codex in", parseCodexAuth("Logged in using an API key", true), AuthSignedIn},
		{"codex api key", parseCodexAuth("API key configured - sk-***\nAuthentication is checked when you send a request.", true), AuthSignedIn},
		{"codex out", parseCodexAuth("Not logged in", false), AuthSignedOut},
		{"codex junk", parseCodexAuth("boom", false), AuthUnknown},
		{"opencode none", parseOpenCodeAuth("└  0 credentials", true), AuthSignedOut},
		{"opencode env only", parseOpenCodeAuth("└  0 credentials\n\n┌  Environment\n│\n●  OpenRouter OPENROUTER_API_KEY\n│\n└  1 environment variable", true), AuthSignedIn},
		{"opencode one", parseOpenCodeAuth("└  1 credential", true), AuthSignedIn},
		{"opencode path heading", parseOpenCodeAuth("┌  Credentials /tmp/1 credential/opencode/auth.json\n│\n└  0 credentials", true), AuthSignedOut},
		{"opencode ansi", parseOpenCodeAuth("\x1b[90m└\x1b[39m  \x1b[0m1 credential\x1b[0m", true), AuthSignedIn},
		{"opencode junk", parseOpenCodeAuth("???", true), AuthUnknown},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, tc.got, tc.want)
		}
	}
}

func TestRegistryFloors(t *testing.T) {
	want := map[string]string{"claude": "2.1.337", "codex": "0.174.0", "opencode": "1.19.6"}
	specs := Registry()
	if len(specs) != len(want) {
		t.Fatalf("registry has %d entries", len(specs))
	}
	for _, s := range specs {
		if want[s.ID] != s.Floor || s.Executable != s.ID {
			t.Errorf("%s: floor %s exe %s", s.ID, s.Floor, s.Executable)
		}
		mustVersion(s.Floor)
	}
}

const catalogLine = `{"type":"control_response","response":{"subtype":"success","request_id":"models","response":{"models":[{"value":"default","resolvedModel":"claude-x","displayName":"Default (recommended)","description":"d"},{"value":"opus","displayName":"Opus"}]}}}`

func TestClaudeSignedOutExitOne(t *testing.T) {
	dir := t.TempDir()
	fake(t, dir, "claude", `case "$1" in --version) echo 2.1.337 ;; auth) echo '{"loggedIn": false}'; exit 1 ;; esac`)
	r := row(t, Detect(context.Background(), Options{Path: dir, Timeout: 2 * time.Second, ProbeModels: true}), "claude")
	if r.Auth.State != AuthSignedOut || r.Models.State != ModelsNotProbed {
		t.Fatalf("auth %s models %s", r.Auth.State, r.Models.State)
	}
}

func TestClaudeStatusExpiryAndTruncation(t *testing.T) {
	if got := parseClaudeExpiry(`{"loggedIn":true,"loginExpiresAt":"2026-12-31T03:28:55.062Z","email":"x"}`); got != "2026-12-31T03:28:55.062Z" {
		t.Errorf("expiry %q", got)
	}
	if got := parseClaudeExpiry(`{"loggedIn":true,"loginExpiresAt":"soon"}`); got != "" {
		t.Errorf("malformed expiry kept: %q", got)
	}
	if parseClaudeAuth(`{"loggedIn": tr`, false) != AuthUnknown {
		t.Error("truncated status must be unknown")
	}
	b, _ := json.Marshal(Snapshot{Runtimes: []Row{{}}})
	if strings.Contains(string(b), "email") {
		t.Error("row leaks status fields")
	}
}

func TestModelProbeNoTurn(t *testing.T) {
	dir := t.TempDir()
	// The fake answers only a control_request initialize and records any other input.
	fake(t, dir, "claude", `case "$1" in
--version) echo 2.1.337 ;;
auth) echo '{"loggedIn": true}' ;;
-p) echo '{"type":"system","subtype":"init"}'
while read -r line; do
  case "$line" in *'"request_id":"models"'*'"subtype":"initialize"'*) echo '{"type":"control_response","response":{"request_id":"other","subtype":"success","response":{"models":[]}}}'
  echo '`+catalogLine+`' ;; *) : > `+dir+`/unexpected ;; esac
done ;;
esac`)
	r := row(t, Detect(context.Background(), Options{Path: dir, Timeout: 3 * time.Second, ProbeModels: true}), "claude")
	if r.Models.State != ModelsReady || r.Models.Profile != ProfileIsolated || len(r.Models.Items) != 2 {
		t.Fatalf("models %+v", r.Models)
	}
	if m := r.Models.Items[0]; m.Value != "default" || m.DisplayName != "Default (recommended)" || m.ResolvedModel != "claude-x" {
		t.Errorf("model %+v", m)
	}
	if _, err := os.Stat(filepath.Join(dir, "unexpected")); err == nil {
		t.Error("probe sent something other than initialize")
	}
}

func TestModelProbeFailureKeepsSignIn(t *testing.T) {
	for name, body := range map[string]string{
		"exit":      `echo boom; exit 3`,
		"truncated": `echo '{"type":"control_response","response":{"request_id":"models","subt'`,
		"error":     `echo '{"type":"control_response","response":{"subtype":"error","request_id":"models","error":"x"}}'`,
		"hang":      `sleep 30`,
		"missing":   `echo '{"type":"control_response","response":{"subtype":"success","request_id":"models","response":{}}}'`,
		"null":      `echo '{"type":"control_response","response":{"subtype":"success","request_id":"models","response":{"models":null}}}'`,
		"malformed": `echo '{"type":"control_response","response":{"subtype":"success","request_id":"models","response":{"models":[{}]}}}'`,
		"partial":   `echo '{"type":"control_response","response":{"subtype":"success","request_id":"models","response":{"models":[{"value":"a","displayName":"A"},{"value":"b"}]}}}'`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			fake(t, dir, "claude", `case "$1" in --version) echo 2.1.337 ;; auth) echo '{"loggedIn": true}' ;; -p) `+body+` ;; esac`)
			r := row(t, Detect(context.Background(), Options{Path: dir, Timeout: time.Second, ProbeModels: true}), "claude")
			if r.Auth.State != AuthSignedIn || r.Models.State != ModelsFailed || len(r.Models.Items) != 0 {
				t.Fatalf("auth %s models %+v", r.Auth.State, r.Models)
			}
		})
	}
}

func TestModelProbeExplicitEmptyCatalog(t *testing.T) {
	dir := t.TempDir()
	fake(t, dir, "claude", `case "$1" in --version) echo 2.1.337 ;; auth) echo '{"loggedIn": true}' ;; -p) echo '{"type":"control_response","response":{"subtype":"success","request_id":"models","response":{"models":[]}}}' ;; esac`)
	r := row(t, Detect(context.Background(), Options{Path: dir, Timeout: 2 * time.Second, ProbeModels: true}), "claude")
	if r.Models.State != ModelsReady || len(r.Models.Items) != 0 {
		t.Fatalf("models %+v", r.Models)
	}
}

func TestCodexAuthMethodIsWhitelisted(t *testing.T) {
	for _, tc := range []struct{ out, want string }{
		{"Logged in using ChatGPT", "chatgpt"},
		{"Logged in using an API key - sk-***", "apikey"},
		{"API key configured - sk-***", "apikey"},
		{"Logged in using something else", ""},
	} {
		dir := t.TempDir()
		fake(t, dir, "codex", `case "$1" in --version) echo "0.174.0" ;; login) echo '`+tc.out+`' ;; esac`)
		r := row(t, Detect(context.Background(), Options{Path: dir, Timeout: 2 * time.Second, Only: []string{"codex"}}), "codex")
		if r.Auth.State != AuthSignedIn || r.Auth.Method != tc.want {
			t.Errorf("%q: state %s method %q, want %q", tc.out, r.Auth.State, r.Auth.Method, tc.want)
		}
	}
	dir := t.TempDir()
	fake(t, dir, "codex", `case "$1" in --version) echo "0.174.0" ;; login) echo "Not logged in"; exit 1 ;; esac`)
	snap := Detect(context.Background(), Options{Path: dir, Timeout: 2 * time.Second, Only: []string{"codex"}})
	if len(snap.Runtimes) != 1 || snap.Runtimes[0].Auth.State != AuthSignedOut || snap.Runtimes[0].Auth.Method != "" {
		t.Fatalf("%+v", snap)
	}
}

func TestUpdateRunsOnlyAllowlistedCommandAndReprobes(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	state := filepath.Join(dir, "ver")
	os.WriteFile(state, []byte("0.173.0"), 0o600)
	fake(t, dir, "codex", `echo "$@" >> `+log+`
case "$1" in
--version) /bin/cat `+state+` ;;
update) echo "0.175.0" > `+state+` ;;
login) echo "Logged in using ChatGPT" ;;
esac`)
	res := Update(context.Background(), "codex", Options{Path: dir, Timeout: 2 * time.Second})
	if res.State != Updated || res.Row.Version.State != VersionSupported || res.Row.Version.Value != "0.175.0" || res.Guidance != "" {
		t.Fatalf("%+v", res)
	}
	b, _ := os.ReadFile(log)
	for _, line := range strings.Fields(strings.ReplaceAll(string(b), " ", "_")) {
		switch line {
		case "update", "--version", "login_status":
		default:
			t.Fatalf("unexpected invocation %q in:\n%s", line, b)
		}
	}
	if !strings.Contains(string(b), "update\n") {
		t.Fatalf("update not run:\n%s", b)
	}
}

func TestUpdateFailureGivesManualGuidanceAndKeepsAuth(t *testing.T) {
	dir := t.TempDir()
	fake(t, dir, "codex", `case "$1" in --version) echo "0.173.0" ;; update) echo "EACCES /usr/lib"; exit 1 ;; login) echo "Logged in using ChatGPT" ;; esac`)
	res := Update(context.Background(), "codex", Options{Path: dir, Timeout: 2 * time.Second})
	if res.State != UpdateManual || !strings.Contains(res.Guidance, "tool you used to install") || strings.Contains(res.Guidance, "EACCES") {
		t.Fatalf("%+v", res)
	}
	if res.Row.Version.State != VersionOutdated || res.Row.Auth.State != AuthSignedIn {
		t.Fatalf("row after failed update: %+v", res.Row)
	}
}

func TestUpdateUnsupportedAndMissing(t *testing.T) {
	if r := Update(context.Background(), "opencode", Options{Path: t.TempDir()}); r.State != UpdateUnsupported {
		t.Fatalf("%+v", r)
	}
	if r := Update(context.Background(), "nope", Options{Path: t.TempDir()}); r.State != UpdateUnsupported {
		t.Fatalf("%+v", r)
	}
	if r := Update(context.Background(), "codex", Options{Path: t.TempDir(), Timeout: time.Second}); r.State != UpdateNotInstalled {
		t.Fatalf("%+v", r)
	}
}

// A managed install names its owning package manager when it cannot update.
func TestUpdateFailureNamesOwningPackageManager(t *testing.T) {
	for dir, want := range map[string]string{
		"opt/homebrew/Cellar/codex/0.173.0/bin": "brew upgrade codex",
		"lib/node_modules/.bin":                 "npm install -g @openai/codex@latest",
		".bun/bin":                              "bun add -g @openai/codex@latest",
	} {
		bin := filepath.Join(t.TempDir(), dir)
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		fake(t, bin, "codex", `case "$1" in --version) echo "0.173.0" ;; update) exit 1 ;; login) echo "Logged in using ChatGPT" ;; esac`)
		res := Update(context.Background(), "codex", Options{Path: bin, Timeout: 2 * time.Second})
		if res.State != UpdateManual || !strings.Contains(res.Guidance, want) {
			t.Fatalf("%s: %+v", dir, res)
		}
	}
}

// A clean exit from the updater is not readiness: the re-probed binary decides.
func TestUpdateSuccessWithStillOutdatedBinary(t *testing.T) {
	dir := t.TempDir()
	fake(t, dir, "codex", `case "$1" in --version) echo "0.173.0" ;; update) exit 0 ;; login) echo "Logged in using ChatGPT" ;; esac`)
	res := Update(context.Background(), "codex", Options{Path: dir, Timeout: 2 * time.Second})
	if res.State != UpdateStillOutdated || res.Guidance == "" || res.Row.Version.State != VersionOutdated {
		t.Fatalf("%+v", res)
	}
}

// Two updates of one runtime never run at once.
func TestUpdateSameRuntimeIsSerialized(t *testing.T) {
	release, ok := BeginUpdate("codex")
	if !ok {
		t.Fatal("slot busy")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "ran")
	fake(t, dir, "codex", `case "$1" in --version) echo "0.200.0" ;; update) echo ran >> `+log+` ;; esac`)
	res := Update(context.Background(), "codex", Options{Path: dir, Timeout: 2 * time.Second})
	if res.State != UpdateBusy || res.Guidance == "" {
		t.Fatalf("%+v", res)
	}
	if _, err := os.Stat(log); err == nil {
		t.Fatal("updater ran while another update held the slot")
	}
	release()
	if res := Update(context.Background(), "codex", Options{Path: dir, Timeout: 2 * time.Second}); res.State != Updated {
		t.Fatalf("after release: %+v", res)
	}
}
