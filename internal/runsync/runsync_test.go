package runsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/relay"
	"github.com/apogeedev/lunar/internal/relay/journal"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

var ctx = context.Background()

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "lrs")
	must(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// host is a relay on its machine, which can be restarted.
type host struct {
	t      *testing.T
	layout relay.Layout
	opts   journal.Options
	sup    *relay.Supervisor
	stop   func()
}

func newHost(t *testing.T, id remote.Identity, home string) *host {
	t.Helper()
	l, err := relay.NewLayout(id, home, "/tmp", os.Getuid())
	must(t, err)
	h := &host{t: t, layout: l}
	t.Cleanup(func() {
		if h.stop != nil {
			h.stop()
		}
	})
	return h
}

func (h *host) start() {
	h.t.Helper()
	sup, err := relay.Start(relay.Options{Layout: h.layout, Journal: h.opts, LiveWork: func() bool { return true }})
	must(h.t, err)
	c, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		sup.Run(c)
	}()
	h.sup, h.stop = sup, func() { cancel(); <-done; h.stop = nil }
}

func (h *host) journal() *journal.Journal {
	h.t.Helper()
	j, err := h.sup.Journal()
	must(h.t, err)
	return j
}

func (h *host) record(ref remote.RunRef, entries ...journal.Entry) {
	h.t.Helper()
	_, err := h.journal().Append(ctx, ref, entries...)
	must(h.t, err)
}

// cutConn breaks once it has carried its budget of received bytes.
type cutConn struct {
	net.Conn
	left atomic.Int64
}

func (c *cutConn) Read(p []byte) (int, error) {
	left := c.left.Load()
	if left <= 0 {
		c.Conn.Close()
		return 0, errors.New("the link broke")
	}
	n, err := c.Conn.Read(p[:min(int64(len(p)), left)])
	c.left.Add(int64(-n))
	return n, err
}

func (h *host) dial(budget int64, limits remote.Limits) *remote.Conn {
	h.t.Helper()
	c, err := net.Dial("unix", h.layout.Socket)
	must(h.t, err)
	cut := &cutConn{Conn: c}
	cut.left.Store(budget)
	d, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := remote.Dial(d, cut, remote.Config{Identity: h.layout.Identity, Limits: limits})
	must(h.t, err)
	h.t.Cleanup(func() { conn.Close() })
	return conn
}

const unlimited = int64(1) << 60

func openStore(t *testing.T) *runs.Manager {
	t.Helper()
	m, err := runs.Open(ctx, t.TempDir(), runs.Options{Tmux: "/nonexistent/tmux", SocketDir: tempDir(t)})
	must(t, err)
	t.Cleanup(func() { m.Close() })
	return m
}

func reserve(t *testing.T, m *runs.Manager, id remote.Identity, card, runID string) runs.Run {
	t.Helper()
	run, err := m.ReserveRemote(ctx, runs.Spec{CardID: card, Runtime: "claude", Model: "m", Effort: "high", Mode: "auto"},
		runs.RemoteTarget{Installation: id.Installation, Machine: id.Machine, Identity: sshHost, Target: "t1", Label: "lab", Cwd: "/srv/work"},
		"", &runs.Kickstart{RunID: runID, Input: runs.Input{Text: "go", Wire: "go"}})
	must(t, err)
	return run
}

