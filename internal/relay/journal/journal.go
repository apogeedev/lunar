// Package journal is the relay's durable record of its runs' events, and of the
// outcomes of the commands it was given. It is what lets recording go on while
// no controller is connected, and lets a controller that returns, to this relay
// process or a later one, resume exactly where its own history stops.
//
// Each run generation has a stream of events numbered from 1 without gaps. An
// event is on disk before Append returns. It is deleted only once a controller
// has acknowledged it, which it does after storing it; until then it is kept,
// however long that takes. When the disk cannot take more, Append fails and
// Health says so: nothing is dropped to make room.
//
// It also keeps, for each run, the notes that were written while no controller was
// connected, and what was last read of the run's own card.
//
// The journal is one SQLite database, private to the relay that holds the
// lock. Only pages asked for are ever in memory.
package journal

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite" // database/sql driver "sqlite"

	"github.com/apogeedev/lunar/internal/remote"
)

var (
	// ErrInvalid is an event, cursor or operation that is not well formed.
	ErrInvalid = errors.New("invalid journal input")
	// ErrNotFound is a run generation or operation the journal does not have.
	ErrNotFound = errors.New("not in the relay journal")
	// ErrTooLarge is an event that no frame could carry, or none of the size
	// a reader takes.
	ErrTooLarge = errors.New("event is too large for the relay protocol")
	// ErrSealed is an append to a run generation that has been sealed.
	ErrSealed = errors.New("the run generation's record is complete")
	// ErrCompacted is a read from before events that were acknowledged and
	// deleted. They cannot be sent again; the reader must have a later cursor.
	ErrCompacted = errors.New("events after the cursor were acknowledged and deleted")
	// ErrCursor is a cursor this journal did not give for the run generation.
	ErrCursor = errors.New("the cursor is not from this relay journal")
	// ErrLowDisk is an append refused because the disk is nearly full. Nothing
	// was recorded; append again once there is room.
	ErrLowDisk = errors.New("the disk of the relay journal is nearly full")
	// ErrStorage is a failure to read or write the journal. An append that
	// returns it recorded nothing.
	ErrStorage = errors.New("the relay journal cannot be read or written")
	// ErrReused is an operation ID used before for another request.
	ErrReused = errors.New("operation ID was used for another request")
)

const (
	// DefaultMinFree is the free disk space below which appends are refused. It
	// leaves room for acknowledgements to be recorded and space to be freed.
	DefaultMinFree = 32 << 20
	// envelope is more than a batch's frame adds around its events: the
	// message, the run generation and the cursor.
	envelope = 2 << 10
	// MaxEvent is the largest encoded event accepted: the largest frame that
	// may be negotiated always carries it.
	MaxEvent = remote.MaxFrameLimit - envelope
	// pageBytes is how much of a page is read ahead, whatever the frame limit
	// allows. A single event may be larger.
	pageBytes = 512 << 10
)

const schema = `CREATE TABLE IF NOT EXISTS streams(
	id INTEGER PRIMARY KEY,
	run TEXT NOT NULL,
	generation INTEGER NOT NULL,
	nonce TEXT NOT NULL,
	last_seq INTEGER NOT NULL DEFAULT 0,
	acked_seq INTEGER NOT NULL DEFAULT 0,
	sealed INTEGER NOT NULL DEFAULT 0,
	UNIQUE(run, generation)
);
CREATE TABLE IF NOT EXISTS events(
	stream INTEGER NOT NULL REFERENCES streams(id),
	seq INTEGER NOT NULL,
	source_key TEXT NOT NULL,
	kind TEXT NOT NULL,
	payload BLOB NOT NULL,
	size INTEGER NOT NULL,
	PRIMARY KEY(stream, seq)
);
CREATE TABLE IF NOT EXISTS source_keys(
	stream INTEGER NOT NULL REFERENCES streams(id),
	source_key TEXT NOT NULL,
	PRIMARY KEY(stream, source_key)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS operations(
	id TEXT PRIMARY KEY,
	request TEXT NOT NULL,
	state TEXT NOT NULL,
	answer TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS operation_targets(
	id TEXT PRIMARY KEY REFERENCES operations(id),
	op TEXT NOT NULL,
	run TEXT NOT NULL,
	generation INTEGER NOT NULL
)`

