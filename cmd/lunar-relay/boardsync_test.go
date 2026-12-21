package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/bdd/cli"

	"github.com/apogeedev/lunar/internal/boardhost"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

// create makes a card on the board itself.
func (d *desk) create(title, description string) string {
	d.t.Helper()
	var c struct{ ID string }
	if out := d.here("create", title, "--description", description, "--json"); json.Unmarshal([]byte(out), &c) != nil || c.ID == "" {
		d.t.Fatalf("create: %s", out)
	}
	return c.ID
}

type cardNote struct{ Body, Author string }

// notes are the bodies of a card's notes on the board, in order.
func (d *desk) notes(card string) (bodies []string, all []cardNote) {
	d.t.Helper()
	var c struct{ Notes []cardNote }
	if out := d.here("show", card, "--json"); json.Unmarshal([]byte(out), &c) != nil {
		d.t.Fatalf("show: %s", out)
	}
	for _, n := range c.Notes {
		bodies = append(bodies, n.Body)
	}
	return bodies, c.Notes
}

func (d *desk) waitNotes(card string, want ...string) {
	d.t.Helper()
	var got []string
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if got, _ = d.notes(card); slices.Equal(got, want) {
			return
		}
	}
	d.t.Fatalf("the card has notes %q, want %q", got, want)
}

func (d *desk) setTrust(on bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.trust = ""
	if on {
		d.grants++
		d.trust = fmt.Sprint("trust", d.grants)
	}
	d.trusted = d.trust // what reserve starts runs under
}

func (d *desk) onNote(f func(context.Context)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.afterNote = f
}

// kept is whether the relay has a text: in its files, or in the copies and notes in
// its journal, which are encoded there.
func (d *desk) kept(text string) bool {
	d.t.Helper()
	db, err := sql.Open("sqlite", d.l.Journal)
	if err != nil {
		d.t.Fatal(err)
	}
	defer db.Close()
	db.Exec(`PRAGMA busy_timeout = 5000`)
	rows, err := db.Query(`SELECT data FROM board_copies UNION ALL SELECT data FROM board_notes`)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	all := ""
	for rows.Next() {
		var data []byte
		var c remote.BoardContext
		var n remote.BoardNote
		if err := rows.Scan(&data); err != nil {
			d.t.Fatal(err)
		}
		json.Unmarshal(data, &c)
		json.Unmarshal(data, &n)
		all += string(data) + string(n.Body)
		for _, o := range c.Outputs {
			all += string(o.Stdout)
		}
	}
	if err := rows.Err(); err != nil {
		d.t.Fatal(err)
	}
	for _, path := range []string{d.l.Journal, d.l.Journal + "-journal", d.l.Log} {
		data, _ := os.ReadFile(path)
		all += string(data)
	}
	return strings.Contains(all, text)
}

func (d *desk) finish(l *link, list ...runs.Run) {
	d.t.Helper()
	for i, run := range list {
		reply, err := l.stop(run, fmt.Sprintf("stop-%d", i))
		decode(d.t, reply, err)
	}
}

// offlineShow reads the run's card without a controller, and what marks it.
func (d *desk) offlineShow(run runs.Run) (description string, pending []string) {
	d.t.Helper()
	o := d.bdd(run, "", "show", run.CardID, "--json")
	var c struct {
		ID, Description string
		Lunar           struct {
			Stale   bool
			AsOf    time.Time `json:"as_of"`
			Pending []struct{ Operation, Body string }
		}
	}
	o.stdout = strings.Replace(o.stdout, `"pending_notes"`, `"pending"`, 1)
	if err := json.Unmarshal([]byte(o.stdout), &c); err != nil || o.exit != 0 || c.ID != run.CardID || !c.Lunar.Stale || c.Lunar.AsOf.IsZero() ||
		!strings.Contains(o.stderr, "out of date") {
		d.t.Fatalf("offline show: %v\n%+v", err, o)
	}
	seen := map[string]bool{}
	for _, n := range c.Lunar.Pending {
		if n.Operation == "" || seen[n.Operation] {
			d.t.Errorf("operation %q of a pending note is not its own", n.Operation)
		}
		seen[n.Operation] = true
		pending = append(pending, n.Body)
	}
	return c.Description, pending
}

