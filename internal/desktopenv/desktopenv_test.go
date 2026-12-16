package desktopenv

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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
	for _, name := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "XDG_DATA_HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(name, "") // restored afterwards
		os.Unsetenv(name)
	}
	return home
}

func setup(t *testing.T) {
	t.Helper()
	if ignored, err := Setup(); err != nil || ignored != 0 {
		t.Fatalf("Setup() = %d, %v", ignored, err)
	}
}

// cli is a fake agent CLI that needs an interpreter from the search path. It
// answers --version, and otherwise records which tools it got.
func cli(out string) string {
	return `#!/usr/bin/env lunar-fake-node
if [ "$1" = --version ]; then echo 99.0.0; exit; fi
if [ "$1" = db ]; then exit; fi
{ echo "$0"; echo "$LUNAR_FAKE_NODE"; command -v git; } >'` + out + `.new' && mv '` + out + `.new' '` + out + `'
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

	// Lunar restarts with an override while its tmux server lives on.
	t.Setenv("PATH", finderPath)
	t.Setenv(OverrideVar, custom)
	setup(t)
	if path := detected()["codex"]; path != filepath.Join(custom, "codex") {
		t.Errorf("codex = %q with an override", path)
	}
	tools, server := launched("codex", "again")
	if want := []string{filepath.Join(custom, "codex"), "custom", filepath.Join(custom, "git")}; !slices.Equal(tools, want) {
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
