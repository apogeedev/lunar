package journal

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/apogeedev/lunar/internal/remote"
)

const handoverSchema = `CREATE TABLE IF NOT EXISTS live_handover (
	attempt TEXT PRIMARY KEY,
	result BLOB NOT NULL
)`

// PrepareHandover persists the binding after all source writers are parked.
func (j *Journal) PrepareHandover(ctx context.Context, result remote.LiveHandoverResult) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return j.add(ctx, "record prepared handover", func(tx *sql.Tx) (bool, error) {
		res, err := tx.ExecContext(ctx, `INSERT INTO live_handover VALUES (?, ?) ON CONFLICT DO NOTHING`, result.Key.Attempt, raw)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		if err == nil && n == 0 {
			return false, ErrReused
		}
		return n != 0, err
	})
}

// EndPreparation records cancellation or expiry before the source resumes.
func (j *Journal) EndPreparation(ctx context.Context, terminal remote.LiveHandoverResult, wasPrepared bool) error {
	after, err := json.Marshal(terminal)
	if err != nil {
		return err
	}
	return j.write(ctx, "end prepared handover", func(tx *sql.Tx) error {
		var res sql.Result
		var err error
		if wasPrepared {
			prepared := terminal
			prepared.Phase = remote.LiveHandoverPrepared
			before, marshalErr := json.Marshal(prepared)
			if marshalErr != nil {
				return marshalErr
			}
			res, err = tx.ExecContext(ctx, `UPDATE live_handover SET result = ? WHERE attempt = ? AND result = ?`, after, prepared.Key.Attempt, before)
		} else {
			res, err = tx.ExecContext(ctx, `INSERT INTO live_handover VALUES (?, ?) ON CONFLICT DO NOTHING`, terminal.Key.Attempt, after)
		}
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrReused
		}
		return nil
	})
}

// Handover returns the recorded binding and phase for an attempt.
func (j *Journal) Handover(ctx context.Context, attempt string) (result remote.LiveHandoverResult, err error) {
	var raw []byte
	err = j.db.QueryRowContext(ctx, `SELECT result FROM live_handover WHERE attempt = ?`, attempt).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return result, ErrNotFound
	}
	if err == nil {
		err = json.Unmarshal(raw, &result)
	}
	if err != nil {
		return result, storage("read handover", err)
	}
	return result, nil
}
