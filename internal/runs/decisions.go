package runs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
)

// A decision of the user on a remote run is recorded here before it is sent, and
// until its outcome is known, under an operation ID that is never used again. It
// is sent once: whichever process finds it later only asks what became of it.

// ErrDisconnected is a decision on a remote run that is out of sight.
var ErrDisconnected = errors.New("the remote run is out of sight")

// Decision is what the user decided about a remote run, as its relay is told.
type Decision struct {
	// Op is remote.OpTrust, remote.OpRespond or remote.OpInterrupt.
	Op string
	// Request is the dialog or request it is about, empty for an interrupt without
	// one.
	Request string
	// Args are the arguments of Op.
	Args json.RawMessage
}

// SentDecision is a decision whose outcome is not known.
type SentDecision struct {
	Operation string
	SentAt    time.Time
	// Lost means that whoever sent it no longer waits for the answer.
	Lost bool
}

// ClaimDecision records a decision that is about to be sent and returns its
// operation ID. The run must be started, live and in sight: otherwise it is
// ErrConflict or ErrDisconnected. An answer is claimed as ClaimAnswer does, and
// refused with claimed false if an earlier one to the same request may have
// arrived.
func (m *Manager) ClaimDecision(ctx context.Context, runID string, d Decision) (operation string, claimed bool, err error) {
	id, err := NewRunID()
	if err != nil {
		return "", false, err
	}
	operation = "decide-" + id
	_, err = m.remoteTx(ctx, runID, func(tx *sql.Tx, run Run) error {
		switch {
		case !run.Live() || run.State == Reserved:
			return fmt.Errorf("run %s takes no decisions: %w", runID, ErrConflict)
		case run.Disconnected:
			return ErrDisconnected
		}
		now := time.Now().UnixMilli()
		if d.Op == remote.OpRespond {
			res, err := tx.ExecContext(ctx, claimAnswer, runID, d.Request, Sending, Failed)
			if err != nil {
				return fmt.Errorf("claim answer: %w", err)
			}
			if n, err := res.RowsAffected(); err != nil || n == 0 {
				return err
			}
			var args remote.RespondArgs
			if err := json.Unmarshal(d.Args, &args); err != nil {
				return fmt.Errorf("claim answer: %w", err)
			}
			if _, err := tx.ExecContext(ctx, noteAnswer, runID, d.Request, string(args.Answer), now); err != nil {
				return fmt.Errorf("claim answer: %w", err)
			}
		}
		claimed = true
		_, err := tx.ExecContext(ctx, `INSERT INTO remote_decisions (operation, run_id, op, request_id, sent_at) VALUES (?, ?, ?, ?, ?)`,
			operation, runID, d.Op, d.Request, now)
		if err != nil {
			return fmt.Errorf("claim decision: %w", err)
		}
		return nil
	})
	return operation, claimed && err == nil, err
}

// LoseDecision records that a decision's answer was not received.
func (m *Manager) LoseDecision(ctx context.Context, operation string) error {
	_, err := m.store.change(ctx, `UPDATE remote_decisions SET lost = 1 WHERE operation = ?`, operation)
	return err
}

// Decisions returns a run's decisions whose outcome is not known.
func (m *Manager) Decisions(ctx context.Context, runID string) ([]SentDecision, error) {
	rows, err := m.store.db.QueryContext(ctx, `SELECT operation, sent_at, lost FROM remote_decisions WHERE run_id = ? ORDER BY rowid`, runID)
	if err != nil {
		return nil, fmt.Errorf("read decisions: %w", err)
	}
	defer rows.Close()
	var out []SentDecision
	for rows.Next() {
		var d SentDecision
		var sent int64
		if err := rows.Scan(&d.Operation, &sent, &d.Lost); err != nil {
			return nil, fmt.Errorf("read decisions: %w", err)
		}
		d.SentAt = time.UnixMilli(sent)
		out = append(out, d)
	}
	return out, rows.Err()
}

// SettleDecision records the outcome of a decision, once. An answer becomes state,
// Failed or Unknown, unless state is empty: it was then written, and awaits the
// runtime.
func (m *Manager) SettleDecision(ctx context.Context, operation string, state Delivery, reason string) error {
	tx, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("settle decision: %w", err)
	}
	defer tx.Rollback()
	var runID, op, request string
	err = tx.QueryRowContext(ctx, `DELETE FROM remote_decisions WHERE operation = ? RETURNING run_id, op, request_id`, operation).
		Scan(&runID, &op, &request)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("settle decision: %w", err)
	}
	if op == remote.OpRespond && state != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE answers SET state = ?, error = ? WHERE run_id = ? AND request_id = ? AND state = ?`,
			state, reason, runID, request, Sending); err != nil {
			return fmt.Errorf("settle decision: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("settle decision: %w", err)
	}
	return nil
}

// keepPrompts stores what a relay says that a live run waits for. If the relay gave
// up waiting for the runtime to take an answer, so does this side, unless another
// answer is on its way.
func keepPrompts(ctx context.Context, tx *sql.Tx, run Run, p remote.Prompts) error {
	if p != run.Remote.Prompts {
		raw, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO remote_prompts (run_id, prompts) VALUES (?, ?)
			ON CONFLICT DO UPDATE SET prompts = excluded.prompts`, run.ID, string(raw)); err != nil {
			return fmt.Errorf("store prompts: %w", err)
		}
	}
	if p.Answer == string(Unknown) {
		if _, err := tx.ExecContext(ctx, `UPDATE answers SET state = ?1, error = 'no_acknowledgment'
			WHERE run_id = ?2 AND request_id = ?3 AND state = ?4
			AND NOT EXISTS(SELECT 1 FROM remote_decisions WHERE run_id = ?2 AND request_id = ?3)`,
			Unknown, run.ID, p.Answered, Sending); err != nil {
			return fmt.Errorf("store prompts: %w", err)
		}
	}
	return nil
}

// RemoteTurn identifies the turn that a remote run is in, as far as its events are
// stored here, to its relay: remote.InterruptArgs.Turn.
func (m *Manager) RemoteTurn(ctx context.Context, runID string) (string, error) {
	var key string
	err := m.store.db.QueryRowContext(ctx, `SELECT source_key FROM events
		WHERE run_id = ? AND kind = ? AND json_extract(payload, '$.state') IS NOT 'working' ORDER BY seq DESC LIMIT 1`,
		runID, EventStatus).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read turn: %w", err)
	}
	return key, nil
}
