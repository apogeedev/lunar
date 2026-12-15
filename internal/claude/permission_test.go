package claude

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

// An allowed tool may run far longer than an answer is waited for. The screen
// moving on shows that the choice was taken; the keys alone do not.
func TestAllowedToolResultComesLater(t *testing.T) {
	dialog := permissionScreen("make", 0, "Yes", "No")
	running := composer("", "esc to interrupt")
	for name, tc := range map[string]struct {
		after string
		taken bool
	}{
		"running":            {running, true},
		"the next dialog":    {permissionScreen("make clean", 0, "Yes", "No"), true},
		"laid out anew":      {strings.Replace(dialog, " make", " │ ma\n │ ke", 1), false},
		"unrecorded dialog":  {permissionScreen("make install", 0, "Yes", "No"), false},
		"key dropped":        {dialog, false},
		"options redrawn":    {permissionScreen("make", 0, "Yes", "Yes, always", "No"), false},
		"dialog to come":     {"  Waiting for permission…\n" + rule + "\n❯ \n" + rule, false},
		"no turn is running": {composer("", "x"), false},
	} {
		r := newRig(t)
		r.use("p1", "Bash", map[string]string{"command": "make"})
		r.hook("PermissionRequest", map[string]any{"tool_name": "Bash", "tool_input": map[string]string{"command": "make"}})
		r.observe(dialog)
		request := json.RawMessage(r.of(runs.EventRequest)[0])
		if name == "laid out anew" && tc.after == dialog {
			t.Fatal("the reflow fixture changed nothing")
		}
		p := &pane{frame: dialog, react: func(p *pane, _ string) {
			if name == "the next dialog" {
				r.use("p2", "Bash", map[string]string{"command": "make clean"})
			}
			p.frame = tc.after
		}}
		err := r.a.Respond(context.Background(), r.run, p, request, launch.Answer{Outcome: "Yes"})
		if tc.taken != (err == nil) || !tc.taken && (!errors.Is(err, launch.ErrUnconfirmed) || errors.Is(err, runs.ErrNotSent)) {
			t.Error(name, err)
			continue
		}
		r.observe(running)
		if resolved := r.of(runs.EventResolved); tc.taken != (len(resolved) == 1) || tc.taken && !strings.Contains(resolved[0], `"outcome":"allowed"`) {
			t.Error(name, resolved)
		}
		if !tc.taken {
			continue
		}
		// A late click finds the same command asked about again.
		late := &pane{frame: dialog}
		if err := r.a.Respond(context.Background(), r.run, late, request, launch.Answer{Outcome: "Yes"}); !errors.Is(err, launch.ErrStale) || len(late.got) != 0 {
			t.Error(name, "late:", err, late.got)
		}
		r.result("p1", "done", false)
		r.observe(running)
		if resolved := r.of(runs.EventResolved); len(resolved) != 1 {
			t.Error(name, resolved)
		}
	}
}

// A refusal is only confirmed by its record.
func TestRefusalNeedsItsResult(t *testing.T) {
	r := newRig(t)
	request := r.ask("p1", map[string]string{"command": "make"})
	p := &pane{frame: permissionScreen("make", 1, "Yes", "No"), react: func(p *pane, _ string) { p.frame = composer("", "esc to interrupt") }}
	if err := r.a.Respond(context.Background(), r.run, p, request, launch.Answer{Outcome: "No"}); !errors.Is(err, launch.ErrUnconfirmed) {
		t.Fatal(err)
	}
}

// The next request may read exactly like the one just allowed. A new permission
// hook and a second call tell them apart; either alone does not.
func TestIdenticalNextPermission(t *testing.T) {
	input := map[string]string{"command": "make"}
	dialog := permissionScreen("make", 0, "Yes", "No")
	for name, tc := range map[string]struct {
		agent, asker  string
		second, asked bool
	}{
		"the session's":      {"", "", true, true},
		"a subagent's":       {"a", "a", true, true},
		"only recorded":      {"", "", true, false},
		"no second call":     {"", "", false, true},
		"another's question": {"", "b", true, true},
	} {
		r := newRig(t)
		hook := func(event, agent, id string) {
			r.hook(event, map[string]any{"tool_name": "Bash", "tool_input": input, "agent_id": agent, "tool_use_id": id})
		}
		call := func(id string) {
			if tc.agent == "a" {
				hook("PreToolUse", tc.agent, id)
			} else {
				r.use(id, "Bash", input)
			}
		}
		call("p1")
		hook("PermissionRequest", tc.agent, "")
		r.observe(dialog)
		first := json.RawMessage(r.of(runs.EventRequest)[0])
		p := &pane{frame: dialog, react: func(*pane, string) {
			if tc.second {
				call("p2")
			}
			if tc.asked {
				hook("PermissionRequest", tc.asker, "")
			}
		}}
		err := r.a.Respond(context.Background(), r.run, p, first, launch.Answer{Outcome: "Yes"})
		if !tc.second || !tc.asked || tc.asker != tc.agent {
			if !errors.Is(err, launch.ErrUnconfirmed) {
				t.Error(name, err)
			}
			continue
		}
		if err != nil {
			t.Fatal(name, err)
		}
		seen := r.observe(dialog)
		if resolved := r.of(runs.EventResolved); len(resolved) != 1 || !strings.Contains(resolved[0], `"id":"p1"`) {
			t.Fatal(resolved)
		}
		if seen.SelectorRequestID != "p2" {
			t.Fatal("the second request is not offered:", seen.SelectorRequestID)
		}
		late := &pane{frame: dialog}
		if err := r.a.Respond(context.Background(), r.run, late, first, launch.Answer{Outcome: "Yes"}); !errors.Is(err, launch.ErrStale) || len(late.got) != 0 {
			t.Fatal("late:", err, late.got)
		}
	}
}

// An approval given under a temporary ID is of that one call, also after its
// hooks are gone and the same subagent makes the same call again.
func TestEarlyApprovalIsOfOneCall(t *testing.T) {
	input := map[string]string{"command": "make"}
	dialog := permissionScreen("make", 0, "Yes", "No")
	running := composer("", "esc to interrupt")
	fields := func(id string) map[string]any {
		return map[string]any{"tool_name": "Bash", "tool_input": input, "agent_id": "sub", "tool_use_id": id}
	}
	// The real ID may be learned before or after the approval is observed.
	for _, idFirst := range []bool{true, false} {
		r := newRig(t)
		r.hook("PermissionRequest", fields(""))
		r.observe(dialog)
		request := json.RawMessage(r.of(runs.EventRequest)[0])
		p := &pane{frame: dialog, react: func(p *pane, _ string) { p.frame = running }}
		if err := r.a.Respond(context.Background(), r.run, p, request, launch.Answer{Outcome: "Yes"}); err != nil {
			t.Fatal(err)
		}
		if !idFirst {
			r.observe(running)
		}
		r.hook("PreToolUse", fields("p1"))
		r.observe(running)
		r.hook("PostToolUse", fields("p1"))
		r.observe(running)
		r.observe(running) // removes the hooks read
		before := len(r.of(runs.EventResolved))
		r.hook("PreToolUse", fields("p2"))
		r.hook("PermissionRequest", fields(""))
		for range 2 {
			if seen := r.observe(dialog); seen.SelectorRequestID != "p2" {
				t.Fatal(idFirst, "p2 is not offered:", seen.SelectorRequestID)
			}
		}
		if resolved := r.of(runs.EventResolved); before != 1 || len(resolved) != before {
			t.Fatal(idFirst, resolved)
		}
	}
}
