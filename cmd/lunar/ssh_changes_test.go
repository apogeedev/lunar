package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/remote"
)

// labSetup is a relay that changes tools: it keeps what it was asked.
type labSetup struct {
	mu      sync.Mutex
	plan    remote.SetupPlan
	applied []string // destination, tool and digest
	asked   int      // after an operation
	// answer settles the operation; nil is pending.
	answer func() (remote.Reply, error)
	// drop loses the connection when a change is applied.
	drop bool
}

func (l *sshLab) setups() *labSetup {
	s := &labSetup{plan: remote.SetupPlan{Name: "Claude Code", Action: remote.SetupInstall, Automatic: true, Method: remote.MethodInstaller,
		Package: "Claude Code", Scope: remote.ScopeUser, Commands: []string{"install it"}, Floor: "2.0.0", Digest: "d1",
		System: remote.SetupSystem{Name: "Ubuntu 24.04 LTS", Host: "lab", User: "dev", Supported: true}}}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.setup = s.call
	if l.runtimes == nil {
		l.runtimes = func(_ context.Context, _ string, only []string) (remote.Readiness, error) {
			return labRuntimes("2.1.400", only), nil
		}
	}
	return s
}

func (s *labSetup) call(l *labLink, c remote.Call) (remote.Reply, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.Op == remote.OpSetupPlan {
		var a remote.SetupPlanArgs
		json.Unmarshal(c.Args, &a)
		p := s.plan
		p.Tool = a.Tool
		b, err := json.Marshal(p)
		return remote.Reply{Result: b}, err
	}
	if c.Op == remote.OpSetupApply {
		var a remote.SetupApplyArgs
		json.Unmarshal(c.Args, &a)
		s.applied = append(s.applied, l.destination+" "+a.Tool+" "+a.Digest)
		if s.drop {
			l.Close()
			return remote.Reply{}, remote.ErrOutcomeUnknown
		}
	} else {
		s.asked++
	}
	if s.answer == nil {
		return remote.Reply{Pending: true}, nil
	}
	return s.answer()
}

func (s *labSetup) set(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn()
}

func (s *labSetup) outcome(o string) {
	b, _ := json.Marshal(remote.SetupResult{Outcome: o, After: "2.1.400"})
	s.set(func() { s.answer = func() (remote.Reply, error) { return remote.Reply{Result: b}, nil } })
}

func (s *labSetup) sent() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.applied)
}

func (p *sshPage) planChange(id board.MachineID, tool string) sshChangeView {
	p.t.Helper()
	var v sshChangeView
	p.do("POST", "/api/ssh/machines/"+string(id)+"/changes", `{"tool":"`+tool+`"}`, http.StatusCreated, &v)
	return v
}

func (p *sshPage) confirmChange(v sshChangeView) {
	p.t.Helper()
	p.do("POST", "/api/ssh/changes/"+v.ID+"/confirm", `{"token":"`+v.Confirm.Token+`"}`, http.StatusAccepted, nil)
}

func (p *sshPage) changed(id string) sshChangeView {
	p.t.Helper()
	var v sshChangeView
	for range 1000 {
		if p.do("GET", "/api/ssh/changes/"+id, "", http.StatusOK, &v); v.State != changeRunning {
			return v
		}
		time.Sleep(5 * time.Millisecond)
	}
	p.t.Fatalf("still running: %+v", v)
	return v
}

func changePage(t *testing.T) (*sshLab, *labSetup, *sshPage, board.MachineID) {
	t.Helper()
	old, oldMissing := changePoll, changeMissing
	changePoll, changeMissing = 5*time.Millisecond, 100*time.Millisecond
	l := newSSHLab(t)
	p := browserPage(t, t.TempDir(), l)
	// Registered last, so that it runs before the application has ended.
	t.Cleanup(func() { p.app.ssh.Halt(); changePoll, changeMissing = old, oldMissing })
	return l, l.setups(), p, p.addTo("lab").Machine
}

