package main

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runtimes"
)

// labRuntimes is a machine on which claude has the version and models given, and
// codex is signed out.
func labRuntimes(version string, only []string, models ...string) remote.Readiness {
	claude := remote.RuntimeStatus{ID: "claude", State: remote.StateReady, Version: version, Served: true,
		Auth: remote.RuntimeAuth{State: remote.AuthSignedIn}, Models: remote.RuntimeModels{State: remote.ModelsReady}}
	for _, m := range models {
		claude.Models.Items = append(claude.Models.Items, remote.RuntimeModel{ID: m, Name: m, Efforts: []string{"low"}})
	}
	all := []remote.RuntimeStatus{claude, {ID: "codex", State: remote.StateSignedOut, Auth: remote.RuntimeAuth{State: remote.AuthSignedOut}}}
	return remote.Readiness{
		Tools: []remote.ToolStatus{{ID: "tmux", State: remote.StateReady}, {ID: "ps", State: remote.StateReady}},
		Runtimes: slices.DeleteFunc(all, func(r remote.RuntimeStatus) bool {
			return len(only) > 0 && !slices.Contains(only, r.ID)
		})}
}

func (l *sshLab) answer(fn func(ctx context.Context, destination string, only []string) (remote.Readiness, error)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.runtimes = fn
}

func (p *sshPage) addTo(destination string) sshSetupView {
	p.t.Helper()
	var v sshSetupView
	p.do("POST", "/api/ssh/setups", `{"destination":"`+destination+`","directory":"~/work/app"}`, http.StatusCreated, &v)
	return p.confirm(p.until(v.ID, setupConfirm), `"relay":true,"board":true`)
}

func (p *sshPage) runtimes(id board.MachineID, check bool) sshRuntimesView {
	p.t.Helper()
	method, path := "GET", "/api/ssh/machines/"+string(id)+"/runtimes"
	if check {
		method, path = "POST", path+"/check"
	}
	var v sshRuntimesView
	p.do(method, path, "", http.StatusOK, &v)
	if v.Machine != id {
		p.t.Fatalf("asked for %s, got %s", id, v.Machine)
	}
	return v
}

func versionOf(v sshRuntimesView) string {
	if v.Found == nil {
		return ""
	}
	return v.Found.Runtimes[0].Version
}

// TestSSHRuntimesOfEachMachine asks two machines at once, the first of which
// answers last: each answer stays with its machine, and none is this one's.
func TestSSHRuntimesOfEachMachine(t *testing.T) {
	l := newSSHLab(t)
	p := browserPage(t, t.TempDir(), l)
	one, two := p.addTo("one").Machine, p.addTo("two").Machine
	slow, asked := make(chan struct{}), make(chan struct{})
	l.answer(func(ctx context.Context, destination string, only []string) (remote.Readiness, error) {
		if destination == "one" {
			close(asked)
			<-slow
			return labRuntimes("1.1.1", only, "a"), nil
		}
		return labRuntimes("2.2.2", only, "b"), nil
	})
	if v := p.runtimes(one, false); v.Found != nil || v.Current || v.Checking || v.Problem != nil {
		t.Errorf("before a check: %+v", v)
	}
	type result struct {
		v   sshRuntimesView
		err error
	}
	first := make(chan result, 1)
	go func() {
		v, err := p.app.ssh.CheckRuntimes(context.Background(), one)
		first <- result{v, err}
	}()
	<-asked
	if v := p.runtimes(two, true); versionOf(v) != "2.2.2" || !v.Current || v.CheckedAt.IsZero() {
		t.Errorf("two: %+v", v)
	}
	if v := p.runtimes(one, false); !v.Checking || v.Found != nil {
		t.Errorf("one, while it is asked: %+v", v)
	}
	close(slow)
	if r := <-first; r.err != nil || r.v.Machine != one || versionOf(r.v) != "1.1.1" {
		t.Errorf("one: %+v", r)
	}
	if versionOf(p.runtimes(one, false)) != "1.1.1" || versionOf(p.runtimes(two, false)) != "2.2.2" {
		t.Error("the machines were mixed up")
	}
	var local runtimes.Snapshot
	p.do("GET", "/api/runtimes", "", http.StatusOK, &local)
	for _, r := range local.Runtimes {
		if r.Version.Value == "1.1.1" || r.Version.Value == "2.2.2" {
			t.Errorf("the local list has the remote %+v", r)
		}
	}
}

