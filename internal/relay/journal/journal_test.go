package journal

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
)

// TestMain lets the test binary be a recorder that is killed: with
// LUNAR_JOURNAL_TEST set it appends to that journal, saying each seq once it
// is confirmed.
func TestMain(m *testing.M) {
	if path := os.Getenv("LUNAR_JOURNAL_TEST"); path != "" {
		ctx := context.Background()
		j, err := Open(ctx, path, Options{})
		if err == nil {
			err = j.Create(ctx, ref)
		}
		pad := strings.Repeat("x", 100<<10)
		for i := 1; err == nil; i++ {
			// From the start each time, as a recorder that starts over does.
			var last uint64
			last, err = j.Append(ctx, ref, entry(i, pad), entry(i+1, pad))
			fmt.Println(last)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

var (
	ctx    = context.Background()
	ref    = remote.RunRef{Run: "run1", Generation: 1}
	limits = remote.DefaultLimits
)

func entry(i int, text string) Entry {
	return Entry{SourceKey: fmt.Sprint("k", i), Kind: "message", Payload: json.RawMessage(fmt.Sprintf(`{"id":"m%d","text":%q}`, i, text))}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func open(t *testing.T, path string, opts Options) *Journal {
	t.Helper()
	j, err := Open(ctx, path, opts)
	must(t, err)
	t.Cleanup(func() { j.Close() })
	return j
}

func fresh(t *testing.T, opts Options) (*Journal, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "journal.db")
	j := open(t, path, opts)
	must(t, j.Create(ctx, ref))
	return j, path
}

// readAll reads from cursor to the end, checking that seqs follow each other.
func readAll(t *testing.T, j *Journal, ref remote.RunRef, cursor string, l remote.Limits) ([]remote.Event, string) {
	t.Helper()
	var out []remote.Event
	for {
		b, err := j.Read(ctx, ref, cursor, l)
		must(t, err)
		if len(b.Events) == 0 {
			return out, cursor
		}
		for _, ev := range b.Events {
			if len(out) > 0 && ev.Seq != out[len(out)-1].Seq+1 {
				t.Fatalf("seq %d after %d", ev.Seq, out[len(out)-1].Seq)
			}
			out = append(out, ev)
		}
		cursor = b.Cursor
	}
}

func appendN(t *testing.T, j *Journal, from, to int, text string) {
	t.Helper()
	for i := from; i <= to; i++ {
		last, err := j.Append(ctx, ref, entry(i, text))
		must(t, err)
		if last != uint64(i) {
			t.Fatalf("append %d gave seq %d", i, last)
		}
	}
}

func TestReplayAfterReopen(t *testing.T) {
	j, path := fresh(t, Options{})
	appendN(t, j, 1, 5, "a <b> & c")
	b, err := j.Read(ctx, ref, "", remote.Limits{MaxFrame: 1 << 20, MaxBatch: 2})
	must(t, err)
	if len(b.Events) != 2 || b.Events[0].Seq != 1 || b.Cursor == "" {
		t.Fatalf("page %+v", b)
	}
	must(t, j.Close())

	j = open(t, path, Options{})
	must(t, j.Create(ctx, ref)) // as a relay that restarts does
	// The recorder starts over from its first source.
	last, err := j.Append(ctx, ref, entry(1, "again"), entry(5, "again"), entry(6, "new"))
	must(t, err)
	if last != 6 {
		t.Fatalf("last seq %d", last)
	}
	got, _ := readAll(t, j, ref, b.Cursor, limits)
	if len(got) != 4 || got[0].Seq != 3 || got[3].SourceKey != "k6" {
		t.Fatalf("resumed with %+v", got)
	}
	var p struct{ Text string }
	must(t, json.Unmarshal(got[0].Payload, &p))
	if p.Text != "a <b> & c" {
		t.Fatalf("payload %s", got[0].Payload)
	}
}

func TestAckDeletesOnlyWhatIsAcknowledged(t *testing.T) {
	j, path := fresh(t, Options{})
	appendN(t, j, 1, 40, strings.Repeat("x", 50<<10))
	before, err := os.Stat(path)
	must(t, err)
	l := remote.Limits{MaxFrame: 1 << 20, MaxBatch: 5}
	first, err := j.Read(ctx, ref, "", l)
	must(t, err)
	var cursor string
	for range 7 {
		b, err := j.Read(ctx, ref, cursor, l)
		must(t, err)
		cursor = b.Cursor
	}
	must(t, j.Ack(ctx, ref, cursor))
	must(t, j.Ack(ctx, ref, first.Cursor)) // late and older
	must(t, j.Ack(ctx, ref, cursor))       // repeated
	st, err := j.Stream(ctx, ref)
	must(t, err)
	if st.AckedSeq != 35 || st.LastSeq != 40 {
		t.Fatalf("stream %+v", st)
	}
	if h := j.Health(ctx); h.State != remote.StorageOK || h.Unacked != 5 {
		t.Fatalf("health %+v", h)
	}
	if got, _ := readAll(t, j, ref, cursor, limits); len(got) != 5 || got[0].Seq != 36 {
		t.Fatalf("%d events left", len(got))
	}
	after, err := os.Stat(path)
	must(t, err)
	if after.Size() > before.Size()/3 {
		t.Errorf("journal went from %d to %d bytes", before.Size(), after.Size())
	}
	// What is gone is said to be, never skipped.
	for _, c := range []string{"", first.Cursor} {
		if _, err := j.Read(ctx, ref, c, limits); !errors.Is(err, ErrCompacted) {
			t.Fatalf("read from %q: %v", c, err)
		}
	}
	// A deleted event is still known to the recorder.
	if last, err := j.Append(ctx, ref, entry(3, "again")); err != nil || last != 40 {
		t.Fatalf("append of a deleted event: %d, %v", last, err)
	}
}

func TestCursorsOfOtherRecordsAreRefused(t *testing.T) {
	j, _ := fresh(t, Options{})
	other := remote.RunRef{Run: "run1", Generation: 2}
	must(t, j.Create(ctx, other))
	appendN(t, j, 1, 3, "a")
	_, end := readAll(t, j, ref, "", limits)
	nonce, _, _ := strings.Cut(end, "-")
	for _, c := range []string{"x", nonce, nonce + "-4", nonce + "-03", nonce + "--1", "0000-1"} {
		if _, err := j.Read(ctx, ref, c, limits); !errors.Is(err, ErrCursor) {
			t.Errorf("read from %q: %v", c, err)
		}
		if err := j.Ack(ctx, ref, c); !errors.Is(err, ErrCursor) {
			t.Errorf("ack of %q: %v", c, err)
		}
	}
	if _, err := j.Read(ctx, other, end, limits); !errors.Is(err, ErrCursor) {
		t.Errorf("cursor of another generation: %v", err)
	}
	if got, _ := readAll(t, j, ref, "", limits); len(got) != 3 {
		t.Fatalf("%d events after refusals", len(got))
	}
	if _, err := j.Read(ctx, remote.RunRef{Run: "none", Generation: 1}, "", limits); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown run: %v", err)
	}
}

func TestPagesFitTheConnection(t *testing.T) {
	j, _ := fresh(t, Options{})
	// '<' takes six bytes on the wire, which its size must count.
	appendN(t, j, 1, 30, strings.Repeat("<", 1500))
	l := remote.Limits{MaxFrame: remote.MinFrameLimit, MaxBatch: 256}
	var cursor string
	n := 0
	for {
		b, err := j.Read(ctx, ref, cursor, l)
		must(t, err)
		if len(b.Events) == 0 {
			break
		}
		raw, err := json.Marshal(b)
		must(t, err)
		if len(raw) > l.MaxFrame-100 {
			t.Fatalf("page of %d bytes", len(raw))
		}
		n += len(b.Events)
		cursor = b.Cursor
	}
	if n != 30 {
		t.Fatalf("%d events", n)
	}
	// One too large for this connection stops it, and passes on a larger one.
	appendN(t, j, 31, 31, strings.Repeat("y", 64<<10))
	appendN(t, j, 32, 32, "small")
	if _, err := j.Read(ctx, ref, cursor, l); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("large event: %v", err)
	}
	if got, _ := readAll(t, j, ref, cursor, limits); len(got) != 2 {
		t.Fatalf("%d events on a larger connection", len(got))
	}
	// One no connection could carry is refused by the recorder.
	if _, err := j.Append(ctx, ref, entry(33, strings.Repeat("<", MaxEvent/6+1))); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("append: %v", err)
	}
}