// TestSSHChange shows the plan for the machine, does nothing until it is
// confirmed, and then checks what agents get.
func TestSSHChange(t *testing.T) {
	l, relay, p, id := changePage(t)
	installed := false
	l.answer(func(_ context.Context, _ string, only []string) (remote.Readiness, error) {
		relay.mu.Lock()
		defer relay.mu.Unlock()
		if installed {
			return labRuntimes("2.1.400", only), nil
		}
		return labRuntimes("", only), nil
	})
	p.runtimes(id, true)

	v := p.planChange(id, "claude")
	if v.State != changeConfirm || v.Machine != id || v.Destination != "lab" || *v.Canonical != (sshCanonical{"dev", "one.example", 2222}) ||
		v.Plan.Package != "Claude Code" || v.Plan.Method != remote.MethodInstaller || v.Plan.Scope != remote.ScopeUser {
		t.Errorf("plan %+v", v)
	}
	confirm := "/api/ssh/changes/" + v.ID + "/confirm"
	p.refused("POST", confirm, `{"token":"wrong"}`, http.StatusConflict, "confirmation_invalid")
	p.refused("POST", confirm, `{"token":"`+v.Confirm.Token+`","command":"id"}`, http.StatusBadRequest, "invalid")
	p.refused("POST", "/api/ssh/machines/"+string(id)+"/changes", `{"tool":"curl"}`, http.StatusBadRequest, "invalid_tool")

	// Declined.
	p.do("POST", "/api/ssh/changes/"+v.ID+"/cancel", "", http.StatusOK, nil)
	p.refused("POST", confirm, `{"token":"`+v.Confirm.Token+`"}`, http.StatusConflict, "confirmation_invalid")
	// Replaced by a newer plan, or too late.
	v = p.planChange(id, "claude")
	newer := p.planChange(id, "claude")
	p.refused("POST", "/api/ssh/changes/"+v.ID+"/confirm", `{"token":"`+v.Confirm.Token+`"}`, http.StatusConflict, "confirmation_invalid")
	l.skew.Store(int64(planLasts))
	p.refused("POST", "/api/ssh/changes/"+newer.ID+"/confirm", `{"token":"`+newer.Confirm.Token+`"}`, http.StatusConflict, "confirmation_expired")
	if sent := relay.sent(); len(sent) != 0 {
		t.Fatalf("changed without a confirmation: %v", sent)
	}

	v = p.planChange(id, "claude")
	p.confirmChange(v)
	// It is at work: neither the token nor a new plan starts it again.
	p.refused("POST", "/api/ssh/changes/"+v.ID+"/confirm", `{"token":"`+v.Confirm.Token+`"}`, http.StatusConflict, "confirmation_invalid")
	p.refused("POST", "/api/ssh/machines/"+string(id)+"/changes", `{"tool":"claude"}`, http.StatusConflict, "change_in_progress")
	p.refused("POST", "/api/ssh/changes/"+v.ID+"/cancel", "", http.StatusConflict, "change_in_progress")
	p.planChange(id, "codex") // another tool can be planned meanwhile
	var list struct{ Changes []sshChangeView }
	p.do("GET", "/api/ssh/machines/"+string(id)+"/changes", "", http.StatusOK, &list)
	if !slices.ContainsFunc(list.Changes, func(c sshChangeView) bool { return c.ID == v.ID && c.State == changeRunning }) {
		t.Errorf("a reloaded page sees %+v", list.Changes)
	}
	relay.set(func() { installed = true })
	relay.outcome(remote.SetupChanged)
	v = p.changed(v.ID)
	if v.State != changeDone || v.Result == nil || v.Result.After != "2.1.400" || v.Problem != nil {
		t.Errorf("done: %+v", v)
	}
	if r := p.runtimes(id, false); !r.Current || versionOf(r) != "2.1.400" {
		t.Errorf("after the change the page shows %+v", r)
	}
	if sent := relay.sent(); !slices.Equal(sent, []string{"lab claude d1"}) {
		t.Errorf("sent %v", sent)
	}
}

