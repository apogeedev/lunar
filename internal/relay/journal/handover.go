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

// ChangeHandover replaces exactly the recorded phase and attempt binding.
func (j *Journal) ChangeHandover(ctx context.Context, from, to remote.LiveHandoverResult) error {
	return j.saveHandover(ctx, to, &from)
}

const activeHandoverPhase = `json_extract(CAST(result AS TEXT), '$.phase') IN ('prepared', 'released')`

// ActiveHandover looks up a reservation that still owns the namespace.
func (j *Journal) ActiveHandover(ctx context.Context) (remote.LiveHandoverResult, error) {
	var attempt string
	err := j.db.QueryRowContext(ctx, `SELECT attempt FROM live_handover WHERE `+activeHandoverPhase).Scan(&attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return remote.LiveHandoverResult{}, ErrNotFound
	}
	if err != nil {
		return remote.LiveHandoverResult{}, storage("read active handover", err)
	}
	return j.Handover(ctx, attempt)
}

// EndPreparation records cancellation or expiry before the source resumes.
func (j *Journal) EndPreparation(ctx context.Context, terminal remote.LiveHandoverResult, wasPrepared bool) error {
	if !wasPrepared {
		return j.saveHandover(ctx, terminal, nil)
	}
	prepared := terminal
	prepared.Phase = remote.LiveHandoverPrepared
	return j.ChangeHandover(ctx, prepared, terminal)
}

func (j *Journal) saveHandover(ctx context.Context, result remote.LiveHandoverResult, from *remote.LiveHandoverResult) error {
	after, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return j.write(ctx, "record handover phase", func(tx *sql.Tx) error {
		var res sql.Result
		var err error
		if from != nil {
			before, marshalErr := json.Marshal(from)
			if marshalErr != nil {
				return marshalErr
			}
			res, err = tx.ExecContext(ctx, `UPDATE live_handover SET result = ? WHERE attempt = ? AND result = ?`, after, result.Key.Attempt, before)
		} else {
			res, err = tx.ExecContext(ctx, `INSERT INTO live_handover VALUES (?, ?) ON CONFLICT DO NOTHING`, result.Key.Attempt, after)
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