func TestLongTranscriptIsReadInPages(t *testing.T) {
	j, _ := fresh(t, Options{})
	const n, size = 2000, 20 << 10 // 40 MB
	text := strings.Repeat("x", size)
	for i := 1; i <= n; i += 100 {
		var es []Entry
		for k := i; k < i+100; k++ {
			es = append(es, entry(k, text))
		}
		_, err := j.Append(ctx, ref, es...)
		must(t, err)
	}
	var cursor string
	var peak uint64
	got := 0
	for {
		b, err := j.Read(ctx, ref, cursor, remote.Limits{MaxFrame: remote.MaxFrameLimit, MaxBatch: 4096})
		must(t, err)
		if len(b.Events) == 0 {
			break
		}
		bytes := 0
		for _, ev := range b.Events {
			bytes += len(ev.Payload)
		}
		if bytes > pageBytes {
			t.Fatalf("page of %d bytes", bytes)
		}
		got += len(b.Events)
		cursor = b.Cursor
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		peak = max(peak, ms.HeapAlloc)
	}
	if got != n {
		t.Fatalf("%d events", got)
	}
	if peak > 16<<20 {
		t.Errorf("heap reached %d bytes", peak)
	}
}

func TestSeal(t *testing.T) {
	j, _ := fresh(t, Options{})
	appendN(t, j, 1, 2, "a")
	_, end := readAll(t, j, ref, "", limits)
	// Several readers at the end, as after a replay, and one that gives up.
	type result struct {
		more bool
		err  error
	}
	woken := make(chan result, 3)
	for range cap(woken) {
		go func() {
			more, err := j.Wait(ctx, ref, end)
			woken <- result{more, err}
		}()
	}
	brief, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := j.Wait(brief, ref, end); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait that gives up: %v", err)
	}
	must(t, j.Seal(ctx, ref))
	for range cap(woken) {
		select {
		case r := <-woken:
			if r.more || r.err != nil {
				t.Fatalf("wait at the end of a sealed record: %+v", r)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("seal did not wake readers")
		}
	}
	// Those that come once it is sealed.
	if more, err := j.Wait(ctx, ref, ""); err != nil || !more {
		t.Fatalf("wait before the events: %v %v", more, err)
	}
	if more, err := j.Wait(ctx, ref, end); err != nil || more {
		t.Fatalf("wait after the events: %v %v", more, err)
	}
	if n := len(j.changed); n != 0 {
		t.Errorf("%d watches left without a waiter", n)
	}
	must(t, j.Seal(ctx, ref))
	if _, err := j.Append(ctx, ref, entry(3, "late")); !errors.Is(err, ErrSealed) {
		t.Fatalf("append after seal: %v", err)
	}
	if got, _ := readAll(t, j, ref, "", limits); len(got) != 2 {
		t.Fatalf("%d events after seal", len(got))
	}
}

