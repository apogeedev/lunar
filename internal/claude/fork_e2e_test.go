package claude

// The installed Claude Code's native fork, through the shared controller and
// the loopback model of e2e_test.go: two children of one ended run.
//
//	LUNAR_CLAUDE_E2E=1 go test -run E2E -v ./internal/claude

import (
	"context"
	"strings"
	"testing"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

// e2eChild forks source natively, waits for an empty composer without any
// model turn, sends said and ends the child. It returns the child and the
// first request the model got after said was sent.
func (e *e2e) e2eChild(key string, source runs.Run, said string) (runs.Run, string) {
	e.t.Helper()
	ctx := context.Background()
	// The baseline comes before Continue, so a request the child makes while
	// it starts counts against it.
	e.mu.Lock()
	calls := len(e.got)
	e.mu.Unlock()
	run, err := e.c.Continue(ctx, launch.Continuation{Key: key, CardID: source.CardID, SourceID: source.ID, Mode: runs.StartNative})
	if err != nil {
		e.t.Fatal(err)
	}
	e.run, e.sent = run, 0
	if run.ID == source.ID || run.Cwd != source.Cwd || run.Model != source.Model || run.Effort != source.Effort {
		e.t.Fatalf("child %+v of %+v", run, source)
	}
	v := e.until("ready", func(v launch.View) bool { return v.Run.State == runs.Ready || v.Trust != nil })
	if v.Trust != nil {
		if err := e.c.Trust(ctx, run.ID, v.Trust.ID); err != nil {
			e.t.Fatal(err)
		}
		e.until("ready", func(v launch.View) bool { return v.Run.State == runs.Ready })
	}
	e.mu.Lock()
	turns := len(e.got) - calls
	e.mu.Unlock()
	if turns != 0 || v.Queue != nil {
		e.t.Fatalf("%d model turns before the user spoke, queue %+v", turns, v.Queue)
	}
	e.mu.Lock()
	sent := len(e.raws)
	e.mu.Unlock()
	e.send(said)
	e.idle()
	e.mu.Lock()
	var request string
	if len(e.raws) > sent {
		request = e.raws[sent]
	}
	e.mu.Unlock()
	if request == "" {
		e.t.Fatalf("the model got no request after %s", said)
	}
	if _, err := e.c.End(ctx, run.ID); err != nil {
		e.t.Fatal(err)
	}
	e.c.Wait()
	run, err = e.m.Run(ctx, run.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return run, request
}

func (e *e2e) said(runID string) string {
	e.t.Helper()
	events, err := e.m.Events(context.Background(), runID, runs.Page{})
	if err != nil {
		e.t.Fatal(err)
	}
	var b strings.Builder
	for _, ev := range events {
		b.Write(ev.Payload)
		b.WriteByte('\n')
	}
	return b.String()
}

func TestE2ESiblingForks(t *testing.T) {
	e := startE2E(t, "PARENT-ASK")
	ctx := context.Background()
	e.trust()
	e.until("kicked off", func(v launch.View) bool { return v.Kickoff.State == runs.Delivered })
	e.idle()
	if _, err := e.c.End(ctx, e.run.ID); err != nil {
		t.Fatal(err)
	}
	e.c.Wait()
	parent, err := e.m.Run(ctx, e.run.ID)
	if err != nil || parent.RuntimeSession == "" {
		t.Fatalf("parent %+v, %v", parent, err)
	}
	archive := e.said(parent.ID)

	one, first := e.e2eChild("fork-1", parent, "CHILD-ONE")
	two, second := e.e2eChild("fork-2", parent, "CHILD-TWO")

	sessions := map[string]bool{parent.RuntimeSession: true, one.RuntimeSession: true, two.RuntimeSession: true}
	if len(sessions) != 3 || one.RuntimeSession == "" || two.RuntimeSession == "" {
		t.Fatalf("sessions: parent %q, children %q %q", parent.RuntimeSession, one.RuntimeSession, two.RuntimeSession)
	}
	for _, child := range []runs.Run{one, two} {
		if child.Lineage == nil || child.Lineage.ParentID != parent.ID || child.Lineage.Kind != runs.Native {
			t.Fatalf("lineage %+v", child.Lineage)
		}
	}
	// What each child's first turn gave the model: the parent's turn and its
	// own message, never its sibling's.
	if !strings.Contains(first, "PARENT-ASK") || !strings.Contains(first, "CHILD-ONE") || strings.Contains(first, "CHILD-TWO") {
		t.Fatalf("first child's request:\n%s", first)
	}
	if !strings.Contains(second, "PARENT-ASK") || !strings.Contains(second, "CHILD-TWO") || strings.Contains(second, "CHILD-ONE") {
		t.Fatalf("second child's request:\n%s", second)
	}
	// Each finalized child records only its own turn: neither the inherited
	// parent turn nor its sibling's.
	if got := e.said(one.ID); !strings.Contains(got, "CHILD-ONE") || strings.Contains(got, "CHILD-TWO") || strings.Contains(got, "PARENT-ASK") {
		t.Fatalf("first child's record:\n%s", got)
	}
	if got := e.said(two.ID); !strings.Contains(got, "CHILD-TWO") || strings.Contains(got, "CHILD-ONE") || strings.Contains(got, "PARENT-ASK") {
		t.Fatalf("second child's record:\n%s", got)
	}
	if e.said(parent.ID) != archive {
		t.Fatal("the parent's archive changed")
	}
}