func TestStartContextIsReadOffline(t *testing.T) {
	t.Parallel()
	d := newMachine(t).desk()
	initBoard(t, d.work, "repo") // the repository's tracker
	card, other := d.create("my card", "the plan"), d.create("somebody else's card", "not for this machine")
	d.here("rune", "set", "conventions/main", "--kind", "conventions", "--title", "rules", "--prime", "required", "--body", "always test")
	l := d.attach()
	run, beside := d.start(l, card), d.start(l, d.create("a third", "d"))
	l.cut() // nothing but the launch has read the board

	want := d.here("show", card)
	o := d.bdd(run, "", "show", card)
	if o.exit != 0 || o.stdout != want || !strings.Contains(o.stderr, "out of date") {
		t.Fatalf("show: %+v\nthe board says\n%s", o, want)
	}
	if text, pending := d.offlineShow(run); text != "the plan" || len(pending) != 0 {
		t.Fatalf("%q, %q", text, pending)
	}
	d.bdd(run, "", "prime").want(t, "prime", 0, "always test", "out of date")
	o = d.bdd(run, "", "prime", "--json")
	var prime struct{ Lunar struct{ Stale bool } }
	if json.Unmarshal([]byte(o.stdout), &prime) != nil || !prime.Lunar.Stale {
		t.Fatalf("prime --json: %+v", o)
	}

	if !d.kept("the plan") {
		t.Fatal("the test does not see what is kept")
	}

	// All else says that it did nothing. Each waits a while, so they are started
	// together, four in a session.
	var jobs []*job
	for i, args := range [][]string{{"show", other}, {"note", other, "astray"}, {"list"}, {"update", card, "--title", "changed"},
		{"close", card}, {"create", "new", "--description", "d"}, {"note", card, "--", "odd"}} {
		jobs = append(jobs, d.begin([]runs.Run{run, beside}[i%2], ownBdd, "", args...))
	}
	for _, j := range jobs {
		j.wait().want(t, "offline", 1, "", "nothing was done")
	}
	if d.kept("somebody else") || d.kept("not for this machine") || d.kept(other) {
		t.Error("the relay keeps another card")
	}
	var session struct{ Token string }
	raw, err := os.ReadFile(filepath.Join(d.l.Bdd, run.ID, "session.json"))
	if json.Unmarshal(raw, &session); err != nil || session.Token == "" || d.kept(session.Token) {
		t.Errorf("the token is kept beside the card, or there is none: %v", err)
	}

	// A change while away is there after the next connection.
	d.here("update", card, "--description", "a better plan")
	l = d.attach()
	if out := d.bdd(run, "", "show", card); out.stderr != "" || !strings.Contains(out.stdout, "a better plan") {
		t.Fatalf("online: %+v", out)
	}
	waitFor(t, "a new copy", 20*time.Second, func() bool { return d.kept("a better plan") })
	l.cut()
	if text, _ := d.offlineShow(run); text != "a better plan" {
		t.Fatalf("the copy has %q", text)
	}
	if out := d.here("list", "--all"); strings.Contains(out, "changed") || strings.Contains(out, "new") {
		t.Fatalf("a refused command ran later:\n%s", out)
	}
	var repo strings.Builder
	cli.Runner{Workspace: d.work, Actor: "t", Stdout: &repo, Profile: cli.ProfileDelegated}.Run(t.Context(), []string{"list", "--all"})
	if strings.Contains(repo.String(), "repo-") {
		t.Fatalf("the repository's tracker was used:\n%s", repo.String())
	}
	l = d.attach()
	d.finish(l, run, beside)
	waitFor(t, "the copy to go with the run", 20*time.Second, func() bool {
		db, err := sql.Open("sqlite", d.l.Journal)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var n int
		return db.QueryRow(`SELECT (SELECT COUNT(*) FROM board_copies) + (SELECT COUNT(*) FROM board_notes)`).Scan(&n) == nil && n == 0
	})
}

