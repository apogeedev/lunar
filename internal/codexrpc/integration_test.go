//go:build integration

package codexrpc

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
)

// isolatedEnv gives the real CLI an empty profile and credential directory, so
// no developer credentials, browser consent, model requests or quota are used.
func isolatedEnv(t *testing.T) []string {
	home := t.TempDir()
	if err := os.Mkdir(home+"/codex", 0o700); err != nil {
		t.Fatal(err)
	}
	// Keep credentials in a file inside the isolated profile, never the OS
	// credential store.
	if err := os.WriteFile(home+"/codex/config.toml", []byte("cli_auth_credentials_store = \"file\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{
		"HOME=" + home, "CODEX_HOME=" + home + "/codex",
		"XDG_CONFIG_HOME=" + home + "/.config", "XDG_DATA_HOME=" + home + "/.local/share",
		"XDG_CACHE_HOME=" + home + "/.cache", "TMPDIR=" + os.TempDir(),
		"PATH=" + os.Getenv("PATH"), "CI=1", "NO_COLOR=1",
	}
}

// TestIntegrationCodexAppServer starts the installed codex app-server over
// stdio, completes initialization and reads the (signed-out) account. It
// fails if codex is missing.
func TestIntegrationCodexAppServer(t *testing.T) {
	path, err := exec.LookPath("codex")
	if err != nil {
		t.Fatalf("preflight: codex not found on PATH: %v", err)
	}
	c, err := Start(path, isolatedEnv(t))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.Initialize(ctx); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	a, err := c.Account(ctx)
	if err != nil {
		t.Fatalf("account/read: %v", err)
	}
	if a.SignedIn {
		t.Fatalf("isolated profile reported signed in: %+v", a)
	}
}

// TestIntegrationBundledCatalog decodes the installed CLI's own catalog.
func TestIntegrationBundledCatalog(t *testing.T) {
	path, err := exec.LookPath("codex")
	if err != nil {
		t.Fatalf("preflight: codex not found on PATH: %v", err)
	}
	cmd := exec.Command(path, "debug", "models", "--bundled")
	cmd.Env = isolatedEnv(t)
	cmd.Dir = os.TempDir()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("codex debug models --bundled: %v", err)
	}
	models, err := DecodeCatalog(out)
	if err != nil || len(models) == 0 {
		t.Fatalf("decode: %d models, %v", len(models), err)
	}
	for _, m := range models {
		if m.ID == "" || m.Name == "" {
			t.Fatalf("incomplete entry %+v", m)
		}
	}
}
