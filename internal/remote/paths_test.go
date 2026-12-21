package remote

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

// fakeCaller answers path.complete after a latency of the injected clock. It
// advances the clock by that latency instead of sleeping, so the 200 ms edge
// is exact.
type fakeCaller struct {
	clock   *fakeClock
	latency time.Duration
	calls   int
	ops     []string
	block   chan struct{} // when set, Call waits for it or ctx
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func (f *fakeCaller) Call(ctx context.Context, call Call) (Reply, error) {
	f.calls++
	f.ops = append(f.ops, call.Op)
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return Reply{}, ctx.Err()
		}
	}
	f.clock.add(f.latency)
	res, _ := json.Marshal(PathSuggestions{Names: []string{"a"}})
	return Reply{Result: res}, nil
}

func TestSuggestDeadlineEdges(t *testing.T) {
	start := time.Unix(1000, 0)
	cases := []struct {
		name     string
		debounce time.Duration
		latency  time.Duration
		want     error
	}{
		{"fast", 0, 5 * time.Millisecond, nil},
		{"debounce plus transport inside", 50 * time.Millisecond, 149 * time.Millisecond, nil},
		{"just inside", 0, 199*time.Millisecond + 999*time.Microsecond, nil},
		{"exactly 200ms", 0, 200 * time.Millisecond, ErrTooLate},
		{"debounce plus transport reaches 200ms", 50 * time.Millisecond, 150 * time.Millisecond, ErrTooLate},
		{"slower", 0, 450 * time.Millisecond, ErrTooLate},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t: start}
			f := &fakeCaller{clock: clk, latency: tc.latency + 0}
			// The debounce elapses on the injected clock too.
			s := &Suggester{Caller: f, Now: clk.now}
			if tc.debounce > 0 {
				clk.add(tc.debounce)
			}
			got, err := s.Suggest(context.Background(), start, PathArgs{Base: "~", Rel: "a"})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err %v, want %v", err, tc.want)
			}
			if tc.want != nil && len(got.Names) != 0 {
				t.Fatalf("late answer leaked: %v", got.Names)
			}
			if tc.want == nil && len(got.Names) != 1 {
				t.Fatalf("names %v", got.Names)
			}
		})
	}
}

func TestSuggestNeverSendsWhenAlreadyLate(t *testing.T) {
	start := time.Unix(1000, 0)
	clk := &fakeClock{t: start.Add(SuggestDeadline)}
	f := &fakeCaller{clock: clk}
	s := &Suggester{Caller: f, Now: clk.now}
	if _, err := s.Suggest(context.Background(), start, PathArgs{Base: "~"}); !errors.Is(err, ErrTooLate) {
		t.Fatal(err)
	}
	if f.calls != 0 {
		t.Fatal("sent a request that could not be shown in time")
	}
}

func TestSuggestRealTimeLateIsCancelled(t *testing.T) {
	f := &fakeCaller{clock: &fakeClock{}, block: make(chan struct{})}
	s := &Suggester{Caller: f}
	begin := time.Now()
	_, err := s.Suggest(context.Background(), begin, PathArgs{Base: "~"})
	if !errors.Is(err, ErrTooLate) {
		t.Fatal(err)
	}
	if d := time.Since(begin); d > 400*time.Millisecond {
		t.Fatalf("took %v", d)
	}
}

func TestSuggestDebounceCountsAgainstDeadline(t *testing.T) {
	f := &fakeCaller{clock: &fakeClock{}}
	s := &Suggester{Caller: f, Debounce: 300 * time.Millisecond}
	if _, err := s.Suggest(context.Background(), time.Now(), PathArgs{Base: "~"}); !errors.Is(err, ErrTooLate) {
		t.Fatal(err)
	}
	if f.calls != 0 {
		t.Fatal("request sent after the deadline")
	}
}

func TestSuggestSupersededAndCancel(t *testing.T) {
	f := &fakeCaller{clock: &fakeClock{}, block: make(chan struct{})}
	s := &Suggester{Caller: f}
	errc := make(chan error, 1)
	go func() {
		_, err := s.Suggest(context.Background(), time.Now(), PathArgs{Base: "~", Rel: "a"})
		errc <- err
	}()
	time.Sleep(20 * time.Millisecond)
	s.Cancel()
	if err := <-errc; !errors.Is(err, ErrSuperseded) {
		t.Fatalf("cancel: %v", err)
	}

	// A newer request replaces the older one even if the older reply is ready.
	f2 := &fakeCaller{clock: &fakeClock{}, block: make(chan struct{})}
	s2 := &Suggester{Caller: f2}
	first := make(chan error, 1)
	go func() {
		_, err := s2.Suggest(context.Background(), time.Now(), PathArgs{Base: "~", Rel: "a"})
		first <- err
	}()
	time.Sleep(20 * time.Millisecond)
	second := make(chan error, 1)
	go func() {
		_, err := s2.Suggest(context.Background(), time.Now(), PathArgs{Base: "~", Rel: "ab"})
		second <- err
	}()
	if err := <-first; !errors.Is(err, ErrSuperseded) {
		t.Fatalf("first: %v", err)
	}
	close(f2.block)
	if err := <-second; err != nil {
		t.Fatalf("second: %v", err)
	}
}

