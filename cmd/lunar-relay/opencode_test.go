//go:build !fixture

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"

	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

func TestOpenCodeRelayConversation(t *testing.T) {
	m := newMachine(t)
	controllerDir := t.TempDir()
	local, err := runs.Open(t.Context(), controllerDir, runs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { local.Close() })
	m.local = local
	bin, data := filepath.Join(m.home, ".opencode", "bin"), filepath.Join(m.home, "account-data")
	for _, dir := range []string{bin, data} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(fmt.Sprintf(`#!/bin/sh
unset LUNAR_RELAY_TEST_MAIN
exec %q -test.run='^TestOpenCodeFixtureProcess$' -- "$@"
`, exe)), 0o700); err != nil {
		t.Fatal(err)
	}
	m.env = []string{"LUNAR_RELAY_TEST_AGENTS=0", "LUNAR_TOOL_PATH=" + bin,
		"LUNAR_OC_FIXTURE_CWD=" + m.work,
		"XDG_CONFIG_HOME=" + filepath.Join(m.home, "config"), "XDG_DATA_HOME=" + data,
		"OPENCODE_PASSWORD=fixture-inherited-password"}

	first := m.connect()
	for _, capability := range []string{remote.CapabilityRuns, remote.CapabilityBoard, remote.CapabilityInput, remote.CapabilityInteraction} {
		if !first.Peer().Has(capability) {
			t.Fatalf("relay lacks %s", capability)
		}
	}
	ready, err := remote.CheckReadiness(t.Context(), first, "opencode")
	if err != nil || len(ready.Runtimes) != 1 {
		t.Fatalf("readiness: %+v, %v", ready, err)
	}
	row := ready.Runtimes[0]
	if !row.Served || row.State != remote.StateReady || row.Path != filepath.Join(bin, "opencode") ||
		row.Auth.State != remote.AuthSignedIn || !slices.ContainsFunc(row.Models.Items, func(m remote.RuntimeModel) bool {
		return m.ID == "lab/m" && slices.Contains(m.Efforts, "high")
	}) {
		t.Fatalf("remote account and model: %+v", row)
	}

	start := func(l *link, card, mode, prompt string) runs.Run {
		t.Helper()
		run, err := m.local.ReserveRemote(t.Context(), runs.Spec{
			CardID: card, Runtime: "opencode", Mode: mode, Model: "lab/m", Effort: "high",
		}, runs.RemoteTarget{Installation: m.id.Installation, Machine: m.id.Machine, Identity: "lab", Target: "t1", Label: "lab", Cwd: m.work}, "k", nil)
		if err != nil {
			t.Fatal(err)
		}
		reply, err := l.launch(run, argsOf(run, prompt))
		st := decode(t, reply, err)
		if _, err := m.local.ObserveRemote(t.Context(), run.ID, l.Peer().Instance, st); err != nil {
			t.Fatal(err)
		}
		l.sync(run)
		return run
	}
	events := func(run runs.Run) []runs.Event {
		t.Helper()
		all, err := m.local.Events(t.Context(), run.ID, runs.Page{After: new(int64), Limit: 200})
		if err != nil {
			t.Fatal(err)
		}
		return all
	}
	waitEvent := func(run runs.Run, kind string, fragments ...string) runs.Event {
		t.Helper()
		var got runs.Event
		waitFor(t, kind+" "+strings.Join(fragments, " "), 25*time.Second, func() bool {
			for _, event := range events(run) {
				if event.Kind == kind && !slices.ContainsFunc(fragments, func(v string) bool {
					return !strings.Contains(string(event.Payload), v)
				}) {
					got = event
					return true
				}
			}
			return false
		})
		return got
	}
	respond := func(l *link, ref *remote.RunRef, request string, answer launch.Answer) {
		t.Helper()
		raw, err := json.Marshal(answer)
		if err != nil {
			t.Fatal(err)
		}
		r, err := l.call(remote.OpRespond, "reply-"+ref.Run+"-"+request, ref, remote.RespondArgs{Request: request, Answer: raw})
		decode(t, r, err)
	}

	run := start(first, "manual", "auto", "kickoff")
	ref := run.Remote.Ref(run.ID)
	st := first.waitRun(run.ID, "permission after kickoff", func(st remote.RunStatus) bool {
		return st.Prompts.Request == "permit" && st.Kickoff == string(runs.Delivered)
	})
	if st.Prompts.Trust.ID != "" {
		t.Fatalf("kickoff: %+v", st)
	}
	waitEvent(run, "message", "streaming from SSE", `"partial":true`)
	waitEvent(run, runs.EventRequest, "permit", "printf fixture")
	path := filepath.Join(m.l.Runs, "opencode", run.ID, "password")
	f, err := os.Stat(path)
	if err != nil || f.Mode().Perm() != 0o600 {
		t.Fatalf("password file at %s: %v, %v", path, f, err)
	}
	password, err := os.ReadFile(path)
	if err != nil || len(password) != 48 {
		t.Fatal("missing private fixture password")
	}
	var state struct{ Port int }
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(path), "state.json"))
	if err != nil || json.Unmarshal(raw, &state) != nil || state.Port == 0 {
		t.Fatalf("fixture run state: %v", err)
	}
	httpReq, err := http.NewRequestWithContext(t.Context(), "GET", fmt.Sprintf("http://127.0.0.1:%d/api/session/active", state.Port), nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status: %d", res.StatusCode)
	}

	respond(first, &ref, "permit", launch.Answer{Outcome: "once"})
	first.cut()
	second := m.connect()
	second.sync(run)
	second.waitRun(run.ID, "question after reconnect", func(st remote.RunStatus) bool { return st.Prompts.Request == "ask" })
	waitEvent(run, runs.EventResolved, "permit", "once")
	waitEvent(run, runs.EventRequest, "ask", "Keep the edit?")
	respond(second, &ref, "ask", launch.Answer{Answers: []launch.Reply{{Selected: []string{"Keep"}}}})
	waitEvent(run, runs.EventResolved, "ask", "answered", "Keep")
	waitEvent(run, "tool_call", "edit", "example.txt")
	waitEvent(run, "tool_result", "@@ -1 +1 @@", "+new")
	waitEvent(run, "message", "fixture complete", `"partial":false`)
	idle := waitEvent(run, runs.EventStatus, `"state":"idle"`)
	second.waitRun(run.ID, "composer", func(st remote.RunStatus) bool { return st.AcceptsInput })
	reply, err := second.call(remote.OpInput, "follow-up", &ref, remote.InputArgs{Text: "interrupt"})
	if err != nil || reply.Pending {
		t.Fatalf("follow-up: %+v, %v", reply, err)
	}
	waitEvent(run, "message", `"text":"interrupt"`, `"role":"user"`)
	reply, err = second.call(remote.OpInterrupt, "abort", &ref, remote.InterruptArgs{Turn: fmt.Sprintf("e%d", idle.Seq)})
	decode(t, reply, err)
	waitEvent(run, "notice", "Interrupted.")
	stop := func(run runs.Run, op string) remote.RunStatus {
		t.Helper()
		if reply, err := second.stop(run, op); err != nil {
			t.Fatalf("stop %s: %+v, %v", run.ID, reply, err)
		}
		return second.waitRun(run.ID, "sealed after stop", isEnded)
	}
	ended := stop(run, "stop")
	waitEvent(run, "message", "recovered from storage")
	waitFor(t, "password cleanup", 5*time.Second, func() bool {
		_, err := os.Stat(path)
		return os.IsNotExist(err)
	})
	if ended.EndReason != string(runs.Stopped) {
		t.Fatalf("ended: %+v", ended)
	}
	reopened, err := runs.Open(t.Context(), controllerDir, runs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	archived, err := reopened.Events(t.Context(), run.ID, runs.Page{After: new(int64), Limit: 200})
	if err != nil || uint64(len(archived)) != ended.LastSeq {
		t.Fatalf("durable history has %d events, want %d: %v", len(archived), ended.LastSeq, err)
	}
	recovered := 0
	for _, event := range archived {
		recovered += strings.Count(string(event.Payload), "recovered from storage")
		if strings.Contains(string(event.Payload), string(password)) {
			t.Fatal("relay synced a private credential")
		}
	}
	if recovered != 1 {
		t.Fatalf("recovered message copies: %d", recovered)
	}

	second.fork(run, ended)

	// YOLO answers only the permission. The question still waits for a person.
	auto := start(second, "yolo", "yolo", "kickoff")
	autoRef := auto.Remote.Ref(auto.ID)
	autoStatus := second.waitRun(auto.ID, "YOLO reaches the question", func(st remote.RunStatus) bool { return st.Prompts.Request == "ask" })
	waitEvent(auto, runs.EventRequest, "Keep the edit?")
	for _, event := range events(auto) {
		if event.Kind == runs.EventRequest && strings.Contains(string(event.Payload), "permit") {
			t.Fatal("YOLO asked for permission")
		}
	}
	respond(second, &autoRef, "ask", launch.Answer{Answers: []launch.Reply{{Selected: []string{"Keep"}}}})
	waitEvent(auto, "message", "fixture complete")
	if err := os.Remove(filepath.Join(data, autoStatus.RuntimeSession+".json")); err != nil {
		t.Fatal(err)
	}
	stop(auto, "stop-yolo")
	waitEvent(auto, "notice", "could not read the end of this session")

	noReply := start(second, "no-reply", "auto", "fail-turn")
	waitEvent(noReply, runs.EventStatus, `"state":"idle"`, "fixture rejected the turn")
	for _, event := range events(noReply) {
		if event.Kind == "message" && strings.Contains(string(event.Payload), `"role":"assistant"`) {
			t.Fatal("a failed first turn produced an assistant reply")
		}
	}
	stop(noReply, "stop-no-reply")

	if err := os.WriteFile(filepath.Join(m.work, "fail-start"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	failed := start(second, "failure", "auto", "kickoff")
	st = second.waitRun(failed.ID, "startup failure sealed", isEnded)
	if st.RuntimeSession != "" || st.Kickoff == string(runs.Delivered) {
		t.Fatalf("failed run reported kickoff or a session: %+v", st)
	}
	waitEvent(failed, "notice", "fixture failed before listening")
}
