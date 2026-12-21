package journal

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
)

// What a run has of the board while no controller is connected. It is not part of
// the run's events.
const boardSchema = `CREATE TABLE IF NOT EXISTS board_copies(
	run TEXT NOT NULL,
	generation INTEGER NOT NULL,
	data BLOB NOT NULL,
	read_at INTEGER NOT NULL,
	PRIMARY KEY(run, generation)
);
CREATE TABLE IF NOT EXISTS board_notes(
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	run TEXT NOT NULL,
	generation INTEGER NOT NULL,
	operation TEXT NOT NULL UNIQUE,
	data BLOB NOT NULL,
	refused TEXT NOT NULL DEFAULT ''
)`

const (
	// MaxNotes and MaxNoteBytes bound the notes kept for a run.
	MaxNotes     = 1000
	MaxNoteBytes = 32 << 20
)

// ErrFull is a note refused because the run has too many waiting.
var ErrFull = errors.New("too many notes are waiting")

// Note is a note to be delivered under its operation ID.
type Note struct {
	Operation string
	Data      []byte
	// Refused says why it never will be, once that is known.
	Refused string
}

// QueueNote keeps a note, after those the run has. It is on disk on return.
func (j *Journal) QueueNote(ctx context.Context, ref remote.RunRef, n Note) error {
	if remote.ValidID(n.Operation) != nil {
		return fmt.Errorf("%w: operation ID", ErrInvalid)
	}
	if err := j.roomToAdd(); err != nil {
		return err
	}
	full := false
	err := j.write(ctx, "queue note", func(tx *sql.Tx) error {
		var count, size int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(LENGTH(data)), 0) FROM board_notes WHERE run = ? AND generation = ?`,
			ref.Run, int64(ref.Generation)).Scan(&count, &size); err != nil {
			return err
		}
		if full = count >= MaxNotes || size+int64(len(n.Data)) > MaxNoteBytes; full {
			return nil
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO board_notes (run, generation, operation, data) VALUES (?, ?, ?, ?)`,
			ref.Run, int64(ref.Generation), n.Operation, n.Data)
		return err
	})
	if err == nil && full {
		return ErrFull
	}
	return err
}

// Notes returns a run's notes in the order they were queued: those waiting, or
// those refused.
func (j *Journal) Notes(ctx context.Context, ref remote.RunRef, refused bool) ([]Note, error) {
	rows, err := j.db.QueryContext(ctx, `SELECT operation, data, refused FROM board_notes
		WHERE run = ? AND generation = ? AND (refused <> '') = ? ORDER BY id`, ref.Run, int64(ref.Generation), refused)
	if err != nil {
		return nil, storage("read notes", err)
	}
	defer rows.Close()
	var out []Note
	for rows.Next() {
		var n Note
		if err := rows.Scan(&n.Operation, &n.Data, &n.Refused); err != nil {
			return nil, storage("read notes", err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, storage("read notes", err)
	}
	return out, nil
}

// Waiting counts the notes of a run that wait for delivery.
func (j *Journal) Waiting(ctx context.Context, ref remote.RunRef) (n int, err error) {
	err = j.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM board_notes WHERE run = ? AND generation = ? AND refused = ''`,
		ref.Run, int64(ref.Generation)).Scan(&n)
	if err != nil {
		return 0, storage("count notes", err)
	}
	return n, nil
}

// RefuseNote keeps a note that was refused until it is dropped, and never offers
// it for delivery again.
func (j *Journal) RefuseNote(ctx context.Context, operation, why string) error {
	if why == "" {
		return fmt.Errorf("%w: a refusal needs a reason", ErrInvalid)
	}
	return j.write(ctx, "refuse note", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE board_notes SET refused = ? WHERE operation = ?`, why, operation)
		return err
	})
}

// DropNotes forgets notes that were delivered, or whose refusal was told.
func (j *Journal) DropNotes(ctx context.Context, operations ...string) error {
	if len(operations) == 0 {
		return nil
	}
	return j.write(ctx, "drop notes", func(tx *sql.Tx) error {
		for _, op := range operations {
			if _, err := tx.ExecContext(ctx, `DELETE FROM board_notes WHERE operation = ?`, op); err != nil {
				return err
			}
		}
		return nil
	})
}

// KeepCopy replaces what is kept of the board for a run.
func (j *Journal) KeepCopy(ctx context.Context, ref remote.RunRef, data []byte, readAt time.Time) error {
	if err := j.roomToAdd(); err != nil {
		return err
	}
	return j.write(ctx, "keep copy", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO board_copies (run, generation, data, read_at) VALUES (?, ?, ?, ?)
			ON CONFLICT DO UPDATE SET data = excluded.data, read_at = excluded.read_at`,
			ref.Run, int64(ref.Generation), data, readAt.UnixMilli())
		return err
	})
}

// Copy returns what is kept of the board for a run, or ErrNotFound.
func (j *Journal) Copy(ctx context.Context, ref remote.RunRef) (data []byte, readAt time.Time, err error) {
	var at int64
	err = j.db.QueryRowContext(ctx, `SELECT data, read_at FROM board_copies WHERE run = ? AND generation = ?`,
		ref.Run, int64(ref.Generation)).Scan(&data, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, ErrNotFound
	}
	if err != nil {
		return nil, time.Time{}, storage("read copy", err)
	}
	return data, time.UnixMilli(at).UTC(), nil
}

// DropCopy forgets what is kept of the board for a run. Its notes stay.
func (j *Journal) DropCopy(ctx context.Context, ref remote.RunRef) error {
	return j.write(ctx, "drop copy", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM board_copies WHERE run = ? AND generation = ?`, ref.Run, int64(ref.Generation))
		return err
	})
}

// BoardRuns returns the runs that have a copy or a note here.
func (j *Journal) BoardRuns(ctx context.Context) ([]remote.RunRef, error) {
	rows, err := j.db.QueryContext(ctx, `SELECT run, generation FROM board_copies UNION SELECT run, generation FROM board_notes`)
	if err != nil {
		return nil, storage("read notes", err)
	}
	defer rows.Close()
	var out []remote.RunRef
	for rows.Next() {
		var ref remote.RunRef
		if err := rows.Scan(&ref.Run, &ref.Generation); err != nil {
			return nil, storage("read notes", err)
		}
		out = append(out, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, storage("read notes", err)
	}
	return out, nil
}