// TestOfflineNotesArriveOnceInOrder loses answers, and the relay itself, while
// notes are sent.
func TestOfflineNotesArriveOnceInOrder(t *testing.T) {
	t.Parallel()
	d := newMachine(t).desk()
	card := d.create("my card", "the plan")
	l := d.attach()
	run := d.start(l, card)
	d.bdd(run, "", "note", card, "before").want(t, "online", 0, card, "")
	l.cut()

	const again = "same words"
	d.bdd(run, "", "note", card, again).want(t, "first", 0, card, "pending")
	d.bdd(run, again, "note", card, "--stdin").want(t, "second", 0, card, "pending")
	o := d.bdd(run, "", "note", card, "$(id) \"three\"\nlines", "--json")
	var made struct {
		ID        *int64
		CardID    string `json:"card_id"`
		Pending   bool
		Operation string
	}
	if err := json.Unmarshal([]byte(o.stdout), &made); err != nil || o.exit != 0 || made.ID != nil || !made.Pending || made.CardID != card || made.Operation == "" {
		t.Fatalf("note --json: %v, %+v", err, o)
	}
	d.bdd(run, "", "note", card, "").want(t, "an empty note", 2, "", "needs text")
	want := []string{again, again, "$(id) \"three\"\nlines"}
	if _, pending := d.offlineShow(run); !slices.Equal(pending, want) {
		t.Fatalf("pending %q", pending)
	}
	d.bdd(run, "", "show", card).want(t, "show", 0, "[pending]", "3 of this session's notes pending")
	if bodies, _ := d.notes(card); !slices.Equal(bodies, []string{"before"}) {
		t.Fatalf("on the board: %q", bodies)
	}

	// The relay dies with the queue, and its successor dies while it sends the
	// first note, which the board has by then.
	syscall.Kill(supervisorPID(t, d.l), syscall.SIGKILL)
	var calls atomic.Int32
	hit := make(chan struct{}, 100)
	release := make(chan struct{})
	d.onNote(func(context.Context) { calls.Add(1); hit <- struct{}{}; <-release })
	l = d.attach()
	<-hit
	syscall.Kill(supervisorPID(t, d.l), syscall.SIGKILL)
	<-l.Done()
	close(release)
	if bodies, _ := d.notes(card); !slices.Equal(bodies, []string{"before", again}) {
		t.Fatalf("after the crash: %q", bodies)
	}

	// Then each answer is lost once, with its connection.
	for range want {
		lost := make(chan struct{})
		cut := make(chan struct{})
		var once atomic.Bool
		d.onNote(func(context.Context) {
			if once.CompareAndSwap(false, true) {
				close(lost)
			}
			<-cut
		})
		l = d.attach()
		<-lost
		l.cut()
		close(cut)
		// Let one through, so that the next round is about another.
		d.onNote(nil)
	}
	d.onNote(nil)
	l = d.attach()
	d.waitNotes(card, append([]string{"before"}, want...)...)
	if calls.Load() == 0 {
		t.Fatal("no note was sent")
	}
	// A command after reconnecting sees them, and new ones follow.
	d.bdd(run, "", "note", card, "after").want(t, "after", 0, card, "")
	if o := d.bdd(run, "", "show", card); o.stderr != "" || !strings.Contains(o.stdout, "after") {
		t.Fatalf("show: %+v", o)
	}
	time.Sleep(3 * time.Second) // more than a round of the background work
	d.waitNotes(card, append(append([]string{"before"}, want...), "after")...)
	if _, all := d.notes(card); all[1].Author != boardhost.Actor(run) {
		t.Errorf("the author is %q", all[1].Author)
	}

	// An answer lost to a waiting command is no reason to write the note again.
	lost, cut := make(chan struct{}), make(chan struct{})
	d.onNote(func(context.Context) { close(lost); <-cut })
	waiting := d.begin(run, ownBdd, "", "note", card, "ambiguous")
	<-lost
	d.onNote(nil)
	l.cut()
	close(cut)
	waiting.wait().want(t, "a lost answer", 0, card, "pending")
	l = d.attach()
	d.waitNotes(card, append(append([]string{"before"}, want...), "after", "ambiguous")...)
	time.Sleep(3 * time.Second)
	d.waitNotes(card, append(append([]string{"before"}, want...), "after", "ambiguous")...)
	d.finish(l, run)
}