// TestSSHChangeLostConnection asks what became of a change, and never sends it
// again.
func TestSSHChangeLostConnection(t *testing.T) {
	_, relay, p, id := changePage(t)
	relay.set(func() { relay.drop = true })
	v := p.planChange(id, "claude")
	p.confirmChange(v)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		relay.mu.Lock()
		asked := relay.asked
		relay.mu.Unlock()
		if asked > 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("did not ask after the change")
		}
	}
	relay.outcome(remote.SetupInterrupted)
	if v = p.changed(v.ID); v.State != changeFailed || v.Problem.Code != "change_interrupted" || v.Problem.Remedy != "plan_again" {
		t.Errorf("interrupted: %+v, problem %+v", v, v.Problem)
	}
	if sent := relay.sent(); len(sent) != 1 {
		t.Errorf("sent %v", sent)
	}
}

// TestSSHChangeArrivesLate has the relay begin a change only after it was asked
// for it and did not know it.
func TestSSHChangeArrivesLate(t *testing.T) {
	_, relay, p, id := changePage(t)
	changeMissing = time.Minute // restored by changePage
	lost, missing, pending := false, 0, 0
	b, _ := json.Marshal(remote.SetupResult{Outcome: remote.SetupChanged, After: "2.1.400"})
	relay.set(func() {
		relay.answer = func() (remote.Reply, error) {
			if !lost {
				lost = true
				return remote.Reply{}, remote.ErrOutcomeUnknown
			}
			if missing < 3 {
				missing++
				return remote.Reply{}, remote.Errorf(remote.CodeNotFound, remote.NotApplied, "that operation never arrived")
			}
			if pending < 3 {
				pending++
				return remote.Reply{Pending: true}, nil
			}
			return remote.Reply{Result: b}, nil
		}
	})
	v := p.planChange(id, "claude")
	p.confirmChange(v)
	if v = p.changed(v.ID); v.State != changeDone || v.Problem != nil || v.Result.Outcome != remote.SetupChanged {
		t.Errorf("late: %+v, problem %+v", v, v.Problem)
	}

	// It never says more.
	changeMissing = 50 * time.Millisecond
	relay.set(func() {
		lost = false
		relay.answer = func() (remote.Reply, error) {
			if !lost {
				lost = true
				return remote.Reply{}, remote.ErrOutcomeUnknown
			}
			return remote.Reply{}, remote.Errorf(remote.CodeNotFound, remote.NotApplied, "that operation never arrived")
		}
	})
	v = p.planChange(id, "claude")
	p.confirmChange(v)
	if v = p.changed(v.ID); v.State != changeFailed || v.Result != nil || v.Problem.Code != "change_unknown" ||
		strings.Contains(v.Problem.Guidance, "nothing was done") || !strings.Contains(v.Problem.Guidance, "Check the machine") {
		t.Errorf("missing: %+v, problem %+v", v, v.Problem)
	}
	if sent := relay.sent(); len(sent) != 2 { // once for each
		t.Errorf("sent %v", sent)
	}
}