// Options configure a journal.
type Options struct {
	// MinFree is the free space, in bytes, below which appends are refused;
	// zero means DefaultMinFree.
	MinFree uint64
	// FreeSpace reports the bytes free to the user on the disk that holds dir.
	// Nil asks the system.
	FreeSpace func(dir string) (uint64, error)
}

// Journal is an open journal. It is safe for concurrent use.
type Journal struct {
	db   *sql.DB
	dir  string
	opts Options

	mu sync.Mutex
	// changed holds a watch for each stream somebody waits on, and no other.
	changed map[remote.RunRef]*watch
	// blocked holds, for each stream, the appends that failed until all their
	// entries are recorded: other writes that succeed do not mean that these
	// can. Under the zero RunRef is the last failure to add a stream or an
	// operation, until anything is added.
	blocked map[remote.RunRef]*failure
	// failure is the last failure of a write that adds nothing, such as an
	// acknowledgement, until a write succeeds.
	failure *failure
}

// watch is what the waiters on a stream share.
type watch struct {
	// ch is closed at the stream's next append or seal.
	ch      chan struct{}
	waiters int
}

// failure is a write that failed, since when it did.
type failure struct {
	err   error
	since time.Time
	// keys are the source keys of the failed appends, less those found to be
	// recorded since.
	keys map[string]bool
}

// Open opens the journal at path, creating it when absent. The caller makes
// sure that path is private and that no other process has it open. What a
// process that died was writing is rolled back; all it had confirmed is kept.
func Open(ctx context.Context, path string, opts Options) (*Journal, error) {
	return openJournal(ctx, path, opts, false)
}

// OpenExisting opens without creating or initializing the recovery journal.
func OpenExisting(ctx context.Context, path string, opts Options) (*Journal, error) {
	return openJournal(ctx, path, opts, true)
}

func openJournal(ctx context.Context, path string, opts Options, existing bool) (*Journal, error) {
	if opts.MinFree == 0 {
		opts.MinFree = DefaultMinFree
	}
	if opts.FreeSpace == nil {
		opts.FreeSpace = freeSpace
	}
	// EXTRA also makes a commit survive a power loss just after it.
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "_txlock=immediate&_pragma=busy_timeout(5000)" +
		"&_pragma=foreign_keys(1)&_pragma=synchronous(EXTRA)"}
	if existing {
		dsn.RawQuery += "&mode=rw"
	} else {
		dsn.RawQuery += "&_pragma=auto_vacuum(INCREMENTAL)"
	}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, storage("open", err)
	}
	db.SetMaxOpenConns(1)
	j := &Journal{db: db, dir: filepath.Dir(path), opts: opts,
		changed: map[remote.RunRef]*watch{}, blocked: map[remote.RunRef]*failure{}}
	if !existing {
		if err := j.Initialize(ctx); err != nil {
			db.Close()
			return nil, err
		}
	}
	return j, nil
}

// Initialize applies the journal schema to the open database.
func (j *Journal) Initialize(ctx context.Context) error {
	if _, err := j.db.ExecContext(ctx, schema+";\n"+boardSchema+";\n"+handoverSchema); err != nil {
		return storage("initialize journal schema", err)
	}
	return nil
}

// Close closes the journal. Everything recorded is already on disk.
func (j *Journal) Close() error { return j.db.Close() }

func storage(what string, err error) error {
	return fmt.Errorf("%w: %s: %w", ErrStorage, what, err)
}