// TestQueuedNotesThatCannotBeAdded has the trust taken back, the card removed and
// the session given up while their agents write.
func TestQueuedNotesThatCannotBeAdded(t *testing.T) {
	t.Parallel()
	d := newMachine(t).desk()
	cards := []string{d.create("a", "d"), d.create("b", "d"), d.create("c", "d")}
	l := d.attach()
	untrusted, removed, orphaned := d.start(l, cards[0]), d.start(l, cards[1]), d.start(l, cards[2])
	l.cut()
	for _, run := range []runs.Run{untrusted, removed, orphaned} {
		d.bdd(run, "", "note", run.CardID, "from "+run.ID).want(t, "queue", 0, run.CardID, "pending")
	}
	notices := func(run runs.Run) (all string) {
		events, err := d.local.Events(t.Context(), run.ID, runs.Page{})
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range events {
			if ev.Kind == "notice" {
				all += string(ev.Payload)
			}
		}
		return all
	}

	d.here("delete", removed.CardID, "--force")
	if _, err := d.local.OrphanRemote(t.Context(), orphaned.ID); err != nil {
		t.Fatal(err)
	}
	l = d.attach()
	for run, why := range map[string]string{removed.ID: "removed", orphaned.ID: "ended"} {
		r := map[string]runs.Run{removed.ID: removed, orphaned.ID: orphaned}[run]
		waitFor(t, "the user to be told", 20*time.Second, func() bool {
			return strings.Contains(notices(r), why) && strings.Contains(notices(r), "from "+run)
		})
		// Its agent is told as well, once.
		d.bdd(r, "", "list").stderrHas(t, why, "from "+run)
	}
	if o := d.bdd(removed, "", "list"); o.exit != 0 || o.stderr != "" {
		t.Errorf("told again: %+v", o)
	}
	d.waitNotes(untrusted.CardID, "from "+untrusted.ID)

	// The trust is taken back while a note waits, and given again later.
	l.cut()
	d.bdd(untrusted, "", "note", untrusted.CardID, "unsent").want(t, "queue", 0, untrusted.CardID, "pending")
	d.setTrust(false)
	l = d.attach()
	waitFor(t, "the user to be told", 20*time.Second, func() bool { return strings.Contains(notices(untrusted), "unsent") })
	d.bdd(untrusted, "", "show", untrusted.CardID).stderrHas(t, "does not trust", "unsent")
	l.cut()
	jobs := []*job{d.begin(untrusted, ownBdd, "", "show", untrusted.CardID), d.begin(untrusted, ownBdd, "", "note", untrusted.CardID, "more"),
		d.begin(removed, ownBdd, "", "show", removed.CardID), d.begin(removed, ownBdd, "", "note", removed.CardID, "more"),
		d.begin(orphaned, ownBdd, "", "show", orphaned.CardID)}
	for i, j := range jobs {
		if o := j.wait(); o.exit != 1 || o.stdout != "" || o.stderr == "" {
			t.Errorf("offline, without a right to the card, case %d: %+v", i, o)
		}
	}
	d.setTrust(true)
	l = d.attach()
	d.bdd(untrusted, "", "note", untrusted.CardID, "trusted again").want(t, "trusted again", 1, "", "taken back")
	time.Sleep(3 * time.Second)
	d.waitNotes(untrusted.CardID, "from "+untrusted.ID)
	if bodies, _ := d.notes(orphaned.CardID); len(bodies) != 0 {
		t.Errorf("an ended session wrote %q", bodies)
	}

	// The trust is taken back and given again before anyone asks.
	unaware := d.start(l, d.create("d", "d"))
	l.cut()
	d.bdd(unaware, "", "note", unaware.CardID, "under old trust").want(t, "queue", 0, unaware.CardID, "pending")
	d.setTrust(false)
	d.setTrust(true)
	l = d.attach()
	waitFor(t, "the user to be told", 20*time.Second, func() bool { return strings.Contains(notices(unaware), "under old trust") })
	d.bdd(unaware, "", "note", unaware.CardID, "--", "more").want(t, "an old session", 1, "", "taken back")
	d.waitNotes(unaware.CardID)
	fresh := d.start(l, d.create("e", "d"))
	d.bdd(fresh, "", "note", fresh.CardID, "under new trust").want(t, "a new session", 0, fresh.CardID, "")
	d.finish(l, untrusted, removed, orphaned, unaware, fresh)
}

// TestNoCommandPassesAWaitingNote has Lunar connected and not take a note yet.
func TestNoCommandPassesAWaitingNote(t *testing.T) {
	t.Parallel()
	d := newMachine(t).desk()
	card := d.create("my card", "the plan")
	l := d.attach()
	run := d.start(l, card)
	setBusy := func(on bool) {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.busy = on
	}
	setBusy(true)
	d.bdd(run, "", "note", card, "same").want(t, "the first", 0, card, "pending")
	for _, args := range [][]string{{"note", card, "--", "same"}, {"note", "--stdin=1", card}, {"close", card, "same"}, {"update", card, "--title", "x"}, {"list"}} {
		d.bdd(run, "same", args...).want(t, strings.Join(args, " "), 1, "", "not on the board yet, and no command may pass them; nothing was done")
	}
	// Its own card can be read, and the answer says what is missing.
	d.bdd(run, "", "show", card).want(t, "show", 0, "the plan", "1 of this session's notes pending")
	d.waitNotes(card)
	setBusy(false)
	d.bdd(run, "", "note", card, "--", "same").want(t, "the second", 0, card, "")
	time.Sleep(3 * time.Second)
	d.waitNotes(card, "same", "same")
	d.finish(l, run)
}

func (o outcome) stderrHas(t *testing.T, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if !strings.Contains(o.stderr, text) {
			t.Errorf("no %q in %+v", text, o)
		}
	}
}
