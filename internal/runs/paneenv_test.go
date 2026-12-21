package runs

import (
	"context"
	"errors"
	"fmt"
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
	for name, v := range map[string]string{
		"LINES":      "one\ntwo\n",
		"ASSIGNMENT": "one\nLUNAR_T_OTHER=two",
		"DASH":       "one\n-LUNAR_T_GONE\n-r",
		"QUOTED":     "a\"b\\c$d`e`'f'\\",
		"SHELL":      "x\"; export LUNAR_T_SHELL;\nunset LUNAR_T_KEY;\nLUNAR_T_MORE=\"y",
		"BYTES":      "é\t\a\b\v\f\r\x01\x1b[1m\x7f\xff7",
		"DOLLARS":    "$a \\$a \\\\${b} $_ $1 $ \\033 \\r $",
		"EMPTY":      "",
	} {
		t.Setenv("LUNAR_T_"+name, v)
	}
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
		return fmt.Sprintf("%q", out)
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

func TestParseEnv(t *testing.T) {
	got, err := parseEnv("A=\"1\\\"\nB=2\"; export A;\nunset GONE;\nBASH_FUNC_f%%=\"() { :; }\"; export BASH_FUNC_f%%;\n")
	if want := []string{"A=1\"\nB=2", "BASH_FUNC_f%%=() { :; }"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("%q, %v, want %q", got, err, want)
	}
	// As tmux 3.4 has it.
	got, err = parseEnv(`A="\033[1m\r\3777 \\\\033 \\$b \\\\\\$b \$1"; export A;` + "\n")
	if want := []string{"A=\x1b[1m\r\xff7 \\\\033 $b \\\\$b $1"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("%q, %v, want %q", got, err, want)
	}
	for _, out := range []string{"A=1\n", "A=\"1", "A=\"1\\", "A=\"1\"; export B;\n", "A=\"$b\"; export A;\n", "A=\"\\q\"; export A;\n", "secret\n"} {
		if env, err := parseEnv(out); !errors.Is(err, ErrUncertain) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: %q, %v", out, env, err)
		}
	}
}

// TestPaneEnvUnreadable has a tmux that cannot say what its server has.
func TestPaneEnvUnreadable(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte("#!/bin/sh\necho lost server >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if env, err := PaneEnv(t.Context(), filepath.Join(dir, "s")); !errors.Is(err, ErrUncertain) || env != nil {
		t.Errorf("%d variables, %v", len(env), err)
	}
}
