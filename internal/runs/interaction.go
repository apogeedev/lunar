package runs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// What Lunar sends to a run is recorded before it is written to the pane, so
// that a restart never writes it a second time.

const interactionSchema = `CREATE TABLE IF NOT EXISTS interactions(
	run_id TEXT PRIMARY KEY REFERENCES runs(id),
	folder_id INTEGER NOT NULL,
	cursor TEXT NOT NULL DEFAULT '',
	accepted_seq INTEGER NOT NULL DEFAULT 0,
	closed INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS inputs(
	run_id TEXT NOT NULL REFERENCES runs(id),
	slot TEXT NOT NULL,
	id TEXT NOT NULL,
	text TEXT NOT NULL,
	wire TEXT NOT NULL,
	state TEXT NOT NULL,
	error TEXT NOT NULL DEFAULT '',
	after_seq INTEGER NOT NULL DEFAULT 0,
	sent_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(run_id, slot)
);
CREATE TABLE IF NOT EXISTS queued_ids(
	run_id TEXT NOT NULL REFERENCES runs(id),
	id TEXT NOT NULL,
	text TEXT NOT NULL,
	PRIMARY KEY(run_id, id)
);
CREATE TABLE IF NOT EXISTS answers(
	run_id TEXT NOT NULL REFERENCES runs(id),
	request_id TEXT NOT NULL,
	state TEXT NOT NULL,
	error TEXT NOT NULL DEFAULT '',
	PRIMARY KEY(run_id, request_id)
)`

// Slot names the one input of its kind a run can hold.
type Slot string

const (
	// Kickoff is the first turn of a run.
	Kickoff Slot = "kickoff"
	// Queue is the single follow-up.
	Queue Slot = "queue"
)

// Delivery is how far an input or an answer has got.
type Delivery string

const (
	// Queued has not been written to the pane.
	Queued Delivery = "queued"
	// Sending may have been written and awaits the runtime's acknowledgment.
	Sending Delivery = "sending"
	// Delivered was acknowledged by the runtime.
	Delivered Delivery = "delivered"
	// Unknown may or may not have arrived. It is never sent again.
	Unknown Delivery = "unknown"
	// Failed was certainly not delivered.
	Failed Delivery = "failed"
	// Cancelled was withdrawn or dismissed by the user.
	Cancelled Delivery = "cancelled"
)

// Input is the content of one slot.
type Input struct {
	ID string `json:"id"`
	// Text is what the user wrote; Wire is what is written to the runtime.
	Text     string    `json:"text"`
	Wire     string    `json:"-"`
	State    Delivery  `json:"state"`
	Error    string    `json:"error,omitempty"`
	AfterSeq int64     `json:"-"`
	SentAt   time.Time `json:"-"`
}

// Interaction is what a run's controller keeps across restarts.
type Interaction struct {
	FolderID int64
	// Cursor is the adapter's position in the runtime's own record.
	Cursor string
	// AcceptedSeq is the event that acknowledged the latest input.
	AcceptedSeq int64
}

// Begin records a run's kickoff before its session is spawned. Its id is the
// slot's name, which no follow-up can take, so an id names one input of a run.
func (m *Manager) Begin(ctx context.Context, runID string, folderID int64, kickoff Input) error {
	tx, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record kickoff: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO interactions (run_id, folder_id) VALUES (?, ?)`, runID, folderID); err != nil {
		return fmt.Errorf("record kickoff: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO inputs (run_id, slot, id, text, wire, state) VALUES (?, ?, ?, ?, ?, ?)`,
		runID, Kickoff, Kickoff, kickoff.Text, kickoff.Wire, Queued); err != nil {
		return fmt.Errorf("record kickoff: %w", err)
	}
	return tx.Commit()
}

// Interaction returns a run's controller state, or ErrNotFound for a run that
// was not started through Begin.
func (m *Manager) Interaction(ctx context.Context, runID string) (Interaction, error) {
	var i Interaction
	err := m.store.db.QueryRowContext(ctx, `SELECT folder_id, cursor, accepted_seq FROM interactions WHERE run_id = ?`, runID).
		Scan(&i.FolderID, &i.Cursor, &i.AcceptedSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return i, ErrNotFound
	}
	return i, err
}

// SetCursor records how far the runtime's record has been read.
func (m *Manager) SetCursor(ctx context.Context, runID, cursor string) error {
	_, err := m.store.change(ctx, `UPDATE interactions SET cursor = ? WHERE run_id = ?`, cursor, runID)
	return err
}