func TestWaitSeesAppends(t *testing.T) {
	j, _ := fresh(t, Options{})
	woken := make(chan error, 1)
	go func() {
		more, err := j.Wait(ctx, ref, "")
		if err == nil && !more {
			err = errors.New("the record is not complete")
		}
		woken <- err
	}()
	appendN(t, j, 1, 1, "a")
	select {
	case err := <-woken:
		must(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("append did not wake the reader")
	}
	if n := len(j.changed); n != 0 {
		t.Errorf("%d watches left without a waiter", n)
	}
}

func TestLowDiskRefusesAppendsAndKeepsHistory(t *testing.T) {
	var free atomic.Uint64
	free.Store(1 << 30)
	j, _ := fresh(t, Options{MinFree: 1 << 20, FreeSpace: func(string) (uint64, error) { return free.Load(), nil }})
	appendN(t, j, 1, 3, "a")
	free.Store(1000)
	if h := j.Health(ctx); h.State != remote.StorageLowDisk {
		t.Fatalf("health before an append %+v", h)
	}
	if _, err := j.Append(ctx, ref, entry(4, "b")); !errors.Is(err, ErrLowDisk) {
		t.Fatalf("append: %v", err)
	}
	h := j.Health(ctx)
	if h.State != remote.StorageLowDisk || h.Since.IsZero() || h.Unacked != 3 {
		t.Fatalf("health %+v", h)
	}
	// What is recorded can still be read and acknowledged.
	got, end := readAll(t, j, ref, "", limits)
	if len(got) != 3 {
		t.Fatalf("%d events", len(got))
	}
	must(t, j.Ack(ctx, ref, end))
	free.Store(1 << 30)
	appendN(t, j, 4, 4, "b")
	if h := j.Health(ctx); h.State != remote.StorageOK || !h.Since.IsZero() {
		t.Fatalf("health after recovery %+v", h)
	}
}

func TestFullDatabaseRecordsAllOrNothing(t *testing.T) {
	j, _ := fresh(t, Options{})
	appendN(t, j, 1, 3, "a")
	// SQLite's own "disk is full", in the middle of a transaction.
	var pages int
	must(t, j.db.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pages))
	_, err := j.db.ExecContext(ctx, fmt.Sprintf(`PRAGMA max_page_count = %d`, pages+20))
	must(t, err)
	big := strings.Repeat("x", 30<<10)
	// It ends with an entry recorded before.
	batch := []Entry{entry(4, big), entry(5, big), entry(6, big), entry(7, big), entry(3, "a")}
	if _, err := j.Append(ctx, ref, batch...); !errors.Is(err, ErrStorage) {
		t.Fatalf("append: %v", err)
	}
	first := j.Health(ctx)
	blocked := func(after string) {
		t.Helper()
		if h := j.Health(ctx); h.State != remote.StorageFailed || h.Message == "" || h.Since.IsZero() || !h.Since.Equal(first.Since) {
			t.Fatalf("health after %s: %+v", after, h)
		}
	}
	blocked("a failed append")
	got, end := readAll(t, j, ref, "", limits)
	if len(got) != 3 {
		t.Fatalf("%d events after a failed append", len(got))
	}
	// Writes that succeed meanwhile do not mean that recording can go on.
	must(t, j.Ack(ctx, ref, end))
	blocked("an acknowledgement")
	if last, err := j.Append(ctx, ref, entry(1, "a"), entry(2, "a")); err != nil || last != 3 {
		t.Fatalf("repeats: %d %v", last, err)
	}
	blocked("an append of repeats")
	if last, err := j.Append(ctx, ref, entry(3, "a")); err != nil || last != 3 {
		t.Fatalf("repeat of the last entry: %d %v", last, err)
	}
	blocked("a repeat of the failed append's last entry")
	other := remote.RunRef{Run: "run2", Generation: 1}
	must(t, j.Create(ctx, other))
	_, err = j.Append(ctx, other, entry(1, "a"))
	must(t, err)
	must(t, j.Seal(ctx, other))
	blocked("recording another run")
	if _, err := j.Append(ctx, ref, batch...); !errors.Is(err, ErrStorage) {
		t.Fatalf("append again: %v", err)
	}
	blocked("failing again")
	_, err = j.db.ExecContext(ctx, `PRAGMA max_page_count = 1000000`)
	must(t, err)
	last, err := j.Append(ctx, ref, batch...)
	must(t, err)
	if last != 7 {
		t.Fatalf("retry gave seq %d", last)
	}
	if h := j.Health(ctx); h.State != remote.StorageOK {
		t.Fatalf("health after recovery %+v", h)
	}
}

