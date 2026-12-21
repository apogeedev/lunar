package runs

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/tmuxtest"
)

// TestPaneEnv compares it with what a program in a new pane has, on a server that
// was started from another environment.
func TestPaneEnv(t *testing.T) {
	bin, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	dir, err := os.MkdirTemp("/tmp", "lpe")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	t.Cleanup(func() {
		if err := tmuxtest.StopSocket(socket); err != nil {
			t.Error(err)
		}
	})
	ctx := context.Background()
	t.Setenv("LUNAR_T_KEY", "old")
	t.Setenv("LUNAR_T_LINES", "one\ntwo")
	t.Setenv("CODEX_HOME", "/old/codex")
	t.Setenv("CLAUDE_CONFIG_DIR", "/old/claude")
	of := func(env []string) string {
		var out []string
		for _, v := range env {
			for _, name := range []string{"LUNAR_T_", "CODEX_HOME=", "CLAUDE_CONFIG_DIR=", "PATH=", "HOME="} {
				if strings.HasPrefix(v, name) {
					out = append(out, v)
				}
			}
		}
		slices.Sort(out)
		return strings.Join(out, "|")
	}

	env, err := PaneEnv(ctx, socket)
	if err != nil || !strings.Contains(of(env), "LUNAR_T_KEY=old") {
		t.Fatalf("without a server: %s, %v", of(env), err)
	}
	pane := func(id string) string {
		t.Helper()
		file := filepath.Join(dir, id)
		if _, err := (tmux{bin}).spawn(ctx, socket, id, dir, nil, []string{"/bin/sh", "-c", "env -0 >" + file + ".new; mv " + file + ".new " + file + "; sleep 60"}); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if b, err := os.ReadFile(file); err == nil {
				return of(strings.Split(string(b), "\x00"))
			}
		}
		t.Fatal("the pane never wrote its environment")
		return ""
	}
	if got := pane("one"); got != of(env) {
		t.Errorf("the first pane has\n%s, expected\n%s", got, of(env))
	}

	// A later relay has another environment; the server keeps its own.
	t.Setenv("LUNAR_T_KEY", "new")
	t.Setenv("CODEX_HOME", "/new/codex")
	t.Setenv("PATH", os.Getenv("PATH")+":/new/bin")
	os.Unsetenv("CLAUDE_CONFIG_DIR")
	if env, err = PaneEnv(ctx, socket); err != nil {
		t.Fatal(err)
	}
	got := of(env)
	if !strings.Contains(got, "LUNAR_T_KEY=old") || !strings.Contains(got, "CODEX_HOME=/new/codex") || strings.Contains(got, "CLAUDE_CONFIG_DIR") {
		t.Errorf("expected %s", got)
	}
	if real := pane("two"); real != got {
		t.Errorf("the second pane has\n%s, expected\n%s", real, got)
	}
}
