package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

// records makes runs in a store without tmux.
type records struct {
	t *testing.T
	m *Manager
}

func newRecords(t *testing.T) records {
	t.Helper()
	m, err := Open(context.Background(), t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return records{t, m}
}

func spec(card, runtime string) Spec {
	return Spec{CardID: card, Cwd: filepath.Clean("/"), Runtime: runtime}
}

func (r records) reserve(s Spec, key string, from *Continuation) (Run, error) {
	run, _, err := r.m.store.reserve(context.Background(), s, key, "s", nil, from)
	return run, err
}

func (r records) end(id string) {
	r.t.Helper()
	if err := r.m.store.finish(context.Background(), id, Exited); err != nil {
		r.t.Fatal(err)
	}
}

func (r records) say(id string, n int) {
	r.t.Helper()
	for range n {
		key, err := NewRunID()
		if err == nil {
			_, _, err = r.m.Append(context.Background(), id, key, "notice", json.RawMessage(`{"text":"-"}`))
		}
		if err != nil {
			r.t.Fatal(err)
		}
	}
}

// ended makes an ended run with n events.
func (r records) ended(s Spec, n int, from *Continuation) Run {
	r.t.Helper()
	run, err := r.reserve(s, "", from)
	if err != nil {
		r.t.Fatal(err)
	}
	r.say(run.ID, n)
	r.end(run.ID)
	return run
}

func (r records) exec(query string, args ...any) {
	r.t.Helper()
	if _, err := r.m.store.db.Exec(query, args...); err != nil {
		r.t.Fatal(err)
	}
}

func ids(h History) (out []string) {
	for _, e := range h.Runs {
		out = append(out, e.ID)
	}
	return out
}

func TestHistoryOrderAndPaging(t *testing.T) {
	ctx := context.Background()
	r := newRecords(t)
	h, err := r.m.History(ctx, "c", "", 0)
	if err != nil || h.Total != 0 || h.Runs == nil || len(h.Runs) != 0 || h.Next != "" {
		t.Fatalf("empty history = %+v, %v", h, err)
	}
	var made []string
	for range 5 {
		made = append(made, r.ended(spec("c", "claude"), 0, nil).ID)
	}
	other := r.ended(spec("other", "claude"), 0, nil)
	live, err := r.reserve(spec("c", "codex"), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Equal starts: the live run still leads, and insertion breaks the tie.
	r.exec(`UPDATE runs SET created_at = 1`)

	var got []string
	before := ""
	for page := 0; ; page++ {
		h, err = r.m.History(ctx, "c", before, 2)
		if err != nil || h.Total != 6 || page > 3 {
			t.Fatalf("page %d = %+v, %v", page, h, err)
		}
		got = append(got, ids(h)...)
		if before = h.Next; before == "" {
			break
		}
		if page == 0 {
			r.end(live.ID) // ending between pages repeats and loses nothing
		}
	}
	want := []string{live.ID, made[4], made[3], made[2], made[1], made[0]}
	if !slices.Equal(got, want) {
		t.Errorf("history = %v, want %v", got, want)
	}
	if h, err = r.m.History(ctx, "c", "", 6); err != nil || len(h.Runs) != 6 || h.Next != "" {
		t.Errorf("exact page = %+v, %v", h, err)
	}
	for _, cursor := range []string{"missing", other.ID} {
		if _, err := r.m.History(ctx, "c", cursor, 2); !errors.Is(err, ErrNotFound) {
			t.Errorf("before %q: %v", cursor, err)
		}
	}
}

func TestLineageIsFrozenAndBranches(t *testing.T) {
	ctx := context.Background()
	r := newRecords(t)
	a := r.ended(spec("c", "claude"), 3, nil)
	b := r.ended(spec("c", "codex"), 2, &Continuation{a.ID, Handoff})
	r.say(a.ID, 4) // after the cutoff
	empty := r.ended(spec("c", "codex"), 0, &Continuation{b.ID, Native})
	c := r.ended(spec("c", "codex"), 1, &Continuation{empty.ID, Native})
	d := r.ended(spec("c", "claude"), 1, &Continuation{a.ID, Native})

	for _, want := range []struct {
		id      string
		parents []string
		through []int64
	}{
		{a.ID, nil, nil},
		{c.ID, []string{a.ID, b.ID, empty.ID}, []int64{3, 2, 0}},
		{d.ID, []string{a.ID}, []int64{7}},
	} {
		segments, err := r.m.Ancestry(ctx, "c", want.id)
		if err != nil {
			t.Fatal(err)
		}
		var parents []string
		var through []int64
		for _, s := range segments {
			parents, through = append(parents, s.Run.ID), append(through, s.Through)
		}
		if !slices.Equal(parents, want.parents) || !slices.Equal(through, want.through) {
			t.Errorf("ancestry of %s = %v %v, want %v %v", want.id, parents, through, want.parents, want.through)
		}
	}
	h, err := r.m.History(ctx, "c", "", 0)
	if err != nil || h.Runs[0].ID != d.ID || h.Runs[0].ParentRuntime != "claude" {
		t.Errorf("history = %+v, %v", h, err)
	}
	if _, err := r.m.Ancestry(ctx, "other", c.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("another card's ancestry: %v", err)
	}
}

func TestReservingAContinuation(t *testing.T) {
	r := newRecords(t)
	a := r.ended(spec("c", "claude"), 1, nil)
	b := r.ended(spec("c", "claude"), 1, nil)
	foreign := r.ended(spec("other", "claude"), 1, nil)
	for _, c := range []struct {
		runtime string
		from    Continuation
		want    error
	}{
		{"claude", Continuation{"missing", Handoff}, ErrNotFound},
		{"claude", Continuation{foreign.ID, Handoff}, ErrNotFound},
		{"codex", Continuation{a.ID, Native}, ErrInvalid},
		{"claude", Continuation{a.ID, "other"}, ErrInvalid},
	} {
		if _, err := r.reserve(spec("c", c.runtime), "bad", &c.from); !errors.Is(err, c.want) {
			t.Errorf("%+v: %v, want %v", c.from, err, c.want)
		}
	}

	// Racing continuations of two ancestors make one live run.
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		from := &Continuation{[]string{a.ID, b.ID}[i%2], Handoff}
		wg.Go(func() { _, errs[i] = r.reserve(spec("c", "codex"), fmt.Sprint("race", i), from) })
	}
	wg.Wait()
	won := -1
	for i, err := range errs {
		switch {
		case err == nil && won < 0:
			won = i
		case !errors.Is(err, ErrCardBusy):
			t.Errorf("racer %d: %v", i, err)
		}
	}
	if won < 0 {
		t.Fatal("nobody won")
	}
	key, parent := fmt.Sprint("race", won), []string{a.ID, b.ID}[won%2]
	again, err := r.reserve(spec("c", "codex"), key, &Continuation{parent, Handoff})
	if err != nil || again.Lineage == nil || again.Lineage.ParentID != parent || again.Lineage.SourceSeq != 1 {
		t.Fatalf("retry = %+v, %v", again, err)
	}
	r.say(parent, 1)
	if again, err = r.reserve(spec("c", "codex"), key, &Continuation{parent, Handoff}); err != nil || again.Lineage.SourceSeq != 1 {
		t.Errorf("retry moved the cutoff: %+v, %v", again.Lineage, err)
	}
	for _, from := range []*Continuation{nil, {parent, Native}, {[]string{b.ID, a.ID}[won%2], Handoff}} {
		if _, err := r.reserve(spec("c", "codex"), key, from); !errors.Is(err, ErrConflict) {
			t.Errorf("key reused for %+v: %v", from, err)
		}
	}
}

func TestBrokenAncestry(t *testing.T) {
	r := newRecords(t)
	a := r.ended(spec("c", "claude"), 2, nil)
	b := r.ended(spec("c", "claude"), 1, &Continuation{a.ID, Native})
	foreign := r.ended(spec("other", "claude"), 2, nil)
	later := r.ended(spec("c", "claude"), 2, &Continuation{a.ID, Native})
	for name, damage := range map[string][2]any{
		"missing parent": {"parent_run_id", "gone"},
		"other card":     {"parent_run_id", foreign.ID},
		"itself":         {"parent_run_id", b.ID},
		"no parent":      {"parent_run_id", nil},
		"no cutoff":      {"source_seq", nil},
		"long cutoff":    {"source_seq", 3},
		"unknown kind":   {"resume_kind", "x"},
		"later sibling":  {"parent_run_id", later.ID},
	} {
		r.exec(`UPDATE runs SET parent_run_id = ?, source_seq = 2, resume_kind = 'native' WHERE id = ?`, a.ID, b.ID)
		r.exec(`UPDATE runs SET `+damage[0].(string)+` = ? WHERE id = ?`, damage[1], b.ID)
		if got, err := r.m.Ancestry(context.Background(), "c", b.ID); !errors.Is(err, ErrLineage) {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
	// A cycle further up.
	r.exec(`UPDATE runs SET parent_run_id = ?, source_seq = 2, resume_kind = 'native' WHERE id = ?`, a.ID, b.ID)
	r.exec(`UPDATE runs SET parent_run_id = ?, source_seq = 1, resume_kind = 'native' WHERE id = ?`, b.ID, a.ID)
	if _, err := r.m.Ancestry(context.Background(), "c", b.ID); !errors.Is(err, ErrLineage) {
		t.Errorf("cycle: %v", err)
	}
}

func TestHistoryNeverRepeatsTheRunThatWasLive(t *testing.T) {
	ctx := context.Background()
	r := newRecords(t)
	older := r.ended(spec("c", "claude"), 0, nil)
	newer := r.ended(spec("c", "claude"), 0, nil)
	oldest := r.ended(spec("c", "claude"), 0, nil)
	live, err := r.reserve(spec("c", "claude"), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// The wall clock moved back before the live run started.
	for i, id := range []string{oldest.ID, live.ID, older.ID, newer.ID} {
		r.exec(`UPDATE runs SET created_at = ? WHERE id = ?`, i, id)
	}
	var got []string
	before := ""
	for page := 0; ; page++ {
		h, err := r.m.History(ctx, "c", before, 1)
		if err != nil || page > 3 {
			t.Fatalf("page %d = %+v, %v", page, h, err)
		}
		got = append(got, ids(h)...)
		if before = h.Next; before == "" {
			break
		}
		if page == 0 {
			r.end(live.ID)
		}
	}
	if want := []string{live.ID, newer.ID, older.ID, oldest.ID}; !slices.Equal(got, want) {
		t.Errorf("history = %v, want %v", got, want)
	}
}

func TestBrokenSourceIsNotContinued(t *testing.T) {
	ctx := context.Background()
	m, err := Open(ctx, t.TempDir(), Options{Tmux: "true", SocketDir: filepath.Join(t.TempDir(), "s")})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	r := records{t, m}
	a := r.ended(spec("c", "claude"), 1, nil)
	b := r.ended(spec("c", "claude"), 0, &Continuation{a.ID, Native}) // empty
	child := r.ended(spec("c", "claude"), 1, &Continuation{b.ID, Native})
	r.exec(`UPDATE runs SET parent_run_id = 'gone' WHERE id = ?`, b.ID)

	// The damage is found in the source itself and further up its chain.
	for _, source := range []string{b.ID, child.ID} {
		_, err := m.StartContinuation(ctx, spec("c", "claude"), "key", Continuation{source, Handoff},
			func(Run) (Command, error) {
				t.Error("the provider command was built")
				return Command{}, nil
			})
		if !errors.Is(err, ErrLineage) {
			t.Errorf("continuing %s: %v", source, err)
		}
	}
	if h, err := m.History(ctx, "c", "", 0); err != nil || h.Total != 3 {
		t.Errorf("history = %+v, %v", h, err)
	}
}

func TestNativeEdgeKeepsItsRuntime(t *testing.T) {
	ctx := context.Background()
	m, err := Open(ctx, t.TempDir(), Options{Tmux: "true", SocketDir: filepath.Join(t.TempDir(), "s")})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	r := records{t, m}
	a := r.ended(spec("c", "codex"), 2, nil)
	b := r.ended(spec("c", "claude"), 2, nil)
	child := r.ended(spec("c", "claude"), 0, &Continuation{b.ID, Native})
	r.exec(`UPDATE runs SET parent_run_id = ? WHERE id = ?`, a.ID, child.ID)

	if got, err := m.Ancestry(ctx, "c", child.ID); !errors.Is(err, ErrLineage) {
		t.Errorf("ancestry = %+v, %v", got, err)
	}
	_, err = m.StartContinuation(ctx, spec("c", "claude"), "key", Continuation{child.ID, Handoff},
		func(Run) (Command, error) {
			t.Error("the provider command was built")
			return Command{}, nil
		})
	if !errors.Is(err, ErrLineage) {
		t.Errorf("continuing: %v", err)
	}
	if h, err := m.History(ctx, "c", "", 0); err != nil || h.Total != 3 {
		t.Errorf("history = %+v, %v", h, err)
	}
}

func TestSummaryNeverMovesBack(t *testing.T) {
	ctx := context.Background()
	r := newRecords(t)
	a := r.ended(spec("c", "claude"), 3, nil)
	set := func(text string, seq int64) error {
		return r.m.SetSummary(ctx, a.ID, Summary{Text: text, Model: "m", Seq: seq})
	}
	if err := set("two", 2); err != nil {
		t.Fatal(err)
	}
	if err := set("stale", 1); !errors.Is(err, ErrConflict) {
		t.Errorf("stale: %v", err)
	}
	if err := set("past the record", 4); !errors.Is(err, ErrConflict) {
		t.Errorf("past: %v", err)
	}
	if err := set("", 3); !errors.Is(err, ErrInvalid) {
		t.Errorf("empty: %v", err)
	}
	if err := r.m.SetSummary(ctx, "missing", Summary{"x", "m", 1}); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
	run, err := r.m.CardRun(ctx, "c", a.ID)
	if err != nil || run.Summary == nil || *run.Summary != (Summary{"two", "m", 2}) {
		t.Errorf("summary = %+v, %v", run.Summary, err)
	}
}

func TestOlderStoreIsUpgraded(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	m, err := Open(ctx, root, Options{})
	if err != nil {
		t.Fatal(err)
	}
	old := records{t, m}.ended(spec("c", "claude"), 2, nil)
	// Back to the table as it was before lineage and summaries.
	records{t, m}.exec(`DROP INDEX runs_history`)
	records{t, m}.exec(`DROP INDEX runs_one_interruption`)
	for _, c := range added {
		records{t, m}.exec(`ALTER TABLE runs DROP COLUMN ` + c.name)
	}
	m.Close()

	// Processes opening together upgrade once.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			m, err := Open(ctx, root, Options{})
			if err != nil {
				t.Error(err)
				return
			}
			m.Close()
		})
	}
	wg.Wait()
	m, err = Open(ctx, root, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if got, err := m.Interrupted(ctx); err != nil || len(got) != 0 {
		t.Fatalf("old history backfilled interruptions: %+v, %v", got, err)
	}
	h, err := m.History(ctx, "c", "", 0)
	if err != nil || len(h.Runs) != 1 || h.Runs[0].ID != old.ID || h.Runs[0].Lineage != nil || h.Runs[0].Summary != nil {
		t.Fatalf("history = %+v, %v", h, err)
	}
	if got, err := m.Events(ctx, old.ID, Page{}); err != nil || len(got) != 2 {
		t.Errorf("events = %v, %v", got, err)
	}
	child := records{t, m}.ended(spec("c", "claude"), 0, &Continuation{old.ID, Native})
	if child.Lineage == nil || child.Lineage.SourceSeq != 2 {
		t.Errorf("child = %+v", child.Lineage)
	}
}

func TestSummariesOfAnOlderStore(t *testing.T) {
	ctx := context.Background()
	r := newRecords(t)
	old := r.ended(spec("c", "claude"), 1, nil)
	live, err := r.reserve(spec("c", "claude"), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"summary_stage", "summary_status", "summary_tries", "summary_retry_at"} {
		r.exec(`ALTER TABLE runs DROP COLUMN ` + column)
	}
	for range 2 { // the second changes nothing
		if err := migrate(ctx, r.m.store.db); err != nil {
			t.Fatal(err)
		}
		r.end(live.ID)
	}
	for id, want := range map[string]SummaryStage{old.ID: SummaryBackfill, live.ID: ""} {
		run, err := r.m.Run(ctx, id)
		if err != nil || run.SummaryWork.Stage != want {
			t.Errorf("stage %q, %v; want %q", run.SummaryWork.Stage, err, want)
		}
	}
}

func TestEndClearsTheSummaryRetry(t *testing.T) {
	ctx := context.Background()
	r := newRecords(t)
	run, err := r.reserve(spec("c", "claude"), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	check := func(tries int, status SummaryStatus) {
		t.Helper()
		got, err := r.m.Run(ctx, run.ID)
		if err != nil || got.SummaryWork.Tries != tries || got.SummaryStatus != status || (tries > 0) != got.SummaryWork.RetryAt.After(time.Now()) {
			t.Fatalf("run %+v, %v", got, err)
		}
	}
	fail := func(live bool) {
		t.Helper()
		if err := r.m.FailSummary(ctx, run.ID, live, later); err != nil {
			t.Fatal(err)
		}
	}
	fail(true)
	check(1, SummaryFailed)
	if err := r.m.FinishSummary(ctx, run.ID, 0); !errors.Is(err, ErrConflict) {
		t.Errorf("finishing a live run's summary: %v", err)
	}
	r.end(run.ID)
	check(0, SummaryFailed)
	fail(true) // from before the end
	check(0, "")
	fail(false)
	check(1, SummaryFailed)
}
