//go:build integration

package opencode

import (
	"strings"
	"testing"

	"lunar/internal/launch"
	"lunar/internal/runs"
)

// TestIntegrationOpenCodeSiblingForks forks one ended run of the installed
// opencode twice through the owned server's session fork, with the loopback
// model and a disposable profile. Each child opens with no model turn and a
// session of its own; neither the model's input nor the child's record holds
// its sibling's message.
func TestIntegrationOpenCodeSiblingForks(t *testing.T) {
	w := newWorld(t)
	parent := w.launch("PARENT-TURN")
	w.until(parent.ID, "the kickoff", func(v launch.View, events string) bool {
		return v.Kickoff.State == runs.Delivered && strings.Contains(events, "Hello world") && strings.Contains(events, idle)
	})
	if _, err := w.control.End(w.ctx, parent.ID); err != nil {
		t.Fatal(err)
	}
	w.control.Wait()
	parent, err := w.agents.Run(w.ctx, parent.ID)
	if err != nil || parent.RuntimeSession == "" {
		t.Fatalf("parent %+v, %v", parent, err)
	}
	archive := w.events(parent.ID)

	child := func(key, said string) (runs.Run, string) {
		t.Helper()
		// The baseline comes before Continue, so a request the child makes
		// while it starts counts against it.
		before := len(w.model.seen())
		run, err := w.control.Continue(w.ctx, launch.Continuation{Key: key, CardID: parent.CardID, SourceID: parent.ID, Mode: runs.StartNative})
		if err != nil {
			t.Fatal(err)
		}
		if run.Model != parent.Model || run.Effort != parent.Effort || run.Cwd != parent.Cwd {
			t.Fatalf("child %+v of %+v", run, parent)
		}
		v := w.until(run.ID, "ready", func(v launch.View, _ string) bool { return v.Run.State == runs.Ready })
		if len(w.model.seen()) != before || v.Queue != nil {
			t.Fatalf("a model turn before the user spoke, queue %+v", v.Queue)
		}
		if err := w.control.Send(w.ctx, run.ID, launch.Input{ID: "m1", Text: said}); err != nil {
			t.Fatal(err)
		}
		w.until(run.ID, said, func(v launch.View, events string) bool {
			return v.Queue != nil && v.Queue.State == runs.Delivered && strings.Contains(events, said) && strings.Contains(events, "Hello world")
		})
		request := w.model.seen()[before:]
		events := w.events(run.ID)
		if _, err := w.control.End(w.ctx, run.ID); err != nil {
			t.Fatal(err)
		}
		w.control.Wait()
		if run, err = w.agents.Run(w.ctx, run.ID); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(request, "PARENT-TURN") || !strings.Contains(request, said) {
			t.Fatalf("the model was not given the fork's history and %s:\n%s", said, request)
		}
		return run, request + "\n" + events
	}
	one, first := child("fork-1", "CHILD-ONE")
	two, second := child("fork-2", "CHILD-TWO")
	sessions := map[string]bool{parent.RuntimeSession: true, one.RuntimeSession: true, two.RuntimeSession: true}
	if len(sessions) != 3 || one.RuntimeSession == "" || two.RuntimeSession == "" {
		t.Fatalf("sessions: parent %q, children %q %q", parent.RuntimeSession, one.RuntimeSession, two.RuntimeSession)
	}
	if strings.Contains(first, "CHILD-TWO") || strings.Contains(second, "CHILD-ONE") {
		t.Fatalf("a sibling's turn leaked:\n%s\n---\n%s", first, second)
	}
	for _, id := range []string{one.ID, two.ID} {
		if strings.Contains(w.events(id), "PARENT-TURN") {
			t.Fatalf("a child recorded its inherited history:\n%s", w.events(id))
		}
	}
	if w.events(parent.ID) != archive {
		t.Fatal("the parent's archive changed")
	}
}