// TestSSHChangeUnverified keeps what the installer did apart from what the check
// after it finds.
func TestSSHChangeUnverified(t *testing.T) {
	l, relay, p, id := changePage(t)
	state := func(st remote.ReadyState, reason string) func([]string) (remote.Readiness, error) {
		return func(only []string) (remote.Readiness, error) {
			r := labRuntimes("2.1.400", only)
			r.Runtimes[0].State, r.Runtimes[0].Reason = st, reason
			return r, nil
		}
	}
	for _, tc := range []struct {
		name, outcome string
		check         func([]string) (remote.Readiness, error)
		state, code   string
	}{
		{"the check fails", remote.SetupChanged, func([]string) (remote.Readiness, error) {
			return remote.Readiness{}, remote.Errorf(remote.CodeFailed, remote.Unknown, "no")
		}, changeUnverified, "change_unverified"},
		{"the environment is unreadable", remote.SetupUnverified, state(remote.StateUnknown, remote.ReasonEnvironment), changeUnverified, "change_unverified"},
		{"its version is not understood", remote.SetupUnverified, state(remote.StateUnknown, remote.ReasonVersion), changeUnverified, "change_unverified"},
		{"its version takes too long", remote.SetupUnverified, state(remote.StateTimeout, remote.ReasonVersion), changeUnverified, "change_unverified"},
		{"it is readable by then", remote.SetupUnverified, state(remote.StateReady, ""), changeDone, ""},
		{"only the sign-in is unknown", remote.SetupChanged, state(remote.StateUnknown, remote.ReasonAuth), changeDone, ""},
		{"agents do not find it", remote.SetupChanged, state(remote.StateMissing, ""), changeFailed, "change_not_found"},
		{"the installer failed too", remote.SetupFailed, state(remote.StateUnknown, remote.ReasonEnvironment), changeFailed, "change_failed"},
	} {
		l.answer(func(_ context.Context, _ string, only []string) (remote.Readiness, error) { return tc.check(only) })
		relay.outcome(tc.outcome)
		v := p.planChange(id, "claude")
		p.confirmChange(v)
		v = p.changed(v.ID)
		code := ""
		if v.Problem != nil {
			code = v.Problem.Code
		}
		if v.State != tc.state || code != tc.code || v.Result == nil || v.Result.Outcome != tc.outcome {
			t.Errorf("%s: %+v, problem %+v, result %+v", tc.name, v, v.Problem, v.Result)
		}
		if tc.state == changeUnverified && (!strings.Contains(v.Guidance, "Check the machine again") || strings.Contains(v.Guidance, "run the commands")) {
			t.Errorf("%s: advises %q", tc.name, v.Guidance)
		}
	}
}

func TestSSHChangeProblems(t *testing.T) {
	_, relay, p, id := changePage(t)
	refusal := func(code string) func() {
		return func() {
			relay.answer = func() (remote.Reply, error) { return remote.Reply{}, remote.Errorf(code, remote.NotApplied, "no") }
		}
	}
	result := func(o string) func() {
		b, _ := json.Marshal(remote.SetupResult{Outcome: o})
		return func() { relay.answer = func() (remote.Reply, error) { return remote.Reply{Result: b}, nil } }
	}
	for _, tc := range []struct {
		answer             func()
		state, code, words string
	}{
		{refusal(remote.CodePlanChanged), changeFailed, "plan_changed", "nothing was done"},
		{refusal(remote.CodeBusy), changeFailed, "change_busy", "already"},
		{refusal(remote.CodeNotFound), changeFailed, "change_unknown", "may still begin"},
		{result(remote.SetupFailed), changeFailed, "change_failed", "in a terminal"},
		{result(remote.SetupTimeout), changeFailed, "change_timeout", "too long"},
		{result(remote.SetupNotFound), changeFailed, "change_not_found", "would not find"},
		{result(remote.SetupStillOutdated), changeFailed, "change_outdated", "older than 2.0.0"},
		{result(remote.SetupPlanChanged), changeFailed, "plan_changed", "not installed"},
		{result(remote.SetupCurrent), changeDone, "", ""},
	} {
		relay.set(tc.answer)
		v := p.planChange(id, "claude")
		p.confirmChange(v)
		v = p.changed(v.ID)
		code, words := "", ""
		if v.Problem != nil {
			code, words = v.Problem.Code, v.Problem.Guidance
		}
		if v.State != tc.state || code != tc.code || !strings.Contains(words, tc.words) {
			t.Errorf("want %s: %+v, problem %+v", tc.code, v, v.Problem)
		}
	}

	// Plans that are not for Lunar to carry out.
	relay.set(func() { relay.plan.Automatic, relay.plan.Reason = false, remote.SetupNeedsRoot })
	if v := p.planChange(id, "tmux"); v.State != changeManual || v.Confirm != nil || !strings.Contains(v.Guidance, "administrator") {
		t.Errorf("manual: %+v", v)
	}
	relay.set(func() { relay.plan.Action, relay.plan.Reason = remote.SetupNone, "" })
	if v := p.planChange(id, "tmux"); v.State != changeCurrent || v.Confirm != nil || v.Guidance != "" {
		t.Errorf("current: %+v", v)
	}
}

