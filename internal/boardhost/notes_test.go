package boardhost

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

// card makes a card on the board and a run reserved for it.
func (l *lab) card(title string) runs.Run {
	l.t.Helper()
	maker := l.reserve("maker-" + title)
	r := l.do(maker, "", "create", title, "--description", "about "+title, "--json")
	var c struct{ ID string }
	if json.Unmarshal(r.Stdout, &c) != nil || c.ID == "" {
		l.t.Fatalf("%+v", r)
	}
	return l.reserve(c.ID)
}

func (l *lab) note(run runs.Run, operation, body string, queued bool) error {
	l.t.Helper()
	return l.noteOn(here, run, run.CardID, operation, body, queued)
}

func (l *lab) noteOn(id remote.Identity, run runs.Run, card, operation, body string, queued bool) error {
	l.t.Helper()
	in := remote.BoardNote{Card: card, Body: []byte(body)}
	if queued {
		at := time.Now()
		in.Queued = &at
	}
	raw, _ := json.Marshal(in)
	ref := run.Remote.Ref(run.ID)
	r, err := l.serve(id, remote.Call{Op: remote.OpBoardNote, Operation: operation, Run: &ref, Args: raw})
	if err == nil && r.Exit != 0 {
		return errors.New(string(r.Stderr))
	}
	return err
}

// bodies are the notes of a run's card, in order.
func (l *lab) bodies(run runs.Run) (out []string) {
	l.t.Helper()
	var card struct {
		Notes []struct{ Body, Author string }
	}
	r := l.do(l.reserve("reader"), "", "show", run.CardID, "--json")
	if err := json.Unmarshal(r.Stdout, &card); err != nil {
		l.t.Fatalf("%v: %+v", err, r)
	}
	for _, n := range card.Notes {
		out = append(out, n.Body)
	}
	return out
}

func (l *lab) wantNotes(run runs.Run, want ...string) {
	l.t.Helper()
	if got := l.bodies(run); strings.Join(got, "|") != strings.Join(want, "|") {
		l.t.Fatalf("notes %q, want %q", got, want)
	}
}

// notices are what a run's transcript says of its notes.
func (l *lab) notices(run runs.Run) (out []string) {
	l.t.Helper()
	events, err := l.runs.Events(l.t.Context(), run.ID, runs.Page{})
	if err != nil {
		l.t.Fatal(err)
	}
	for _, ev := range events {
		var p struct{ Text string }
		json.Unmarshal(ev.Payload, &p)
		if ev.Kind == "notice" {
			out = append(out, p.Text)
		}
	}
	return out
}

func (l *lab) trust(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refusal = err
}

func TestContextIsTheRunsOwnCard(t *testing.T) {
	l := newLab(t, nil)
	run, other := l.card("mine"), l.card("theirs")
	read := func() (c remote.BoardContext, err error) {
		ref := run.Remote.Ref(run.ID)
		reply, err := l.host.Handler(here).ServeCall(t.Context(), remote.Call{Op: remote.OpBoardContext, Run: &ref})
		if err == nil {
			err = json.Unmarshal(reply.Result, &c)
		}
		return c, err
	}
	c, err := read()
	if err != nil || c.Card != run.CardID || c.Removed || len(c.Outputs) != 4 {
		t.Fatalf("%+v, %v", c, err)
	}
	for _, o := range c.Outputs {
		if live := l.do(run, "", o.Args...); string(live.Stdout) != string(o.Stdout) {
			t.Errorf("%q is not what bdd says", o.Args)
		}
		if strings.Contains(string(o.Stdout), "theirs") || strings.Contains(string(o.Stdout), other.CardID) {
			t.Errorf("%q tells of another card", o.Args)
		}
	}
	l.do(other, "", "delete", run.CardID, "--force")
	if c, err := read(); err != nil || !c.Removed || len(c.Outputs) != 0 {
		t.Fatalf("removed: %+v, %v", c, err)
	}
	l.trust(errors.New("revoked"))
	_, err = read()
	l.refused(err, remote.CodeNotAuthorized, remote.NotApplied)
}

