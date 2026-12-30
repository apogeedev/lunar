package desktopenv

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/claude"
	"github.com/apogeedev/lunar/internal/codex"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/opencode"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/runtimes"
	"github.com/apogeedev/lunar/internal/tmuxtest"
)

const finderPath = "/usr/bin:/bin:/usr/sbin:/sbin"

func TestSearchPath(t *testing.T) {
	const install = "/h/.local/bin:/h/.opencode/bin:/h/.bun/bin:/opt/homebrew/bin:/usr/local/bin"
	for _, tc := range []struct {
		name, override, inherited, home, want string
		ignored                               int
	}{
		{"finder", "", finderPath, "/h", install + ":" + finderPath, 0},
		{"nothing inherited", "", "", "/h", install + ":" + finderPath, 0},
		{"no home", "", finderPath, "", "/opt/homebrew/bin:/usr/local/bin:" + finderPath, 0},
		{"relative home", "", finderPath, "h", "/opt/homebrew/bin:/usr/local/bin:" + finderPath, 0},
		{"inherited order is kept", "", "/usr/local/bin:/a:/bin:/b:/h/.local/bin:/usr/bin", "/h",
			"/usr/local/bin:/a:/h/.opencode/bin:/h/.bun/bin:/opt/homebrew/bin:/bin:/b:/h/.local/bin:/usr/bin:/usr/sbin:/sbin", 0},
		{"no system directory inherited", "", "/a", "/h", "/a:" + install + ":" + finderPath, 0},
		{"override comes first", "/v 1/bin:/usr/local/bin", finderPath, "/h",
			"/v 1/bin:/usr/local/bin:/h/.local/bin:/h/.opencode/bin:/h/.bun/bin:/opt/homebrew/bin:" + finderPath, 0},
		{"override is checked", ":rel:/v/:~/x:.:/v", finderPath, "/h", "/v:" + install + ":" + finderPath, 4},
		{"inherited is checked", "", ":.:rel:/a//b/:/a/b:" + finderPath + ":", "/h", "/a/b:" + install + ":" + finderPath, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ignored := SearchPath(tc.override, tc.inherited, tc.home)
			if got != tc.want || ignored != tc.ignored {
				t.Errorf("got  %s (%d ignored)\nwant %s (%d)", got, ignored, tc.want, tc.ignored)
			}
			if again, _ := SearchPath(tc.override, got, tc.home); again != got {
				t.Errorf("a second pass changed it to %s", again)
			}
		})
	}
}

// script writes an executable script.
func script(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
}

// machine is a disposable home, opened from Finder, on which nothing installed
// for real is found.
func machine(t *testing.T) (home string) {
	t.Helper()
	shared := sharedDirs
	t.Cleanup(func() { sharedDirs = shared })
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sharedDirs = []string{filepath.Join(base, "home brew", "bin")}
	home = filepath.Join(base, "a home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", finderPath)
	t.Setenv(OverrideVar, "")
	t.Setenv("TERM", "dumb")
	t.Setenv("SHELL", "/bin/sh")
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "XDG_DATA_HOME", "XDG_CONFIG_HOME", "ZDOTDIR", "LUNAR_RESOLVING_ENVIRONMENT", "LUNAR_TEST_SHELL_ONLY"} {
		t.Setenv(name, "") // restored afterwards
		os.Unsetenv(name)
	}
	return home
}

func setup(t *testing.T) {
	t.Helper()
	if ignored, warning, err := Setup(); err != nil || ignored != 0 || warning != "" {
		t.Fatalf("Setup() = %d, %q, %v", ignored, warning, err)
	}
}

func TestLoginShellStartupFiles(t *testing.T) {
	fish, _ := exec.LookPath("fish")
	for _, tc := range []struct {
		name, shell, file, startup string
	}{
		{"zsh interactive", "", ".zshrc", `export PATH="$HOME/tool versions/bin:$PATH"`},
		{"zsh login", "/bin/zsh", ".zprofile", `export PATH="$HOME/tool versions/bin:$PATH"`},
		{"bash login", "/bin/bash", ".bash_profile", `export PATH="$HOME/tool versions/bin:$PATH"`},
		{"fish", fish, ".config/fish/config.fish", `set -gx PATH "$HOME/tool versions/bin" $PATH`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "fish" && fish == "" {
				t.Skip("fish is not installed")
			}
			requireShell(t, tc.shell)
			home := machine(t)
			t.Setenv("SHELL", tc.shell)
			t.Setenv("TERM", "")
			if tc.shell == "" {
				os.Unsetenv("SHELL")
			}
			script(t, filepath.Join(home, tc.file), tc.startup+"\n")
			tool := filepath.Join(home, "tool versions", "bin", "lunar-shell-tool")
			script(t, tool, "#!/bin/sh\n")
			setup(t)
			if got, err := exec.LookPath(filepath.Base(tool)); got != tool || err != nil {
				t.Fatalf("LookPath() = %q, %v, want %q", got, err, tool)
			}
		})
	}
}