// TestSSHChangeOfAnotherMachine confirms a plan after the destination was made to
// lead elsewhere, and after the machine was removed.
func TestSSHChangeOfAnotherMachine(t *testing.T) {
	l, relay, p, id := changePage(t)
	v := p.planChange(id, "claude")
	l.write("host", "two.example")
	again := p.until(p.add("~/work/app").ID, setupConfirm)
	p.confirm(again, `"relay":true`)
	p.refused("POST", "/api/ssh/changes/"+v.ID+"/confirm", `{"token":"`+v.Confirm.Token+`"}`, http.StatusConflict, codeIdentityChanged)

	v = p.planChange(id, "claude")
	if v.Canonical.Host != "two.example" {
		t.Errorf("planned for %+v", v.Canonical)
	}
	if err := p.app.ssh.consent.Revoke(string(id)); err != nil {
		t.Fatal(err)
	}
	p.refused("POST", "/api/ssh/changes/"+v.ID+"/confirm", `{"token":"`+v.Confirm.Token+`"}`, http.StatusConflict, "relay_consent_required")
	p.refused("POST", "/api/ssh/machines/"+string(id)+"/changes", `{"tool":"claude"}`, http.StatusConflict, "relay_consent_required")
	p.do("DELETE", "/api/ssh/machines/"+string(id), "", http.StatusNoContent, nil)
	p.refused("POST", "/api/ssh/changes/"+v.ID+"/confirm", `{"token":"`+v.Confirm.Token+`"}`, http.StatusNotFound, "change_not_found")
	p.refused("GET", "/api/ssh/machines/"+string(id)+"/changes", "", http.StatusNotFound, "machine_not_found")
	if sent := relay.sent(); len(sent) != 0 {
		t.Errorf("changed %v", sent)
	}
}

func TestSSHChangeNeedsANewerRelay(t *testing.T) {
	l := newSSHLab(t)
	p := browserPage(t, t.TempDir(), l)
	id := p.addTo("lab").Machine
	var out struct {
		Error   string
		Problem sshProblem
	}
	p.do("POST", "/api/ssh/machines/"+string(id)+"/changes", `{"tool":"claude"}`, http.StatusBadGateway, &out)
	if out.Error != "plan_failed" || out.Problem.Code != "relay_outdated" {
		t.Errorf("answered %+v", out)
	}
}

// TestSSHChangeBesideBoardAccess has a change wait on a machine that is trusted
// with the board: taking back that trust is not about the change, and removing the
// machine ends both.
func TestSSHChangeBesideBoardAccess(t *testing.T) {
	_, relay, p, id := changePage(t)
	from := sourceOf(t, p.app, id)
	access := func() error { _, err := p.app.ssh.boardAccess(t.Context(), from); return err }
	trust := func() {
		var v sshSetupView
		p.do("POST", "/api/ssh/machines/"+string(id)+"/authorize", "", http.StatusCreated, &v)
		p.until(p.confirm(p.until(v.ID, setupConfirm), `"board":true`).ID, setupDone)
	}
	if access() != nil {
		trust()
	}
	if err := access(); err != nil {
		t.Fatal(err)
	}
	v := p.planChange(id, "claude")
	p.do("DELETE", "/api/ssh/machines/"+string(id)+"/trust", "", http.StatusOK, nil)
	if err := access(); !errors.Is(err, ErrBoardTrust) {
		t.Errorf("without trust: %v", err)
	}
	p.confirmChange(v)
	relay.outcome(remote.SetupChanged)
	if v = p.changed(v.ID); v.State != changeDone {
		t.Errorf("changed: %+v", v)
	}

	trust()
	v = p.planChange(id, "codex")
	p.do("DELETE", "/api/ssh/machines/"+string(id), "", http.StatusNoContent, nil)
	if err := access(); !errors.Is(err, board.ErrMachineNotFound) {
		t.Errorf("removed: %v", err)
	}
	p.refused("POST", "/api/ssh/changes/"+v.ID+"/confirm", `{"token":"`+v.Confirm.Token+`"}`, http.StatusNotFound, "change_not_found")
	if sent := relay.sent(); !slices.Equal(sent, []string{"lab claude d1"}) {
		t.Errorf("sent %v", sent)
	}
}
