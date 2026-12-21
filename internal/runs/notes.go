package runs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// A remote run's notes for its card can reach Lunar more than once, as when an
// answer was lost. What became of each is kept here, by its operation. The board is
// another database, so a note is recorded as begun before it is added, with the
// last note the card had: what a crash left begun is then found out from the board.

const noteSchema = `CREATE TABLE IF NOT EXISTS remote_notes(
	run_id TEXT NOT NULL REFERENCES remote_runs(run_id),
	operation TEXT NOT NULL,
	digest TEXT NOT NULL,
	state TEXT NOT NULL,
	after_note INTEGER NOT NULL DEFAULT 0,
	note INTEGER NOT NULL DEFAULT 0,
	code TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT '',
	PRIMARY KEY(run_id, operation)
)`

// States of a RemoteNote.
const (
	NoteBegun   = "begun"
	NoteAdded   = "added"
	NoteRefused = "refused"
)

// RemoteNote is what became of a remote run's note.
type RemoteNote struct {
	Operation string
	// Digest tells the note from another sent under the same operation.
	Digest string
	State  string
	// After is the card's last note before this one was begun.
	After int64
	// Note is the note on the board, once added.
	Note int64
	// Code and Reason say why it was refused, for good.
	Code, Reason string
}

// RemoteNote returns what became of a note, or ErrNotFound if it never came.
func (m *Manager) RemoteNote(ctx context.Context, runID, operation string) (RemoteNote, error) {
	n := RemoteNote{Operation: operation}
	err := m.store.db.QueryRowContext(ctx, `SELECT digest, state, after_note, note, code, reason FROM remote_notes
		WHERE run_id = ? AND operation = ?`, runID, operation).Scan(&n.Digest, &n.State, &n.After, &n.Note, &n.Code, &n.Reason)
	if errors.Is(err, sql.ErrNoRows) {
		return n, ErrNotFound
	}
	if err != nil {
		return n, fmt.Errorf("read note: %w", err)
	}
	return n, nil
}

// BeginRemoteNote records that a note is about to be added. One begun before
// stays as it is.
func (m *Manager) BeginRemoteNote(ctx context.Context, runID string, n RemoteNote) error {
	_, err := m.store.db.ExecContext(ctx, `INSERT INTO remote_notes (run_id, operation, digest, state, after_note)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`, runID, n.Operation, n.Digest, NoteBegun, n.After)
	if err != nil {
		return fmt.Errorf("record note: %w", err)
	}
	return nil
}

// AddedRemoteNote records which note of the board a begun one became.
func (m *Manager) AddedRemoteNote(ctx context.Context, runID, operation string, note int64) error {
	_, err := m.store.db.ExecContext(ctx, `UPDATE remote_notes SET state = ?, note = ? WHERE run_id = ? AND operation = ? AND state = ?`,
		NoteAdded, note, runID, operation, NoteBegun)
	if err != nil {
		return fmt.Errorf("record note: %w", err)
	}
	return nil
}

// AddedRemoteNotes are the notes of the board that a run's operations became.
func (m *Manager) AddedRemoteNotes(ctx context.Context, runID string) (map[int64]bool, error) {
	rows, err := m.store.db.QueryContext(ctx, `SELECT note FROM remote_notes WHERE run_id = ? AND state = ?`, runID, NoteAdded)
	if err != nil {
		return nil, fmt.Errorf("read notes: %w", err)
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read notes: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

// RefuseRemoteNote records that a note will never be added, and says so in the
// run's transcript with text, both or neither. The run may have ended.
func (m *Manager) RefuseRemoteNote(ctx context.Context, runID string, n RemoteNote, text string) error {
	payload, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return err
	}
	_, err = m.remoteTx(ctx, runID, func(tx *sql.Tx, _ Run) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO remote_notes (run_id, operation, digest, state, code, reason)
			VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT DO UPDATE SET state = excluded.state, code = excluded.code, reason = excluded.reason`,
			runID, n.Operation, n.Digest, NoteRefused, n.Code, n.Reason); err != nil {
			return fmt.Errorf("record note: %w", err)
		}
		_, _, err := appendTx(ctx, tx, runID, "lunar:note:"+n.Operation, "notice", payload)
		return err
	})
	return err
}
