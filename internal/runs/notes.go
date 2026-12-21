package runs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// A remote run's notes for its card can reach Lunar more than once, as when an
// answer was lost. What became of each is kept here, by its operation. The board is
// another database, so a note is recorded as begun before it is added, with the
// last note the card had: what a crash left begun is then found out from the board.
// That is certain only if the run writes nothing else to the board in between, so
// whoever writes there for a run holds LockRemoteNotes, and first finds out what
// became of BegunRemoteNotes.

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

// BeginRemoteNote records that a note, of which nothing is recorded, is about to be
// added.
func (m *Manager) BeginRemoteNote(ctx context.Context, runID string, n RemoteNote) error {
	_, err := m.store.db.ExecContext(ctx, `INSERT INTO remote_notes (run_id, operation, digest, state, after_note)
		VALUES (?, ?, ?, ?, ?)`, runID, n.Operation, n.Digest, NoteBegun, n.After)
	if err != nil {
		return fmt.Errorf("record note: %w", err)
	}
	return nil
}

// LockRemoteNotes waits until no other process of the data root writes to the board
// for remote runs, and keeps it so until release is called or this process ends.
func (m *Manager) LockRemoteNotes(ctx context.Context) (release func(), err error) {
	f, err := os.OpenFile(filepath.Join(filepath.Dir(m.lock), "notes.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("lock notes: %w", err)
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, fmt.Errorf("lock notes: %w", err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// BegunRemoteNotes are a run's notes of which it is not recorded whether they were
// added, in the order they were begun.
func (m *Manager) BegunRemoteNotes(ctx context.Context, runID string) ([]RemoteNote, error) {
	rows, err := m.store.db.QueryContext(ctx, `SELECT operation, digest, state, after_note FROM remote_notes
		WHERE run_id = ? AND state = ? ORDER BY rowid`, runID, NoteBegun)
	if err != nil {
		return nil, fmt.Errorf("read notes: %w", err)
	}
	defer rows.Close()
	var out []RemoteNote
	for rows.Next() {
		var n RemoteNote
		if err := rows.Scan(&n.Operation, &n.Digest, &n.State, &n.After); err != nil {
			return nil, fmt.Errorf("read notes: %w", err)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ForgetRemoteNote records that a begun note did not reach the board: it is then as
// one that never came.
func (m *Manager) ForgetRemoteNote(ctx context.Context, runID, operation string) error {
	_, err := m.store.db.ExecContext(ctx, `DELETE FROM remote_notes WHERE run_id = ? AND operation = ? AND state = ?`,
		runID, operation, NoteBegun)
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