func requireShell(t *testing.T, shell string) {
	t.Helper()
	if shell == "" {
		shell = "/bin/zsh"
	}
	if _, err := exec.LookPath(shell); err != nil {
		t.Skipf("%s is not installed", shell)
	}
}

func TestLoginShellPathOrder(t *testing.T) {
	home := machine(t)
	shell := filepath.Join(home, "zsh")
	script(t, shell, `#!/bin/sh
export PATH=relative:/shell-one::/shell-two:/shared
exec /bin/sh -c "$4"
`)
	t.Setenv("SHELL", shell)
	t.Setenv("TERM", "")
	t.Setenv("PATH", "/inherited:/shared:"+finderPath)
	t.Setenv(OverrideVar, "/override:/shell-one")
	setup(t)
	want := strings.Join([]string{"/override", "/shell-one", "/shell-two", "/shared", "/inherited",
		filepath.Join(home, ".local/bin"), filepath.Join(home, ".opencode/bin"), filepath.Join(home, ".bun/bin"), sharedDirs[0], finderPath}, ":")
	if got := os.Getenv("PATH"); got != want {
		t.Fatalf("PATH = %q, want %q", got, want)
	}
	if again, _ := SearchPath(os.Getenv(OverrideVar), want, home); again != want {
		t.Errorf("a second pass changed PATH to %q", again)
	}
}

