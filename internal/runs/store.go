package runs

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	_ "modernc.org/sqlite" // database/sql driver "sqlite"
)

// State is a run's lifecycle stage. It only moves forward, and is unrelated to
// the card's board column.
type State string

const (
	// Reserved holds the card before its tmux session is known to exist.
	Reserved State = "reserved"
	// Starting has a live pane that is not yet ready for input.
	Starting State = "starting"
	Ready    State = "ready"
	Ended    State = "ended"
)

// EndReason says why a run ended.
type EndReason string

const (
	// Exited means the run's pane is gone or its process has exited.
	Exited EndReason = "exited"
	// Stopped means Lunar ended the run.
	Stopped EndReason = "stopped"
	// SpawnFailed means the run ended before a tmux session was recorded for it,
	// or, for a remote run, that its launch certainly did not happen.
	SpawnFailed EndReason = "spawn_failed"
	// Orphaned means the user released the card of a remote run that Lunar could
	// not confirm had ended. Its remote session may still be running.
	Orphaned EndReason = "orphaned"
)

var (
	ErrInvalid = errors.New("invalid run input")
	// ErrNoDirectory means the run's directory is missing or is not one.
	ErrNoDirectory = fmt.Errorf("directory is not available: %w", ErrInvalid)
	// ErrNoRuntime is for a build that finds no executable of the run's runtime.
	ErrNoRuntime = errors.New("runtime executable not found")
	ErrNotFound  = errors.New("run not found")
	ErrCardBusy  = errors.New("card already has a live run")
	ErrUncertain = errors.New("tmux state is unknown")
	ErrNoTmux    = errors.New("tmux is not installed")
	ErrConflict  = errors.New("run is not in a state that allows this")
	// ErrRemote is for a local operation, such as reading a pane, asked of a run
	// on a remote machine.
	ErrRemote      = errors.New("run is on a remote machine")
	errKeyMismatch = fmt.Errorf("request key reused with other selections: %w", ErrConflict)
)

// Spec is what a run is launched with. It never changes afterwards.
type Spec struct {
	CardID  string `json:"cardId"`
	Cwd     string `json:"cwd"`
	Runtime string `json:"runtime"`
	Model   string `json:"model"`
	Effort  string `json:"effort"`
	Mode    string `json:"mode"`
}

// Pane identifies the process Lunar owns. A tmux server restart reuses session
// and pane IDs, so the server and pane processes are part of the identity.
type Pane struct {
	ServerPID int
	// ServerStarted tells the server process from a later one with its PID.
	ServerStarted string
	SessionID     string
	PaneID        string
	PanePID       int
}

// Run is one launch of an agent on a card.
type Run struct {
	ID string `json:"id"`
	Spec
	State     State     `json:"state"`
	EndReason EndReason `json:"endReason,omitempty"`
	// Disconnected means the last look could not tell whether the run is alive,
	// or found its worker running without its pane.
	Disconnected bool       `json:"disconnected"`
	CreatedAt    time.Time  `json:"createdAt"`
	EndedAt      *time.Time `json:"endedAt,omitempty"`
	Lineage      *Lineage   `json:"lineage,omitempty"`
	Summary      *Summary   `json:"summary,omitempty"`
	// SummaryStatus is what is happening to the summary, whether or not there
	// already is one.
	SummaryStatus  SummaryStatus `json:"summaryStatus,omitempty"`
	SummaryWork    SummaryWork   `json:"-"`
	RuntimeSession string        `json:"-"`
	Socket         string        `json:"-"`
	Pane           Pane          `json:"-"`
	// Remote is set for a run on a remote machine, which has no local
	// directory, socket or pane: its Cwd is empty.
	Remote        *Remote `json:"remote,omitempty"`
	Interrupted   bool    `json:"-"`
	Recovery      bool    `json:"-"`
	ForkRefused   bool    `json:"-"`
	RecoveryReady bool    `json:"-"`
}