// transcript is n turns that use every kind of event, deltas and replacements
// included.
func transcript(n int) []journal.Entry {
	var out []journal.Entry
	add := func(kind string, v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			panic(err)
		}
		out = append(out, journal.Entry{SourceKey: fmt.Sprint("s", len(out)), Kind: kind, Payload: raw})
	}
	type o = map[string]any
	for i := range n {
		id := func(s string) string { return fmt.Sprint(s, i) }
		add("status", o{"state": "working"})
		add("message", o{"id": id("u"), "role": "user", "text": "do <this> & \"that\" — né\u2028"})
		add("message", o{"id": id("tmp"), "role": "assistant", "delta": "Hel", "partial": true})
		add("message", o{"id": id("tmp"), "role": "assistant", "delta": "lo", "partial": true})
		add("message", o{"id": id("a"), "replaces": id("tmp"), "role": "assistant", "text": "Hello"})
		add("tool_call", o{"id": id("c"), "name": "Bash", "input": o{"command": "make", "n": 12345678901234567}})
		add("tool_result", o{"id": id("c"), "output": strings.Repeat("line\n", i%50), "error": i%7 == 0})
		add("request", o{"id": id("q"), "type": "question", "questions": []o{{"question": "?", "options": []string{"a", "b"}}}})
		add("request", o{"id": id("q2"), "replaces": id("q"), "type": "permission", "command": "rm"})
		add("resolved", o{"id": id("q"), "answers": []o{{"selected": []string{"a"}, "text": ""}}})
		add("plan", o{"id": id("p"), "text": "plan", "status": "approved"})
		add("notice", o{"text": "runtime \u0001 extra", "vendor": o{"x": nil}})
		add("status", o{"state": "idle", "error": "limit"})
	}
	return append(out, journal.Entry{SourceKey: "end", Kind: "status", Payload: json.RawMessage(`{"state":"idle","error":"process exited"}`)})
}

type item struct {
	Seq     int64
	Kind    string
	Payload any
}

func history(t *testing.T, m *runs.Manager, runID string) []item {
	t.Helper()
	var out []item
	after := int64(0)
	for {
		page, err := m.Events(ctx, runID, runs.Page{After: &after})
		must(t, err)
		if len(page) == 0 {
			return out
		}
		for _, ev := range page {
			d := json.NewDecoder(strings.NewReader(string(ev.Payload)))
			d.UseNumber()
			var v any
			must(t, d.Decode(&v))
			out = append(out, item{ev.Seq, ev.Kind, v})
			after = ev.Seq
		}
	}
}

// uninterrupted is the history of entries recorded directly by a local store.
func uninterrupted(t *testing.T, entries []journal.Entry) []item {
	t.Helper()
	m := openStore(t)
	run := reserve(t, m, remote.Identity{Installation: "i", Machine: "m"}, "c", "")
	for _, e := range entries {
		_, _, err := m.Append(ctx, run.ID, e.SourceKey, e.Kind, e.Payload)
		must(t, err)
	}
	return history(t, m, run.ID)
}

func same(t *testing.T, got, want []item) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d events, want %d", len(got), len(want))
	}
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Fatalf("event %d is %+v, want %+v", i, got[i], want[i])
		}
	}
}

