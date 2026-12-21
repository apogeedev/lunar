package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	// The launch below must not depend on this one, as the check does not.
	write("sys/ps", "#!/bin/sh\nexit 2\n")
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
	l.waitRun(run.ID, "a ready run", func(st remote.RunStatus) bool { return st.State == remote.RunReady })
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

// TestReadinessKeepsEveryRow has a long model list for a controller that takes
// small frames only, then a tmux server that does not tell its environment.
func TestReadinessKeepsEveryRow(t *testing.T) {
	m := newMachine(t)
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	var models []string
	for i := range 100 {
		models = append(models, fmt.Sprintf(`{"value":"m%d","displayName":"%s"}`, i, strings.Repeat("<", 120)))
	}
	bin := filepath.Join(m.home, "sys")
	for name, text := range map[string]string{
		"models": strings.Join(models, ","),
		"tmux": "#!/bin/sh\nif [ -e '" + bin + "/broken' ]; then case \"$*\" in *show-options*|*show-environment*) echo lost server >&2; exit 1;; esac; fi\n" +
			"exec '" + tmux + "' \"$@\"\n",
		"claude": "#!/bin/sh\ncase \"$1\" in --version) echo 2.1.400;; auth) echo '{\"loggedIn\":true}';;\n" +
			"-p) read line; printf '{\"type\":\"control_response\",\"response\":{\"subtype\":\"success\",\"request_id\":\"models\",\"response\":{\"models\":[%s]}}}\\n' \"$(cat '" + bin + "/models')\";; esac\n",
	} {
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, name), []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m.env = append(m.env, "PATH="+bin+":/usr/bin:/bin")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	c, err := remote.Dial(ctx, attach1(t, m.home, m.id, "", longIdle, m.env...),
		remote.Config{Identity: m.id, Limits: remote.Limits{MaxFrame: remote.MinFrameLimit}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	r, err := remote.CheckReadiness(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Tools) != 2 || len(r.Runtimes) != 3 {
		t.Fatalf("%+v", r)
	}
	if s := r.Runtimes[0]; s.State != remote.StateReady || !s.Models.Truncated || len(s.Models.Items) == 0 || len(s.Models.Items) >= len(models) {
		t.Errorf("claude is %s with %d models, truncated %v", s.State, len(s.Models.Items), s.Models.Truncated)
	}

	if err := os.WriteFile(filepath.Join(bin, "broken"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if r, err = remote.CheckReadiness(ctx, c, "claude"); err != nil {
		t.Fatal(err)
	}
	if s := r.Runtimes[0]; s.State != remote.StateUnknown || s.Reason != remote.ReasonEnvironment || r.Tools[0].State != remote.StateReady {
		t.Errorf("claude: %+v, tools %+v", s, r.Tools)
	}
}
