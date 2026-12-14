package runs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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
	sent_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(run_id, slot)
);
CREATE TABLE IF NOT EXISTS sends(
	run_id TEXT NOT NULL REFERENCES runs(id),
	input_id TEXT NOT NULL,
	wire TEXT NOT NULL,
	after_seq INTEGER NOT NULL,
	ack_seq INTEGER,
	PRIMARY KEY(run_id, input_id)
);
CREATE TABLE IF NOT EXISTS queued_ids(
	run_id TEXT NOT NULL REFERENCES runs(id),
	id TEXT NOT NULL,
	text TEXT NOT NULL,
	PRIMARY KEY(run_id, id)
);
CREATE TABLE IF NOT EXISTS withdrawals(
	run_id TEXT NOT NULL REFERENCES runs(id),
	input_id TEXT NOT NULL,
	op TEXT NOT NULL,
	text TEXT NOT NULL,
	PRIMARY KEY(run_id, input_id)
);
CREATE TABLE IF NOT EXISTS answers(
	run_id TEXT NOT NULL REFERENCES runs(id),
	request_id TEXT NOT NULL,
	state TEXT NOT NULL,
	error TEXT NOT NULL DEFAULT '',
	PRIMARY KEY(run_id, request_id)
);
CREATE TABLE IF NOT EXISTS sent_answers(
	run_id TEXT NOT NULL REFERENCES runs(id),
	request_id TEXT NOT NULL,
	answer TEXT NOT NULL,
	sent_at INTEGER NOT NULL,
	PRIMARY KEY(run_id, request_id)
);
CREATE TABLE IF NOT EXISTS openings(
	run_id TEXT PRIMARY KEY REFERENCES runs(id),
	mode TEXT NOT NULL,
	source_run_id TEXT NOT NULL,
	source_session TEXT NOT NULL,
	system TEXT NOT NULL,
	context_digest TEXT NOT NULL
)`

// StartMode says what a run's session begins from.
type StartMode string

const (
	// StartFresh is a new session whose first turn is the kickoff.
	StartFresh StartMode = "fresh"
	// StartNative is a fork of an ended run's own runtime session.
	StartNative StartMode = "native"
	// StartHandoff is a new session that is given an ended run's context.
	StartHandoff StartMode = "handoff"
)

// Opening is how a run that continues another was started. Such a run has no
// kickoff: its composer stays empty until the user sends something.
type Opening struct {
	Mode     StartMode `json:"mode"`
	SourceID string    `json:"sourceRunId"`
	// SourceSession is the runtime session of the source, which a native fork
	// must not take for its own.
	SourceSession string `json:"-"`
	// System is the context the run was started with, kept because a runtime may
	// only be given it along with the first message.
	System string `json:"-"`
	// ContextDigest identifies the context a handoff was asked with, apart from
	// the rest of System, which a later request would build differently.
	ContextDigest string `json:"-"`
	// ContextPending means a handoff's context has not yet been acknowledged
	// along with any message.
	ContextPending bool `json:"contextPending"`
}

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
	Text   string    `json:"text"`
	Wire   string    `json:"-"`
	State  Delivery  `json:"state"`
	Error  string    `json:"error,omitempty"`
	SentAt time.Time `json:"-"`
	// AfterSeq is the last event from before the input was claimed, and AckSeq
	// the one that acknowledged it. Each is nil until there is one.
	AfterSeq *int64 `json:"afterSeq,omitempty"`
	AckSeq   *int64 `json:"ackSeq,omitempty"`
}

// Interaction is what a run's controller keeps across restarts.
type Interaction struct {
	FolderID int64
	// Cursor is the adapter's position in the runtime's own record.
	Cursor string
	// AcceptedSeq is the event that acknowledged the latest input.
	AcceptedSeq int64
	// Closed means CloseInteraction has settled the run.
	Closed bool
}

// Kickstart is what a run is started to do, stored along with its reservation.
type Kickstart struct {
	FolderID int64
	Input    Input
	// RunID, from NewRunID, is the ID the run is to have, so that Input.Wire can
	// name it. Empty leaves the choice to the store.
	RunID string
	// Opening, if set, starts the run with an empty composer instead: Input is
	// not used.
	Opening *Opening
}

// record stores a run's kickoff, or its opening. The kickoff's id is the slot's name, which no follow-up
// can take, so an id names one input of a run.
func (k Kickstart) record(ctx context.Context, tx *sql.Tx, runID string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO interactions (run_id, folder_id) VALUES (?, ?)`, runID, k.FolderID); err != nil {
		return fmt.Errorf("record kickoff: %w", err)
	}
	if o := k.Opening; o != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO openings (run_id, mode, source_run_id, source_session, system, context_digest)
			VALUES (?, ?, ?, ?, ?, ?)`, runID, o.Mode, o.SourceID, o.SourceSession, o.System, o.ContextDigest); err != nil {
			return fmt.Errorf("record opening: %w", err)
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO inputs (run_id, slot, id, text, wire, state) VALUES (?, ?, ?, ?, ?, ?)`,
		runID, Kickoff, Kickoff, k.Input.Text, k.Input.Wire, Queued); err != nil {
		return fmt.Errorf("record kickoff: %w", err)
	}
	return nil
}

