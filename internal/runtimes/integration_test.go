//go:build integration

package runtimes

import (
	"context"
	"os"
	"path/filepath"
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
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + home + "/.config", "TMPDIR=" + os.TempDir(), "CI=1", "NO_COLOR=1", "PATH=" + os.Getenv("PATH")}
	path, err := resolve("claude", os.Getenv("PATH"))
	if err != nil {
		t.Fatal("claude not found on PATH")
	}
	out, runErr := run(context.Background(), path, []string{"auth", "status", "--json"}, env, 20*time.Second)
	if runErr == nil {
		t.Error("isolated signed-out status should exit nonzero")
	}
	if got := parseClaudeAuth(out, runErr == nil); got != AuthSignedOut {
		t.Errorf("auth = %s, want signed_out", got)
	}
	models, err := ProbeClaudeModels(context.Background(), path, env, 30*time.Second)
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	for _, m := range models {
		if m.Value == "" || m.DisplayName == "" {
			t.Errorf("undecoded model %+v", m)
		}
	}
}