// A failed append stays in the health until every entry of it is recorded,
// whatever else is, and in however many appends.
func TestFailedAppendsAreSettledByTheirEntries(t *testing.T) {
	free := uint64(DefaultMinFree)
	j, _ := fresh(t, Options{FreeSpace: func(string) (uint64, error) { return free, nil }})
	appendN(t, j, 1, 1, "a")
	var pages int
	must(t, j.db.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pages))
	_, err := j.db.ExecContext(ctx, fmt.Sprintf(`PRAGMA max_page_count = %d`, pages+20))
	must(t, err)
	big := strings.Repeat("x", 120<<10)
	for _, batch := range [][]Entry{{entry(2, big), entry(3, "a")}, {entry(4, big), entry(1, "a")}} {
		if _, err := j.Append(ctx, ref, batch...); !errors.Is(err, ErrStorage) {
			t.Fatalf("append: %v", err)
		}
	}
	first := j.Health(ctx)
	// Running low on space as well, and having it again, settles nothing.
	free--
	if _, err := j.Append(ctx, ref, entry(2, big)); !errors.Is(err, ErrLowDisk) {
		t.Fatalf("append on low disk: %v", err)
	}
	free++
	check := func(after, state string) {
		t.Helper()
		h := j.Health(ctx)
		if h.State != state || state == remote.StorageFailed && (h.Message != first.Message || !h.Since.Equal(first.Since)) {
			t.Fatalf("health after %s: %+v, at first %+v", after, h, first)
		}
	}
	check("low disk", remote.StorageFailed)
	for _, step := range []struct {
		key   int
		text  string
		state string
	}{
		{5, "a", remote.StorageFailed}, // new, but not one that failed
		{3, "a", remote.StorageFailed},
		{2, big, remote.StorageFailed},
		{4, big, remote.StorageOK},
	} {
		if step.text == big {
			_, err = j.db.ExecContext(ctx, `PRAGMA max_page_count = 1000000`)
			must(t, err)
		}
		_, err := j.Append(ctx, ref, entry(step.key, step.text))
		must(t, err)
		check(fmt.Sprint("recording entry ", step.key), step.state)
	}
	if len(j.blocked) != 0 {
		t.Fatalf("still blocked: %v", j.blocked)
	}
}