func seq(t *testing.T, m *runs.Manager, runID string) uint64 {
	t.Helper()
	run, err := m.Run(ctx, runID)
	must(t, err)
	return run.Remote.SyncedSeq
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func unacked(t *testing.T, h *host) uint64 { return h.journal().Health(ctx).Unacked }

// flaky is a store with failures around the commit.
type flaky struct {
	*runs.Manager
	// before and after run around a batch's commit.
	before, after func(remote.Batch) error
}

func (f *flaky) IngestRemote(ctx context.Context, from runs.Source, b remote.Batch) (remote.Ack, error) {
	if f.before != nil {
		if err := f.before(b); err != nil {
			return remote.Ack{}, err
		}
	}
	ack, err := f.Manager.IngestRemote(ctx, from, b)
	if err == nil && f.after != nil {
		err = f.after(b)
	}
	return ack, err
}

func call(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(ctx, 20*time.Second)
	t.Cleanup(cancel)
	return c
}

// sshHost is the machine that every relay here is verified to be on.
const sshHost = "lab"

var identity = remote.Identity{Installation: "iaaaa0000", Machine: "m0001"}

// Links that break after any number of bytes, a relay that restarts, a
// recorder that starts over and acks that are lost: the local history comes
// out as if nothing had happened.
func TestInterruptedSyncMatchesUninterruptedRun(t *testing.T) {
	entries := transcript(40)
	want := uninterrupted(t, entries)
	for seed := range int64(6) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			rnd := rand.New(rand.NewSource(seed))
			h, m := newHost(t, identity, tempDir(t)), openStore(t)
			h.start()
			run := reserve(t, m, identity, "c", "run1")
			ref := run.Remote.Ref(run.ID)
			must(t, h.journal().Create(ctx, ref))
			breaks, next := 0, 0
			for next < len(entries) || seq(t, m, run.ID) < uint64(len(entries)) {
				if breaks++; breaks > 500 {
					t.Fatal("no progress")
				}
				// Recorded while nobody is connected.
				step := min(len(entries), next+rnd.Intn(60))
				h.record(ref, entries[next:step]...)
				next = step
				if rnd.Intn(4) == 0 {
					h.stop()
					h.start()
					must(t, h.journal().Create(ctx, ref))
					h.record(ref, entries[:next]...)
				}
				conn := h.dial(1200+rnd.Int63n(20000), remote.Limits{MaxBatch: 1 + rnd.Intn(20), EventWindow: 1 + rnd.Intn(4)})
				store := &flaky{Manager: m}
				if lose := rnd.Intn(4); lose < 2 {
					n := rnd.Intn(5)
					hook := func(remote.Batch) error {
						if n--; n < 0 {
							conn.Close() // so the ack never leaves
						}
						return nil
					}
					if lose == 0 {
						store.before = hook
					} else {
						store.after = hook
					}
				}
				c := New(conn, sshHost, store)
				done := make(chan error, 1)
				go func() { done <- c.Run(ctx) }()
				if err := c.Subscribe(call(t), run.ID); err != nil && conn.Err() == nil {
					t.Fatalf("subscribe: %v", err)
				}
				// Recorded while the events stream.
				step = min(len(entries), next+rnd.Intn(30))
				h.record(ref, entries[next:step]...)
				next = step
				select {
				case <-done:
				case <-time.After(50 * time.Millisecond):
					conn.Close()
					<-done
				}
			}
			same(t, history(t, m, run.ID), want)

			// The last ack may be lost; subscribing again settles it.
			conn := h.dial(unlimited, Limits)
			c := New(conn, sshHost, m)
			go c.Run(ctx)
			must(t, c.Subscribe(call(t), run.ID))
			waitFor(t, "the relay to forget what is stored", func() bool { return unacked(t, h) == 0 })
			got, err := m.Run(ctx, run.ID)
			must(t, err)
			if a, err := m.Activity(ctx, got); err != nil || a.State != runs.ActivityStarting {
				t.Errorf("activity %+v, %v", a, err)
			}
		})
	}
}

func TestLostAckIsReplayedOnce(t *testing.T) {
	entries := transcript(3)
	h, m := newHost(t, identity, tempDir(t)), openStore(t)
	h.start()
	run := reserve(t, m, identity, "c", "run1")
	ref := run.Remote.Ref(run.ID)
	must(t, h.journal().Create(ctx, ref))
	h.record(ref, entries...)
	conn := h.dial(unlimited, remote.Limits{MaxBatch: 10})
	lost := errors.New("crashed after the commit")
	c := New(conn, sshHost, &flaky{Manager: m, after: func(remote.Batch) error { return lost }})
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	c.Subscribe(call(t), run.ID)
	var re *RunError
	if err := <-done; !errors.Is(err, lost) || !errors.As(err, &re) || re.RunID != run.ID {
		t.Fatalf("run: %v", err)
	}
	if n := seq(t, m, run.ID); n != 10 || unacked(t, h) != uint64(len(entries)) {
		t.Fatalf("%d stored, %d kept", n, unacked(t, h))
	}
	// A replay from before what is stored, as from an older cursor, adds nothing.
	b, err := h.journal().Read(ctx, ref, "", remote.Limits{MaxFrame: 1 << 20, MaxBatch: 15})
	must(t, err)
	for range 2 {
		if ack, err := m.IngestRemote(ctx, runs.Source{Relay: identity, Identity: sshHost}, b); err != nil || ack.Seq != 15 {
			t.Fatalf("ingest: %+v %v", ack, err)
		}
	}
	conn = h.dial(unlimited, Limits)
	c = New(conn, sshHost, m)
	go c.Run(ctx)
	must(t, c.Subscribe(call(t), run.ID))
	waitFor(t, "the rest", func() bool { return unacked(t, h) == 0 })
	same(t, history(t, m, run.ID), uninterrupted(t, entries))
}

