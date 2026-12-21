package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
)

// TestReadinessInTheLaunchEnvironment gives the relay the bare PATH of a
// non-interactive SSH session, on a machine whose runtimes are where installers
// put them.
func TestReadinessInTheLaunchEnvironment(t *testing.T) {
	m := newMachine(t)
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, text string) {
		t.Helper()
		file := filepath.Join(m.home, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("sys/none", "")
	if err := os.Symlink(tmux, filepath.Join(m.home, "sys/tmux")); err != nil {
		t.Fatal(err)
	}
	const rc = "touch \"$HOME/sourced\"\n"
	for _, name := range []string{".profile", ".bashrc", ".zshenv", ".bash_profile"} {
		write(name, rc)
	}
	write(".local/bin/claude", "#!/bin/sh\ncase \"$1\" in --version) echo 2.1.400;; auth) echo '{\"loggedIn\":true}';; esac\n")
	write(".local/bin/opencode", "#!/bin/sh\necho 1.0.0\n")
	// Codex was installed with npm, under a Node of nvm's.
	node := ".nvm/versions/node/v22.1.0/bin/"
	write(node+"codex", "#!/usr/bin/env node\n")
	m.env = append(m.env, "PATH="+m.home+"/sys:/usr/bin:/bin")
	l := m.connect()

	if !l.Peer().Has(remote.CapabilityReadiness) {
		t.Fatal("the relay does not announce readiness")
	}
	check := func(only ...string) map[string]remote.RuntimeStatus {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		r, err := remote.CheckReadiness(ctx, l, only...)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range r.Tools {
			if tool.State != remote.StateReady {
				t.Errorf("tool %+v", tool)
			}
		}
		out := map[string]remote.RuntimeStatus{}
		for _, s := range r.Runtimes {
			out[s.ID] = s
		}
		return out
	}
	all := check()
	if s := all["claude"]; s.State != remote.StateReady || s.Path != filepath.Join(m.home, ".local/bin/claude") {
		t.Errorf("claude: %+v", s)
	}
	if s := all["opencode"]; s.State != remote.StateOutdated {
		t.Errorf("opencode: %+v", s)
	}
	if s := all["codex"]; s.Path != filepath.Join(m.home, node, "codex") {
		t.Errorf("codex: %+v", s)
	}

	// What is installed while the relay runs is found, next to a live pane too.
	run := m.reserve("card")
	if _, err := l.launch(run, argsOf(run, "hello")); err != nil {
		t.Fatal(err)
	}
	newer := ".nvm/versions/node/v24.0.0/bin/"
	write(newer+"node", "#!/bin/sh\ncase \"$2\" in --version) echo codex-cli 0.180.0;; login) echo Not logged in; exit 1;; esac\n")
	write(newer+"codex", "#!/usr/bin/env node\n")
	if got := check("codex"); len(got) != 1 || got["codex"].State != remote.StateSignedOut || got["codex"].Path != filepath.Join(m.home, newer, "codex") {
		t.Errorf("codex, installed later: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(m.home, "sourced")); err == nil {
		t.Error("a shell startup file was read")
	}
	if _, err := remote.CheckReadiness(t.Context(), l, "sh"); err == nil {
		t.Error("checked a runtime that Lunar does not have")
	}
	if _, err := l.stop(run, "stop-1"); err != nil {
		t.Fatal(err)
	}
}
