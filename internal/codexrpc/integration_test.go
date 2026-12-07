//go:build integration

package codexrpc

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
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
	out, err := boundedOutput(20*time.Second, isolatedEnv(t), path, "debug", "models", "--bundled")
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

// boundedOutput runs a one-shot CLI command in its own process group, and kills
// and reaps the group at the deadline or once the command has exited.
func boundedOutput(timeout time.Duration, env []string, path string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = env
	cmd.Dir = os.TempDir()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 500 * time.Millisecond
	out, err := cmd.Output()
	if cmd.Process != nil {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return out, err
}

// TestIntegrationBoundedOutput hangs a wrapper and its child, and expects both
// gone at the deadline.
func TestIntegrationBoundedOutput(t *testing.T) {
	pidFile := t.TempDir() + "/pid"
	start := time.Now()
	_, err := boundedOutput(time.Second, []string{"PATH=/usr/bin:/bin"}, "/bin/sh", "-c", `sleep 60 & echo $! > "$0"; wait`, pidFile)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 10*time.Second {
		t.Fatalf("after %v: %v", time.Since(start), err)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	// The orphan is reaped by init, which can lag the kill.
	for end := time.Now().Add(5 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("descendant %d survived", pid)
		}
	}
}
