package runs

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

const stopSchema = `CREATE TABLE IF NOT EXISTS remote_stops(
	run_id TEXT PRIMARY KEY REFERENCES remote_runs(run_id),
	initial_until INTEGER NOT NULL,
	last_link_since INTEGER NOT NULL,
	next_at INTEGER NOT NULL,
	delay INTEGER NOT NULL,
	acknowledged INTEGER NOT NULL DEFAULT 0,
	offered INTEGER NOT NULL DEFAULT 0
)`

// RemoteStop is joined to its immutable remote reservation by run ID. The
// reservation stores the profile, machine identity, relay namespace and run
// generation that every delivery of this request must use.
type RemoteStop struct {
	LastLinkSince int64 `json:"-"`
	InitialUntil  int64 `json:"-"`
	NextAt        int64 `json:"-"`
	Delay         int64 `json:"-"`
	Acknowledged  bool  `json:"acknowledged"`
	Offered       bool  `json:"orphanOffered"`
}

const stopDelay = time.Minute

// RequestRemoteStop records the intent and reserves foreground delivery. A
// repeated request can reserve delivery after the earlier reservation expires
// or is cleared, while leaving the background schedule intact.
func (m *Manager) RequestRemoteStop(ctx context.Context, id string, now time.Time, initial time.Duration) (Run, bool, error) {
	var deliver bool
	run, err := m.remoteTx(ctx, id, func(tx *sql.Tx, run Run) error {
		if !run.Live() {
			return nil
		}
		if run.State == Reserved {
			return fmt.Errorf("the start of run %s is not confirmed yet: %w", id, ErrConflict)
		}
		if err := supersedeRemoteInputTx(ctx, tx, id); err != nil {
			return err
		}
		until := now.Add(initial).UnixMilli()
		if stop := run.Remote.Stop; stop != nil {
			if stop.Acknowledged || stop.Offered || now.UnixMilli() < stop.InitialUntil {
				return nil
			}
			_, err := tx.ExecContext(ctx, `UPDATE remote_stops SET initial_until = ? WHERE run_id = ?`, until, id)
			deliver = err == nil
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO remote_stops (run_id, initial_until, last_link_since, next_at, delay)
			VALUES (?, ?, ?, ?, ?)`, id, until, 0, now.Add(stopDelay).UnixMilli(), stopDelay.Milliseconds())
		deliver = err == nil
		return err
	})
	return run, deliver, err
}

// RemoteWork includes live runs and orphan cleanup, even after a restart.
func (m *Manager) RemoteWork(ctx context.Context) ([]Run, error) {
	return m.store.runs(ctx, `(state <> ? AND id IN (SELECT run_id FROM remote_runs))
		OR id IN (SELECT run_id FROM remote_stops)`, Ended)
}

// RecordRemoteStop records an acknowledgement or offer while the stop is
// pending. A late response cannot recreate a stop that has been reconciled.
func (m *Manager) RecordRemoteStop(ctx context.Context, id string, ack, offer bool, connectedAt time.Time) (Run, error) {
	return m.remoteTx(ctx, id, func(tx *sql.Tx, _ Run) error {
		_, err := tx.ExecContext(ctx, `UPDATE remote_stops SET acknowledged = MAX(acknowledged, ?),
			offered = MAX(offered, ?),
			last_link_since = MAX(last_link_since, ?),
			initial_until = 0 WHERE run_id = ?`, ack, offer, linkTimestamp(connectedAt), id)
		return err
	})
}

// ScheduleRemoteStop advances the retry for the exact pending work observed by
// the scheduler. Reconnection may bypass the deadline, without pushing the
// offline backoff out again on rapid reconnects.
func (m *Manager) ScheduleRemoteStop(ctx context.Context, id string, now, connectedAt time.Time) (Run, bool, error) {
	var claimed bool
	run, err := m.remoteTx(ctx, id, func(tx *sql.Tx, run Run) error {
		stop := run.Remote.Stop
		if stop == nil || !stop.Due(now, connectedAt) {
			return nil
		}
		next, delay := stop.NextAt, stop.Delay
		if now.UnixMilli() >= stop.NextAt {
			delay = stopDelay.Milliseconds()
			if !run.Live() {
				delay = min(stop.Delay*3/2, (24 * time.Hour).Milliseconds())
			}
			next = now.UnixMilli() + delay
		}
		_, err := tx.ExecContext(ctx, `UPDATE remote_stops SET next_at = ?, delay = ?, last_link_since = ? WHERE run_id = ?`,
			next, delay, max(stop.LastLinkSince, linkTimestamp(connectedAt)), id)
		claimed = err == nil
		return err
	})
	return run, claimed, err
}

// Due reports whether the attempt is scheduled now or the pool has a newer
// link than the one on which it was last tried.
func (s *RemoteStop) Due(now, connectedAt time.Time) bool {
	return s != nil && now.UnixMilli() >= s.InitialUntil &&
		(now.UnixMilli() >= s.NextAt || linkTimestamp(connectedAt) > s.LastLinkSince)
}

func linkTimestamp(connectedAt time.Time) int64 {
	if connectedAt.IsZero() {
		return 0
	}
	return connectedAt.UnixNano()
}

// ResolveRemoteStop applies the answer to a pending offer. Declining leaves
// the run occupied and cleanup scheduled. Accepting revokes authority and
// releases the card in the same transaction that retains the pending cleanup.
func (m *Manager) ResolveRemoteStop(ctx context.Context, id string, release bool, now time.Time) (Run, error) {
	return m.remoteTx(ctx, id, func(tx *sql.Tx, run Run) error {
		if !run.Live() {
			return nil
		}
		if run.Remote.Stop == nil || !run.Remote.Stop.Offered {
			return fmt.Errorf("run %s has no orphan offer: %w", id, ErrConflict)
		}
		if !release {
			return nil
		}
		if err := supersedeRemoteInputTx(ctx, tx, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE remote_stops SET next_at = ?, delay = ? WHERE run_id = ?`,
			now.Add(stopDelay).UnixMilli(), stopDelay.Milliseconds(), id); err != nil {
			return err
		}
		return finishTx(ctx, tx, id, Orphaned)
	})
}

// ConfirmRemoteGone settles cleanup after the bound relay confirms absence.
// For a live run that the relay still knows, use ObserveRemote after syncing its
// final events instead.
func (m *Manager) ConfirmRemoteGone(ctx context.Context, id string) (Run, error) {
	return m.remoteTx(ctx, id, func(tx *sql.Tx, run Run) error {
		if run.Remote.Stop == nil {
			return nil
		}
		if err := finishTx(ctx, tx, id, Stopped); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM remote_stops WHERE run_id = ?`, id)
		return err
	})
}

// AbandonRemoteStops releases the explicitly selected orphan cleanup records.
// It preserves the ended runs and their history.
func (m *Manager) AbandonRemoteStops(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM remote_stops WHERE run_id = ?
			AND EXISTS (SELECT 1 FROM runs WHERE id = ? AND state = ?)`, id, id, Ended); err != nil {
			return err
		}
	}
	return tx.Commit()
}
