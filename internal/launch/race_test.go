package launch

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/runs"

	_ "modernc.org/sqlite"
)

// barrier holds its first n arrivals until all n have come, so that racing
// requests all pass their checks before any of them reserves. Later arrivals,
// such as the winner's own calls once it runs, go straight through.
type barrier struct {
	mu   sync.Mutex
	left int
	open chan struct{}
}

func newBarrier(n int) *barrier { return &barrier{left: n, open: make(chan struct{})} }

func (b *barrier) arrive(t *testing.T) {
	b.mu.Lock()
	if b.left > 0 {
		b.left--
		if b.left == 0 {
			close(b.open)
		}
	}
	b.mu.Unlock()
	select {
	case <-b.open:
	case <-time.After(10 * time.Second):
		t.Error("the other contender never reached its reservation")
	}
}

// racingAdapter is a forking fake whose native check and fresh first turn,
// both made before a run is reserved, wait at a barrier.
type racingAdapter struct {
	forkingAdapter
	t    *testing.T
	gate *barrier
}

func (a racingAdapter) CheckFork(ctx context.Context, run runs.Run, cursor string) error {
	a.gate.arrive(a.t)
	return a.forkingAdapter.CheckFork(ctx, run, cursor)
}

func (a racingAdapter) FirstTurn(system, prompt string) string {
	a.gate.arrive(a.t)
	return a.fakeAdapter.FirstTurn(system, prompt)
}

// Mixed requests for one card, each with its own key, released together once
// every one has passed its checks: a native continuation against a handoff,
// and a fresh launch against either. Exactly one is reserved and spawned; the
// other reserves nothing and names the winner.
func TestMixedStartsRaceForOneCard(t *testing.T) {
	type contender struct {
		name string
		run  func(f *fixture, source runs.Run) (runs.Run, error)
	}
	ctx := context.Background()
	native := contender{"native", func(f *fixture, source runs.Run) (runs.Run, error) {
		return f.c.Continue(ctx, f.continuation("k-native", source, runs.StartNative))
	}}
	handoff := contender{"handoff", func(f *fixture, source runs.Run) (runs.Run, error) {
		req := f.continuation("k-handoff", source, runs.StartHandoff)
		req.Runtime = "codex"
		return f.c.Continue(ctx, req)
	}}
	fresh := contender{"launch", func(f *fixture, _ runs.Run) (runs.Run, error) {
		return f.c.Launch(ctx, f.request("k-launch"))
	}}
	keys := map[string]string{"native": "k-native", "handoff": "k-handoff", "launch": "k-launch"}
	for _, pair := range [][2]contender{{native, handoff}, {fresh, native}, {fresh, handoff}} {
		t.Run(pair[0].name+" vs "+pair[1].name, func(t *testing.T) {
			f := newFixture(t, "")
			source := f.ended()
			gate := newBarrier(2)
			f.c.opts.Adapters["fake"] = racingAdapter{forkingAdapter{f.adapter, new(bool)}, t, gate}
			f.c.opts.Adapters["codex"] = f.adapter
			f.c.opts.ValidateTarget = func(context.Context, string, string, string) error {
				gate.arrive(t)
				return nil
			}
			starts, cards := len(f.adapter.starts), f.runsOfCard()
			type result struct {
				run runs.Run
				err error
			}
			results := make([]result, 2)
			var wg sync.WaitGroup
			for i, c := range pair {
				wg.Go(func() {
					run, err := c.run(f, source)
					results[i] = result{run, err}
				})
			}
			wg.Wait()
			winner, loser := -1, -1
			for i, r := range results {
				switch {
				case r.err == nil:
					winner = i
				case errors.Is(r.err, runs.ErrCardBusy):
					loser = i
				default:
					t.Fatalf("%s: %v", pair[i].name, r.err)
				}
			}
			if winner < 0 || loser < 0 {
				t.Fatalf("not one winner and one loser: %+v", results)
			}
			won := results[winner].run
			if results[loser].run.ID != won.ID {
				t.Fatalf("the loser names %q, the winner is %q", results[loser].run.ID, won.ID)
			}
			if got := len(f.adapter.starts) - starts; got != 1 {
				t.Fatalf("%d sessions were started", got)
			}
			if got := f.runsOfCard() - cards; got != 1 {
				t.Fatalf("%d runs were reserved", got)
			}
			if live, err := f.m.Live(ctx); err != nil || len(live) != 1 || live[0].ID != won.ID {
				t.Fatalf("live runs %+v, %v", live, err)
			}
			if _, err := f.m.ByKey(ctx, f.card.ID, keys[pair[loser].name]); !errors.Is(err, runs.ErrNotFound) {
				t.Fatalf("the loser's key holds a run: %v", err)
			}
			if got, err := f.m.Run(ctx, source.ID); err != nil || got.State != runs.Ended {
				t.Fatalf("source %+v, %v", got, err)
			}
		})
	}
}

// A reservation whose last write, the opening, fails leaves nothing behind:
// no run, no interaction, no live reservation, no session, and the source
// archive as it was. The same request succeeds once the fault is gone.
func TestInterruptedReservationLeavesNothing(t *testing.T) {
	f := newFixture(t, "")
	ctx := context.Background()
	source := f.ran("claude", transcript()...)
	archive, err := f.m.Events(ctx, source.ID, runs.Page{})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.root, "runs", "db.sqlite")
	exec := func(query string) {
		t.Helper()
		f.m.Close()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
		db.Close()
		f.restart()
		f.runtimes()
	}
	count := func(table string) int {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	exec(`CREATE TRIGGER interrupt_opening BEFORE INSERT ON openings BEGIN SELECT RAISE(ABORT, 'interrupted'); END`)
	tables := []string{"runs", "interactions", "openings", "inputs"}
	before := map[string]int{}
	for _, table := range tables {
		before[table] = count(table)
	}
	starts := len(f.adapter.starts)
	if run, err := f.handoff("k-cut", source, "codex", "m"); err == nil || run.ID != "" || !strings.Contains(err.Error(), "record opening") {
		t.Fatalf("an interrupted reservation returned %+v, %v", run, err)
	}
	for _, table := range tables {
		if got := count(table); got != before[table] {
			t.Errorf("%s: %d rows, was %d", table, got, before[table])
		}
	}
	if len(f.adapter.starts) != starts {
		t.Fatal("a session was started")
	}
	if live, err := f.m.Live(ctx); err != nil || len(live) != 0 {
		t.Fatalf("live runs %+v, %v", live, err)
	}
	if _, err := f.m.ByKey(ctx, f.card.ID, "k-cut"); !errors.Is(err, runs.ErrNotFound) {
		t.Fatalf("the key holds a run: %v", err)
	}
	after, err := f.m.Events(ctx, source.ID, runs.Page{})
	if err != nil || !reflect.DeepEqual(after, archive) {
		t.Fatalf("the archive changed: %v", err)
	}
	exec(`DROP TRIGGER interrupt_opening`)
	run, err := f.handoff("k-cut", source, "codex", "m")
	if err != nil {
		t.Fatal(err)
	}
	if run.Lineage == nil || run.Lineage.ParentID != source.ID {
		t.Fatalf("lineage %+v", run.Lineage)
	}
	f.ready(run.ID)
	if again, err := f.handoff("k-cut", source, "codex", "m"); err != nil || again.ID != run.ID {
		t.Fatalf("retry: %q, %v", again.ID, err)
	}
	if len(f.adapter.starts) != starts+1 {
		t.Fatalf("%d sessions started", len(f.adapter.starts)-starts)
	}
}
