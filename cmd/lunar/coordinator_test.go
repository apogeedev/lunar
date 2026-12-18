package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/profile"
	"github.com/apogeedev/lunar/internal/runs"
)

// syncBuffer is a log that tests read while the coordinator writes it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func openCatalog(t *testing.T) (*profile.Catalog, profile.Layout) {
	t.Helper()
	layout, err := profile.LayoutIn(t.TempDir(), profile.Production)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := profile.Open(layout)
	if err != nil {
		t.Fatal(err)
	}
	return cat, layout
}

// realBoards opens real applications, as the Mac app does.
type realBoards struct{ opts applicationOptions }

func newRealBoards(t *testing.T) *realBoards { return &realBoards{opts: testOptions(t)} }

func (r *realBoards) factory() serviceFactory {
	return appFactory(func(b profile.Board) applicationOptions {
		return r.opts
	})
}

func testCoordinator(t *testing.T, cat *profile.Catalog, factory serviceFactory) (*coordinator, *syncBuffer) {
	t.Helper()
	log := &syncBuffer{}
	c := newCoordinator(coordinatorOptions{Catalog: cat, Factory: factory, Log: log,
		BusyRetry: 20 * time.Millisecond, Grace: 200 * time.Millisecond})
	t.Cleanup(func() { c.Stop() })
	return c, log
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1"+path, nil))
	return rec
}

func status(t *testing.T, c *coordinator, id string) BoardStatus {
	t.Helper()
	for _, st := range c.Status() {
		if st.ID == id {
			return st
		}
	}
	t.Fatalf("no status for %s", id)
	return BoardStatus{}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// fake is a board that serves its name, and counts what happens to it.
type fake struct {
	mu         sync.Mutex
	starts     map[string]int
	stops      map[string]int
	started    atomic.Int32
	enter      chan string   // if set, receives the board of a request that has started
	hold       chan struct{} // if set, requests wait for it to be closed
	fail       map[string]error
	live       map[string]int   // agents each board reports live, 0 if absent
	liveErr    map[string]error // why a board cannot count its agents
	noLive     bool             // boards have no Live at all
	halts      map[string]int
	onHalt     map[string]func()   // run by a board's Halt, which comes before its removal is checked
	onStop     map[string]func()   // run by a board's Stop, which comes after
	stopErr    map[string]error    // what a board's Stop reports
	folders    map[string][]string // the working folders each board has registered
	foldersErr map[string]error    // why a board cannot list them
}

func newFake() *fake {
	return &fake{starts: map[string]int{}, stops: map[string]int{}, fail: map[string]error{},
		live: map[string]int{}, liveErr: map[string]error{}, halts: map[string]int{},
		onHalt: map[string]func(){}, onStop: map[string]func(){}, stopErr: map[string]error{},
		folders: map[string][]string{}, foldersErr: map[string]error{}}
}

func (f *fake) factory(t *testing.T) serviceFactory {
	return func(ctx context.Context, b profile.Board, held *profile.Lock) (*boardService, error) {
		f.mu.Lock()
		err := f.fail[b.ID]
		f.mu.Unlock()
		if err != nil {
			return nil, err
		}
		lock := held
		if lock == nil {
			var err error
			if lock, err = profile.AcquireDesktop(b.Root); err != nil {
				return nil, err
			}
		}
		count := func(m map[string]int) { f.mu.Lock(); m[b.ID]++; f.mu.Unlock() }
		return &boardService{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if f.enter != nil {
					f.enter <- b.ID
				}
				if f.hold != nil {
					<-f.hold
				}
				w.Write([]byte(b.Name))
			}),
			Start:  func(context.Context) { count(f.starts) },
			Cancel: func() {},
			Stop: func() error {
				count(f.stops)
				f.mu.Lock()
				fn := f.onStop[b.ID]
				f.mu.Unlock()
				if fn != nil {
					fn()
				}
				f.mu.Lock()
				defer f.mu.Unlock()
				return f.stopErr[b.ID]
			},
			Target: func(_ context.Context, card, run string) (string, string, bool) {
				return card + "@" + b.Name, run, true
			},
			Lock: lock,
			Halt: func() {
				count(f.halts)
				f.mu.Lock()
				fn := f.onHalt[b.ID]
				f.mu.Unlock()
				if fn != nil {
					fn()
				}
			},
			Folders: func(context.Context) ([]string, error) {
				f.mu.Lock()
				defer f.mu.Unlock()
				return slices.Clone(f.folders[b.ID]), f.foldersErr[b.ID]
			},
			Live: func() func(context.Context) (int, error) {
				if f.noLive {
					return nil
				}
				return func(context.Context) (int, error) {
					f.mu.Lock()
					defer f.mu.Unlock()
					return f.live[b.ID], f.liveErr[b.ID]
				}
			}(),
		}, nil
	}
}