func freeSpace(dir string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

// Stream is what the journal holds of one run generation.
type Stream struct {
	Run remote.RunRef
	// LastSeq is the last event recorded, and AckedSeq the last one a
	// controller has stored: those after it are still here.
	LastSeq, AckedSeq uint64
	// Sealed means no event will follow LastSeq.
	Sealed bool

	id    int64
	nonce string
}

// cursor names the position after seq. The nonce, new with every stream, keeps
// a cursor of a journal that was lost from being taken for one of its successor.
func (s Stream) cursor(seq uint64) string {
	return s.nonce + "-" + strconv.FormatUint(seq, 10)
}

// position reads a cursor of this stream; an empty one is its start.
func (s Stream) position(cursor string) (uint64, error) {
	if cursor == "" {
		return 0, nil
	}
	nonce, num, ok := strings.Cut(cursor, "-")
	seq, err := strconv.ParseUint(num, 10, 63)
	if !ok || err != nil || nonce != s.nonce || s.cursor(seq) != cursor || seq > s.LastSeq {
		return 0, ErrCursor
	}
	return seq, nil
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func stream(ctx context.Context, q queryer, ref remote.RunRef) (Stream, error) {
	s := Stream{Run: ref}
	err := q.QueryRowContext(ctx, `SELECT id, nonce, last_seq, acked_seq, sealed FROM streams WHERE run = ? AND generation = ?`,
		ref.Run, int64(ref.Generation)).Scan(&s.id, &s.nonce, &s.LastSeq, &s.AckedSeq, &s.Sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return Stream{}, fmt.Errorf("run %s generation %d: %w", ref.Run, ref.Generation, ErrNotFound)
	}
	if err != nil {
		return Stream{}, storage("read stream", err)
	}
	return s, nil
}

// Stream returns what the journal holds of a run generation, or ErrNotFound.
func (j *Journal) Stream(ctx context.Context, ref remote.RunRef) (Stream, error) {
	return stream(ctx, j.db, ref)
}

// HasRun reports whether the journal has any generation of a run.
func (j *Journal) HasRun(ctx context.Context, run string) (bool, error) {
	var has bool
	if err := j.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM streams WHERE run = ?)`, run).Scan(&has); err != nil {
		return false, storage("read stream", err)
	}
	return has, nil
}

// Create starts the stream of a run generation. One that exists is left as it
// is, so a relay that restarts creates it again and goes on.
func (j *Journal) Create(ctx context.Context, ref remote.RunRef) error {
	if remote.ValidID(ref.Run) != nil || ref.Generation == 0 || ref.Generation > 1<<62 {
		return fmt.Errorf("%w: run generation", ErrInvalid)
	}
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	return j.add(ctx, "create stream", func(tx *sql.Tx) (bool, error) {
		res, err := tx.ExecContext(ctx, `INSERT INTO streams (run, generation, nonce) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`,
			ref.Run, int64(ref.Generation), hex.EncodeToString(raw))
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		return n > 0, err
	})
}

// transact runs fn in one transaction, on disk once transact returns nil and
// without effect otherwise.
func (j *Journal) transact(ctx context.Context, what string, fn func(tx *sql.Tx) error) error {
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return storage(what, err)
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		for _, own := range []error{ErrInvalid, ErrNotFound, ErrSealed, ErrCursor, ErrReused, ErrStorage} {
			if errors.Is(err, own) {
				return err
			}
		}
		return storage(what, err)
	}
	if err := tx.Commit(); err != nil {
		return storage(what, err)
	}
	return nil
}

// roomToAdd fails when what is left of the disk is the reserve.
func (j *Journal) roomToAdd() error {
	// Not being able to tell is no reason to stop recording.
	if free, err := j.opts.FreeSpace(j.dir); err == nil && free < j.opts.MinFree {
		return fmt.Errorf("%w: %d bytes free, %d kept in reserve", ErrLowDisk, free, j.opts.MinFree)
	}
	return nil
}

// write is a transaction that adds nothing to the record and may use the
// reserve. Its success says nothing about whether more can be recorded.
func (j *Journal) write(ctx context.Context, what string, fn func(tx *sql.Tx) error) error {
	err := j.transact(ctx, what, fn)
	j.mu.Lock()
	defer j.mu.Unlock()
	if err == nil {
		j.failure = nil
	} else {
		j.failure = keep(ctx, j.failure, err, nil)
	}
	return err
}

// add is a transaction that adds a stream or an operation, unless fn returns
// false because there is nothing to add.
func (j *Journal) add(ctx context.Context, what string, fn func(tx *sql.Tx) (bool, error)) error {
	added := false
	return j.record(ctx, what, remote.RunRef{}, nil, func(tx *sql.Tx) (err error) {
		added, err = fn(tx)
		return err
	}, func() {
		if added {
			delete(j.blocked, remote.RunRef{})
		}
	})
}

// record is a transaction that adds to the record of ref, or for the zero
// RunRef a stream or an operation. entries are those of an append. done is
// called with j.mu held once the transaction is on disk, to drop from blocked
// what it settled.
func (j *Journal) record(ctx context.Context, what string, ref remote.RunRef, entries []Entry, fn func(tx *sql.Tx) error, done func()) error {
	err := j.roomToAdd()
	if err == nil {
		err = j.transact(ctx, what, fn)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if err != nil {
		if f := keep(ctx, j.blocked[ref], err, entries); f != nil {
			j.blocked[ref] = f
		}
		return err
	}
	j.failure = nil
	done()
	return nil
}

// keep returns the failure to keep after err, given the one before it.
func keep(ctx context.Context, before *failure, err error, entries []Entry) *failure {
	if ctx.Err() != nil || !errors.Is(err, ErrStorage) && !errors.Is(err, ErrLowDisk) {
		// The caller gave up or asked for something wrong; that says nothing
		// about the disk.
		return before
	}
	f := &failure{err: err, since: time.Now(), keys: map[string]bool{}}
	if before != nil {
		f.since, f.keys = before.since, before.keys
		if errors.Is(err, ErrLowDisk) && !errors.Is(before.err, ErrLowDisk) {
			// Space alone does not settle the failure before this one.
			f.err = before.err
		}
	}
	for _, e := range entries {
		f.keys[e.SourceKey] = true
	}
	return f
}

// Entry is an event to record. SourceKey names it within its run generation,
// and Kind and Payload are as in package runs.
type Entry struct {
	SourceKey string
	Kind      string
	Payload   json.RawMessage
}

// Append records entries in order after those already there, all of them or, on
// an error, none, and returns the stream's last seq. An entry whose source key
// the stream has had is skipped, even if that event has since been acknowledged
// and deleted, so a recorder that starts over repeats nothing.
//
// A recorder that gets an error must append the same entries again before any
// later one; otherwise the record would silently lack them.
func (j *Journal) Append(ctx context.Context, ref remote.RunRef, entries ...Entry) (uint64, error) {
	if len(entries) == 0 {
		s, err := j.Stream(ctx, ref)
		return s.LastSeq, err
	}
	wire := make([]remote.Event, len(entries))
	sizes := make([]int, len(entries))
	for i, e := range entries {
		var obj map[string]json.RawMessage
		if !text(e.SourceKey, 512) || !text(e.Kind, 64) || json.Unmarshal(e.Payload, &obj) != nil || obj == nil {
			return 0, fmt.Errorf("%w: an event needs a source key, a kind and a JSON object", ErrInvalid)
		}
		// Kept as it will be sent, so that its size on the wire is known.
		payload, err := json.Marshal(e.Payload)
		if err != nil {
			return 0, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		wire[i] = remote.Event{Seq: 1 << 62, SourceKey: e.SourceKey, Kind: e.Kind, Payload: payload}
		raw, err := json.Marshal(wire[i])
		if err != nil {
			return 0, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		if sizes[i] = len(raw) + 1; sizes[i] > MaxEvent {
			return 0, fmt.Errorf("%w: event %q takes %d bytes, at most %d", ErrTooLarge, e.SourceKey, sizes[i], MaxEvent)
		}
	}
	var last uint64
	added := false
	var settled []string
	err := j.record(ctx, "append events", ref, entries, func(tx *sql.Tx) error {
		s, err := stream(ctx, tx, ref)
		if err != nil {
			return err
		}
		if s.Sealed {
			return ErrSealed
		}
		last = s.LastSeq
		for i, e := range wire {
			res, err := tx.ExecContext(ctx, `INSERT INTO source_keys (stream, source_key) VALUES (?, ?) ON CONFLICT DO NOTHING`,
				s.id, e.SourceKey)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n == 0 {
				continue
			}
			last++
			added = true
			if _, err := tx.ExecContext(ctx, `INSERT INTO events (stream, seq, source_key, kind, payload, size) VALUES (?, ?, ?, ?, ?, ?)`,
				s.id, int64(last), e.SourceKey, e.Kind, []byte(e.Payload), sizes[i]); err != nil {
				return err
			}
		}
		if added {
			if _, err := tx.ExecContext(ctx, `UPDATE streams SET last_seq = ? WHERE id = ?`, int64(last), s.id); err != nil {
				return err
			}
		}
		settled, err = j.settled(ctx, tx, ref, s.id)
		return err
	}, func() {
		if added {
			delete(j.blocked, remote.RunRef{})
		}
		if f := j.blocked[ref]; f != nil {
			for _, key := range settled {
				delete(f.keys, key)
			}
			if len(f.keys) == 0 {
				delete(j.blocked, ref)
			}
		}
	})
	if err != nil {
		return 0, err
	}
	if added {
		j.notify(ref)
	}
	return last, nil
}

// settled returns which entries of the failed appends to ref are recorded, as
// tx sees it. Neither a repeat nor another entry that could be appended shows
// that the ones that failed have been.
func (j *Journal) settled(ctx context.Context, tx *sql.Tx, ref remote.RunRef, id int64) ([]string, error) {
	j.mu.Lock()
	var keys []string
	if f := j.blocked[ref]; f != nil {
		keys = slices.Collect(maps.Keys(f.keys))
	}
	j.mu.Unlock()
	var recorded []string
	for _, key := range keys {
		var has bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM source_keys WHERE stream = ? AND source_key = ?)`,
			id, key).Scan(&has); err != nil {
			return nil, err
		}
		if has {
			recorded = append(recorded, key)
		}
	}
	return recorded, nil
}