func TestLoginShellNoisyStartup(t *testing.T) {
	requireShell(t, "/bin/zsh")
	home := machine(t)
	t.Setenv("SHELL", "/bin/zsh")
	os.Unsetenv("TERM")
	pidFile := filepath.Join(home, "background.pid")
	t.Cleanup(func() {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	script(t, filepath.Join(home, ".zshrc"), `
/usr/bin/printf 'startup message without a line break'
/usr/bin/printf 'private startup diagnostic\n' >&2
if read -r answer; then exit 1; fi
/bin/sleep 30 &
echo $! > "$HOME/background.pid"
if [ "$PWD" = "$HOME" ] && [ "$TERM" = dumb ] && [ "$LUNAR_RESOLVING_ENVIRONMENT" = 1 ]; then
  export PATH="$HOME/tool versions/bin:$PATH"
fi
export LUNAR_TEST_SHELL_ONLY=private
`)
	setup(t)
	if got := filepath.SplitList(os.Getenv("PATH"))[0]; got != filepath.Join(home, "tool versions/bin") {
		t.Errorf("unexpected first PATH entry %q", got)
	}
	for _, name := range []string{"TERM", "LUNAR_RESOLVING_ENVIRONMENT", "LUNAR_TEST_SHELL_ONLY"} {
		if _, exists := os.LookupEnv(name); exists {
			t.Errorf("%s leaked from the lookup into Lunar", name)
		}
	}
}

func TestLoginShellFallback(t *testing.T) {
	for _, tc := range []struct {
		name, shell, startup, term, warning string
	}{
		{"terminal", "zsh", `echo ran > invoked; exit 1`, "xterm", ""},
		{"unsupported", "sh", `echo ran > invoked; exit 1`, "", "unsupported login shell"},
		{"relative", "", "", "", "unsupported login shell"},
		{"missing", "zsh", "", "", "could not start login shell"},
		{"early exit", "zsh", `echo private-output; exit 0`, "", "login shell did not return a complete PATH"},
		{"output limit", "zsh", `exec /usr/bin/yes private-output`, "", "login shell did not return a complete PATH"},
		{"hang", "zsh", `echo $$ > invoked; exec /bin/sleep 30`, "", "login shell timed out"},
		{"hang after markers", "zsh", `echo $$ > invoked; /bin/sh -c "$4"; exec /bin/sleep 30`, "", "login shell timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := machine(t)
			shell := "zsh"
			if tc.shell != "" {
				shell = filepath.Join(home, tc.shell)
			}
			if tc.startup != "" {
				script(t, shell, "#!/bin/sh\n"+tc.startup+"\n")
			}
			t.Setenv("SHELL", shell)
			t.Setenv("TERM", tc.term)
			timesOut := tc.warning == "login shell timed out"
			if timesOut {
				limit := shellTimeout
				t.Cleanup(func() { shellTimeout = limit })
				shellTimeout = 500 * time.Millisecond
			}
			want, _ := SearchPath("", finderPath, home)
			if ignored, warning, err := Setup(); ignored != 0 || warning != tc.warning || err != nil {
				t.Fatalf("Setup() = %d, %q, %v, want warning %q", ignored, warning, err, tc.warning)
			}
			if got := os.Getenv("PATH"); got != want {
				t.Errorf("PATH = %q, want fallback %q", got, want)
			}
			data, err := os.ReadFile(filepath.Join(home, "invoked"))
			if !timesOut {
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("unexpected invocation marker: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil || pid <= 0 {
				t.Fatalf("invalid shell PID %q", data)
			}
			if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
				t.Errorf("shell still exists after timeout: %v", err)
			}
		})
	}
}

// cli is a fake agent CLI that needs an interpreter from the search path. It
// answers --version, and otherwise records which tools it got.
func cli(out string) string {
	return `#!/usr/bin/env lunar-fake-node
if [ "$1" = --version ]; then echo 99.0.0; exit; fi
{ echo "$0"; echo "$LUNAR_FAKE_NODE"; command -v git; command -v lunar-shell-only || :; } >'` + out + `.new' && mv '` + out + `.new' '` + out + `'
`
}

func node(name string) string {
	return "#!/bin/sh\nLUNAR_FAKE_NODE=" + name + "\nexport LUNAR_FAKE_NODE\nexec /bin/sh \"$@\"\n"
}

func TestToolsResolveFromFinder(t *testing.T) {
	realTmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux is not installed")
	}
	home := machine(t)
	t.Setenv("OPENCODE_DB", ":memory:")
	local, brew := filepath.Join(home, ".local", "bin"), sharedDirs[0]
	custom := filepath.Join(home, "node versions", "bin")
	out := filepath.Join(home, "out")

	script(t, filepath.Join(brew, "lunar-fake-node"), node("brew"))
	script(t, filepath.Join(brew, "git"), "#!/bin/sh\n")
	script(t, filepath.Join(brew, "tmux"), "#!/bin/sh\nexec '"+realTmux+"' \"$@\"\n")
	script(t, filepath.Join(brew, "codex"), cli(out))
	script(t, filepath.Join(local, "claude"), cli(out))
	script(t, filepath.Join(home, ".opencode", "bin", "opencode"), cli(out))
	script(t, filepath.Join(custom, "lunar-fake-node"), node("custom"))
	script(t, filepath.Join(custom, "git"), "#!/bin/sh\n")
	script(t, filepath.Join(custom, "codex"), cli(out))
	script(t, filepath.Join(custom, "lunar-shell-only"), "#!/bin/sh\n")

	detected := func() map[string]string {
		paths := map[string]string{}
		for _, row := range runtimes.Detect(t.Context(), runtimes.Options{SkipAuth: true}).Runtimes {
			if row.Install.State == runtimes.Installed {
				// Only its interpreter makes it tell a version.
				if row.Version.Value != "99.0.0" {
					t.Errorf("%s did not run: %+v", row.ID, row.Version)
				}
				paths[row.ID] = row.Install.Path
			}
		}
		return paths
	}
	if got := detected(); len(got) != 0 {
		t.Fatalf("found without a search path: %v", got)
	}
	setup(t)
	got := detected()
	for id, want := range map[string]string{
		"claude":   filepath.Join(local, "claude"),
		"codex":    filepath.Join(brew, "codex"),
		"opencode": filepath.Join(home, ".opencode", "bin", "opencode"),
	} {
		if got[id] != want {
			t.Errorf("%s = %q, want %q", id, got[id], want)
		}
	}

	root, sockets := t.TempDir(), tmuxtest.Dir(t, "lunar-it-")
	adapters := map[string]launch.Adapter{
		"claude":   claude.New(claude.Options{Dir: filepath.Join(root, "claude")}),
		"codex":    codex.New(codex.Options{Dir: filepath.Join(root, "codex")}),
		"opencode": opencode.NewAdapter(filepath.Join(root, "opencode")),
	}
	// launched starts a run as a newly started Lunar would, and returns what its
	// process found and the tmux server it ran on.
	launched := func(runtime, card string) (tools []string, server int) {
		t.Helper()
		os.Remove(out)
		m, err := runs.Open(t.Context(), root, runs.Options{SocketDir: sockets})
		if err != nil {
			t.Fatal(err)
		}
		defer m.Close()
		spec := runs.Spec{CardID: card, Cwd: home, Runtime: runtime, Mode: "auto"}
		run, err := m.Start(t.Context(), spec, "", func(run runs.Run) (runs.Command, error) {
			return adapters[runtime].Command(t.Context(), launch.Start{Run: run, Mode: runs.StartFresh})
		})
		if err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if b, err := os.ReadFile(out); err == nil {
				return strings.Split(strings.TrimSpace(string(b)), "\n"), run.Pane.ServerPID
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s did not run in its pane", runtime)
			}
		}
	}
	// A session that stays keeps the server for the restart below.
	m, err := runs.Open(t.Context(), root, runs.Options{SocketDir: sockets})
	if err != nil {
		t.Fatal(err)
	}
	stays, err := m.Start(t.Context(), runs.Spec{CardID: "stays", Cwd: home, Runtime: "codex", Mode: "auto"}, "",
		func(runs.Run) (runs.Command, error) { return runs.Command{Argv: []string{"/bin/sleep", "60"}}, nil })
	m.Close()
	if err != nil {
		t.Fatal(err)
	}
	for id := range adapters {
		want := []string{got[id], "brew", filepath.Join(brew, "git")}
		if tools, _ := launched(id, id); !slices.Equal(tools, want) {
			t.Errorf("%s ran with %q, want %q", id, tools, want)
		}
	}

	// Lunar restarts with a shell PATH while its tmux server lives on.
	requireShell(t, "/bin/zsh")
	t.Setenv("PATH", finderPath)
	t.Setenv("SHELL", "/bin/zsh")
	os.Unsetenv("TERM")
	script(t, filepath.Join(home, ".zshrc"), `export PATH="$HOME/node versions/bin:$PATH"`+"\n")
	setup(t)
	if path, err := exec.LookPath("lunar-shell-only"); err != nil || path != filepath.Join(custom, "lunar-shell-only") {
		t.Errorf("lunar-shell-only = %q, %v with a login shell PATH", path, err)
	}
	if path := detected()["codex"]; path != filepath.Join(custom, "codex") {
		t.Errorf("codex = %q with a login shell PATH", path)
	}
	tools, server := launched("codex", "again")
	if want := []string{filepath.Join(custom, "codex"), "custom", filepath.Join(custom, "git"), filepath.Join(custom, "lunar-shell-only")}; !slices.Equal(tools, want) {
		t.Errorf("after a restart codex ran with %q, want %q", tools, want)
	}
	if server != stays.Pane.ServerPID {
		t.Error("the tmux server was not reused")
	}
}

func TestMissingToolsAreReported(t *testing.T) {
	if path, err := exec.LookPath("/usr/bin/tmux"); err == nil {
		t.Skip(path + " is a system tool here")
	}
	home := machine(t)
	setup(t)
	for _, row := range runtimes.Detect(t.Context(), runtimes.Options{SkipAuth: true}).Runtimes {
		if row.Install.State != runtimes.NotInstalled {
			t.Errorf("%s = %+v", row.ID, row.Install)
		}
	}
	_, err := codex.New(codex.Options{}).Command(t.Context(), launch.Start{})
	if !errors.Is(err, runs.ErrNoRuntime) {
		t.Errorf("codex command: %v", err)
	}
	m, err := runs.Open(t.Context(), t.TempDir(), runs.Options{SocketDir: tmuxtest.Dir(t, "lunar-it-")})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	_, err = m.Start(context.Background(), runs.Spec{CardID: "c", Cwd: home, Runtime: "codex", Mode: "auto"}, "",
		func(runs.Run) (runs.Command, error) { return runs.Command{}, errors.New("built without tmux") })
	if !errors.Is(err, runs.ErrNoTmux) {
		t.Errorf("start: %v", err)
	}
}