func TestMissingEventIsNotSkipped(t *testing.T) {
	j, _ := fresh(t, Options{})
	appendN(t, j, 1, 5, "a")
	_, err := j.db.ExecContext(ctx, `DELETE FROM events WHERE seq = 3`)
	must(t, err)
	if _, err := j.Read(ctx, ref, "", limits); !errors.Is(err, ErrStorage) {
		t.Fatalf("read over a gap: %v", err)
	}
}

func TestDamagedFileIsRefusedUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.db")
	junk := []byte(strings.Repeat("not a database ", 1000))
	must(t, os.WriteFile(path, junk, 0o600))
	if _, err := Open(ctx, path, Options{}); !errors.Is(err, ErrStorage) {
		t.Fatalf("open: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !reflect.DeepEqual(got, junk) {
		t.Fatalf("the file was changed: %v", err)
	}
}

// A recorder killed at any moment, writes half done, leaves every confirmed
// event, in order, and nothing torn.
func TestKilledWhileWriting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.db")
	var kept uint64
	for round := range 8 {
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), "LUNAR_JOURNAL_TEST="+path)
		cmd.Stderr = os.Stderr
		out, err := cmd.StdoutPipe()
		must(t, err)
		must(t, cmd.Start())
		time.AfterFunc(time.Duration(150+round*17)*time.Millisecond, func() { cmd.Process.Kill() })
		var confirmed uint64
		for sc := bufio.NewScanner(out); sc.Scan(); {
			if n, err := strconv.ParseUint(sc.Text(), 10, 64); err == nil {
				confirmed = n
			}
		}
		cmd.Wait()
		j, err := Open(ctx, path, Options{})
		must(t, err)
		if err := j.Create(ctx, ref); err != nil {
			t.Fatal(err)
		}
		got, _ := readAll(t, j, ref, "", limits)
		n := uint64(len(got))
		if n < max(confirmed, kept) {
			t.Fatalf("round %d: %d events, %d were confirmed and %d kept before", round, n, confirmed, kept)
		}
		for i, ev := range got {
			if ev.Seq != uint64(i+1) || ev.SourceKey != fmt.Sprint("k", i+1) || !json.Valid(ev.Payload) {
				t.Fatalf("round %d: event %d is %d, %s", round, i+1, ev.Seq, ev.SourceKey)
			}
		}
		kept = n
		must(t, j.Close())
	}
	if kept == 0 {
		t.Fatal("nothing was ever recorded")
	}
}