func TestSuggestUsesOnlyPathComplete(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1, 0)}
	f := &fakeCaller{clock: clk}
	s := &Suggester{Caller: f, Now: clk.now, Limit: 7}
	if _, err := s.Suggest(context.Background(), clk.now(), PathArgs{Base: "~"}); err != nil {
		t.Fatal(err)
	}
	if len(f.ops) != 1 || f.ops[0] != OpPathComplete {
		t.Fatalf("ops %v", f.ops)
	}
}

func TestSuggestDeadlineIsHardCap(t *testing.T) {
	start := time.Unix(1000, 0)
	clk := &fakeClock{t: start}
	f := &fakeCaller{clock: clk, latency: 250 * time.Millisecond}
	s := &Suggester{Caller: f, Now: clk.now, Deadline: time.Second}
	got, err := s.Suggest(context.Background(), start, PathArgs{Base: "~"})
	if !errors.Is(err, ErrTooLate) || len(got.Names) != 0 {
		t.Fatalf("Deadline above 200ms was honoured: %v %v", got, err)
	}
	// A shorter Deadline still shortens the budget.
	clk2 := &fakeClock{t: start}
	s2 := &Suggester{Caller: &fakeCaller{clock: clk2, latency: 60 * time.Millisecond}, Now: clk2.now, Deadline: 50 * time.Millisecond}
	if _, err := s2.Suggest(context.Background(), start, PathArgs{Base: "~"}); !errors.Is(err, ErrTooLate) {
		t.Fatal(err)
	}
}

// readyCaller cancels the caller's parent context and still returns a result.
type readyCaller struct{ cancel context.CancelFunc }

func (r readyCaller) Call(ctx context.Context, call Call) (Reply, error) {
	r.cancel()
	res, _ := json.Marshal(PathSuggestions{Names: []string{"a"}})
	return Reply{Result: res}, nil
}

func TestSuggestCancelledContextReturnsNoNames(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Suggester{Caller: readyCaller{cancel}}
	got, err := s.Suggest(ctx, time.Now(), PathArgs{Base: "~"})
	if err == nil || len(got.Names) != 0 {
		t.Fatalf("names after cancellation: %v %v", got, err)
	}
}

func TestSuggestDebounceWithDelayedReplyExactCutoff(t *testing.T) {
	start := time.Unix(1000, 0)
	cases := []struct {
		name              string
		debounce, latency time.Duration
		want              error
	}{
		{"debounce+reply 1us inside", 80 * time.Millisecond, 120*time.Millisecond - time.Microsecond, nil},
		{"debounce+reply exactly 200ms", 80 * time.Millisecond, 120 * time.Millisecond, ErrTooLate},
		{"debounce+reply slower", 80 * time.Millisecond, 300 * time.Millisecond, ErrTooLate},
		{"debounce alone exactly 200ms", 200 * time.Millisecond, 0, ErrTooLate},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t: start}
			f := &fakeCaller{clock: clk, latency: tc.latency}
			s := &Suggester{
				Caller: f, Now: clk.now, Debounce: tc.debounce,
				Wait: func(ctx context.Context, d time.Duration) error { clk.add(d); return nil },
			}
			got, err := s.Suggest(context.Background(), start, PathArgs{Base: "~"})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err %v, want %v", err, tc.want)
			}
			if tc.want != nil && len(got.Names) != 0 {
				t.Fatalf("late names: %v", got.Names)
			}
			if tc.debounce >= SuggestDeadline && f.calls != 0 {
				t.Fatal("sent after debounce used the budget")
			}
		})
	}
}

// A reply that reaches the controller before the cutoff but is still being
// processed after it must not produce names.
func TestSuggestReplyProcessedAfterCutoff(t *testing.T) {
	start := time.Unix(1000, 0)
	elapsed := 199 * time.Millisecond
	now := func() time.Time { return start.Add(elapsed) }
	res, _ := json.Marshal(map[string]any{"names": []string{"app"}})
	s := &Suggester{Caller: fixedCaller{Reply{Result: res}}, Now: now}
	// The reply is in budget when received; decoding crosses the cutoff.
	s.decode = func(b []byte, v any) error {
		err := json.Unmarshal(b, v)
		elapsed = 201 * time.Millisecond
		return err
	}
	got, err := s.Suggest(context.Background(), start, PathArgs{Base: "~"})
	if !errors.Is(err, ErrTooLate) || len(got.Names) != 0 {
		t.Fatalf("names after cutoff: %v %v", got, err)
	}
	// Control: without the slow decode the same reply is accepted.
	elapsed = 199 * time.Millisecond
	s2 := &Suggester{Caller: fixedCaller{Reply{Result: res}}, Now: now}
	if got, err := s2.Suggest(context.Background(), start, PathArgs{Base: "~"}); err != nil || len(got.Names) != 1 {
		t.Fatalf("in-budget reply: %v %v", got, err)
	}
}

type fixedCaller struct{ r Reply }

func (f fixedCaller) Call(context.Context, Call) (Reply, error) { return f.r, nil }