func TestSameRunIDInTwoProfiles(t *testing.T) {
	home := tempDir(t) // one account on one machine
	ids := []remote.Identity{identity, {Installation: "ibbbb0000", Machine: "m0001"}}
	var wg sync.WaitGroup
	var checks []func()
	for i, id := range ids {
		h, m := newHost(t, id, home), openStore(t)
		h.start()
		run := reserve(t, m, id, "c", "run1")
		ref := run.Remote.Ref(run.ID)
		must(t, h.journal().Create(ctx, ref))
		entries := transcript(5 + i)
		for k := range entries {
			entries[k].Payload = json.RawMessage(strings.Replace(string(entries[k].Payload), "{", fmt.Sprintf(`{"profile":%d,`, i), 1))
		}
		want := uninterrupted(t, entries)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, e := range entries {
				if _, err := h.journal().Append(ctx, ref, e); err != nil {
					t.Error(err)
				}
			}
		}()
		c := New(h.dial(unlimited, Limits), sshHost, m)
		go c.Run(ctx)
		must(t, c.Subscribe(call(t), run.ID))
		checks = append(checks, func() {
			waitFor(t, "sync", func() bool { return seq(t, m, run.ID) == uint64(len(entries)) })
			same(t, history(t, m, run.ID), want)
		})
	}
	wg.Wait()
	for _, check := range checks {
		check()
	}
}

// A connection to one profile's relay leaves another profile's run alone, though
// that relay has a run of the same ID and generation. So does one to the relay of
// another machine that the same SSH destination leads to, whose IDs are all the same.
func TestRunOfAnotherRelayIsRefused(t *testing.T) {
	t.Run("another profile", func(t *testing.T) {
		home := tempDir(t)
		refusesAnotherRelay(t, home, home, remote.Identity{Installation: "ibbbb0000", Machine: identity.Machine}, sshHost)
	})
	t.Run("another machine", func(t *testing.T) {
		refusesAnotherRelay(t, tempDir(t), tempDir(t), identity, "another host")
	})
}

func refusesAnotherRelay(t *testing.T, home, otherHome string, other remote.Identity, otherHost string) {
	t.Helper()
	m := openStore(t)
	run := reserve(t, m, identity, "c", "run1")
	ref := run.Remote.Ref(run.ID)
	a, b := newHost(t, identity, home), newHost(t, other, otherHome)
	entries := transcript(1)
	for _, h := range []*host{a, b} {
		h.start()
		must(t, h.journal().Create(ctx, ref))
	}
	a.record(ref, entries...)
	b.record(ref, journal.Entry{SourceKey: "b", Kind: "notice", Payload: json.RawMessage(`{"text":"of the other relay"}`)})
	untouched := func() {
		t.Helper()
		got, err := m.Run(ctx, run.ID)
		must(t, err)
		if got.Remote.Cursor != "" || got.Remote.SyncedSeq != 0 || len(history(t, m, run.ID)) != 0 {
			t.Fatalf("stored another relay's events: %+v", got.Remote)
		}
		if n := unacked(t, b); n != 1 {
			t.Fatalf("the other relay keeps %d events, want 1", n)
		}
	}

	conn := b.dial(unlimited, Limits)
	c := New(conn, otherHost, m)
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	if err := c.Subscribe(call(t), run.ID); !errors.Is(err, remote.ErrWrongProfile) {
		t.Fatalf("subscribe: %v", err)
	}
	untouched()

	// Its events are refused even if they come, and are not acknowledged.
	_, err := conn.Call(call(t), remote.Call{Op: remote.OpSubscribe, Run: &ref})
	must(t, err)
	var re *RunError
	select {
	case err = <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the events were not refused")
	}
	if !errors.Is(err, remote.ErrWrongProfile) || !errors.As(err, &re) || re.RunID != run.ID {
		t.Fatalf("run: %v", err)
	}
	untouched()

	// The run's own relay then delivers all of it.
	c = New(a.dial(unlimited, Limits), sshHost, m)
	go c.Run(ctx)
	must(t, c.Subscribe(call(t), run.ID))
	waitFor(t, "sync", func() bool { return unacked(t, a) == 0 })
	same(t, history(t, m, run.ID), uninterrupted(t, entries))
	if n := unacked(t, b); n != 1 {
		t.Fatalf("the other relay keeps %d events, want 1", n)
	}
}