func TestOperationsAreBegunOnce(t *testing.T) {
	j, path := fresh(t, Options{})
	call := remote.Call{Op: remote.OpLaunch, Operation: "op1", Run: &ref, Args: json.RawMessage(`{"cwd":"/a","runtime":"x"}`)}
	if _, err := j.Operation(ctx, "op1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("before: %v", err)
	}
	if _, err := j.Answer(ctx, call); !errors.Is(err, ErrNotFound) {
		t.Fatalf("answer before: %v", err)
	}
	if _, begun, err := j.Begin(ctx, call); err != nil || !begun {
		t.Fatalf("first: %v %v", begun, err)
	}
	must(t, j.Close())
	j = open(t, path, Options{})

	// The relay died: the retry is told that it is pending, not begun again.
	retry := call
	retry.Args = json.RawMessage(`{ "runtime":"x", "cwd":"/a" }`)
	if r, begun, err := j.Begin(ctx, retry); err != nil || begun || !r.Pending {
		t.Fatalf("retry: %+v %v %v", r, begun, err)
	}
	if r, err := j.Answer(ctx, retry); err != nil || !r.Pending {
		t.Fatalf("answer while pending: %+v %v", r, err)
	}
	left := []remote.Call{{Op: call.Op, Operation: "op1", Run: call.Run}}
	if calls, err := j.Pending(ctx); err != nil || !reflect.DeepEqual(calls, left) {
		t.Fatalf("pending: %+v %v", calls, err)
	}
	other := call
	other.Args = json.RawMessage(`{"cwd":"/b","runtime":"x"}`)
	if _, _, err := j.Begin(ctx, other); !errors.Is(err, ErrReused) {
		t.Fatalf("other request: %v", err)
	}
	if _, err := j.Answer(ctx, other); !errors.Is(err, ErrReused) {
		t.Fatalf("answer to another request: %v", err)
	}
	if err := j.Finish(ctx, "op1", remote.Reply{}, remote.Errorf(remote.CodeFailed, remote.Unknown, "?")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown outcome: %v", err)
	}
	// Not applied: the same operation may be tried again.
	must(t, j.Finish(ctx, "op1", remote.Reply{}, remote.Errorf(remote.CodeBusy, remote.NotApplied, "later")))
	var re *remote.Error
	if _, err := j.Operation(ctx, "op1"); !errors.As(err, &re) || re.Outcome != remote.NotApplied {
		t.Fatalf("not applied: %v", err)
	}
	if _, begun, err := j.Begin(ctx, call); err != nil || !begun {
		t.Fatalf("after not applied: %v %v", begun, err)
	}
	want := remote.Reply{Result: json.RawMessage(`{"state":"ready"}`)}
	must(t, j.Finish(ctx, "op1", want, nil))
	if err := j.Finish(ctx, "op1", want, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("finished twice: %v", err)
	}
	if r, begun, err := j.Begin(ctx, call); err != nil || begun || string(r.Result) != string(want.Result) {
		t.Fatalf("after done: %+v %v %v", r, begun, err)
	}
	// Numbers that are the same as float64 are not the same request.
	number := remote.Call{Op: remote.OpLaunch, Operation: "op3", Run: &ref, Args: json.RawMessage(`{"options":{"number":9007199254740992}}`)}
	if _, begun, err := j.Begin(ctx, number); err != nil || !begun {
		t.Fatalf("large number: %v %v", begun, err)
	}
	must(t, j.Finish(ctx, "op3", want, nil))
	if _, begun, err := j.Begin(ctx, number); err != nil || begun {
		t.Fatalf("large number again: %v %v", begun, err)
	}
	number.Args = json.RawMessage(`{"options":{"number":9007199254740993}}`)
	if _, _, err := j.Begin(ctx, number); !errors.Is(err, ErrReused) {
		t.Fatalf("another large number: %v", err)
	}
	// A failure is terminal.
	call.Operation = "op2"
	_, _, err := j.Begin(ctx, call)
	must(t, err)
	must(t, j.Finish(ctx, "op2", remote.Reply{}, remote.Errorf(remote.CodeFailed, remote.Failed, "no")))
	if _, begun, err := j.Begin(ctx, call); begun || !errors.As(err, &re) || re.Outcome != remote.Failed {
		t.Fatalf("after failure: %v %v", begun, err)
	}
}

