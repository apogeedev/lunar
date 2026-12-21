package runs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
)

// The queue of a remote run is the one here, so a follow-up can be put, replaced
// and withdrawn while its machine is out of reach. When the relay says that the
// agent waits for a message, the follow-up is claimed under a new operation ID,
// kept here before anything is sent. Until the relay has answered for that
// operation nothing else is sent to the run, whatever becomes of the follow-up
// meanwhile, and the answer decides: it was written, or may have been, and is
// never sent again; or it certainly was not and never will be, and waits in the
// queue as before, for another operation.

const remoteInputSchema = `CREATE TABLE IF NOT EXISTS remote_inputs(
	operation TEXT PRIMARY KEY,
	run_id TEXT NOT NULL REFERENCES remote_runs(run_id),
	input_id TEXT NOT NULL,
	resolved INTEGER NOT NULL DEFAULT 0,
	superseded INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS remote_inputs_open ON remote_inputs(run_id) WHERE resolved = 0`

// RemoteInput is one attempt to send a follow-up to a remote run.
type RemoteInput struct {
	Operation string
	RunID     string
	InputID   string
	// Text is what to send, set by ClaimRemoteInput.
	Text string
}

// ClaimRemoteInput marks the follow-up of a remote run as being sent, under a new
// operation, and returns it for the caller to send, once. It is nil if there is
// nothing to send now: no follow-up waits, the run is not ready, its first message
// is not dealt with, or an earlier operation is unresolved.
func (m *Manager) ClaimRemoteInput(ctx context.Context, runID string) (*RemoteInput, error) {
	op, err := NewRunID()
	if err != nil {
		return nil, err
	}
	in := &RemoteInput{Operation: "input-" + op, RunID: runID}
	due := false
	_, err = m.remoteTx(ctx, runID, func(tx *sql.Tx, run Run) error {
		if run.State != Ready {
			return nil
		}
		err := tx.QueryRowContext(ctx, `SELECT id, text FROM inputs WHERE run_id = ?1 AND slot = ?2 AND state = ?3
			AND NOT EXISTS(SELECT 1 FROM remote_inputs WHERE run_id = ?1 AND resolved = 0)
			AND NOT EXISTS(SELECT 1 FROM inputs WHERE run_id = ?1 AND slot = ?4 AND state NOT IN (?5, ?6))`,
			runID, Queue, Queued, Kickoff, Delivered, Cancelled).Scan(&in.InputID, &in.Text)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("claim remote input: %w", err)
		}
		if due, err = claimTx(ctx, tx, runID, in.InputID); err != nil || !due {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO remote_inputs (operation, run_id, input_id) VALUES (?, ?, ?)`,
			in.Operation, runID, in.InputID); err != nil {
			return fmt.Errorf("claim remote input: %w", err)
		}
		return nil
	})
	if err != nil || !due {
		return nil, err
	}
	return in, nil
}

// OpenRemoteInput returns the operation of a run that the relay has not answered
// for yet, or nil.
func (m *Manager) OpenRemoteInput(ctx context.Context, runID string) (*RemoteInput, error) {
	in := &RemoteInput{RunID: runID}
	err := m.store.db.QueryRowContext(ctx, `SELECT operation, input_id FROM remote_inputs WHERE run_id = ? AND resolved = 0`, runID).
		Scan(&in.Operation, &in.InputID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read remote input: %w", err)
	}
	return in, nil
}

// resolveTx marks an operation of a run as answered for and returns its input's ID,
// or "" for an operation that is not the run's.
func resolveTx(ctx context.Context, tx *sql.Tx, runID, operation string) (id string, err error) {
	err = tx.QueryRowContext(ctx, `UPDATE remote_inputs SET resolved = 1 WHERE operation = ? AND run_id = ? RETURNING input_id`,
		operation, runID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("resolve remote input: %w", err)
	}
	return id, nil
}

// ReturnRemoteInput records that an operation certainly wrote nothing and never
// will. Its follow-up is queued again, unless the user has withdrawn it meanwhile,
// or has ended the run or asked for that, which it then failed for.
func (m *Manager) ReturnRemoteInput(ctx context.Context, runID, operation string) error {
	_, err := m.remoteTx(ctx, runID, func(tx *sql.Tx, run Run) error {
		id, err := resolveTx(ctx, tx, runID, operation)
		if err != nil || id == "" {
			return err
		}
		var superseded bool
		if err := tx.QueryRowContext(ctx, `SELECT superseded FROM remote_inputs WHERE operation = ?`, operation).Scan(&superseded); err != nil {
			return fmt.Errorf("resolve remote input: %w", err)
		}
		state, reason := Queued, "not_sent"
		if superseded || !run.Live() {
			state, reason = Failed, "run_ended"
		}
		return unsentTx(ctx, tx, runID, id, state, reason)
	})
	return err
}

// unsentTx settles an input that was not written, and forgets its send.
func unsentTx(ctx context.Context, tx *sql.Tx, runID, id string, state Delivery, reason string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE inputs SET state = ?, error = ? WHERE run_id = ? AND id = ? AND state IN (?, ?)`,
		state, reason, runID, id, Sending, Unknown); err != nil {
		return fmt.Errorf("settle remote input: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sends WHERE run_id = ? AND input_id = ? AND ack_seq IS NULL`, runID, id); err != nil {
		return fmt.Errorf("settle remote input: %w", err)
	}
	return nil
}

// RecordRemoteInput stores what the relay says of a message it has taken, and
// reports whether that is all there is to store of it. It is not while the event
// that shows a delivered message is still to come: the message counts as delivered
// along with it. If whole, no further events will come.
//
// One that the user has given up on and withdrawn stays so. An operation unknown
// here is ignored.
func (m *Manager) RecordRemoteInput(ctx context.Context, runID string, st remote.InputStatus, whole bool) (bool, error) {
	done := true
	_, err := m.remoteTx(ctx, runID, func(tx *sql.Tx, run Run) error {
		id, err := resolveTx(ctx, tx, runID, st.Operation)
		if err != nil || id == "" {
			return err
		}
		switch state := Delivery(st.State); state {
		case Sending:
			// As it was claimed. If it is in doubt by now it stays so until the
			// relay knows more.
			return nil
		case Failed:
			return unsentTx(ctx, tx, runID, id, Failed, st.Error)
		case Unknown:
			_, err = tx.ExecContext(ctx, `UPDATE inputs SET state = ?, error = ? WHERE run_id = ? AND id = ? AND state = ?`,
				Unknown, st.Error, runID, id, Sending)
		case Delivered:
			var seq sql.NullInt64
			err = tx.QueryRowContext(ctx, `SELECT seq FROM events WHERE run_id = ? AND source_key = ?`, runID, st.Ack).Scan(&seq)
			if errors.Is(err, sql.ErrNoRows) {
				if !whole {
					done = false
					return nil
				}
				err = nil
			}
			if err != nil {
				break
			}
			if seq.Valid {
				if _, err = tx.ExecContext(ctx, `UPDATE sends SET ack_seq = ? WHERE run_id = ? AND input_id = ? AND ack_seq IS NULL`,
					seq, runID, id); err != nil {
					break
				}
				if _, err = tx.ExecContext(ctx, `UPDATE interactions SET accepted_seq = MAX(accepted_seq, ?) WHERE run_id = ?`,
					seq, runID); err != nil {
					break
				}
			}
			_, err = tx.ExecContext(ctx, `UPDATE inputs SET state = ?, error = '' WHERE run_id = ? AND id = ? AND state IN (?, ?)`,
				Delivered, runID, id, Sending, Unknown)
		default:
			return fmt.Errorf("unknown delivery %q: %w", st.State, ErrInvalid)
		}
		if err != nil {
			return fmt.Errorf("record remote input: %w", err)
		}
		return nil
	})
	return done && err == nil, err
}

// ExpireRemoteInputs records as unknown the follow-ups claimed before t whose
// delivery nothing tells now: the relay has not answered, or is out of reach. What
// it says later still counts.
func (m *Manager) ExpireRemoteInputs(ctx context.Context, t time.Time) error {
	_, err := m.store.change(ctx, `UPDATE inputs SET state = ?, error = 'no_acknowledgment'
		WHERE slot = ? AND state = ? AND sent_at < ? AND (
			run_id IN (SELECT run_id FROM remote_inputs WHERE resolved = 0) OR
			run_id IN (SELECT r.run_id FROM remote_runs r JOIN runs ON runs.id = r.run_id WHERE runs.disconnected = 1))`,
		Unknown, Queue, Sending, t.UnixMilli())
	return err
}

// SupersedeRemoteInput gives up the follow-up of a remote run because the user ends
// the run, whether or not the machine learns of that: one that waits has failed,
// with its text kept, and one on its way is not queued again if it did not arrive.
func (m *Manager) SupersedeRemoteInput(ctx context.Context, runID string) error {
	_, err := m.remoteTx(ctx, runID, func(tx *sql.Tx, _ Run) error {
		return supersedeRemoteInputTx(ctx, tx, runID)
	})
	return err
}

func supersedeRemoteInputTx(ctx context.Context, tx *sql.Tx, runID string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE inputs SET state = ?, error = 'run_ended' WHERE run_id = ? AND slot = ? AND state = ?`,
		Failed, runID, Queue, Queued); err != nil {
		return fmt.Errorf("supersede remote input: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE remote_inputs SET superseded = 1 WHERE run_id = ? AND resolved = 0`, runID); err != nil {
		return fmt.Errorf("supersede remote input: %w", err)
	}
	return nil
}
