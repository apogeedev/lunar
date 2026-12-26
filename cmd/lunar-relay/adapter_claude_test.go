//go:build !fixture

package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/claude"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

func TestProductionClaudeAdapter(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	root := t.TempDir()
	session := func(profile string) string {
		t.Helper()
		a, ok := runtimeAdapters(filepath.Join(root, profile, "runs"))["claude"].(*claude.Adapter)
		if !ok {
			t.Fatal("the ordinary relay does not register the Claude Code adapter")
		}
		seen, err := a.Observe(t.Context(), runs.Run{ID: "same-run"}, "", "")
		if err != nil || seen.RuntimeSession == "" {
			t.Fatalf("session for %s: %q, %v", profile, seen.RuntimeSession, err)
		}
		return seen.RuntimeSession
	}
	first := session("first")
	if first == session("second") || first != session("first") {
		t.Fatal("Claude sessions must be distinct across relays and stable across restarts")
	}
	out, err := exec.Command("go", "list", "-deps", ".").CombinedOutput()
	if err != nil || strings.Contains(string(out), "/relayfixture") {
		t.Fatalf("ordinary relay dependencies: %v, %s", err, out)
	}
}

func TestClaudeRelayConversation(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	m := newMachine(t)
	fixture, err := filepath.Abs("../../qa/smoke/fake-tui.mjs")
	if err != nil {
		t.Fatal(err)
	}
	bin, config := filepath.Join(m.home, "bin"), filepath.Join(m.home, "remote-config")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	script := "#!/bin/sh\nexec " + quote(node) + " " + quote(fixture) + " claude " + quote(m.home) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	m.env = []string{"LUNAR_RELAY_TEST_AGENTS=0", "LUNAR_TEST_CLAUDE_RELAY=1", "CLAUDE_CONFIG_DIR=" + config,
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}
	archiveRoot := t.TempDir()
	local, err := runs.Open(t.Context(), archiveRoot, runs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { local.Close() })
	m.local = local
	reserve := func(card, mode, model string) runs.Run {
		t.Helper()
		run, err := m.local.ReserveRemote(t.Context(), runs.Spec{CardID: card, Runtime: "claude", Mode: mode, Model: model, Effort: "high"},
			runs.RemoteTarget{Installation: m.id.Installation, Machine: m.id.Machine, Identity: "lab", Target: "t1", Label: "lab", Cwd: m.work}, "launch", nil)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	c := m.connect()
	ready, err := remote.CheckReadiness(t.Context(), c, "claude")
	if err != nil || len(ready.Runtimes) != 1 || !ready.Runtimes[0].Served || ready.Runtimes[0].State != remote.StateReady ||
		ready.Runtimes[0].Path != filepath.Join(bin, "claude") || !c.Peer().Has(remote.CapabilityRuns) {
		t.Fatalf("Claude readiness = %+v, %v", ready, err)
	}
	run := reserve("card", "auto", "fixture-model")
	ref := run.Remote.Ref(run.ID)
	reply, err := c.launch(run, argsOf(run, "scen:stream"))
	st := decode(t, reply, err)
	if _, err := m.local.ObserveRemote(t.Context(), run.ID, c.Peer().Instance, st); err != nil {
		t.Fatal(err)
	}
	c.sync(run)
	waitEvent := func(runID, kind string, pieces ...string) {
		t.Helper()
		waitFor(t, kind+" "+strings.Join(pieces, " "), 20*time.Second, func() bool {
			events, err := m.local.Events(t.Context(), runID, runs.Page{Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			return slices.ContainsFunc(events, func(ev runs.Event) bool {
				return ev.Kind == kind && !slices.ContainsFunc(pieces, func(s string) bool { return !strings.Contains(string(ev.Payload), s) })
			})
		})
	}
	perform := func(op, operation string, args any) {
		t.Helper()
		if reply, err := c.call(op, operation, &ref, args); err != nil || reply.Pending {
			t.Fatalf("%s: %+v, %v", op, reply, err)
		}
	}
	trust := c.waitRun(run.ID, "folder trust", func(st remote.RunStatus) bool { return st.Prompts.Trust.ID != "" })
	if trust.Prompts.Trust.Dir != m.work || trust.Kickoff != string(runs.Queued) {
		t.Fatalf("before trust: %+v", trust)
	}
	offer := filepath.Join(m.home, "fullscreen-offer")
	if err := os.WriteFile(offer, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	perform(remote.OpTrust, "trust", remote.TrustArgs{Request: trust.Prompts.Trust.ID, Decision: remote.DecisionTrust})
	blocked := c.waitRun(run.ID, "fullscreen renderer offer", func(st remote.RunStatus) bool { return st.Prompts.Blocked != "" })
	if blocked.State != string(runs.Starting) || blocked.Kickoff != string(runs.Queued) ||
		blocked.AcceptsInput || blocked.Prompts.Request != "" || blocked.Prompts.Slow {
		t.Fatalf("fullscreen offer: %+v", blocked)
	}
	tmux := func(args ...string) string {
		t.Helper()
		data, err := exec.Command("tmux", append([]string{"-S", m.l.TmuxSocket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %s, %v", args, data, err)
		}
		return strings.TrimSpace(string(data))
	}
	pane := tmux("list-panes", "-a", "-F", "#{pane_id}")
	attach := (runs.Run{Socket: m.l.TmuxSocket, Pane: runs.Pane{PaneID: pane}}).Attach()
	for _, want := range []string{"fullscreen renderer", "has not sent the kickoff yet", attach, `"Not now"`} {
		if !strings.Contains(blocked.Prompts.Blocked, want) {
			t.Errorf("blocked message %q lacks %q", blocked.Prompts.Blocked, want)
		}
	}
	control := launch.New(m.local, nil, launch.Options{})
	controllerView := func(st remote.RunStatus) launch.View {
		t.Helper()
		if _, err := m.local.ObserveRemote(t.Context(), run.ID, c.Peer().Instance, st); err != nil {
			t.Fatal(err)
		}
		v, err := control.View(t.Context(), run.ID)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := controllerView(blocked); v.Blocked != "On lab: "+blocked.Prompts.Blocked || v.Slow {
		t.Fatalf("controller fullscreen offer: %+v", v)
	}
	offerLog := offer + ".log"
	if data, err := os.ReadFile(offerLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("input before dismissing offer: %s, %v", data, err)
	}
	if err := os.Remove(offer); err != nil {
		t.Fatal(err)
	}
	tmux("send-keys", "-t", pane, "Down", "Enter")
	dismissed := c.waitRun(run.ID, "fullscreen offer cleared", func(st remote.RunStatus) bool {
		return st.Prompts.Blocked == "" && st.Kickoff == string(runs.Delivered)
	})
	if v := controllerView(dismissed); v.Blocked != "" || v.Slow || v.Run.State != runs.Ready {
		t.Fatalf("controller after fullscreen offer: %+v", v)
	}
	waitEvent(run.ID, "message", "First streamed message")
	launchData, err := os.ReadFile(filepath.Join(m.home, trust.RuntimeSession+".launch"))
	var command struct {
		Args           []string
		Cwd, Bdd, Path string
	}
	if err != nil || json.Unmarshal(launchData, &command) != nil {
		t.Fatalf("fixture command: %s, %v", launchData, err)
	}
	argv := strings.Join(command.Args, "\x00")
	for _, want := range []string{"--permission-mode\x00acceptEdits", "--model\x00fixture-model", "--effort\x00high", "--append-system-prompt\x00You were started from Lunar."} {
		if !strings.Contains(argv, want) {
			t.Errorf("fixture command lacks %q: %+v", want, command)
		}
	}
	if command.Cwd != m.work || !strings.HasPrefix(command.Bdd, m.l.Bdd+string(os.PathSeparator)) ||
		strings.Split(command.Path, string(os.PathListSeparator))[0] != filepath.Dir(command.Bdd) {
		t.Fatalf("fixture working directory or bdd environment: %+v", command)
	}
	stateDir := filepath.Join(m.l.Runs, "claude", run.ID)
	for _, dir := range []string{stateDir, filepath.Join(stateDir, "hooks")} {
		if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("private state directory %s: %v, %v", dir, info, err)
		}
	}

	first := c
	first.cut()
	transcript := filepath.Join(config, "projects", "fake", trust.RuntimeSession+".jsonl")
	if err := os.WriteFile(filepath.Join(m.home, "continue"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "Claude writing while detached", 20*time.Second, func() bool {
		data, err := os.ReadFile(transcript)
		return err == nil && strings.Contains(string(data), "Second streamed message")
	})
	c = m.connect()
	if first.Peer().Instance != c.Peer().Instance {
		t.Fatal("disconnect replaced the relay")
	}
	c.sync(run)
	waitEvent(run.ID, "message", "Second streamed message")
	waitEvent(run.ID, "tool_call", "Edit", "fixture.txt", "old line", "new line")
	waitEvent(run.ID, "tool_result", "toolu_1")

	respond := func(operation string, answer launch.Answer, outcome string) remote.RunStatus {
		t.Helper()
		st := c.waitRun(run.ID, operation+" request", func(st remote.RunStatus) bool { return st.Prompts.Request != "" })
		raw, err := json.Marshal(answer)
		if err != nil {
			t.Fatal(err)
		}
		perform(remote.OpRespond, operation, remote.RespondArgs{Request: st.Prompts.Request, Answer: raw})
		waitEvent(run.ID, "resolved", st.Prompts.Request, outcome)
		return c.waitRun(run.ID, "composer", func(st remote.RunStatus) bool { return st.AcceptsInput })
	}
	respond("permission", launch.Answer{Outcome: "Yes"}, "allowed")
	waitEvent(run.ID, "tool_result", "toolu_2", `"error":false`)
	perform(remote.OpInput, "question-input", remote.InputArgs{Text: "scen:question"})
	respond("question", launch.Answer{Answers: []launch.Reply{{Selected: []string{"Beta"}}}}, "Beta")
	perform(remote.OpInput, "plan-input", remote.InputArgs{Text: "scen:plan"})
	idle := respond("plan", launch.Answer{Outcome: "approved"}, "approved")
	perform(remote.OpInput, "interrupt-input", remote.InputArgs{Text: "scen:interrupt"})
	waitEvent(run.ID, "message", "scen:interrupt")
	// Claude writes the prompt to the transcript before UserPromptSubmit reports working.
	after := int64(idle.LastSeq)
	waitFor(t, "interrupt turn working", 20*time.Second, func() bool {
		events, err := m.local.Events(t.Context(), run.ID, runs.Page{After: &after})
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(events, func(ev runs.Event) bool {
			return ev.Kind == runs.EventStatus && string(ev.Payload) == `{"state":"working"}`
		})
	})
	turn, err := m.local.RemoteTurn(t.Context(), run.ID)
	if err != nil || turn == "" {
		t.Fatalf("interruption turn: %q, %v", turn, err)
	}
	perform(remote.OpInterrupt, "interrupt", remote.InterruptArgs{Turn: turn})
	waitEvent(run.ID, "notice", "Interrupted")

	perform(remote.OpStop, "stop", nil)
	ended := c.waitRun(run.ID, "sealed history", isEnded)
	data, err := os.ReadFile(offerLog)
	wantInput := "{\"key\":\"Down\"}\n{\"key\":\"Enter\"}\n{\"paste\":\"scen:stream\"}\n{\"key\":\"Enter\"}\n"
	if err != nil || string(data) != wantInput {
		t.Fatalf("fullscreen choice and kickoff log: %s, %v", data, err)
	}
	if ended.EndReason != string(runs.Stopped) || ended.Kickoff != string(runs.Delivered) || ended.RuntimeSession != trust.RuntimeSession {
		t.Fatalf("ended run: %+v", ended)
	}
	if _, err := os.Stat(stateDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("run state survived End: %v", err)
	}
	if _, err := os.Stat(transcript); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "all events synchronized", 20*time.Second, func() bool {
		events, err := m.local.Events(t.Context(), run.ID, runs.Page{Limit: 100})
		return err == nil && uint64(len(events)) == ended.LastSeq
	})
	c.fork(run, ended)
	c.cut()
	archive, err := runs.Open(t.Context(), archiveRoot, runs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	events, err := archive.Events(t.Context(), run.ID, runs.Page{Limit: 100})
	if err != nil || uint64(len(events)) != ended.LastSeq {
		t.Fatalf("offline history: %d events, %v; want %d", len(events), err, ended.LastSeq)
	}
	for _, message := range []string{"scen:stream", "First streamed message", "Second streamed message", "scen:question", "scen:plan", "scen:interrupt"} {
		count := 0
		for _, ev := range events {
			if ev.Kind == "message" && strings.Contains(string(ev.Payload), message) {
				count++
			}
		}
		if count != 1 {
			t.Errorf("%q appears %d times in history", message, count)
		}
	}

	c = m.connect()
	failed := reserve("failed", "yolo", "fixture-fail")
	reply, err = c.launch(failed, argsOf(failed, "never sent"))
	var refusal *remote.Error
	if err != nil && (!errors.As(err, &refusal) || refusal.Code != remote.CodeLaunchFailed) {
		t.Fatalf("failed launch: %+v, %v", reply, err)
	}
	c.sync(failed)
	failure := c.waitRun(failed.ID, "startup failure", isEnded)
	if failure.Kickoff == string(runs.Delivered) {
		t.Fatalf("the failed startup received its kickoff: %+v", failure)
	}
	waitEvent(failed.ID, "notice", "fixture startup failed before the composer")
	if _, err := os.Stat(filepath.Join(m.l.Runs, "claude", failed.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed run state survived cleanup: %v", err)
	}
	launches, err := filepath.Glob(filepath.Join(m.home, "*.launch"))
	if err != nil || len(launches) != 3 {
		t.Fatalf("fixture launches: %v, %v", launches, err)
	}
	for _, path := range launches {
		data, err := os.ReadFile(path)
		var settings struct {
			TUI   string
			Hooks []string
		}
		if err != nil || json.Unmarshal(data, &settings) != nil || settings.TUI != "default" || len(settings.Hooks) == 0 {
			t.Fatalf("Claude launch settings: %s, %v", data, err)
		}
		if filepath.Base(path) == ended.RuntimeSession+".launch" {
			continue
		}
		if strings.Contains(string(data), "--fork-session") {
			if !strings.Contains(string(data), `"--resume","`+ended.RuntimeSession+`"`) {
				t.Fatalf("Claude fork command: %s", data)
			}
			continue
		}
		if !strings.Contains(string(data), "--dangerously-skip-permissions") || strings.Contains(string(data), "--permission-mode") {
			t.Fatalf("YOLO fixture command: %s, %v", data, err)
		}
		var command struct{ SkipDangerousModePermissionPrompt bool }
		if err := json.Unmarshal(data, &command); err != nil || !command.SkipDangerousModePermissionPrompt {
			t.Fatalf("YOLO fixture settings: %s, %v", data, err)
		}
	}
}