// Live reports whether the run still holds its card.
func (r Run) Live() bool { return r.State != Ended }

// Attach is the shell command that opens the run's pane in a terminal. A
// remote run has none here.
func (r Run) Attach() string {
	if r.Remote != nil {
		return ""
	}
	return fmt.Sprintf("tmux -S '%s' attach -t '%s'", strings.ReplaceAll(r.Socket, "'", `'\''`), r.Pane.PaneID)
}

// Event is one entry of a run's record, numbered from 1 within the run.
type Event struct {
	Seq       int64           `json:"seq"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"createdAt"`
}

// The partial index makes the reservation atomic across processes.
const schema = `CREATE TABLE IF NOT EXISTS runs(
	id TEXT PRIMARY KEY,
	card_id TEXT NOT NULL,
	request_key TEXT,
	cwd TEXT NOT NULL,
	runtime TEXT NOT NULL,
	model TEXT NOT NULL,
	effort TEXT NOT NULL,
	mode TEXT NOT NULL,
	state TEXT NOT NULL,
	end_reason TEXT NOT NULL DEFAULT '',
	disconnected INTEGER NOT NULL DEFAULT 0,
	socket TEXT NOT NULL,
	server_pid INTEGER NOT NULL DEFAULT 0,
	server_started TEXT NOT NULL DEFAULT '',
	session_id TEXT NOT NULL DEFAULT '',
	pane_id TEXT NOT NULL DEFAULT '',
	pane_pid INTEGER NOT NULL DEFAULT 0,
	runtime_session TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	ended_at INTEGER,
	parent_run_id TEXT,
	source_seq INTEGER,
	resume_kind TEXT,
	summary_text TEXT,
	summary_model TEXT,
	summary_seq INTEGER,
	summary_stage TEXT,
	summary_status TEXT,
	summary_tries INTEGER,
	summary_retry_at INTEGER,
	interrupted INTEGER,
	recovery INTEGER
);
CREATE UNIQUE INDEX IF NOT EXISTS runs_one_live ON runs(card_id) WHERE state <> 'ended';
CREATE UNIQUE INDEX IF NOT EXISTS runs_request ON runs(card_id, request_key);
CREATE TABLE IF NOT EXISTS events(
	run_id TEXT NOT NULL REFERENCES runs(id),
	seq INTEGER NOT NULL,
	source_key TEXT NOT NULL,
	kind TEXT NOT NULL,
	payload TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	PRIMARY KEY(run_id, seq),
	UNIQUE(run_id, source_key)
);
` + interactionSchema + ";\n" + remoteSchema + ";\n" + remoteInputSchema + ";\n" + noteSchema + ";\n" + stopSchema

const columns = `id, card_id, cwd, runtime, model, effort, mode, state, end_reason, disconnected,
	socket, server_pid, server_started, session_id, pane_id, pane_pid, runtime_session, created_at, ended_at,
	parent_run_id, source_seq, resume_kind, summary_text, summary_model, summary_seq,
	COALESCE(summary_stage, ''), COALESCE(summary_status, ''), COALESCE(summary_tries, 0), COALESCE(summary_retry_at, 0),
	COALESCE(interrupted, 0), COALESCE(recovery, 0), ` + remoteColumn

// store is the run database. It is safe for concurrent use.
type store struct{ db *sql.DB }

func openStore(ctx context.Context, path string, existing bool) (*store, error) {
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"}
	if existing {
		dsn.RawQuery += "&mode=rw"
	}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("open run store: %w", err)
	}
	db.SetMaxOpenConns(1)
	if existing {
		if err := db.PingContext(ctx); err != nil {
			db.Close()
			return nil, fmt.Errorf("open existing run store: %w", err)
		}
	} else if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("create run store: %w", err)
	}
	if err := migrate(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("upgrade run store: %w", err)
	}
	return &store{db}, nil
}