// TestWithdraw settles an operation that never arrived for good, and changes
// nothing about one that did.
func TestWithdraw(t *testing.T) {
	j, path := fresh(t, Options{})
	call := remote.Call{Op: remote.OpInterrupt, Operation: "op1", Run: &ref, Args: json.RawMessage(`{"turn":"e1"}`)}
	bare := remote.Call{Op: remote.OpInterrupt, Operation: "op1"}
	withdrawn := func(err error) {
		t.Helper()
		var e *remote.Error
		if !errors.As(err, &e) || e.Code != remote.CodeWithdrawn || e.Outcome != remote.Failed {
			t.Fatalf("got %v, want a withdrawn operation", err)
		}
	}
	_, err := j.Withdraw(ctx, "op1")
	withdrawn(err)
	must(t, j.Close())
	j = open(t, path, Options{})
	for _, late := range []remote.Call{call, bare} {
		if _, begun, err := j.Begin(ctx, late); begun || !errors.Is(err, ErrReused) {
			t.Fatalf("a withdrawn operation was begun: %v, %v", begun, err)
		}
	}
	_, err = j.Withdraw(ctx, "op1")
	withdrawn(err)
	if left, err := j.Pending(ctx); err != nil || len(left) != 0 {
		t.Fatalf("pending %+v, %v", left, err)
	}

	call.Operation = "op2"
	if _, begun, err := j.Begin(ctx, call); err != nil || !begun {
		t.Fatalf("begin: %v, %v", begun, err)
	}
	if r, err := j.Withdraw(ctx, "op2"); err != nil || !r.Pending {
		t.Fatalf("under way: %+v, %v", r, err)
	}
	must(t, j.Finish(ctx, "op2", remote.Reply{Result: json.RawMessage(`{"a":1}`)}, nil))
	if r, err := j.Withdraw(ctx, "op2"); err != nil || string(r.Result) != `{"a":1}` {
		t.Fatalf("done: %+v, %v", r, err)
	}
}