// Unclosed returns the ended runs whose record and inputs are not yet settled.
func (m *Manager) Unclosed(ctx context.Context) ([]Run, error) {
	return m.store.runs(ctx, `state = ? AND id IN (SELECT run_id FROM interactions WHERE closed = 0)`, Ended)
}

// CloseInteraction settles an ended run's inputs: what was never written failed,
// and what was written without an acknowledgment stays unknown.
func (m *Manager) CloseInteraction(ctx context.Context, runID string) error {
	for _, q := range []string{
		`UPDATE inputs SET state = 'failed', error = 'run_ended' WHERE run_id = ? AND state = 'queued'`,
		`UPDATE inputs SET state = 'unknown', error = 'run_ended' WHERE run_id = ? AND state = 'sending'`,
		`UPDATE answers SET state = 'unknown', error = 'run_ended' WHERE run_id = ? AND state = 'sending'`,
		`UPDATE interactions SET closed = 1 WHERE run_id = ?`,
	} {
		if _, err := m.store.change(ctx, q, runID); err != nil {
			return err
		}
	}
	return nil
}

// Input returns the content of a slot, or nil if it never had one.
func (m *Manager) Input(ctx context.Context, runID string, slot Slot) (*Input, error) {
	var in Input
	var sent int64
	err := m.store.db.QueryRowContext(ctx, `SELECT id, text, wire, state, error, after_seq, sent_at
		FROM inputs WHERE run_id = ? AND slot = ?`, runID, slot).
		Scan(&in.ID, &in.Text, &in.Wire, &in.State, &in.Error, &in.AfterSeq, &sent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read input: %w", err)
	}
	in.SentAt = time.UnixMilli(sent)
	return &in, nil
}

// WasQueued reports whether the queue of a run has ever accepted the input id.
func (m *Manager) WasQueued(ctx context.Context, runID, id string) (bool, error) {
	var found bool
	err := m.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM queued_ids WHERE run_id = ? AND id = ?)`,
		runID, id).Scan(&found)
	return found, err
}

// PutQueued fills a live run's queue. replaces is the id of the item the caller
// saw there, empty if it saw none, so that one browser tab cannot silently
// overwrite what another queued. Repeating an accepted put changes nothing, however
// long ago it was: the item may since have been delivered and the slot reused.
func (m *Manager) PutQueued(ctx context.Context, runID, id, replaces, text string) error {
	if id == string(Kickoff) {
		return fmt.Errorf("input id %q is the kickoff's: %w", id, ErrConflict)
	}
	tx, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("queue input: %w", err)
	}
	defer tx.Rollback()
	var accepted string
	err = tx.QueryRowContext(ctx, `SELECT text FROM queued_ids WHERE run_id = ? AND id = ?`, runID, id).Scan(&accepted)
	if err == nil {
		if accepted != text {
			return errKeyMismatch
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("queue input: %w", err)
	}
	run, err := scanRun(tx.QueryRowContext(ctx, `SELECT `+columns+` FROM runs WHERE id = ?`, runID))
	if err != nil {
		return err
	}
	if !run.Live() {
		return ErrConflict
	}
	var held string
	var state Delivery
	err = tx.QueryRowContext(ctx, `SELECT id, state FROM inputs WHERE run_id = ? AND slot = ?`, runID, Queue).
		Scan(&held, &state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("queue input: %w", err)
	}
	switch state {
	case Sending:
		return ErrConflict
	case Delivered, Cancelled:
		// The slot is free, though the caller may not have seen that yet.
		if replaces != "" && replaces != held {
			return ErrConflict
		}
	default:
		if replaces != held {
			return ErrConflict
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO inputs (run_id, slot, id, text, wire, state) VALUES (?, ?, ?, ?, ?, ?)`,
		runID, Queue, id, text, text, Queued); err != nil {
		return fmt.Errorf("queue input: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO queued_ids (run_id, id, text) VALUES (?, ?, ?)`, runID, id, text); err != nil {
		return fmt.Errorf("queue input: %w", err)
	}
	return tx.Commit()
}

// CancelInput withdraws a queued input, or dismisses a failed or unknown one,
// and returns it. One that is being sent or was delivered is ErrConflict.
func (m *Manager) CancelInput(ctx context.Context, runID, id string) (Input, error) {
	var in Input
	err := m.store.db.QueryRowContext(ctx, `UPDATE inputs SET state = ?, error = ''
		WHERE run_id = ? AND id = ? AND state IN (?, ?, ?, ?) RETURNING id, text, state`,
		Cancelled, runID, id, Queued, Failed, Unknown, Cancelled).Scan(&in.ID, &in.Text, &in.State)
	if errors.Is(err, sql.ErrNoRows) {
		return in, ErrConflict
	}
	return in, err
}