// Interaction returns a run's controller state, or ErrNotFound for a run that
// was started with neither a kickoff nor an opening.
func (m *Manager) Interaction(ctx context.Context, runID string) (Interaction, error) {
	var i Interaction
	err := m.store.db.QueryRowContext(ctx, `SELECT folder_id, cursor, accepted_seq, closed FROM interactions WHERE run_id = ?`, runID).
		Scan(&i.FolderID, &i.Cursor, &i.AcceptedSeq, &i.Closed)
	if errors.Is(err, sql.ErrNoRows) {
		return i, ErrNotFound
	}
	return i, err
}

// Opening returns how a continuation was started, or nil for any other run.
func (m *Manager) Opening(ctx context.Context, runID string) (*Opening, error) {
	var o Opening
	err := m.store.db.QueryRowContext(ctx, `SELECT mode, source_run_id, source_session, system, context_digest,
		mode = ?2 AND NOT EXISTS(SELECT 1 FROM sends WHERE run_id = ?1 AND ack_seq IS NOT NULL)
		FROM openings WHERE run_id = ?1`, runID, StartHandoff).
		Scan(&o.Mode, &o.SourceID, &o.SourceSession, &o.System, &o.ContextDigest, &o.ContextPending)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read opening: %w", err)
	}
	return &o, nil
}

