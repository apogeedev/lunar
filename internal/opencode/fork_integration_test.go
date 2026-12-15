//go:build integration

package opencode

import (
	"strings"
	"testing"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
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

	// child forks the parent, waits for an empty composer without any model
	// turn, sends said and ends the child. It returns the child and the first
	// request the model got after said was sent.
	child := func(key, said string) (runs.Run, string) {
		t.Helper()
		// The baseline comes before Continue, so a request the child makes
		// while it starts counts against it.
		before := w.model.count()
		run, err := w.control.Continue(w.ctx, launch.Continuation{Key: key, CardID: parent.CardID, SourceID: parent.ID, Mode: runs.StartNative})
		if err != nil {
			t.Fatal(err)
		}
		if run.Model != parent.Model || run.Effort != parent.Effort || run.Cwd != parent.Cwd {
			t.Fatalf("child %+v of %+v", run, parent)
		}
		v := w.until(run.ID, "ready", func(v launch.View, _ string) bool { return v.Run.State == runs.Ready })
		if w.model.count() != before || v.Queue != nil {
			t.Fatalf("%d model turns before the user spoke, queue %+v", w.model.count()-before, v.Queue)
		}
		if err := w.control.Send(w.ctx, run.ID, launch.Input{ID: "m1", Text: said}); err != nil {
			t.Fatal(err)
		}
		w.until(run.ID, said, func(v launch.View, events string) bool {
			return v.Queue != nil && v.Queue.State == runs.Delivered && strings.Contains(events, said) && strings.Contains(events, "Hello world")
		})
		// The first request after the send, by index: a later request cannot
		// stand in for it.
		request := w.model.request(before)
		if request == "" {
			t.Fatalf("the model got no request after %s", said)
		}
		if _, err := w.control.End(w.ctx, run.ID); err != nil {
			t.Fatal(err)
		}
		w.control.Wait()
		if run, err = w.agents.Run(w.ctx, run.ID); err != nil {
			t.Fatal(err)
		}
		return run, request
	}
	one, first := child("fork-1", "CHILD-ONE")
	two, second := child("fork-2", "CHILD-TWO")
	sessions := map[string]bool{parent.RuntimeSession: true, one.RuntimeSession: true, two.RuntimeSession: true}
	if len(sessions) != 3 || one.RuntimeSession == "" || two.RuntimeSession == "" {
		t.Fatalf("sessions: parent %q, children %q %q", parent.RuntimeSession, one.RuntimeSession, two.RuntimeSession)
	}
	// What each child's first turn gave the model: the parent's turn and its
	// own message, never its sibling's.
	if !strings.Contains(first, "PARENT-TURN") || !strings.Contains(first, "CHILD-ONE") || strings.Contains(first, "CHILD-TWO") {
		t.Fatalf("first child's request:\n%s", first)
	}
	if !strings.Contains(second, "PARENT-TURN") || !strings.Contains(second, "CHILD-TWO") || strings.Contains(second, "CHILD-ONE") {
		t.Fatalf("second child's request:\n%s", second)
	}
	// Each finalized child records only its own turn: neither the inherited
	// parent turn nor its sibling's.
	if got := w.events(one.ID); !strings.Contains(got, "CHILD-ONE") || strings.Contains(got, "CHILD-TWO") || strings.Contains(got, "PARENT-TURN") {
		t.Fatalf("first child's record:\n%s", got)
	}
	if got := w.events(two.ID); !strings.Contains(got, "CHILD-TWO") || strings.Contains(got, "CHILD-ONE") || strings.Contains(got, "PARENT-TURN") {
		t.Fatalf("second child's record:\n%s", got)
	}
	if w.events(parent.ID) != archive {
		t.Fatal("the parent's archive changed")
	}
}