func text(s string, max int) bool { return s != "" && len(s) <= max && utf8.ValidString(s) }

// Seal marks a run generation's record as complete: nothing can be appended
// any more, and its readers finish after the last event. Call it only once the
// run has ended and its last events are recorded.
func (j *Journal) Seal(ctx context.Context, ref remote.RunRef) error {
	err := j.write(ctx, "seal stream", func(tx *sql.Tx) error {
		s, err := stream(ctx, tx, ref)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE streams SET sealed = 1 WHERE id = ?`, s.id); err != nil {
			return err
		}
		// Nothing is appended again, so no source key is looked up again.
		_, err = tx.ExecContext(ctx, `DELETE FROM source_keys WHERE stream = ?`, s.id)
		return err
	})
	if err == nil {
		// Its recorder is done, so nothing of it is waiting to be recorded.
		j.mu.Lock()
		delete(j.blocked, ref)
		j.mu.Unlock()
		j.notify(ref)
	}
	return err
}

// Wait waits until a run generation has events after cursor, and returns true,
// or until its record is complete without any, and returns false.
func (j *Journal) Wait(ctx context.Context, ref remote.RunRef, cursor string) (bool, error) {
	for {
		if more, done, err := j.wait(ctx, ref, cursor); done || err != nil {
			return more, err
		}
	}
}

// wait looks once, and if there is nothing yet waits for a change.
func (j *Journal) wait(ctx context.Context, ref remote.RunRef, cursor string) (more, done bool, err error) {
	// Taken before looking, so that no change falls in between.
	changed, release := j.watch(ref)
	defer release()
	s, err := j.Stream(ctx, ref)
	if err != nil {
		return false, false, err
	}
	after, err := s.position(cursor)
	if err != nil {
		return false, false, err
	}
	if after < s.LastSeq || s.Sealed {
		return after < s.LastSeq, true, nil
	}
	select {
	case <-changed:
		return false, false, nil
	case <-ctx.Done():
		return false, false, ctx.Err()
	}
}

// watch returns a channel that is closed at the next append to, or seal of, a
// run generation, and a function to call once when done with it.
func (j *Journal) watch(ref remote.RunRef) (<-chan struct{}, func()) {
	j.mu.Lock()
	defer j.mu.Unlock()
	w := j.changed[ref]
	if w == nil {
		w = &watch{ch: make(chan struct{})}
		j.changed[ref] = w
	}
	w.waiters++
	return w.ch, func() {
		j.mu.Lock()
		defer j.mu.Unlock()
		// After a change, another watch may have taken its place.
		if w.waiters--; w.waiters == 0 && j.changed[ref] == w {
			delete(j.changed, ref)
		}
	}
}

func (j *Journal) notify(ref remote.RunRef) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if w := j.changed[ref]; w != nil {
		close(w.ch)
		delete(j.changed, ref)
	}
}

// start finds the stream and the seq that a read after cursor starts from.
func start(ctx context.Context, tx *sql.Tx, ref remote.RunRef, cursor string) (Stream, uint64, error) {
	s, err := stream(ctx, tx, ref)
	if err != nil {
		return Stream{}, 0, err
	}
	after, err := s.position(cursor)
	if err != nil {
		return Stream{}, 0, err
	}
	if after < s.AckedSeq {
		return Stream{}, 0, fmt.Errorf("%w: events %d to %d", ErrCompacted, after+1, s.AckedSeq)
	}
	return s, after, nil
}

func tooLarge(seq uint64, size, room int) error {
	return fmt.Errorf("%w: event %d takes %d bytes, the connection carries %d", ErrTooLarge, seq, size, room)
}

func missing(seq uint64) error {
	return storage("read events", fmt.Errorf("event %d is missing", seq))
}

// Check fails as Read would, without loading any event.
func (j *Journal) Check(ctx context.Context, ref remote.RunRef, cursor string, limits remote.Limits) error {
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return storage("read events", err)
	}
	defer tx.Rollback()
	s, after, err := start(ctx, tx, ref, cursor)
	if err != nil || after == s.LastSeq {
		return err
	}
	var size int
	err = tx.QueryRowContext(ctx, `SELECT size FROM events WHERE stream = ? AND seq = ?`, s.id, int64(after+1)).Scan(&size)
	if errors.Is(err, sql.ErrNoRows) {
		return missing(after + 1)
	}
	if err != nil {
		return storage("read events", err)
	}
	if room := limits.MaxFrame - envelope; size > room {
		return tooLarge(after+1, size, room)
	}
	return nil
}

// Read returns the batch of events that follows cursor, for a connection with
// the given limits, or one without events when there are none yet. It fails
// rather than leave out an event: with ErrCompacted when the next ones were
// acknowledged and deleted, ErrTooLarge when the next one does not fit the
// connection's frames, and ErrStorage when one is missing.
func (j *Journal) Read(ctx context.Context, ref remote.RunRef, cursor string, limits remote.Limits) (remote.Batch, error) {
	// One transaction, so that an ack cannot delete what is being read.
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return remote.Batch{}, storage("read events", err)
	}
	defer tx.Rollback()
	s, after, err := start(ctx, tx, ref, cursor)
	if err != nil {
		return remote.Batch{}, err
	}
	b := remote.Batch{Run: ref, Cursor: cursor}
	if after == s.LastSeq {
		return b, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT seq, size, source_key, kind, payload FROM events
		WHERE stream = ? AND seq > ? ORDER BY seq LIMIT ?`, s.id, int64(after), limits.MaxBatch)
	if err != nil {
		return remote.Batch{}, storage("read events", err)
	}
	defer rows.Close()
	room := limits.MaxFrame - envelope
	total, next := 0, after+1
	for rows.Next() {
		var ev remote.Event
		var size int
		var payload []byte
		if err := rows.Scan(&ev.Seq, &size, &ev.SourceKey, &ev.Kind, &payload); err != nil {
			return remote.Batch{}, storage("read events", err)
		}
		if ev.Seq != next {
			return remote.Batch{}, missing(next)
		}
		if len(b.Events) == 0 && size > room {
			return remote.Batch{}, tooLarge(ev.Seq, size, room)
		}
		if total += size; len(b.Events) > 0 && total > min(room, pageBytes) {
			break
		}
		ev.Payload = payload
		b.Events = append(b.Events, ev)
		next++
	}
	if err := rows.Err(); err != nil {
		return remote.Batch{}, storage("read events", err)
	}
	if len(b.Events) == 0 {
		return remote.Batch{}, missing(next)
	}
	b.Cursor = s.cursor(next - 1)
	return b, nil
}

// Ack records that a controller has stored every event up to cursor, and
// deletes them. An older cursor than one acknowledged before changes nothing.
func (j *Journal) Ack(ctx context.Context, ref remote.RunRef, cursor string) error {
	freed := false
	err := j.write(ctx, "acknowledge events", func(tx *sql.Tx) error {
		s, err := stream(ctx, tx, ref)
		if err != nil {
			return err
		}
		seq, err := s.position(cursor)
		if err != nil || seq <= s.AckedSeq {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE streams SET acked_seq = ? WHERE id = ?`, int64(seq), s.id); err != nil {
			return err
		}
		freed = true
		_, err = tx.ExecContext(ctx, `DELETE FROM events WHERE stream = ? AND seq <= ?`, s.id, int64(seq))
		return err
	})
	if err == nil && freed {
		// Give the space back to the disk. The events are deleted either way,
		// and their space is used again if this fails.
		j.db.ExecContext(ctx, `PRAGMA incremental_vacuum`)
	}
	return err
}

// Health is whether the journal can record.
type Health struct {
	// State is one of the remote.Storage states.
	State   string
	Message string
	// Since is when the writes that fail began to.
	Since time.Time
	// Unacked counts the events no controller has stored yet.
	Unacked uint64
}

// Health reports whether the journal can record: an append that failed, until
// all its entries are recorded, any other failed write, until one like it
// succeeds, and low disk space as it is now.
func (j *Journal) Health(ctx context.Context) Health {
	h := Health{State: remote.StorageOK}
	j.mu.Lock()
	// The oldest failure, and the oldest of those not explained by low disk
	// space, which is over once there is space.
	var first, other *failure
	note := func(f *failure) {
		if first == nil || f.since.Before(first.since) {
			first = f
		}
		if !errors.Is(f.err, ErrLowDisk) && (other == nil || f.since.Before(other.since)) {
			other = f
		}
	}
	for _, f := range j.blocked {
		note(f)
	}
	if j.failure != nil {
		note(j.failure)
	}
	j.mu.Unlock()
	free, ferr := j.opts.FreeSpace(j.dir)
	low := ferr == nil && free < j.opts.MinFree
	switch {
	case low:
		h.State, h.Message = remote.StorageLowDisk, fmt.Sprintf("%d bytes free, %d needed to record", free, j.opts.MinFree)
		if first != nil {
			h.Since = first.since
		}
	case other != nil:
		h.State, h.Message, h.Since = remote.StorageFailed, other.err.Error(), other.since
	}
	if err := j.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(last_seq - acked_seq), 0) FROM streams`).Scan(&h.Unacked); err != nil && h.State == remote.StorageOK {
		h.State, h.Message = remote.StorageFailed, err.Error()
	}
	return h
}

// Settled reports whether all recorded runs, events, notes and operations
// have reached a durable outcome before the namespace is removed.
func (j *Journal) Settled(ctx context.Context) (bool, error) {
	var settled bool
	err := j.db.QueryRowContext(ctx, `SELECT NOT (
		EXISTS (SELECT 1 FROM streams WHERE NOT sealed OR acked_seq < last_seq)
		OR EXISTS (SELECT 1 FROM operations WHERE state = ?)
		OR EXISTS (SELECT 1 FROM board_notes)
		OR EXISTS (SELECT 1 FROM live_handover WHERE `+activeHandoverPhase+`)
	)`, pending).Scan(&settled)
	return settled, err
}