func TestLongTranscriptAndLargeEvents(t *testing.T) {
	entries := transcript(400)
	big := strings.Repeat("<output>", 300<<10) // 2.4 MB, over the default frame
	entries = append(entries, journal.Entry{SourceKey: "big", Kind: "tool_result", Payload: json.RawMessage(fmt.Sprintf(`{"id":"big","output":%q}`, big))},
		journal.Entry{SourceKey: "after", Kind: "notice", Payload: json.RawMessage(`{"text":"after"}`)})
	h, m := newHost(t, identity, tempDir(t)), openStore(t)
	h.start()
	run := reserve(t, m, identity, "c", "run1")
	ref := run.Remote.Ref(run.ID)
	must(t, h.journal().Create(ctx, ref))
	h.record(ref, entries...)

	// A connection with small frames stops before the large event and says why.
	small := func() error {
		conn := h.dial(unlimited, remote.Limits{})
		c := New(conn, sshHost, m)
		done := make(chan error, 1)
		go func() { done <- c.Run(ctx) }()
		if err := c.Subscribe(call(t), run.ID); err != nil {
			conn.Close()
			<-done
			return err
		}
		<-done
		return nil
	}
	var err error
	for range 50 {
		if err = small(); err != nil {
			break
		}
	}
	var re *remote.Error
	if !errors.As(err, &re) || re.Code != remote.CodeEventTooLarge {
		t.Fatalf("small frames: %v", err)
	}
	if n := seq(t, m, run.ID); n != uint64(len(entries)-2) {
		t.Fatalf("%d events before the large one", n)
	}
	c := New(h.dial(unlimited, Limits), sshHost, m)
	go c.Run(ctx)
	must(t, c.Subscribe(call(t), run.ID))
	waitFor(t, "the large event", func() bool { return seq(t, m, run.ID) == uint64(len(entries)) })
	same(t, history(t, m, run.ID), uninterrupted(t, entries))
}

