package boardhost

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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

func (l *lab) noteOn(from runs.Source, run runs.Run, card, operation, body string, queued bool) error {
	l.t.Helper()
	in := remote.BoardNote{Card: card, Body: []byte(body)}
	if queued {
		at := time.Now()
		in.Queued = &at
	}
	raw, _ := json.Marshal(in)
	ref := run.Remote.Ref(run.ID)
	r, err := l.serve(from, remote.Call{Op: remote.OpBoardNote, Operation: operation, Run: &ref, Args: raw})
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
	l.revoke()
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

// begin records a note as begun, as Lunar does just before it writes it.
func (l *lab) begin(run runs.Run, op, body string) {
	l.t.Helper()
	rec := runs.RemoteNote{Operation: op, Digest: digest(run.CardID, []byte(body))}
	notes, err := l.host.notes(l.t.Context(), run)
	if err != nil {
		l.t.Fatal(err)
	}
	for _, n := range notes {
		rec.After = max(rec.After, n.ID)
	}
	if err := l.runs.BeginRemoteNote(l.t.Context(), run.ID, rec); err != nil {
		l.t.Fatal(err)
	}
}

// write adds a note to the board and records nothing.
func (l *lab) write(run runs.Run, body string) {
	l.t.Helper()
	if _, err := l.host.run(l.t.Context(), run, remote.BoardArgs{Args: []string{"note", run.CardID, "--", body}}); err != nil {
		l.t.Fatal(err)
	}
}

// Lunar ended between recording a note as begun and recording it as added.
func TestANoteLeftBegunIsFoundOut(t *testing.T) {
	l := newLab(t, nil)
	run := l.card("c")
	send := func(op, body string) {
		t.Helper()
		if err := l.note(run, op, body, true); err != nil {
			t.Fatal(err)
		}
	}
	// It had reached the board.
	l.begin(run, "n1", "x")
	l.write(run, "x")
	l.restart()
	send("n1", "x")
	l.wantNotes(run, "x")

	// It had not, and there are notes with its text: the run's, from before, and
	// somebody else's, from after.
	l.begin(run, "n2", "x")
	l.do(l.reserve("other"), "", "note", run.CardID, "x")
	send("n2", "x")
	send("n2", "x")
	l.wantNotes(run, "x", "x", "x")

	// Another note, sent first, is not taken for it either.
	l.begin(run, "n3", "x")
	send("n4", "x")
	send("n3", "x")
	l.wantNotes(run, "x", "x", "x", "x", "x")

	// One that did arrive is reported as added, also when the run may write no more.
	l.begin(run, "n5", "z")
	l.write(run, "z")
	if _, err := l.runs.OrphanRemote(t.Context(), run.ID); err != nil {
		t.Fatal(err)
	}
	send("n5", "z")
	l.begin(run, "n6", "never")
	l.refused(l.note(run, "n6", "never", true), remote.CodeNotAuthorized, remote.NotApplied)
	l.wantNotes(run, "x", "x", "x", "x", "x", "z")
}

// A crash came before the write, and the run then writes the same words with an
// ordinary command, in whichever form, before its note is sent again.
func TestAnotherCommandsNoteIsNotTakenForOneLeftBegun(t *testing.T) {
	l := newLab(t, nil)
	for _, args := range [][]string{{"note", "ID", "--", "same"}, {"note", "ID", "same"}, {"note", "--stdin=1", "ID"}, {"close", "ID", "same"}} {
		for _, reached := range []bool{false, true} {
			run := l.card(strings.Join(args, "_") + fmt.Sprint(reached))
			want := []string{"same", "same"}
			l.begin(run, "queued", "same")
			if reached {
				l.write(run, "same")
			}
			l.restart()
			cmd := slices.Clone(args)
			cmd[slices.Index(cmd, "ID")] = run.CardID
			if r := l.do(run, "same", cmd...); r.Exit != 0 {
				t.Fatalf("%q: %+v", args, r)
			}
			for range 2 {
				if err := l.note(run, "queued", "same", true); err != nil {
					t.Fatal(err)
				}
			}
			t.Log(args, reached)
			l.wantNotes(run, want...)
		}
	}
}

// Two Lunar processes of one data root do not write for a run at once.
func TestNotesAreWrittenByOneProcessAtATime(t *testing.T) {
	l := newLab(t, func(c *Config) { c.Timeout = 300 * time.Millisecond })
	run := l.card("c")
	other, err := runs.Open(t.Context(), l.root, runs.Options{SocketDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	release, err := other.LockRemoteNotes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	l.refused(l.note(run, "n1", "x", true), remote.CodeBusy, remote.NotApplied)
	_, err = l.serve(here, l.call(run.Remote.Ref(run.ID), "", "note", run.CardID, "x"))
	l.refused(err, remote.CodeBusy, remote.NotApplied)
	release()
	if err := l.note(run, "n1", "x", true); err != nil {
		t.Fatal(err)
	}
	l.wantNotes(run, "x")
}

// The trust is taken back and given again while the relay is away, so that nobody
// asks in between.
func TestNewTrustIsNotForNotesQueuedBefore(t *testing.T) {
	for name, between := range map[string]func(*lab){"running": func(*lab) {}, "restarted": (*lab).restart} {
		t.Run(name, func(t *testing.T) {
			l := newLab(t, nil)
			run := l.card("c")
			l.begin(run, "arrived", "on the board")
			l.write(run, "on the board")
			l.revoke()
			between(l)
			l.trust()
			between(l)

			for range 2 {
				l.refused(l.note(run, "unseen", "my findings", true), remote.CodeNotAuthorized, remote.NotApplied)
			}
			if err := l.note(run, "arrived", "on the board", true); err != nil {
				t.Fatalf("a note that was added before: %v", err)
			}
			for _, args := range [][]string{{"list"}, {"note", run.CardID, "--", "later"}} {
				_, err := l.serve(here, l.call(run.Remote.Ref(run.ID), "", args...))
				l.refused(err, remote.CodeNotAuthorized, remote.NotApplied)
			}
			got := l.notices(run)
			if len(got) != 1 || !strings.Contains(got[0], "my findings") || !strings.Contains(got[0], "taken back") {
				t.Fatalf("notices %q", got)
			}
			l.wantNotes(run, "on the board")

			// A session started since then has access.
			next := l.card("next")
			if err := l.note(next, "n1", "fresh", true); err != nil {
				t.Fatal(err)
			}
			l.wantNotes(next, "fresh")
		})
	}
	// Nor has a run any access that was reserved without a trust.
	l := newLab(t, nil)
	l.revoke()
	run := l.reserve("card1")
	l.trust()
	_, err := l.serve(here, l.call(run.Remote.Ref(run.ID), "", "list"))
	l.refused(err, remote.CodeNotAuthorized, remote.NotApplied)
}

func TestARefusedNoteStaysRefusedAndIsShown(t *testing.T) {
	l := newLab(t, nil)
	untrusted := l.card("untrusted")
	l.revoke()
	// Its agent waits for this answer and is told.
	l.refused(l.note(untrusted, "direct", "told", false), remote.CodeNotAuthorized, remote.NotApplied)
	for range 2 {
		l.refused(l.note(untrusted, "n1", "my findings", true), remote.CodeNotAuthorized, remote.NotApplied)
	}
	l.trust()
	// New trust is not for what was refused.
	l.refused(l.note(untrusted, "n1", "my findings", true), remote.CodeNotAuthorized, remote.NotApplied)
	l.wantNotes(untrusted)
	got := l.notices(untrusted)
	if len(got) != 1 || !strings.Contains(got[0], "my findings") || !strings.Contains(got[0], untrusted.CardID) || !strings.Contains(got[0], "does not trust") {
		t.Fatalf("notices %q", got)
	}

	run := l.card("c")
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
	if got := l.notices(run); len(got) != 3 || !strings.Contains(got[2], "removed") {
		t.Fatalf("notices %q", got)
	}

	// Another relay cannot write to the run's transcript either.
	other := runs.Source{Relay: remote.Identity{Installation: here.Relay.Installation, Machine: "m2"}, Identity: here.Identity}
	l.refused(l.noteOn(other, run, run.CardID, "n7", "from elsewhere", true), remote.CodeNotAuthorized, remote.NotApplied)
	if got := l.notices(run); len(got) != 3 {
		t.Fatalf("notices %q", got)
	}
}

// The machine that a destination has come to lead to goes by the same IDs. It
// neither reads the card of a run of the one before, nor learns, settles or refuses
// that run's notes, which wait for the machine that has them.
func TestAnotherMachineHasNothingOfTheRunsNotes(t *testing.T) {
	l := newLab(t, nil)
	run := l.card("c")
	if err := l.note(run, "n1", "added", true); err != nil {
		t.Fatal(err)
	}
	l.begin(run, "n2", "begun")
	l.write(run, "begun")
	for name, from := range map[string]runs.Source{
		"another account": {Relay: here.Relay, Identity: "r2"},
		"not verified":    {Relay: here.Relay},
	} {
		ref := run.Remote.Ref(run.ID)
		_, err := l.serve(from, remote.Call{Op: remote.OpBoardContext, Run: &ref})
		l.refused(err, remote.CodeNotAuthorized, remote.NotApplied)
		for op, body := range map[string]string{"n1": "added", "n2": "begun", "n3": "waiting"} {
			if err := l.noteOn(from, run, run.CardID, op, body, true); err == nil {
				t.Fatalf("%s: %s was accepted", name, op)
			} else {
				l.refused(err, remote.CodeNotAuthorized, remote.NotApplied)
			}
		}
		if begun, err := l.runs.BegunRemoteNotes(t.Context(), run.ID); err != nil || len(begun) != 1 {
			t.Fatalf("%s: begun notes %+v, %v", name, begun, err)
		}
		if _, err := l.runs.RemoteNote(t.Context(), run.ID, "n3"); !errors.Is(err, runs.ErrNotFound) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if got := l.notices(run); len(got) != 0 {
		t.Fatalf("notices %q", got)
	}
	for op, body := range map[string]string{"n1": "added", "n2": "begun"} {
		if err := l.note(run, op, body, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.note(run, "n3", "waiting", true); err != nil {
		t.Fatal(err)
	}
	l.wantNotes(run, "added", "begun", "waiting")
}