func (f *fake) count(m map[string]int, id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return m[id]
}

// Two boards whose cards have the same ID, on independent roots, each with its
// own loops, lock and stores; one window shows one of them, and a selection
// stops neither.
func TestCoordinatorRunsEveryBoardWithItsOwnLoops(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	cat, _ := openCatalog(t)
	boards := newRealBoards(t)
	c, _ := testCoordinator(t, cat, boards.factory())
	ctx := context.Background()
	if _, err := cat.Create("Second", func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	list, _ := cat.List()
	if len(list) != 2 {
		t.Fatalf("catalog %+v", list)
	}
	first, second := list[0], list[1]
	if first.Root == second.Root {
		t.Fatal("one root for two boards")
	}
	for _, b := range list {
		if st := status(t, c, b.ID); st.State != "running" {
			t.Fatalf("%s: %+v", b.Name, st)
		}
	}
	if got := c.Active(); got != first.ID {
		t.Fatalf("active %s, want the first board %s", got, first.ID)
	}

	// The same card ID in both boards: nothing is shared.
	cwd, _ := filepath.EvalSymlinks(t.TempDir())
	for _, b := range list {
		if err := c.Select(b.ID); err != nil {
			t.Fatal(err)
		}
		if rec := get(c, "/"); rec.Code != 200 {
			t.Fatalf("page of %s: %d", b.Name, rec.Code)
		}
		if rec := httptest.NewRecorder(); true {
			req := httptest.NewRequest("POST", "http://127.0.0.1/api/projects", strings.NewReader(`{"name":"`+b.Name+` project"}`))
			req.Header.Set(bindingHeader, shownToken(t, c))
			c.ServeHTTP(rec, req)
			if rec.Code != http.StatusCreated {
				t.Fatalf("create in %s: %d %s", b.Name, rec.Code, rec.Body)
			}
		}
	}
	if rec := call(c, "GET", "/api/board", shownToken(t, c), ""); !strings.Contains(rec.Body.String(), "second-project") || strings.Contains(rec.Body.String(), "default-project") {
		t.Errorf("the window shows another board: %s", rec.Body)
	}

	// A run with the card ID "c" in each board, which ends by itself: both
	// reconcile loops record it, neither takes the other's.
	apps := map[string]*application{}
	for _, b := range list {
		app := openedApp(t, c, b.ID)
		apps[b.ID] = app
		if _, err := app.Runs.Start(ctx, runs.Spec{CardID: "c", Cwd: cwd, Runtime: "none", Mode: "auto"}, "",
			func(runs.Run) (runs.Command, error) { return runs.Command{Argv: []string{"/bin/sleep", "2"}}, nil }); err != nil {
			t.Fatal(err)
		}
		if live, _ := app.Runs.Live(ctx); len(live) != 1 {
			t.Fatalf("%s: %d live runs", b.Name, len(live))
		}
	}
	for _, b := range list {
		app := apps[b.ID]
		eventually(t, b.Name+"'s loop to see its run end", func() bool {
			live, err := app.Runs.Live(ctx)
			return err == nil && len(live) == 0
		})
	}

	// Each root has one owner: any other claim is refused, until Stop.
	for _, b := range list {
		if _, err := profile.AcquireDesktop(b.Root); !errors.Is(err, profile.ErrInUse) {
			t.Errorf("%s: a second owner got the root: %v", b.Name, err)
		}
		if _, err := profile.AcquireCLI(b.Root); !errors.Is(err, profile.ErrInUse) {
			t.Errorf("%s: the command line got the root: %v", b.Name, err)
		}
	}
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	for _, b := range list {
		lock, err := profile.AcquireDesktop(b.Root)
		if err != nil {
			t.Errorf("%s: the root is still held after Stop: %v", b.Name, err)
			continue
		}
		lock.Close()
		if left := openFiles(t, b.Root); len(left) > 0 {
			t.Errorf("%s: still open after Stop: %v", b.Name, left)
		}
	}
}

// openedApp finds the application of a running board by reading its store
// through the handler: the coordinator hides it, so tests ask the factory.
func openedApp(t *testing.T, c *coordinator, id string) *application {
	t.Helper()
	l, err := c.Acquire(id)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	app := l.Service.app
	if app == nil {
		t.Fatal("not a real board")
	}
	return app
}

func TestSelectionIsKeptAndNothingStopsOnASwitch(t *testing.T) {
	cat, layout := openCatalog(t)
	f := newFake()
	c, _ := testCoordinator(t, cat, f.factory(t))
	ctx := context.Background()
	other, err := cat.Create("Other", func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	def, _ := cat.List()
	if rec := get(c, "/"); rec.Body.String() != "Default" {
		t.Fatalf("first launch shows %q, want the existing first board", rec.Body)
	}
	if err := c.Select(other.ID); err != nil {
		t.Fatal(err)
	}
	if rec := get(c, "/"); rec.Body.String() != "Other" {
		t.Fatalf("after the switch: %q", rec.Body)
	}
	if f.count(f.stops, def[0].ID) != 0 || f.count(f.stops, other.ID) != 0 || f.count(f.starts, def[0].ID) != 1 {
		t.Errorf("a switch started or stopped something: %v %v", f.starts, f.stops)
	}
	if err := c.Select("0123456789abcdef0123456789abcdef"); !errors.Is(err, ErrUnknownBoard) {
		t.Errorf("unknown board: %v", err)
	}
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}

	// A new launch reads the selection back.
	cat2, err := profile.Open(layout)
	if err != nil {
		t.Fatal(err)
	}
	c2, _ := testCoordinator(t, cat2, newFake().factory(t))
	if err := c2.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if rec := get(c2, "/"); rec.Body.String() != "Other" {
		t.Errorf("after a restart the window shows %q", rec.Body)
	}
}

func TestBusyAndDamagedSiblingsDoNotHurtHealthyBoards(t *testing.T) {
	cat, _ := openCatalog(t)
	f := newFake()
	c, log := testCoordinator(t, cat, f.factory(t))
	ctx := context.Background()
	busy, _ := cat.Create("Busy", func(string) error { return nil })
	gone, _ := cat.Create("Gone", func(string) error { return nil })
	broken, _ := cat.Create("Broken", func(string) error { return nil })
	// Another Lunar holds one, one folder is missing, one fails to open.
	theirs, err := profile.AcquireDesktop(busy.Root)
	if err != nil {
		t.Fatal(err)
	}
	defer theirs.Close()
	if err := os.RemoveAll(gone.Root); err != nil {
		t.Fatal(err)
	}
	f.fail[broken.ID] = errors.New("database is damaged")

	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	def, _ := cat.Active()
	if st := status(t, c, def.ID); st.State != "running" {
		t.Fatalf("healthy board: %+v", st)
	}
	if st := status(t, c, busy.ID); st.State != "failed" || !errors.Is(st.Err, profile.ErrInUse) {
		t.Errorf("busy: %+v", st)
	}
	if st := status(t, c, gone.ID); st.State != "failed" || st.Err == nil {
		t.Errorf("missing: %+v", st)
	}
	if _, err := os.Stat(gone.Root); err == nil {
		t.Error("the missing folder was recreated")
	}
	if st := status(t, c, broken.ID); st.State != "failed" || !strings.Contains(st.Err.Error(), "damaged") {
		t.Errorf("broken: %+v", st)
	}
	for _, name := range []string{"Busy", "Gone", "Broken"} {
		if !strings.Contains(log.String(), `board "`+name+`" did not start`) {
			t.Errorf("no report of %s in %q", name, log.String())
		}
	}
	if rec := get(c, "/"); rec.Body.String() != "Default" {
		t.Errorf("healthy board served %q", rec.Body)
	}
	if err := c.Select(busy.ID); !errors.Is(err, ErrNotRunning) {
		t.Errorf("selecting a failed board: %v", err)
	}
	if _, err := c.Acquire(busy.ID); !errors.Is(err, ErrNotRunning) {
		t.Errorf("leasing a failed board: %v", err)
	}

	// The other Lunar quits: the busy board comes up by itself. Nothing else does.
	theirs.Close()
	eventually(t, "the busy board to start", func() bool { return status(t, c, busy.ID).State == "running" })
	if st := status(t, c, broken.ID); st.State != "failed" {
		t.Errorf("a damaged board was retried by itself: %+v", st)
	}
	if n := f.count(f.starts, def.ID); n != 1 {
		t.Errorf("the healthy board started %d times", n)
	}

	// A damaged board is retried on request, and runs once it can.
	f.mu.Lock()
	delete(f.fail, broken.ID)
	f.mu.Unlock()
	if err := c.Retry(ctx, broken.ID); err != nil {
		t.Fatal(err)
	}
	if st := status(t, c, broken.ID); st.State != "running" {
		t.Errorf("after a retry: %+v", st)
	}
	if err := c.Retry(ctx, broken.ID); err != nil || f.count(f.starts, broken.ID) != 1 {
		t.Errorf("retrying a running board: %v, %d starts", err, f.count(f.starts, broken.ID))
	}
}

func TestNoBoardRunningSaysWhy(t *testing.T) {
	cat, _ := openCatalog(t)
	f := newFake()
	def, _ := cat.Active()
	f.fail[def.ID] = errors.New("it <b>broke</b>")
	c, _ := testCoordinator(t, cat, f.factory(t))
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec := get(c, "/")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "it &lt;b&gt;broke") || strings.Contains(rec.Body.String(), "<b>broke") {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
	if _, _, _, ok := c.NotificationTarget(context.Background(), def.ID, "c", ""); ok {
		t.Error("a notification target in a board that does not run")
	}
}

func TestAddStartsABoardAndNamesAreChecked(t *testing.T) {
	cat, _ := openCatalog(t)
	f := newFake()
	c, _ := testCoordinator(t, cat, f.factory(t))
	ctx := context.Background()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	b, err := c.Add(ctx, "  Work  ")
	if err != nil || b.Name != "Work" {
		t.Fatalf("%+v, %v", b, err)
	}
	if st := status(t, c, b.ID); st.State != "running" || f.count(f.starts, b.ID) != 1 {
		t.Errorf("%+v", st)
	}
	if _, err := c.Add(ctx, "work"); !errors.Is(err, profile.ErrDuplicate) {
		t.Errorf("duplicate: %v", err)
	}
	if _, err := c.Add(ctx, " "); !errors.Is(err, profile.ErrInvalidName) {
		t.Errorf("empty: %v", err)
	}
	if len(c.Status()) != 2 {
		t.Errorf("%+v", c.Status())
	}
	// Concurrent adds are serialized, and each board starts once.
	var wg sync.WaitGroup
	for _, n := range []string{"A", "B", "C", "D"} {
		wg.Go(func() {
			if _, err := c.Add(ctx, n); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for _, st := range c.Status() {
		if f.count(f.starts, st.ID) != 1 && st.Name != "Default" {
			t.Errorf("%s started %d times", st.Name, f.count(f.starts, st.ID))
		}
	}
}

func TestQuiesceWaitsForRequestsAndKeepsOwnership(t *testing.T) {
	cat, _ := openCatalog(t)
	f := newFake()
	f.enter, f.hold = make(chan string, 1), make(chan struct{})
	c, _ := testCoordinator(t, cat, f.factory(t))
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	def, _ := cat.Active()
	done := make(chan *httptest.ResponseRecorder)
	go func() { done <- get(c, "/") }()
	<-f.enter

	// Not while a request is in flight.
	short, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	if _, err := c.Quiesce(short, def.ID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("quiesce with a request in flight: %v", err)
	}
	cancel()
	if st := status(t, c, def.ID); st.Quiesced {
		t.Fatal("a failed quiesce left the board quiesced")
	}

	quiesced := make(chan *Maintenance)
	go func() {
		m, err := c.Quiesce(context.Background(), def.ID)
		if err != nil {
			t.Error(err)
		}
		quiesced <- m
	}()
	eventually(t, "the board to be quiesced", func() bool { return status(t, c, def.ID).Quiesced })
	if rec := get(c, "/"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("a new request during maintenance: %d", rec.Code)
	}
	select {
	case <-quiesced:
		t.Fatal("quiesced before the request ended")
	default:
	}
	close(f.hold)
	if rec := <-done; rec.Body.String() != "Default" {
		t.Errorf("the request in flight was cut: %q", rec.Body)
	}
	m := <-quiesced
	// Owned, open and running through the maintenance.
	if _, err := profile.AcquireDesktop(m.Root()); !errors.Is(err, profile.ErrInUse) {
		t.Errorf("ownership during maintenance: %v", err)
	}
	if f.count(f.stops, def.ID) != 0 {
		t.Error("maintenance stopped the board")
	}
	if _, err := c.Quiesce(context.Background(), def.ID); !errors.Is(err, ErrQuiesced) {
		t.Errorf("second maintenance: %v", err)
	}
	m.Resume()
	m.Resume()
	if rec := get(c, "/"); rec.Code != 200 {
		t.Errorf("after Resume: %d", rec.Code)
	}
}

// An operation that holds a lease and starts maintenance does not wait for itself.
func TestLeaseHolderCanStartMaintenance(t *testing.T) {
	cat, _ := openCatalog(t)
	f := newFake()
	c, _ := testCoordinator(t, cat, f.factory(t))
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	def, _ := cat.Active()
	l, err := c.Acquire(def.ID)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := c.Acquire(def.ID)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() { time.Sleep(50 * time.Millisecond); other.Release() }()
	m, err := l.Quiesce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	l.Release() // after the trade, harmless
	if st := status(t, c, def.ID); st.Leases != 0 || !st.Quiesced {
		t.Errorf("%+v", st)
	}
	m.Resume()
	if st := status(t, c, def.ID); st.Leases != 0 || st.Quiesced {
		t.Errorf("%+v", st)
	}
	// A failed trade still gives the lease up: here another maintenance is
	// already waiting for it, and gets the board.
	l2, _ := c.Acquire(def.ID)
	waiting := make(chan *Maintenance)
	go func() {
		m, err := c.Quiesce(ctx, def.ID)
		if err != nil {
			t.Error(err)
		}
		waiting <- m
	}()
	eventually(t, "the other maintenance to start", func() bool { return status(t, c, def.ID).Quiesced })
	if _, err := l2.Quiesce(ctx); !errors.Is(err, ErrQuiesced) {
		t.Errorf("trade during maintenance: %v", err)
	}
	(<-waiting).Resume()
	if st := status(t, c, def.ID); st.Leases != 0 || st.Quiesced {
		t.Errorf("leaked a lease: %+v", st)
	}
}

func TestRetireHoldsTheLockForTheOperationAndForgetsTheBoard(t *testing.T) {
	cat, _ := openCatalog(t)
	f := newFake()
	c, _ := testCoordinator(t, cat, f.factory(t))
	ctx := context.Background()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	extra, err := c.Add(ctx, "Extra")
	if err != nil {
		t.Fatal(err)
	}
	m, err := c.Quiesce(ctx, extra.ID)
	if err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	err = m.Retire(ctx, func(root string) error {
		if _, lockErr := profile.AcquireDesktop(root); !errors.Is(lockErr, profile.ErrInUse) {
			t.Errorf("the lock is not held during the operation: %v", lockErr)
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("retire: %v", err)
	}
	// The failed operation leaves the board running as before.
	if st := status(t, c, extra.ID); st.State != "running" || st.Quiesced || f.count(f.starts, extra.ID) != 2 {
		t.Fatalf("after a failed retire: %+v, %d starts", st, f.count(f.starts, extra.ID))
	}
	if rec := get(httpOf(c, extra.ID), "/"); rec.Body.String() != "Extra" {
		t.Errorf("board does not serve: %q", rec.Body)
	}

	m, err = c.Quiesce(ctx, extra.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = m.Retire(ctx, func(root string) error { return cat.Remove(extra.ID) })
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Status()) != 1 || f.count(f.stops, extra.ID) != 2 {
		t.Errorf("%+v, %d stops", c.Status(), f.count(f.stops, extra.ID))
	}
	if err := m.Retire(ctx, nil); err == nil {
		t.Error("retiring twice")
	}
	if _, err := cat.Get(extra.ID); !errors.Is(err, profile.ErrNotFound) {
		t.Errorf("removed board: %v", err)
	}
}

// httpOf serves one board, whether or not the window shows it.
func httpOf(c *coordinator, id string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l, err := c.Acquire(id)
		if err != nil {
			http.Error(w, err.Error(), 503)
			return
		}
		defer l.Release()
		l.Service.Handler.ServeHTTP(w, r)
	})
}

func TestQuitStopsEveryBoardOnceAndMaintenanceBlocksNothing(t *testing.T) {
	cat, _ := openCatalog(t)
	f := newFake()
	f.enter, f.hold = make(chan string, 1), make(chan struct{})
	c, _ := testCoordinator(t, cat, f.factory(t))
	ctx := context.Background()
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	extra, _ := c.Add(ctx, "Extra")
	def, _ := cat.Active()
	// A request that never ends, as with a dialog nobody answers.
	go get(c, "/")
	<-f.enter
	m, err := c.Quiesce(ctx, extra.ID)
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if err := c.Stop(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if d := time.Since(start); d > 4*time.Second {
		t.Errorf("Quit took %v", d)
	}
	for _, id := range []string{def.ID, extra.ID} {
		if n := f.count(f.stops, id); n != 1 {
			t.Errorf("board %s stopped %d times", id, n)
		}
		lock, err := profile.AcquireDesktop(mustGet(t, cat, id).Root)
		if err != nil {
			t.Errorf("lock of %s after Quit: %v", id, err)
			continue
		}
		lock.Close()
	}
	if _, err := c.Acquire(def.ID); !errors.Is(err, ErrClosing) {
		t.Errorf("lease after Quit: %v", err)
	}
	if _, err := c.Add(ctx, "Late"); !errors.Is(err, ErrClosing) {
		t.Errorf("add after Quit: %v", err)
	}
	if err := m.Retire(ctx, func(string) error { return nil }); err == nil {
		t.Error("retire after Quit")
	}
	close(f.hold)
}

func mustGet(t *testing.T, cat *profile.Catalog, id string) profile.Board {
	t.Helper()
	b, err := cat.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Agents survive a Quit in tmux and each board finds its own after a restart.
func TestQuitLeavesAgentsAliveAndRestartFindsThem(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
	cat, _ := openCatalog(t)
	boards := newRealBoards(t)
	ctx := context.Background()
	if _, err := cat.Create("Second", func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	c, _ := testCoordinator(t, cat, boards.factory())
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	list, _ := cat.List()
	cwd, _ := filepath.EvalSymlinks(t.TempDir())
	ids := map[string]string{}
	for _, b := range list {
		run, err := openedApp(t, c, b.ID).Runs.Start(ctx, runs.Spec{CardID: "c", Cwd: cwd, Runtime: "none", Mode: "auto"}, "",
			func(runs.Run) (runs.Command, error) { return runs.Command{Argv: []string{"/bin/sleep", "60"}}, nil })
		if err != nil {
			t.Fatal(err)
		}
		ids[b.ID] = run.ID
	}
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}

	again, _ := testCoordinator(t, cat, boards.factory())
	if err := again.Start(ctx); err != nil {
		t.Fatal(err)
	}
	for _, b := range list {
		app := openedApp(t, again, b.ID)
		if err := app.Runs.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		live, err := app.Runs.Live(ctx)
		if err != nil || len(live) != 1 || live[0].ID != ids[b.ID] || live[0].Disconnected {
			t.Errorf("%s after a restart: %+v, %v", b.Name, live, err)
		}
		app.Runs.End(ctx, ids[b.ID])
	}
}