// added are the columns of runs that a store made before them lacks. All are
// nullable, so the runs already there stay valid.
var added = []struct{ name, kind string }{
	{"interrupted", "INTEGER"}, {"recovery", "INTEGER"},
	{"parent_run_id", "TEXT"}, {"source_seq", "INTEGER"}, {"resume_kind", "TEXT"},
	{"summary_text", "TEXT"}, {"summary_model", "TEXT"}, {"summary_seq", "INTEGER"},
	{"summary_stage", "TEXT"}, {"summary_status", "TEXT"}, {"summary_tries", "INTEGER"}, {"summary_retry_at", "INTEGER"},
}

// migrate brings an older store up to the schema. Its transaction takes the
// write lock at once, so processes opening together do not add a column twice.
func migrate(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range added {
		var have bool
		err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('runs') WHERE name = ?`, c.name).Scan(&have)
		if err != nil {
			return err
		}
		if have {
			continue
		}
		if _, err := tx.ExecContext(ctx, `ALTER TABLE runs ADD COLUMN `+c.name+` `+c.kind); err != nil {
			return err
		}
		if c.name == "summary_stage" {
			// What ended before there were summaries waits behind what ends from now on.
			if _, err := tx.ExecContext(ctx, `UPDATE runs SET summary_stage = ? WHERE state = ?`, SummaryBackfill, Ended); err != nil {
				return err
			}
		}
	}
	// The index for runtime settings changes also marks the first open
	// with SSH summaries. Older SSH history waits for an explicit card open.
	var sshSummaries bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pragma_index_list('runs')
		WHERE name = 'runs_runtime_summary')`).Scan(&sshSummaries); err != nil {
		return err
	}
	if !sshSummaries {
		if _, err := tx.ExecContext(ctx, `UPDATE runs SET summary_stage = ?
			WHERE state = ? AND id IN (SELECT run_id FROM remote_runs)`, SummarySkipped, Ended); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `CREATE INDEX runs_runtime_summary ON runs(runtime, state)`); err != nil {
			return err
		}
	}
	var bound bool
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info('remote_runs') WHERE name = 'remote_identity'`).Scan(&bound); err != nil {
		return err
	}
	if !bound {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE remote_runs ADD COLUMN remote_identity TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS runs_one_interruption
		ON runs(card_id) WHERE interrupted = 1`); err != nil {
		return err
	}
	// A card's history in order; the rowid that breaks ties is part of any index.
	if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS runs_history ON runs(card_id, created_at)`); err != nil {
		return err
	}
	return tx.Commit()
}

type row interface{ Scan(...any) error }

func scanRun(r row) (Run, error) {
	var run Run
	var created, retryAt int64
	var recovery int
	var ended, sourceSeq, summarySeq sql.NullInt64
	var parent, kind, summary, model, remote sql.NullString
	err := r.Scan(&run.ID, &run.CardID, &run.Cwd, &run.Runtime, &run.Model, &run.Effort, &run.Mode,
		&run.State, &run.EndReason, &run.Disconnected, &run.Socket,
		&run.Pane.ServerPID, &run.Pane.ServerStarted, &run.Pane.SessionID, &run.Pane.PaneID, &run.Pane.PanePID,
		&run.RuntimeSession, &created, &ended,
		&parent, &sourceSeq, &kind, &summary, &model, &summarySeq,
		&run.SummaryWork.Stage, &run.SummaryStatus, &run.SummaryWork.Tries, &retryAt, &run.Interrupted, &recovery, &remote)
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, ErrNotFound
	}
	if err != nil {
		return Run{}, fmt.Errorf("read run: %w", err)
	}
	run.Recovery, run.ForkRefused, run.RecoveryReady = recovery != 0, recovery == 2, recovery == 3
	run.CreatedAt = time.UnixMilli(created).UTC()
	run.SummaryWork.RetryAt = time.UnixMilli(retryAt).UTC()
	if ended.Valid {
		t := time.UnixMilli(ended.Int64).UTC()
		run.EndedAt = &t
	}
	if parent.Valid || sourceSeq.Valid || kind.Valid {
		run.Lineage = &Lineage{ParentID: parent.String, Kind: ResumeKind(kind.String), SourceSeq: sourceSeq.Int64, AutomaticFallback: run.Recovery && ResumeKind(kind.String) == Handoff}
		// A missing cutoff is damage, not an empty parent.
		if !sourceSeq.Valid {
			run.Lineage.SourceSeq = -1
		}
	}
	if summary.Valid {
		run.Summary = &Summary{Text: summary.String, Model: model.String, Seq: summarySeq.Int64}
	}
	if remote.Valid {
		if run.Remote, err = scanRemote(remote.String); err != nil {
			return Run{}, err
		}
	}
	return run, nil
}

func (s *store) run(ctx context.Context, id string) (Run, error) {
	return scanRun(s.db.QueryRowContext(ctx, `SELECT `+columns+` FROM runs WHERE id = ?`, id))
}

func (s *store) runs(ctx context.Context, where string, args ...any) ([]Run, error) {
	return scanRuns(s.db.QueryContext(ctx, `SELECT `+columns+` FROM runs WHERE `+where+` ORDER BY created_at, rowid`, args...))
}

func scanRuns(rows *sql.Rows, err error) ([]Run, error) {
	if err != nil {
		return nil, fmt.Errorf("read runs: %w", err)
	}
	defer rows.Close()
	out := []Run{}
	for rows.Next() {
		run, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

// reserve inserts a Reserved run. A repeated request key returns the run it
// first made, with created false; a card with a live run returns that run and
// ErrCardBusy. A kickoff is stored with a new run or not at all, so whoever finds
// the run also finds what it was asked. A continuation's lineage is fixed in the
// same step, and its key is not reused for another parent or kind.
func (s *store) reserve(ctx context.Context, spec Spec, key, socket string, kickoff *Kickstart, from *Continuation) (run Run, created bool, err error) {
	return s.reserveAt(ctx, spec, nil, key, socket, kickoff, from)
}

// reserveAt is reserve for a run here, with where nil, or on a remote target. A
// request key names one location as well as one spec.
func (s *store) reserveAt(ctx context.Context, spec Spec, where *RemoteTarget, key, socket string, kickoff *Kickstart,
	from *Continuation) (run Run, created bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Run{}, false, fmt.Errorf("reserve run: %w", err)
	}
	defer tx.Rollback()
	recovery := kickoff != nil && kickoff.RecoveryPeerKey != ""
	if recovery && (from == nil || where != nil) {
		return Run{}, false, ErrInvalid
	}
	if key != "" {
		run, err = scanRun(tx.QueryRowContext(ctx,
			`SELECT `+columns+` FROM runs WHERE card_id = ? AND request_key = ?`, spec.CardID, key))
		if err == nil {
			var made Continuation
			if run.Lineage != nil {
				made = Continuation{run.Lineage.ParentID, run.Lineage.Kind}
			}
			if run.Recovery != recovery || run.Spec != spec || (from == nil) != (run.Lineage == nil) || from != nil && *from != made ||
				!sameTarget(run.Remote, where) {
				return Run{}, false, errKeyMismatch
			}
			return run, false, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return Run{}, false, err
		}
	}
	run, err = scanRun(tx.QueryRowContext(ctx,
		`SELECT `+columns+` FROM runs WHERE card_id = ? AND state <> ?`, spec.CardID, Ended))
	if err == nil {
		return run, false, ErrCardBusy
	}
	if !errors.Is(err, ErrNotFound) {
		return Run{}, false, err
	}
	var lineage *Lineage
	var parent, kind, sourceSeq any // NULL for a fresh run
	if from != nil {
		if lineage, err = lineageOf(ctx, tx, spec, where, *from); err != nil {
			return Run{}, false, err
		}
		if kickoff != nil && kickoff.SourceSeq != nil && lineage.SourceSeq != *kickoff.SourceSeq {
			return Run{}, false, fmt.Errorf("the source conversation changed while the context was built: %w", ErrConflict)
		}
		parent, kind, sourceSeq = lineage.ParentID, lineage.Kind, lineage.SourceSeq
		if recovery {
			var peerBlocks bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs
				WHERE card_id = ? AND request_key = ? AND NOT (
					? = 'handoff' AND state = 'ended' AND recovery = 2 AND parent_run_id = ?))`,
				spec.CardID, kickoff.RecoveryPeerKey, from.Kind, from.ParentID).Scan(&peerBlocks); err != nil {
				return Run{}, false, err
			}
			if peerBlocks {
				return Run{}, false, ErrConflict
			}
			var eligible bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runs
				WHERE id = ? AND interrupted = 1)`, from.ParentID).Scan(&eligible); err != nil {
				return Run{}, false, err
			}
			if !eligible {
				return Run{}, false, ErrNotInterrupted
			}
			lineage.AutomaticFallback = from.Kind == Handoff
		}
	}
	id := ""
	if kickoff != nil {
		id = kickoff.RunID
	}
	if id == "" {
		if id, err = NewRunID(); err != nil {
			return Run{}, false, err
		}
	}
	// A zero in interrupted records that this run replaced an interruption.
	// It stays ineligible if it exits before readiness, even if the user
	// dismisses the earlier interruption during launch.
	run = Run{ID: id, Spec: spec, State: Reserved, Socket: socket, Lineage: lineage,
		CreatedAt: time.UnixMilli(time.Now().UnixMilli()).UTC(), Recovery: recovery}
	_, err = tx.ExecContext(ctx, `INSERT INTO runs
		(id, card_id, request_key, cwd, runtime, model, effort, mode, state, socket, created_at,
			parent_run_id, resume_kind, source_seq, recovery, interrupted)
		VALUES (?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, 0),
			(SELECT 0 FROM runs WHERE card_id = ? AND interrupted = 1))`,
		run.ID, spec.CardID, key, spec.Cwd, spec.Runtime, spec.Model, spec.Effort, spec.Mode,
		run.State, socket, run.CreatedAt.UnixMilli(), parent, kind, sourceSeq, recovery, spec.CardID)
	if err != nil {
		return Run{}, false, fmt.Errorf("reserve run: %w", err)
	}
	if where != nil {
		if run.Remote, err = recordRemote(ctx, tx, run.ID, *where); err != nil {
			return Run{}, false, err
		}
	}
	if kickoff != nil {
		if where != nil && kickoff.Opening != nil {
			if _, err := tx.ExecContext(ctx, `INSERT INTO remote_opening_launch (run_id, wire) VALUES (?, ?)`, run.ID, kickoff.Input.Wire); err != nil {
				return Run{}, false, err
			}
		}
		if err := kickoff.record(ctx, tx, run.ID); err != nil {
			return Run{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Run{}, false, fmt.Errorf("reserve run: %w", err)
	}
	return run, true, nil
}

// NewRunID makes an ID for a run.
func NewRunID() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// change runs an update of one run, reporting whether it matched.
func (s *store) change(ctx context.Context, query string, args ...any) (bool, error) {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return false, fmt.Errorf("update run: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// attach records the pane of a reserved run.
func (s *store) attach(ctx context.Context, id string, p Pane) error {
	_, err := s.change(ctx, `UPDATE runs SET state = ?, disconnected = 0,
		server_pid = ?, server_started = ?, session_id = ?, pane_id = ?, pane_pid = ?
		WHERE id = ? AND state = ?`,
		Starting, p.ServerPID, p.ServerStarted, p.SessionID, p.PaneID, p.PanePID, id, Reserved)
	return err
}

// finish ends a run. Its final summary does not wait for the retry of an earlier one.
func (s *store) finish(ctx context.Context, id string, reason EndReason) error {
	return s.finishLocal(ctx, id, reason, false, false)
}

// The end and its sidebar entry are a single transition. A replacement that
// never became ready cannot take over the source's place in the sidebar.
func (s *store) finishLocal(ctx context.Context, id string, reason EndReason, remember, refused bool) error {
	_, err := s.change(ctx, `UPDATE runs SET state = ?, end_reason = ?, disconnected = 0, ended_at = ?,
		summary_tries = NULL, summary_retry_at = NULL,
		interrupted = CASE WHEN ? AND (state = 'ready' OR (interrupted IS NULL AND recovery IS NULL))
			AND NOT EXISTS (SELECT 1 FROM runs older WHERE older.card_id = runs.card_id AND older.interrupted = 1)
			THEN 1 END,
		recovery = CASE WHEN ? AND recovery = 1 AND state <> 'ready' THEN 2 ELSE recovery END
		WHERE id = ? AND state <> ?`, Ended, reason, time.Now().UnixMilli(), remember, refused, id, Ended)
	return err
}

func (s *store) setDisconnected(ctx context.Context, id string, v bool) error {
	_, err := s.change(ctx, `UPDATE runs SET disconnected = ? WHERE id = ? AND state <> ?`, v, id, Ended)
	return err
}

// appendEvent adds an event unless the run already has one from sourceKey, in
// which case it returns that one with added false.
func (s *store) appendEvent(ctx context.Context, runID, sourceKey, kind string, payload json.RawMessage) (ev Event, added bool, err error) {
	if sourceKey == "" || kind == "" || !json.Valid(payload) {
		return Event{}, false, fmt.Errorf("event needs a source key, a kind and a JSON payload: %w", ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Event{}, false, fmt.Errorf("append event: %w", err)
	}
	defer tx.Rollback()
	if _, err := scanRun(tx.QueryRowContext(ctx, `SELECT `+columns+` FROM runs WHERE id = ?`, runID)); err != nil {
		return Event{}, false, err
	}
	if ev, added, err = appendTx(ctx, tx, runID, sourceKey, kind, payload); err != nil {
		return Event{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Event{}, false, fmt.Errorf("append event: %w", err)
	}
	return ev, added, nil
}

// appendTx is appendEvent within tx, for a run known to exist.
func appendTx(ctx context.Context, tx *sql.Tx, runID, sourceKey, kind string, payload json.RawMessage) (ev Event, added bool, err error) {
	ev, err = scanEvent(tx.QueryRowContext(ctx,
		`SELECT seq, kind, payload, created_at FROM events WHERE run_id = ? AND source_key = ?`, runID, sourceKey))
	if err == nil {
		return ev, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Event{}, false, fmt.Errorf("append event: %w", err)
	}
	ev = Event{Kind: kind, Payload: payload, CreatedAt: time.UnixMilli(time.Now().UnixMilli()).UTC()}
	err = tx.QueryRowContext(ctx, `INSERT INTO events (run_id, seq, source_key, kind, payload, created_at)
		SELECT ?1, COALESCE(MAX(seq), 0) + 1, ?2, ?3, ?4, ?5 FROM events WHERE run_id = ?1 RETURNING seq`,
		runID, sourceKey, kind, string(payload), ev.CreatedAt.UnixMilli()).Scan(&ev.Seq)
	if err != nil {
		return Event{}, false, fmt.Errorf("append event: %w", err)
	}
	return ev, true, nil
}

func scanEvent(r row) (Event, error) {
	var ev Event
	var payload string
	var created int64
	if err := r.Scan(&ev.Seq, &ev.Kind, &payload, &created); err != nil {
		return Event{}, err
	}
	ev.Payload, ev.CreatedAt = json.RawMessage(payload), time.UnixMilli(created).UTC()
	return ev, nil
}

// Page selects events: those following After, or else the latest ones before
// Before (0 for the end of the record).
//
// A page also brings the earlier events of every item it touches (a message and
// its deltas, a tool call and its result, a request and its answer), since the
// later ones cannot be read without them. It stays one unbroken stretch of the
// record, so it can then be longer than Limit. A reader following the record
// gives From, the first event it holds, to be sent what it lacks before that.
type Page struct {
	After  *int64
	From   int64
	Before int64
	Limit  int
}

// MaxPage is the default page size and the largest that can be asked for.
const MaxPage = 500

// events returns a page of a run's events in ascending order.
func (s *store) events(ctx context.Context, runID string, p Page) ([]Event, error) {
	if _, err := s.run(ctx, runID); err != nil {
		return nil, err
	}
	if p.Limit <= 0 || p.Limit > MaxPage {
		p.Limit = MaxPage
	}
	const cols = `SELECT seq, kind, payload, created_at FROM events WHERE run_id = ?`
	var rows *sql.Rows
	var err error
	switch {
	case p.After != nil:
		rows, err = s.db.QueryContext(ctx, cols+` AND seq > ? ORDER BY seq LIMIT ?`, runID, *p.After, p.Limit)
	default:
		rows, err = s.db.QueryContext(ctx, `SELECT * FROM (`+cols+
			` AND (?2 = 0 OR seq < ?2) ORDER BY seq DESC LIMIT ?3) ORDER BY seq`, runID, p.Before, p.Limit)
	}
	out, err := scanEvents(rows, err)
	if err != nil || len(out) == 0 || p.After != nil && p.From <= 0 {
		return out, err
	}
	held := out[0].Seq
	if p.After != nil {
		held = min(p.From, held)
	}
	earlier, err := s.prerequisites(ctx, runID, held, out[0].Seq, out[len(out)-1].Seq)
	return append(earlier, out...), err
}

// prerequisites returns the events before held that those from lo to hi cannot be
// read without: back to the first one of any item they touch, under any of its
// ids, and so on for the events that this brings in.
func (s *store) prerequisites(ctx context.Context, runID string, held, lo, hi int64) ([]Event, error) {
	const item = `CASE kind WHEN 'message' THEN 'message' WHEN 'plan' THEN 'plan'
		WHEN 'tool_call' THEN 'tool' WHEN 'tool_result' THEN 'tool'
		WHEN 'request' THEN 'request' WHEN 'resolved' THEN 'request' END`
	var out []Event
	for {
		var start sql.NullInt64
		err := s.db.QueryRowContext(ctx, `
			WITH touched AS (SELECT `+item+` AS item, payload FROM events WHERE run_id = ?1 AND seq BETWEEN ?3 AND ?4),
			ids AS (SELECT item, json_extract(payload, '$.id') AS id FROM touched
				UNION SELECT item, json_extract(payload, '$.replaces') FROM touched)
			SELECT MIN(seq) FROM events WHERE run_id = ?1 AND seq < ?2 AND (
				(`+item+`, json_extract(payload, '$.id')) IN (SELECT item, id FROM ids) OR
				(`+item+`, json_extract(payload, '$.replaces')) IN (SELECT item, id FROM ids))`,
			runID, held, lo, hi).Scan(&start)
		if err != nil {
			return nil, fmt.Errorf("read events: %w", err)
		}
		if !start.Valid {
			return out, nil
		}
		earlier, err := scanEvents(s.db.QueryContext(ctx, `SELECT seq, kind, payload, created_at FROM events
			WHERE run_id = ? AND seq >= ? AND seq < ? ORDER BY seq`, runID, start.Int64, held))
		if err != nil {
			return nil, err
		}
		out = append(earlier, out...)
		lo, hi, held = start.Int64, held-1, start.Int64
	}
}

func scanEvents(rows *sql.Rows, err error) ([]Event, error) {
	if err != nil {
		return nil, fmt.Errorf("read events: %w", err)
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		ev, err := scanEvent(rows)
		if err != nil {
			return nil, fmt.Errorf("read events: %w", err)
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}