// A local store that fails keeps its place, and the relay keeps the events.
// However many runs are replayed to a controller that has stopped
// acknowledging, only the window and one more page are in memory.
func TestStalledReplayOfManyRunsIsBounded(t *testing.T) {
	h := newHost(t, identity, tempDir(t))
	h.start()
	const runs, size = 40, 400 << 10
	payload, err := json.Marshal(map[string]string{"text": strings.Repeat("x", size)})
	must(t, err)
	refs := make([]remote.RunRef, runs)
	for i := range refs {
		refs[i] = remote.RunRef{Run: fmt.Sprint("run", i), Generation: 1}
		must(t, h.journal().Create(ctx, refs[i]))
		h.record(refs[i], journal.Entry{SourceKey: "a", Kind: "notice", Payload: payload},
			journal.Entry{SourceKey: "b", Kind: "notice", Payload: payload})
		must(t, h.journal().Seal(ctx, refs[i]))
	}
	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	conn := h.dial(unlimited, remote.Limits{EventWindow: 1})
	before := heap()
	for _, ref := range refs {
		// Answered though the window is full.
		_, err := conn.Call(call(t), remote.Call{Op: remote.OpSubscribe, Run: &ref})
		must(t, err)
	}
	// A page and its frame for each run would be some 32 MB.
	for end := time.Now().Add(500 * time.Millisecond); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if now := heap(); now > before+8<<20 {
			t.Fatalf("a stalled controller holds %d bytes", now-before)
		}
	}
	// Once it goes on, every run gets there.
	last := map[remote.RunRef]uint64{}
	for n := 0; n < 2*runs; {
		select {
		case b, ok := <-conn.Events():
			if !ok {
				t.Fatal(conn.Err())
			}
			for _, ev := range b.Events {
				if n++; ev.Seq != last[b.Run]+1 {
					t.Fatalf("event %d of %v after %d", ev.Seq, b.Run, last[b.Run])
				}
				last[b.Run] = ev.Seq
			}
			must(t, conn.Ack(remote.Ack{Run: b.Run, Seq: last[b.Run], Cursor: b.Cursor}))
		case <-time.After(20 * time.Second):
			t.Fatalf("stuck after %d events", n)
		}
	}
	waitFor(t, "acknowledgements", func() bool { return unacked(t, h) == 0 })
}

func TestLocalStorageFailure(t *testing.T) {
	entries := transcript(4)
	h, m := newHost(t, identity, tempDir(t)), openStore(t)
	h.start()
	run := reserve(t, m, identity, "c", "run1")
	ref := run.Remote.Ref(run.ID)
	must(t, h.journal().Create(ctx, ref))
	h.record(ref, entries...)
	full := errors.New("disk full")
	conn := h.dial(unlimited, remote.Limits{MaxBatch: 7})
	n := 0
	c := New(conn, sshHost, &flaky{Manager: m, before: func(remote.Batch) error {
		if n++; n > 2 {
			return full
		}
		return nil
	}})
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	c.Subscribe(call(t), run.ID)
	if err := <-done; !errors.Is(err, full) {
		t.Fatalf("run: %v", err)
	}
	if got := seq(t, m, run.ID); got != 14 {
		t.Fatalf("%d events stored", got)
	}
	if left := unacked(t, h); left < uint64(len(entries)-14) {
		t.Fatalf("the relay kept only %d events", left)
	}
	c = New(h.dial(unlimited, Limits), sshHost, m)
	go c.Run(ctx)
	must(t, c.Subscribe(call(t), run.ID))
	waitFor(t, "the rest", func() bool { return unacked(t, h) == 0 })
	same(t, history(t, m, run.ID), uninterrupted(t, entries))
}

// fakeRelay answers every subscription and sends batches of its choosing.
func fakeRelay(t *testing.T, batches ...remote.Batch) *remote.Conn {
	t.Helper()
	a, b := net.Pipe()
	var conn *remote.Conn
	ready := make(chan struct{})
	accepted := make(chan error, 1)
	go func() {
		var err error
		conn, err = remote.Accept(call(t), b, remote.Config{Identity: identity, Instance: "r1",
			Handler: remote.HandlerFunc(func(context.Context, remote.Call) (remote.Reply, error) {
				<-ready
				return remote.Reply{Sent: func() {
					go func() {
						for _, b := range batches {
							conn.SendEvents(ctx, b)
						}
					}()
				}}, nil
			})})
		close(ready)
		accepted <- err
	}()
	c, err := remote.Dial(call(t), a, remote.Config{Identity: identity})
	must(t, err)
	must(t, <-accepted)
	t.Cleanup(func() { c.Close(); conn.Close() })
	return c
}

