//go:build integration

package runtimes

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestIntegrationRealPATH runs Lunar's discovery against the real PATH. It
// fails, naming the executable, if any supported CLI is missing, unreadable
// or below its floor. Probes use an empty temporary HOME so no developer
// credentials, browser consent, model requests or paid quota are involved.
// The preflight is install and version only (SkipAuth), so no sign-in probe
// ever reads OS credential storage; auth parsing is covered by fixtures.
func TestIntegrationRealPATH(t *testing.T) {
	home := t.TempDir()
	env := []string{
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + home + "/.config",
		"XDG_DATA_HOME=" + home + "/.local/share",
		"XDG_CACHE_HOME=" + home + "/.cache",
		"TMPDIR=" + os.TempDir(),
		"CI=1",
		"NO_COLOR=1",
	}
	snap := Detect(context.Background(), Options{Env: env, Timeout: 20 * time.Second, SkipAuth: true})
	if len(snap.Runtimes) != 3 {
		t.Fatalf("rows = %d, want 3", len(snap.Runtimes))
	}
	for i, want := range []string{"claude", "codex", "opencode"} {
		if got := snap.Runtimes[i].Executable; got != want {
			t.Fatalf("row %d executable = %q, want %q", i, got, want)
		}
	}
	for _, r := range snap.Runtimes {
		if r.Install.State != Installed {
			t.Errorf("preflight: executable %q not found on PATH", r.Executable)
			continue
		}
		if filepath.Base(r.Install.Path) != r.Executable {
			t.Errorf("%s resolved to unexpected identity %q", r.Executable, r.Install.Path)
		}
		if r.Version.State != VersionSupported {
			t.Errorf("%s (%s): version %s %q, want supported (floor %s)", r.Executable, r.Install.Path, r.Version.State, r.Version.Value, r.Version.Floor)
			continue
		}
		t.Logf("%s %s at %s", r.Executable, r.Version.Value, r.Install.Path)
	}
}

// TestIntegrationClaudeIsolated checks the real Claude Code in an empty
// profile: status must parse as signed out despite exit 1, and the stream
// initialize handshake must yield a decoded control response with no user
// turn. Exact model counts are fixture-only because catalogs change.
func TestIntegrationClaudeIsolated(t *testing.T) {
	home := t.TempDir()
	isolateCredentialStore(t, home)
	cfg := filepath.Join(home, "claude")
	// CLAUDE_CONFIG_DIR moves both the config files and the credential entry
	// the CLI looks up (macOS derives the keychain item from it), so the
	// developer's own sign-in is never read.
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + home + "/.config", "CLAUDE_CONFIG_DIR=" + cfg, "TMPDIR=" + os.TempDir(), "CI=1", "NO_COLOR=1", "PATH=" + os.Getenv("PATH")}
	path, err := resolve("claude", os.Getenv("PATH"))
	if err != nil {
		t.Fatal("claude not found on PATH")
	}
	out, runErr := run(context.Background(), path, []string{"auth", "status", "--json"}, env, 20*time.Second)
	var exit *exec.ExitError
	if !errors.As(runErr, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("isolated signed-out status exit = %v, want exit status 1", runErr)
	}
	var st struct {
		LoggedIn        *bool  `json:"loggedIn"`
		ConfigDirectory string `json:"configDirectory"`
	}
	if err := json.Unmarshal([]byte(out), &st); err != nil || st.LoggedIn == nil || *st.LoggedIn {
		// Never print raw output: it may carry account fields or diagnostics.
		t.Fatalf("status output (%d bytes) did not parse as signed out (decode err: %v, loggedIn present: %t)", len(out), err, st.LoggedIn != nil)
	}
	if st.ConfigDirectory != "" && !strings.HasSuffix(st.ConfigDirectory, "/claude") {
		t.Fatalf("status read profile %q, not the isolated one", st.ConfigDirectory)
	}
	if got := parseClaudeAuth(out, false); got != AuthSignedOut {
		t.Errorf("auth = %s, want signed_out", got)
	}
	models, err := ProbeClaudeModels(context.Background(), path, env, 30*time.Second)
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	if len(models) == 0 {
		t.Fatal("handshake decoded an empty catalog")
	}
	for _, m := range models {
		if m.Value == "" || m.DisplayName == "" {
			t.Errorf("undecoded model %+v", m)
		}
	}
}

// isolateCredentialStore refuses to run the live Claude checks unless the OS
// credential store is known to be disposable. Overriding HOME does not move
// the macOS login keychain (the system resolves it from the account, not the
// environment), and mutating keychain settings from a test would touch the
// developer's real store, so isolation cannot be established in-process on
// darwin. Run the target as a disposable macOS user or in a throwaway VM/CI
// runner and set LUNAR_ISOLATED_CREDENTIAL_STORE=1 to attest to that. Claude
// on Linux keeps credentials in the config directory, which the temporary
// profile already covers. Anything else fails clearly.
func isolateCredentialStore(t *testing.T, home string) {
	t.Helper()
	if runtime.GOOS == "linux" || os.Getenv("LUNAR_ISOLATED_CREDENTIAL_STORE") == "1" {
		return
	}
	t.Fatalf("live Claude checks need isolated OS credential storage on %s: run as a disposable user or VM and set LUNAR_ISOLATED_CREDENTIAL_STORE=1", runtime.GOOS)
}

// TestIntegrationCodexSignedOutStatus runs the production codex status probe
// against an isolated profile whose credential backend is a file inside that
// profile, so neither the OS keychain nor developer credentials are read.
func TestIntegrationCodexSignedOutStatus(t *testing.T) {
	home := t.TempDir()
	codexHome := filepath.Join(home, "codex")
	if err := os.Mkdir(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := []byte("cli_auth_credentials_store = \"file\"\n")
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"HOME=" + home, "CODEX_HOME=" + codexHome,
		"XDG_CONFIG_HOME=" + home + "/.config", "XDG_DATA_HOME=" + home + "/.local/share",
		"XDG_CACHE_HOME=" + home + "/.cache", "TMPDIR=" + os.TempDir(), "CI=1", "NO_COLOR=1",
	}
	snap := Detect(context.Background(), Options{Env: env, Timeout: 20 * time.Second, Only: []string{"codex"}})
	if len(snap.Runtimes) != 1 {
		t.Fatalf("rows = %d, want 1", len(snap.Runtimes))
	}
	r := snap.Runtimes[0]
	if r.Install.State != Installed {
		t.Fatalf("preflight: codex not found on PATH")
	}
	if r.Auth.State != AuthSignedOut || r.Auth.Method != "" {
		t.Fatalf("isolated codex auth = %s/%q, want signed_out with no method", r.Auth.State, r.Auth.Method)
	}
}
