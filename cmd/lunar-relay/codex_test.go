//go:build !fixture

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

func TestCodexConversationThroughRelay(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is needed for the offline Codex TUI fixture")
	}
	fixture, err := filepath.Abs("../../qa/smoke/fake-tui.mjs")
	if err != nil {
		t.Fatal(err)
	}
	m := newMachine(t)
	bin := filepath.Join(m.home, ".local", "bin")
	home := filepath.Join(m.home, "custom Codex")
	for _, dir := range []string{bin, home} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Only the disposable CLI can be found. It records its argv and has no
	// external accounts or provider connections.
	script := fmt.Sprintf("#!/bin/sh\nexec %s %s codex %s \"$@\"\n", shellWord(node), shellWord(fixture), shellWord(m.work))
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(mustLookPath(t, "tmux"), filepath.Join(bin, "tmux")); err != nil {
		t.Fatal(err)
	}
	claudeConfig := filepath.Join(m.home, "claude-config")
	script = fmt.Sprintf("#!/bin/sh\nexec %s %s claude %s \"$@\"\n", shellWord(node), shellWord(fixture), shellWord(m.work))
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	m.env = []string{"LUNAR_RELAY_TEST_AGENTS=0", "LUNAR_TEST_CODEX_RELAY=1", "LUNAR_TEST_CLAUDE_RELAY=1",
		"CLAUDE_CONFIG_DIR=" + claudeConfig, "NO_COLOR=1",
		"CODEX_HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin"}

	ctx := t.Context()
	localRoot := filepath.Join(m.home, "local-history")
	m.local, err = runs.Open(ctx, localRoot, runs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.local.Close() })
	reserve := func(card, model, mode string) runs.Run {
		t.Helper()
		run, err := m.local.ReserveRemote(ctx, runs.Spec{CardID: card, Runtime: "codex", Model: model, Effort: "high", Mode: mode},
			runs.RemoteTarget{Installation: m.id.Installation, Machine: m.id.Machine, Identity: "lab", Target: "t1", Cwd: m.work}, "k", nil)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	first := m.connect()
	if !first.Peer().Has(remote.CapabilityRuns) || !first.Peer().Has(remote.CapabilityInteraction) {
		t.Fatal("production relay did not advertise conversations and interactions")
	}
	catalog, err := remote.CheckReadiness(ctx, first, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Runtimes) != 1 {
		t.Fatalf("catalog: %+v", catalog)
	}
	codex := catalog.Runtimes[0]
	if !codex.Served || codex.State != remote.StateReady || codex.Path != filepath.Join(bin, "codex") ||
		codex.Models.State != remote.ModelsReady || len(codex.Models.Items) != 1 ||
		codex.Models.Items[0].ID != "fixture-model" || !slices.Equal(codex.Models.Items[0].Efforts, []string{"high"}) {
		t.Fatalf("Codex catalog: %+v", codex)
	}

	run := reserve("actual-board-card", "fixture-model", "auto")
	args := argsOf(run, "scen:relayturn")
	args.System = launch.RemoteKickoff(board.CardDetail{Card: board.Card{ID: run.CardID}})
	reply, err := first.launch(run, args)
	decode(t, reply, err)

	ref := run.Remote.Ref(run.ID)
	decide := func(l *link, op, key string, args any) {
		t.Helper()
		reply, err := l.call(op, key, &ref, args)
		decode(t, reply, err)
	}
	trust := first.waitRun(run.ID, "folder trust", func(st remote.RunStatus) bool { return st.Prompts.Trust.ID != "" })
	if trust.Prompts.Trust.Dir != m.work || trust.RuntimeSession != "" {
		t.Fatalf("trust status: %+v", trust)
	}
	decide(first, remote.OpTrust, "codex-trust", remote.TrustArgs{Request: trust.Prompts.Trust.ID, Decision: remote.DecisionTrust})
	first.sync(run)
	m.waitTranscript(run.ID, []string{"working", "user " + args.Prompt, "assistant Codex started its reply."})
	active := first.waitRun(run.ID, "confirmed kickoff and session", func(st remote.RunStatus) bool {
		return st.Kickoff == string(runs.Delivered) && st.RuntimeSession != ""
	})
	checkCodexLaunch(t, m, home, 1, "--sandbox workspace-write --ask-for-approval on-request", "--model=fixture-model", `model_reasoning_effort="high"`)
	kept, err := os.ReadFile(filepath.Join(m.l.Runs, "codex", run.ID, "home"))
	if err != nil || string(kept) != home {
		t.Fatalf("effective Codex home: %q, %v", kept, err)
	}

	first.cut()
	if err := os.WriteFile(filepath.Join(m.work, "continue"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "Codex advancing with no controller attached", 10*time.Second, func() bool {
		log, _ := os.ReadFile(filepath.Join(m.work, "relayturn.log"))
		return strings.Contains(string(log), `"waiting":"questions"`)
	})
	stopSupervisor(t, m.l)
	second := m.connect()
	second.sync(run)
	asking := second.waitRun(run.ID, "the two-question form and its rollout", func(st remote.RunStatus) bool {
		return st.Prompts.Request == "call_q" && st.LastSeq > active.LastSeq
	})
	if asking.RuntimeSession != active.RuntimeSession {
		t.Fatalf("resumed status: %+v", asking)
	}
	respond := func(key, request, answer string) {
		t.Helper()
		decide(second, remote.OpRespond, key, remote.RespondArgs{Request: request, Answer: json.RawMessage(answer)})
	}
	input := func(key, prompt string) {
		t.Helper()
		second.waitRun(run.ID, "a composer accepting input", func(st remote.RunStatus) bool { return st.AcceptsInput })
		reply, err := second.call(remote.OpInput, key, &ref, remote.InputArgs{Text: prompt})
		if err != nil || reply.Pending {
			t.Fatalf("follow-up %q: %+v, %v", prompt, reply, err)
		}
	}
	respond("codex-question", asking.Prompts.Request, `{"answers":[{"selected":["Blue"],"text":"navy"},{"selected":["Large"]}]}`)
	input("codex-followup", "scen:approval")
	approval := second.waitRun(run.ID, "command approval", func(st remote.RunStatus) bool {
		return st.Prompts.Request != "" && st.Prompts.Request != asking.Prompts.Request
	})
	reply, err = second.call(remote.OpRespond, "stale-codex-response", &ref, remote.RespondArgs{Request: "replaced-dialog", Answer: json.RawMessage(`{"outcome":"allow"}`)})
	wantFailure(t, reply, err, remote.CodeStale, remote.NotApplied)
	respond("codex-approval", approval.Prompts.Request, `{"outcome":"allow"}`)
	input("codex-select-turn", "scen:selection")
	picker := second.waitRun(run.ID, "selection", func(st remote.RunStatus) bool {
		return st.Prompts.Request != "" && st.Prompts.Request != approval.Prompts.Request
	})
	respond("codex-selection", picker.Prompts.Request, `{"answers":[{"selected":["Careful"]}]}`)
	var turn int64
	waitFor(t, "idle after selection in synced history", 10*time.Second, func() bool {
		events, err := m.local.Events(ctx, run.ID, runs.Page{Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		idle := 0
		for _, event := range events {
			if event.Kind == runs.EventStatus && string(event.Payload) == `{"state":"idle"}` {
				idle++
				turn = event.Seq
			}
		}
		return idle == 3
	})
	input("codex-interrupt-turn", "scen:relayinterrupt")
	second.waitRun(run.ID, "active follow-up", func(st remote.RunStatus) bool {
		return st.LastSeq >= uint64(turn)+2 && st.Input != nil && st.Input.State == string(runs.Delivered)
	})
	decide(second, remote.OpInterrupt, "codex-interrupt", remote.InterruptArgs{Turn: fmt.Sprintf("e%d", turn)})
	second.waitRun(run.ID, "idle after interrupt", func(st remote.RunStatus) bool { return st.AcceptsInput })
	if _, err := second.stop(run, "codex-stop"); err != nil {
		t.Fatal(err)
	}
	ended := second.waitRun(run.ID, "sealed conversation", isEnded)
	if ended.EndReason != string(runs.Stopped) || ended.RuntimeSession != active.RuntimeSession {
		t.Fatalf("ended status: %+v", ended)
	}
	history := wantCodexHistory(t, m, run.ID, ended.LastSeq)
	reopened, err := runs.Open(ctx, localRoot, runs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got, err := reopened.Events(ctx, run.ID, runs.Page{Limit: 100}); err != nil || !reflect.DeepEqual(got, history) {
		t.Fatalf("reopened history: %+v, %v", got, err)
	}
	for name, want := range map[string]string{"approval": "Yes, proceed", "selection": "Careful"} {
		log, err := os.ReadFile(filepath.Join(m.work, name+".log"))
		if err != nil || strings.Count(string(log), fmt.Sprintf(`"result":%q`, want)) != 1 {
			t.Fatalf("%s did not reach Codex exactly once: %s, %v", name, log, err)
		}
	}

	failed := reserve("failure-card", "fixture-failure", "yolo")
	bad := argsOf(failed, "never sent")
	bad.System = launch.RemoteKickoff(board.CardDetail{Card: board.Card{ID: failed.CardID}})
	if _, err := second.launch(failed, bad); err != nil {
		// An immediate exit can be detected before the launch reply.
		var refusal *remote.Error
		if !errors.As(err, &refusal) || refusal.Outcome != remote.Failed {
			t.Fatal(err)
		}
	}
	second.sync(failed)
	st := second.waitRun(failed.ID, "startup failure", isEnded)
	if st.RuntimeSession != "" || st.Kickoff == string(runs.Delivered) {
		t.Fatalf("startup failure status: %+v", st)
	}
	waitFor(t, "startup failure notice", 10*time.Second, func() bool {
		lines, _ := m.transcript(failed.ID)
		return strings.Contains(strings.Join(lines, "\n"), "Fixture Codex stopped before its first response.")
	})
	checkCodexLaunch(t, m, home, 2, "--dangerously-bypass-approvals-and-sandbox", "--model=fixture-failure")
	child := second.fork(run, ended)
	if child.Runtime != "codex" {
		t.Fatal("Codex fork switched runtime")
	}
	checkCodexLaunch(t, m, home, 3, "fork", ended.RuntimeSession)

	original := remote.ContinuationSource{Run: ended.Run, Operation: ended.Operation, Session: ended.RuntimeSession}
	paths, err := filepath.Glob(filepath.Join(home, "sessions", "*", "*", "*", "rollout-"+ended.RuntimeSession+".jsonl"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("original rollout: %v, %v", paths, err)
	}
	if err := os.Remove(paths[0]); err != nil {
		t.Fatal(err)
	}
	_, err = second.call(remote.OpCheckContinuation, "", nil, remote.ContinuationArgs{
		Source: original, Cwd: m.work, Runtime: "codex", Start: string(runs.StartNative)})
	var refusal *remote.Error
	if !errors.As(err, &refusal) || refusal.Code != remote.CodeNoSession {
		t.Fatalf("deleted rollout: %v", err)
	}
	// Change agent uses the synchronized context after the provider's rollout is gone.
	const standing = "You were started from Lunar."
	const briefing = "Earlier: Codex started its reply."
	spec := runs.Spec{CardID: run.CardID, Runtime: "claude", Mode: "auto", Model: "fixture-model", Effort: "high"}
	wire := remote.LaunchArgs{Cwd: m.work, Runtime: spec.Runtime, Mode: spec.Mode, Model: spec.Model, Effort: spec.Effort,
		Start: string(runs.StartHandoff), Source: &original, Standing: standing, System: standing + "\n\n" + briefing}
	raw, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	handoff, err := m.local.ReserveRemote(ctx, spec, run.Remote.RemoteTarget, "change-agent", &runs.Kickstart{
		Opening: &runs.Opening{Mode: runs.StartHandoff, SourceID: run.ID}, Input: runs.Input{Wire: string(raw)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.launch(handoff, wire); err != nil {
		t.Fatal(err)
	}
	trust = second.waitRun(handoff.ID, "Claude trust after handoff", func(st remote.RunStatus) bool { return st.Prompts.Trust.ID != "" })
	ref = handoff.Remote.Ref(handoff.ID)
	decide(second, remote.OpTrust, "handoff-trust", remote.TrustArgs{Request: trust.Prompts.Trust.ID, Decision: remote.DecisionTrust})
	ready := second.waitRun(handoff.ID, "empty handoff composer", func(st remote.RunStatus) bool { return st.AcceptsInput })
	if ready.Kickoff != "" || ready.LastSeq != 0 {
		t.Fatalf("handoff wrote before the user: %+v", ready)
	}
	argv, err := os.ReadFile(filepath.Join(m.work, ready.RuntimeSession+".launch"))
	if err != nil || !strings.Contains(string(argv), briefing) {
		t.Fatalf("handoff context did not reach Claude: %s, %v", argv, err)
	}
	decide(second, remote.OpInput, "handoff-first-message", remote.InputArgs{Text: "scen:question"})
	second.waitRun(handoff.ID, "Claude's first question", func(st remote.RunStatus) bool {
		return st.Prompts.Request != "" && st.Input != nil && st.Input.State == string(runs.Delivered)
	})
	if _, err := second.stop(handoff, remote.BoundStopOperation(handoff.Remote.Operation)); err != nil {
		t.Fatal(err)
	}
	second.waitRun(handoff.ID, "sealed handoff", isEnded)
}

func shellWord(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func mustLookPath(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func checkCodexLaunch(t *testing.T, m *machine, home string, count int, flags ...string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(m.work, "launch.log"))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Args []string
		Home string
		Bdd  string
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != count {
		t.Fatalf("started Codex %d times, want %d", len(lines), count)
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &got); err != nil {
		t.Fatal(err)
	}
	if got.Home != home || !strings.HasPrefix(got.Bdd, m.l.Bdd+string(filepath.Separator)) {
		t.Fatalf("launch environment %+v", got)
	}
	for _, flag := range flags {
		if !strings.Contains(strings.Join(got.Args, " "), flag) {
			t.Errorf("launch arguments %q lack %q", got.Args, flag)
		}
	}
}

func wantCodexHistory(t *testing.T, m *machine, id string, last uint64) []runs.Event {
	t.Helper()
	read := func(store *runs.Manager) []runs.Event {
		t.Helper()
		events, err := store.Events(context.Background(), id, runs.Page{Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		return events
	}
	waitFor(t, "synced sealed history", 10*time.Second, func() bool { return uint64(len(read(m.local))) == last })
	got := read(m.local)
	for _, want := range []struct{ kind, text string }{
		{"message", "Codex continued while disconnected."}, {"tool_call", "fixture.txt"},
		{"tool_result", "fixture output"}, {"resolved", "navy"}, {"resolved", "allowed"},
		{"message", "scen:relayinterrupt"}, {"notice", "Interrupted"},
	} {
		if !slices.ContainsFunc(got, func(e runs.Event) bool { return e.Kind == want.kind && strings.Contains(string(e.Payload), want.text) }) {
			t.Errorf("missing %s containing %q in %+v", want.kind, want.text, got)
		}
	}
	if slices.ContainsFunc(got, func(e runs.Event) bool { return strings.Contains(string(e.Payload), "Lunar run:") }) {
		t.Error("private kickoff context appears in synced history")
	}
	return got
}