// ClaimInput marks a queued input as being sent, reporting true to one caller.
// It must be called before writing.
func (m *Manager) ClaimInput(ctx context.Context, runID, id string) (bool, error) {
	return m.store.change(ctx, `UPDATE inputs SET state = ?1, error = '', sent_at = ?2,
		after_seq = (SELECT COALESCE(MAX(seq), 0) FROM events WHERE run_id = ?3)
		WHERE run_id = ?3 AND id = ?4 AND state = ?5`, Sending, time.Now().UnixMilli(), runID, id, Queued)
}

// SettleInput records the outcome of a claimed input. Queued returns one that
// was certainly not written.
func (m *Manager) SettleInput(ctx context.Context, runID, id string, state Delivery, reason string) error {
	_, err := m.store.change(ctx, `UPDATE inputs SET state = ?, error = ? WHERE run_id = ? AND id = ? AND state = ?`,
		state, reason, runID, id, Sending)
	return err
}

// Accept records that event seq shows the runtime received wire: the input sent
// before it with that text is delivered, even one given up on as unknown. Both
// are stored or neither is, so the queue never sees one without the other.
func (m *Manager) Accept(ctx context.Context, runID, wire string, seq int64) error {
	tx, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("accept input: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE inputs SET state = ?, error = '' WHERE run_id = ? AND wire = ?
		AND state IN (?, ?) AND after_seq < ?`, Delivered, runID, wire, Sending, Unknown, seq)
	if err != nil {
		return fmt.Errorf("accept input: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE interactions SET accepted_seq = MAX(accepted_seq, ?) WHERE run_id = ?`,
		seq, runID); err != nil {
		return fmt.Errorf("accept input: %w", err)
	}
	return tx.Commit()
}

// IdleSince reports whether the runtime has reported idle after event seq.
func (m *Manager) IdleSince(ctx context.Context, runID string, seq int64) (bool, error) {
	var idle bool
	err := m.store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events
		WHERE run_id = ? AND kind = ? AND seq > ? AND json_extract(payload, '$.state') = 'idle')`,
		runID, EventStatus, seq).Scan(&idle)
	return idle, err
}

// renamed lists, as "chain", every id of the request ?2 of run ?1: those linked
// to it through "replaces" in either direction, however long the chain.
const renamed = `WITH RECURSIVE
	pair(a, b) AS MATERIALIZED (
		SELECT json_extract(payload, '$.id'), json_extract(payload, '$.replaces') FROM events
		WHERE run_id = ?1 AND kind = '` + EventRequest + `' AND json_extract(payload, '$.replaces') IS NOT NULL),
	link(a, b) AS MATERIALIZED (SELECT a, b FROM pair UNION ALL SELECT b, a FROM pair),
	chain(id) AS (SELECT ?2 UNION SELECT link.b FROM chain JOIN link ON link.a = chain.id)
`

// ClaimAnswer reserves the one delivery of an answer to a request, under any of
// its ids. A request whose earlier answers certainly failed can be claimed again.
func (m *Manager) ClaimAnswer(ctx context.Context, runID, requestID string) (bool, error) {
	return m.store.change(ctx, renamed+`INSERT INTO answers (run_id, request_id, state)
		SELECT ?1, ?2, ?3 WHERE NOT EXISTS(SELECT 1 FROM answers
			WHERE run_id = ?1 AND request_id IN (SELECT id FROM chain) AND state <> ?4)
		ON CONFLICT DO UPDATE SET state = excluded.state, error = ''`,
		runID, requestID, Sending, Failed)
}

// SettleAnswer records that a claimed answer failed or is unknown.
func (m *Manager) SettleAnswer(ctx context.Context, runID, requestID string, state Delivery, reason string) error {
	_, err := m.store.change(ctx, `UPDATE answers SET state = ?, error = ? WHERE run_id = ? AND request_id = ?`,
		state, reason, runID, requestID)
	return err
}

// Answer returns how answering a request has gone, under any of its ids, or ""
// if no answer was given. One that may have arrived outweighs any that failed.
// Success is not recorded here: it is the runtime's resolved event.
func (m *Manager) Answer(ctx context.Context, runID, requestID string) (state Delivery, reason string, err error) {
	err = m.store.db.QueryRowContext(ctx, renamed+`SELECT state, error FROM answers
		WHERE run_id = ?1 AND request_id IN (SELECT id FROM chain)
		ORDER BY state = ?3, rowid DESC LIMIT 1`, runID, requestID, Failed).Scan(&state, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return state, reason, err
}