func TestANoteIsAddedOncePerOperation(t *testing.T) {
	l := newLab(t, nil)
	run := l.card("c")
	for _, op := range []string{"n1", "n2", "n1", "n2", "n1"} {
		if err := l.note(run, op, "same words", op == "n2"); err != nil {
			t.Fatal(err)
		}
	}
	l.wantNotes(run, "same words", "same words")
	l.refused(l.note(run, "n1", "other words", true), remote.CodeOperationReused, remote.Unknown)

	// Another Lunar process remembers.
	l.host.Close()
	l.host = New(l.host.cfg)
	t.Cleanup(l.host.Close)
	if err := l.note(run, "n1", "same words", true); err != nil {
		t.Fatal(err)
	}
	l.wantNotes(run, "same words", "same words")
	if len(l.notices(run)) != 0 {
		t.Error("a note that was added is told of as refused")
	}
}

// Lunar ended between recording a note as begun and recording it as added.
func TestANoteLeftBegunIsFoundOut(t *testing.T) {
	l := newLab(t, nil)
	run := l.card("c")
	begin := func(op, body string) {
		t.Helper()
		rec := runs.RemoteNote{Operation: op, Digest: digest(remote.BoardNote{Card: run.CardID, Body: []byte(body)})}
		if err := l.runs.BeginRemoteNote(t.Context(), run.ID, rec); err != nil {
			t.Fatal(err)
		}
	}
	// Two with the same text, of which one reached the board.
	begin("n1", "x")
	begin("n2", "x")
	l.do(run, "x", "note", run.CardID, "--stdin")
	for _, op := range []string{"n2", "n1", "n2", "n1"} {
		if err := l.note(run, op, "x", true); err != nil {
			t.Fatal(err)
		}
	}
	l.wantNotes(run, "x", "x")

	// Someone else's note with that text is not the run's.
	begin("n3", "y")
	l.do(l.reserve("other"), "", "note", run.CardID, "y")
	if err := l.note(run, "n3", "y", true); err != nil {
		t.Fatal(err)
	}
	l.wantNotes(run, "x", "x", "y", "y")

	// One that did arrive is reported as added, also when the run may write no more.
	begin("n4", "z")
	begin("n5", "never")
	l.do(run, "", "note", run.CardID, "z")
	if _, err := l.runs.OrphanRemote(t.Context(), run.ID); err != nil {
		t.Fatal(err)
	}
	if err := l.note(run, "n4", "z", true); err != nil {
		t.Fatal(err)
	}
	l.refused(l.note(run, "n5", "never", true), remote.CodeNotAuthorized, remote.NotApplied)
	l.wantNotes(run, "x", "x", "y", "y", "z")
}

func TestARefusedNoteStaysRefusedAndIsShown(t *testing.T) {
	l := newLab(t, nil)
	run := l.card("c")
	l.trust(errors.New("revoked"))
	// Its agent waits for this answer and is told.
	l.refused(l.note(run, "direct", "told", false), remote.CodeNotAuthorized, remote.NotApplied)
	for range 2 {
		l.refused(l.note(run, "n1", "my findings", true), remote.CodeNotAuthorized, remote.NotApplied)
	}
	l.trust(nil)
	// New trust is not for what was refused.
	l.refused(l.note(run, "n1", "my findings", true), remote.CodeNotAuthorized, remote.NotApplied)
	l.wantNotes(run)
	got := l.notices(run)
	if len(got) != 1 || !strings.Contains(got[0], "my findings") || !strings.Contains(got[0], run.CardID) || !strings.Contains(got[0], "does not trust") {
		t.Fatalf("notices %q", got)
	}

	l.refused(l.noteOn(here, run, "lab-other", "n2", "astray", true), remote.CodeInvalidArgs, remote.NotApplied)
	l.refused(l.note(run, "n3", "", true), remote.CodeInvalidArgs, remote.NotApplied)
	if err := l.note(run, "n4", "kept", true); err != nil {
		t.Fatal(err)
	}
	l.wantNotes(run, "kept")
	l.do(run, "", "delete", run.CardID, "--force")
	l.refused(l.note(run, "n5", "too late", true), remote.CodeNotFound, remote.NotApplied)
	if err := l.note(run, "n6", "too late", false); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("a direct note to a removed card: %v", err)
	}
	if got := l.notices(run); len(got) != 4 || !strings.Contains(got[3], "removed") {
		t.Fatalf("notices %q", got)
	}

	// Another relay cannot write to the run's transcript either.
	other := remote.Identity{Installation: here.Installation, Machine: "m2"}
	l.refused(l.noteOn(other, run, run.CardID, "n7", "from elsewhere", true), remote.CodeNotAuthorized, remote.NotApplied)
	if got := l.notices(run); len(got) != 4 {
		t.Fatalf("notices %q", got)
	}
}