// Events that skip some are not stored; the next subscription brings all.
func TestGapIsRefusedAndRefetched(t *testing.T) {
	entries := transcript(1)
	h, m := newHost(t, identity, tempDir(t)), openStore(t)
	h.start()
	run := reserve(t, m, identity, "c", "run1")
	ref := run.Remote.Ref(run.ID)
	must(t, h.journal().Create(ctx, ref))
	h.record(ref, entries...)
	first, err := h.journal().Read(ctx, ref, "", remote.Limits{MaxFrame: 1 << 20, MaxBatch: 3})
	must(t, err)
	late, err := h.journal().Read(ctx, ref, first.Cursor, remote.Limits{MaxFrame: 1 << 20, MaxBatch: 3})
	must(t, err)
	c := New(fakeRelay(t, late), sshHost, m)
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	c.Subscribe(call(t), run.ID)
	if err := <-done; !errors.Is(err, runs.ErrConflict) {
		t.Fatalf("run: %v", err)
	}
	if n := seq(t, m, run.ID); n != 0 || len(history(t, m, run.ID)) != 0 {
		t.Fatalf("stored up to %d over a gap", n)
	}
	c = New(h.dial(unlimited, Limits), sshHost, m)
	go c.Run(ctx)
	must(t, c.Subscribe(call(t), run.ID))
	waitFor(t, "all events", func() bool { return unacked(t, h) == 0 })
	same(t, history(t, m, run.ID), uninterrupted(t, entries))
}

func TestSubscribeRefusals(t *testing.T) {
	h, m := newHost(t, identity, tempDir(t)), openStore(t)
	h.start()
	run := reserve(t, m, identity, "c", "run1")
	ref := run.Remote.Ref(run.ID)
	conn := h.dial(unlimited, Limits)
	subscribe := func(ref remote.RunRef, after string) string {
		t.Helper()
		args, err := json.Marshal(remote.SubscribeArgs{After: after})
		must(t, err)
		_, err = conn.Call(call(t), remote.Call{Op: remote.OpSubscribe, Run: &ref, Args: args})
		if err == nil {
			return ""
		}
		var re *remote.Error
		if !errors.As(err, &re) || re.Outcome != remote.NotApplied {
			t.Fatalf("subscribe: %v", err)
		}
		return re.Code
	}
	if got := subscribe(ref, ""); got != remote.CodeNotFound {
		t.Errorf("unknown run: %q", got)
	}
	must(t, h.journal().Create(ctx, ref))
	h.record(ref, transcript(1)...)
	if got := subscribe(remote.RunRef{Run: ref.Run, Generation: 9}, ""); got != remote.CodeStaleGeneration {
		t.Errorf("unknown generation: %q", got)
	}
	if got := subscribe(ref, "0123-1"); got != remote.CodeUnknownCursor {
		t.Errorf("cursor of a lost journal: %q", got)
	}
	b, err := h.journal().Read(ctx, ref, "", remote.Limits{MaxFrame: 1 << 20, MaxBatch: 3})
	must(t, err)
	must(t, h.journal().Ack(ctx, ref, b.Cursor))
	if got := subscribe(ref, ""); got != remote.CodeHistoryGone {
		t.Errorf("acknowledged events: %q", got)
	}
	if err := New(conn, sshHost, m).Subscribe(call(t), run.ID); err == nil {
		t.Error("the client hid that history is gone")
	}
	if got := subscribe(ref, b.Cursor); got != "" {
		t.Errorf("subscribe: %q", got)
	}
	if got := subscribe(ref, b.Cursor); got != remote.CodeInvalidArgs {
		t.Errorf("second subscription: %q", got)
	}
}

func relayStatus(t *testing.T, conn *remote.Conn) *remote.Storage {
	t.Helper()
	r, err := conn.Call(call(t), remote.Call{Op: remote.OpStatus})
	must(t, err)
	var s remote.Status
	must(t, json.Unmarshal(r.Result, &s))
	if s.Storage == nil {
		t.Fatal("status has no storage")
	}
	return s.Storage
}