// SetWire sets what is to be written for a queued input, before it is claimed.
func (m *Manager) SetWire(ctx context.Context, runID, id, wire string) error {
	_, err := m.store.change(ctx, `UPDATE inputs SET wire = ? WHERE run_id = ? AND id = ? AND state = ?`,
		wire, runID, id, Queued)
	return err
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
	err := m.store.db.QueryRowContext(ctx, `SELECT i.id, i.text, i.wire, i.state, i.error, i.sent_at, s.after_seq, s.ack_seq
		FROM inputs i LEFT JOIN sends s ON s.run_id = i.run_id AND s.input_id = i.id
		WHERE i.run_id = ? AND i.slot = ?`, runID, slot).
		Scan(&in.ID, &in.Text, &in.Wire, &in.State, &in.Error, &sent, &in.AfterSeq, &in.AckSeq)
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
// overwrite what another queued, and it must still be queued. Repeating an accepted put changes nothing, however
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
	// A replacement is an edit of an item that is still waiting. Once that item
	// has left the queue, or may have, putting the edit would send it again.
	free := state == "" || state == Delivered || state == Cancelled
	switch {
	case replaces != "":
		if replaces != held || state != Queued {
			return ErrConflict
		}
	case !free:
		return ErrConflict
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
// and returns it. op names the caller's withdrawal: repeating it returns the same
// result, even after the slot is reused, so a lost answer can be asked for again.
// Any other op on that input, and one that is being sent or was delivered, is
// ErrConflict, so that only one caller takes the text back. An ended run takes no
// new withdrawal, but still answers for one made while it was live.
func (m *Manager) CancelInput(ctx context.Context, runID, id, op string) (Input, error) {
	in := Input{ID: id, State: Cancelled}
	if op == "" {
		return in, ErrInvalid
	}
	tx, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		return in, fmt.Errorf("cancel input: %w", err)
	}
	defer tx.Rollback()
	var took string
	err = tx.QueryRowContext(ctx, `SELECT op, text FROM withdrawals WHERE run_id = ? AND input_id = ?`, runID, id).
		Scan(&took, &in.Text)
	if err == nil {
		if took != op {
			return Input{}, ErrConflict
		}
		return in, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return in, fmt.Errorf("cancel input: %w", err)
	}
	run, err := scanRun(tx.QueryRowContext(ctx, `SELECT `+columns+` FROM runs WHERE id = ?`, runID))
	if err != nil {
		return in, err
	}
	if !run.Live() {
		return in, ErrConflict
	}
	err = tx.QueryRowContext(ctx, `UPDATE inputs SET state = ?, error = ''
		WHERE run_id = ? AND id = ? AND state IN (?, ?, ?) RETURNING text`,
		Cancelled, runID, id, Queued, Failed, Unknown).Scan(&in.Text)
	if errors.Is(err, sql.ErrNoRows) {
		return in, ErrConflict
	}
	if err != nil {
		return in, fmt.Errorf("cancel input: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO withdrawals (run_id, input_id, op, text) VALUES (?, ?, ?, ?)`,
		runID, id, op, in.Text); err != nil {
		return in, fmt.Errorf("cancel input: %w", err)
	}
	return in, tx.Commit()
}

// ClaimInput marks a queued input as being sent, reporting true to one caller.
// It must be called before writing. The send is remembered apart from its slot,
// which another input may take while the acknowledgment is still to come.
func (m *Manager) ClaimInput(ctx context.Context, runID, id string) (bool, error) {
	tx, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("claim input: %w", err)
	}
	defer tx.Rollback()
	var wire string
	err = tx.QueryRowContext(ctx, `UPDATE inputs SET state = ?, error = '', sent_at = ?
		WHERE run_id = ? AND id = ? AND state = ? RETURNING wire`,
		Sending, time.Now().UnixMilli(), runID, id, Queued).Scan(&wire)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim input: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sends (run_id, input_id, wire, after_seq)
		SELECT ?1, ?2, ?3, COALESCE(MAX(seq), 0) FROM events WHERE run_id = ?1`, runID, id, wire); err != nil {
		return false, fmt.Errorf("claim input: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("claim input: %w", err)
	}
	return true, nil
}

// SettleInput records the outcome of a claimed input. Queued and
// Failed are for one that was certainly not written, whose send is then
// forgotten: no turn will come of it for the next input to wait for.
func (m *Manager) SettleInput(ctx context.Context, runID, id string, state Delivery, reason string) error {
	tx, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("settle input: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE inputs SET state = ?, error = ? WHERE run_id = ? AND id = ? AND state = ?`,
		state, reason, runID, id, Sending)
	if err != nil {
		return fmt.Errorf("settle input: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if state == Queued || state == Failed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sends WHERE run_id = ? AND input_id = ?`, runID, id); err != nil {
			return fmt.Errorf("settle input: %w", err)
		}
	}
	return tx.Commit()
}

// Accept records that event seq shows the runtime received wire. It acknowledges
// one send: the oldest unacknowledged one of that text made before the event,
// even if since given up on or dismissed. Text cannot tell equal sends apart, so
// a later one stays unconfirmed rather than take an earlier one's proof. The
// input still in a slot becomes delivered. All of it is stored or none, so the
// queue never sees part, and reading the event again changes nothing. If trimming
// changed the message at either end, a notice keeps it as the user wrote it.
func (m *Manager) Accept(ctx context.Context, runID, wire string, seq int64, trimmed bool) error {
	tx, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("accept input: %w", err)
	}
	defer tx.Rollback()
	received := wire
	if trimmed {
		if wire, err = outstanding(ctx, tx, runID, wire, seq); err != nil {
			return fmt.Errorf("accept input: %w", err)
		}
	}
	var id string
	err = tx.QueryRowContext(ctx, `UPDATE sends SET ack_seq = ?3 WHERE rowid = (
			SELECT rowid FROM sends WHERE run_id = ?1 AND wire = ?2 AND ack_seq IS NULL AND after_seq < ?3
			ORDER BY rowid LIMIT 1)
		AND NOT EXISTS(SELECT 1 FROM sends WHERE run_id = ?1 AND ack_seq = ?3)
		RETURNING input_id`, runID, wire, seq).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("accept input: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE inputs SET state = ?, error = '' WHERE run_id = ? AND id = ?
		AND state IN (?, ?)`, Delivered, runID, id, Sending, Unknown); err != nil {
		return fmt.Errorf("accept input: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE interactions SET accepted_seq = MAX(accepted_seq, ?) WHERE run_id = ?`,
		seq, runID); err != nil {
		return fmt.Errorf("accept input: %w", err)
	}
	if trimmed && wire != received {
		// The wire of a first message may also carry Lunar's context, which the
		// user did not write. Their own text is the kickoff's, or what was
		// queued under this id, even if the slot has since been reused.
		var written string
		if err := tx.QueryRowContext(ctx, `SELECT text FROM queued_ids WHERE run_id = ?1 AND id = ?2
			UNION ALL SELECT text FROM inputs WHERE run_id = ?1 AND id = ?2 AND slot = ?3 LIMIT 1`,
			runID, id, Kickoff).Scan(&written); err != nil {
			return fmt.Errorf("accept input: %w", err)
		}
		if err := noteTrimmed(ctx, tx, runID, written, seq); err != nil {
			return fmt.Errorf("accept input: %w", err)
		}
	}
	return tx.Commit()
}