func TestSSHRuntimesCache(t *testing.T) {
	l := newSSHLab(t)
	p := browserPage(t, t.TempDir(), l)
	setup := p.addTo("lab")
	id := setup.Machine
	path := "/api/ssh/machines/" + string(id)

	// A relay from before these checks.
	if v := p.runtimes(id, true); v.Found != nil || v.Problem == nil || v.Problem.Code != "relay_outdated" || v.Problem.Remedy != "finish_conversations" {
		t.Errorf("old relay: %+v, problem %+v", v, v.Problem)
	}

	var asked atomic.Int32
	version := atomic.Value{}
	version.Store("1.0.0")
	l.answer(func(_ context.Context, _ string, only []string) (remote.Readiness, error) {
		asked.Add(1)
		return labRuntimes(version.Load().(string), only, "a"), nil
	})
	if v := p.runtimes(id, true); versionOf(v) != "1.0.0" || !v.Current || v.Problem != nil {
		t.Errorf("checked: %+v", v)
	}
	if p.runtimes(id, false); asked.Load() != 1 {
		t.Error("reading asked the machine")
	}

	// A refresh, or a change that Lunar made, ends what was known.
	version.Store("1.0.1")
	p.do("POST", path+"/refresh", "", http.StatusOK, nil)
	if v := p.runtimes(id, false); versionOf(v) != "1.0.0" || v.Current {
		t.Errorf("after a refresh: %+v", v)
	}
	if v := p.runtimes(id, true); versionOf(v) != "1.0.1" || !v.Current {
		t.Errorf("checked again: %+v", v)
	}

	// A check that a change overtook is not enough: the caller gets a later one.
	var once atomic.Bool
	l.answer(func(_ context.Context, _ string, only []string) (remote.Readiness, error) {
		if once.CompareAndSwap(false, true) {
			p.app.ssh.RuntimesChanged(id)
			return labRuntimes("stale", only), nil
		}
		return labRuntimes("fresh", only), nil
	})
	if v := p.runtimes(id, true); versionOf(v) != "fresh" || !v.Current {
		t.Errorf("overtaken: %+v", v)
	}

	// A failure leaves what was found, and so does a lost connection.
	l.answer(func(context.Context, string, []string) (remote.Readiness, error) {
		return remote.Readiness{}, context.DeadlineExceeded
	})
	if v := p.runtimes(id, true); versionOf(v) != "fresh" || v.Problem == nil || v.Problem.Code != "check_timeout" {
		t.Errorf("timed out: %+v, problem %+v", v, v.Problem)
	}
	lease, err := p.app.ssh.Lease(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	lease.Link().Close()
	lease.Release()
	l.write("down", "")
	if v := p.runtimes(id, false); v.Current || versionOf(v) != "fresh" {
		t.Errorf("disconnected: %+v", v)
	}
	p.do("POST", path+"/refresh", "", http.StatusOK, nil)
	if v := p.runtimes(id, true); v.Current || versionOf(v) != "fresh" || v.Problem == nil || v.Problem.Code != "unreachable" {
		t.Errorf("offline: %+v, problem %+v", v, v.Problem)
	}
	l.remove("down")

	// Another machine behind the alias has nothing of the first.
	l.write("host", "two.example")
	v := p.until(p.add("~/work/app").ID, setupConfirm)
	p.confirm(v, `"relay":true`)
	if v := p.runtimes(id, false); v.Found != nil || v.Problem != nil {
		t.Errorf("another machine: %+v", v)
	}

	p.do("DELETE", path, "", http.StatusNoContent, nil)
	p.refused("GET", path+"/runtimes", "", http.StatusNotFound, "machine_not_found")
	p.refused("POST", path+"/runtimes/check", "", http.StatusNotFound, "machine_not_found")
}

func TestSSHRuntimesNeedConsent(t *testing.T) {
	l := newSSHLab(t)
	p := browserPage(t, t.TempDir(), l)
	id := p.addTo("lab").Machine
	path := "/api/ssh/machines/" + string(id) + "/runtimes"
	if rec := call(p.h, "POST", path+"/check", p.binding, ""); rec.Code != http.StatusForbidden {
		t.Errorf("without a session: %d", rec.Code)
	}
	p.refused("POST", path+"/check", `{"only":["claude"]}`, http.StatusBadRequest, "invalid")
	if err := p.app.ssh.consent.Revoke(string(id)); err != nil {
		t.Fatal(err)
	}
	sessions := l.sessions()
	p.refused("GET", path, "", http.StatusConflict, "relay_consent_required")
	p.refused("POST", path+"/check", "", http.StatusConflict, "relay_consent_required")
	if l.sessions() != sessions {
		t.Error("contacted a machine without consent")
	}
}

// TestSSHCheckBeforeLaunch asks again whatever was known, and only of the
// runtime to be launched.
func TestSSHCheckBeforeLaunch(t *testing.T) {
	l := newSSHLab(t)
	p := browserPage(t, t.TempDir(), l)
	id := p.addTo("lab").Machine
	now := func(edit func(*remote.Readiness)) {
		l.answer(func(_ context.Context, _ string, only []string) (remote.Readiness, error) {
			r := labRuntimes("1.0.0", only, "a", "b")
			edit(&r)
			return r, nil
		})
	}
	now(func(*remote.Readiness) {})
	p.runtimes(id, true)
	lease, err := p.app.ssh.Lease(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	check := func(runtime, model, effort string, want error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		if err := p.app.ssh.CheckRuntime(ctx, id, lease, runtime, model, effort); !errors.Is(err, want) {
			t.Errorf("%s %q %q: %v, want %v", runtime, model, effort, err, want)
		}
	}
	check("claude", "", "", nil)
	check("claude", "b", "low", nil)
	check("claude", "c", "", ErrRuntimeChoice)
	check("claude", "a", "max", ErrRuntimeChoice)
	check("claude", "", "low", ErrRuntimeChoice)
	check("codex", "", "", ErrRuntimeNotReady)
	check("opencode", "", "", ErrRuntimeNotReady)
	if !p.runtimes(id, false).Current {
		t.Error("what was known still holds")
	}

	// The model went away since the page was shown.
	now(func(r *remote.Readiness) { r.Runtimes[0].Models.Items = r.Runtimes[0].Models.Items[:1] })
	check("claude", "b", "", ErrRuntimeChoice)
	if p.runtimes(id, false).Current {
		t.Error("what is shown no longer holds")
	}
	now(func(r *remote.Readiness) { r.Runtimes[0].Models = remote.RuntimeModels{State: remote.ModelsFailed} })
	check("claude", "b", "", nil)
	now(func(r *remote.Readiness) { r.Runtimes[0].Models.Items[0].EffortsTruncated = true })
	check("claude", "a", "max", nil)
	now(func(r *remote.Readiness) { r.Tools[0].State = remote.StateMissing })
	check("claude", "a", "", ErrToolNotReady)
	var nr *sshNotReady
	if err := p.app.ssh.CheckRuntime(t.Context(), id, lease, "claude", "", ""); !errors.As(err, &nr) || nr.ID != "tmux" || !strings.Contains(nr.Error(), "missing") {
		t.Errorf("without tmux: %v", err)
	}
	if status, code := sshErrorCode(nr); status != http.StatusConflict || code != "tool_not_ready" {
		t.Errorf("answered %d %s", status, code)
	}
}