func TestRelayStorageIsReported(t *testing.T) {
	var free atomic.Uint64
	free.Store(1 << 40)
	h, m := newHost(t, identity, tempDir(t)), openStore(t)
	h.opts = journal.Options{FreeSpace: func(string) (uint64, error) { return free.Load(), nil }}
	h.start()
	run := reserve(t, m, identity, "c", "run1")
	ref := run.Remote.Ref(run.ID)
	must(t, h.journal().Create(ctx, ref))
	entries := transcript(1)
	h.record(ref, entries[:5]...)
	conn := h.dial(unlimited, Limits)
	if s := relayStatus(t, conn); s.State != remote.StorageOK || s.Unacked != 5 {
		t.Fatalf("storage %+v", s)
	}
	free.Store(0)
	if _, err := h.journal().Append(ctx, ref, entries[5]); !errors.Is(err, journal.ErrLowDisk) {
		t.Fatalf("append: %v", err)
	}
	if s := relayStatus(t, conn); s.State != remote.StorageLowDisk || s.Since == nil || s.Message == "" {
		t.Fatalf("storage %+v", s)
	}
	// What is recorded is still delivered, and the rest once there is room.
	c := New(conn, sshHost, m)
	go c.Run(ctx)
	must(t, c.Subscribe(call(t), run.ID))
	waitFor(t, "delivery on a full disk", func() bool { return unacked(t, h) == 0 })
	free.Store(1 << 40)
	h.record(ref, entries[5:]...)
	waitFor(t, "the rest", func() bool { return seq(t, m, run.ID) == uint64(len(entries)) })
	same(t, history(t, m, run.ID), uninterrupted(t, entries))
	h.stop()

	// A journal that cannot be read does not keep the relay from saying so.
	must(t, os.WriteFile(h.layout.Journal, []byte(strings.Repeat("junk", 5000)), 0o600))
	h.start()
	conn = h.dial(unlimited, Limits)
	if s := relayStatus(t, conn); s.State != remote.StorageFailed || s.Message == "" {
		t.Fatalf("storage %+v", s)
	}
	args, _ := json.Marshal(remote.OperationArgs{Operation: "op1"})
	_, err := conn.Call(call(t), remote.Call{Op: remote.OpOperation, Args: args})
	var re *remote.Error
	if !errors.As(err, &re) || re.Code != remote.CodeStorage || re.Outcome != remote.Unknown {
		t.Fatalf("operation of an unreadable journal: %v", err)
	}
}

func TestOperationStatusAfterRestart(t *testing.T) {
	h := newHost(t, identity, tempDir(t))
	h.start()
	ask := func(op string) (remote.Reply, error) {
		args, _ := json.Marshal(remote.OperationArgs{Operation: op})
		return h.dial(unlimited, Limits).Call(call(t), remote.Call{Op: remote.OpOperation, Args: args})
	}
	var re *remote.Error
	if _, err := ask("op1"); !errors.As(err, &re) || re.Code != remote.CodeNotFound || re.Outcome != remote.NotApplied {
		t.Fatalf("never sent: %v", err)
	}
	_, begun, err := h.journal().Begin(ctx, remote.Call{Op: remote.OpLaunch, Operation: "op1"})
	if err != nil || !begun {
		t.Fatal(begun, err)
	}
	h.stop()
	h.start()
	if r, err := ask("op1"); err != nil || !r.Pending {
		t.Fatalf("pending: %+v %v", r, err)
	}
	must(t, h.journal().Finish(ctx, "op1", remote.Reply{Result: json.RawMessage(`{"state":"ready"}`)}, nil))
	h.stop()
	h.start()
	if r, err := ask("op1"); err != nil || r.Pending || string(r.Result) != `{"state":"ready"}` {
		t.Fatalf("done: %+v %v", r, err)
	}
}