// noteTrimmed records, for the message of event seq, what the user wrote.
func noteTrimmed(ctx context.Context, tx *sql.Tx, runID, written string, seq int64) error {
	payload, err := json.Marshal(map[string]string{"text": TrimmedNotice + written})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO events (run_id, seq, source_key, kind, payload, created_at)
		SELECT ?1, MAX(seq) + 1, ?2, 'notice', ?3, ?4 FROM events WHERE run_id = ?1`,
		runID, fmt.Sprintf("lunar:trimmed:%d", seq), string(payload), time.Now().UnixMilli())
	return err
}

// TrimmedNotice precedes, in a notice, a message as it was written.
const TrimmedNotice = "The agent received this message with white space trimmed from its ends. As you wrote it:\n"

// outstanding returns the wire of the oldest unacknowledged send, from before
// seq, that is text once trimmed; text itself if there is none.
func outstanding(ctx context.Context, tx *sql.Tx, runID, text string, seq int64) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT wire FROM sends
		WHERE run_id = ? AND ack_seq IS NULL AND after_seq < ? ORDER BY rowid`, runID, seq)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var wire string
		if err := rows.Scan(&wire); err != nil {
			return "", err
		}
		if strings.TrimSpace(wire) == strings.TrimSpace(text) {
			return wire, nil
		}
	}
	return text, rows.Err()
}

// TurnOver reports whether the runtime has reported idle since the latest input
// that may have been written to it, and since the latest acknowledgment. An
// earlier report says nothing about the turn such an input may have started,
// whatever has become of its slot. It is true if nothing was ever written.
func (m *Manager) TurnOver(ctx context.Context, runID string) (bool, error) {
	var over bool
	err := m.store.db.QueryRowContext(ctx, `WITH since(seq) AS (
			SELECT MAX(i.accepted_seq, MAX(s.after_seq))
			FROM sends s JOIN interactions i ON i.run_id = s.run_id WHERE s.run_id = ?1)
		SELECT seq IS NULL OR EXISTS(SELECT 1 FROM events WHERE run_id = ?1 AND kind = ?2
			AND events.seq > since.seq AND json_extract(payload, '$.state') = 'idle') FROM since`,
		runID, EventStatus).Scan(&over)
	return over, err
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

// NoteAnswer keeps what a claimed answer is about to send, and when.
func (m *Manager) NoteAnswer(ctx context.Context, runID, requestID string, answer []byte) error {
	_, err := m.store.change(ctx, `INSERT INTO sent_answers (run_id, request_id, answer, sent_at) VALUES (?, ?, ?, ?)
		ON CONFLICT DO UPDATE SET answer = excluded.answer, sent_at = excluded.sent_at`,
		runID, requestID, string(answer), time.Now().UnixMilli())
	return err
}

// SentAnswer returns what was last sent in answer to a request, or nil if
// nothing was, or it certainly did not arrive.
func (m *Manager) SentAnswer(ctx context.Context, runID, requestID string) ([]byte, error) {
	var answer string
	err := m.store.db.QueryRowContext(ctx, `SELECT s.answer FROM sent_answers s JOIN answers a USING (run_id, request_id)
		WHERE s.run_id = ? AND s.request_id = ? AND a.state <> ?`, runID, requestID, Failed).Scan(&answer)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return []byte(answer), err
}

// ExpireAnswers records as unknown the answers sent before t that still await
// the runtime.
func (m *Manager) ExpireAnswers(ctx context.Context, runID string, t time.Time) error {
	_, err := m.store.change(ctx, `UPDATE answers SET state = ?, error = 'no_acknowledgment'
		WHERE run_id = ? AND state = ? AND request_id IN
			(SELECT request_id FROM sent_answers WHERE run_id = ? AND sent_at < ?)`,
		Unknown, runID, Sending, runID, t.UnixMilli())
	return err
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
