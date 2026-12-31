package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"syscall"

	"github.com/apogeedev/lunar/internal/relay/journal"
	"github.com/apogeedev/lunar/internal/remote"
)

// A persistent marker makes an unavailable journal fail closed after the
// namespace has participated in live handover. The journal owns the phases.
func recoveryMarker(l Layout) string { return filepath.Join(l.Dir, "live-handover") }

func markLiveRecovery(l Layout) error {
	if err := writePrivateFile(recoveryMarker(l), true); err != nil {
		return err
	}
	dir, err := os.Open(l.Dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// liveState records database identities and schemas, independent of live rows
// and event traffic. SQLite may recover its own interrupted transactions when
// these databases are opened. No initialization or migration runs here.
func liveState(ctx context.Context, l Layout, hasRuns bool) (string, error) {
	hash := sha256.New()
	encode := json.NewEncoder(hash)
	paths := []string{l.Journal}
	if hasRuns {
		paths = append(paths, filepath.Join(l.Runs, "db.sqlite"))
	}
	for _, path := range paths {
		if err := fingerprintStore(ctx, l.UID, path, encode); err != nil {
			return "", fmt.Errorf("check %s compatibility: %w", filepath.Base(path), err)
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func fingerprintStore(ctx context.Context, uid int, path string, encode *json.Encoder) error {
	f, err := openPrivateFile(path, os.O_RDWR, uid)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if err := encode.Encode(fi.Sys().(*syscall.Stat_t).Ino); err != nil {
		return err
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw&_pragma=busy_timeout(1000)"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return err
	}
	defer db.Close()
	for _, pragma := range []string{"application_id", "user_version", "schema_version"} {
		var value int64
		if err := db.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&value); err != nil {
			return err
		}
		if err := encode.Encode(value); err != nil {
			return err
		}
	}
	rows, err := db.QueryContext(ctx, "SELECT type, name, tbl_name, COALESCE(sql, '') FROM sqlite_schema ORDER BY type, name")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var row [4]string
		if err := rows.Scan(&row[0], &row[1], &row[2], &row[3]); err != nil {
			return err
		}
		if err := encode.Encode(row); err != nil {
			return err
		}
	}
	return rows.Err()
}

func recoveryRequired(reason string, err error) error {
	return fmt.Errorf("%w: %s: %w", ErrRecoveryRequired, reason, err)
}

// InspectLiveRecovery reads the active reservation after acquiring the
// namespace flock. ErrLocked means the caller must observe the running peer
// or wait within its deadline. The PID file is diagnostic only.
func InspectLiveRecovery(ctx context.Context, l Layout) (remote.LiveHandoverResult, error) {
	ctx, cancel := context.WithTimeout(ctx, DefaultStartTimeout)
	defer cancel()
	var result remote.LiveHandoverResult
	guard, err := l.lockRoot(false)
	if err != nil {
		return result, err
	}
	defer guard.Close()
	if err := l.checkRemoving(); err != nil {
		return result, err
	}
	lock, err := acquireLock(l.Lock, l.UID)
	if err != nil {
		return result, err
	}
	defer lock.release()
	if err := l.checkIdentity(false, true); err != nil {
		return result, err
	}
	j, err := openRecoveryJournal(ctx, l, journal.Options{})
	if err != nil {
		return result, err
	}
	defer j.Close()
	return j.ActiveHandover(ctx)
}

func openRecoveryJournal(ctx context.Context, l Layout, opts journal.Options) (*journal.Journal, error) {
	f, err := openPrivateFile(l.Journal, os.O_RDWR, l.UID)
	if err != nil {
		return nil, err
	}
	f.Close()
	return journal.OpenExisting(ctx, l.Journal, opts)
}

// RecoveryArtifact selects the only build eligible to start from this phase.
// The start path rechecks the phase under the lock before making any changes.
func RecoveryArtifact(record remote.LiveHandoverResult) (remote.RelayArtifact, error) {
	switch record.Phase {
	case remote.LiveHandoverReleased:
		return record.Key.Target, nil
	case remote.LiveHandoverPrepared, remote.LiveHandoverStartingTarget:
		return record.Key.Source.Artifact, nil
	case remote.LiveHandoverRecovered, remote.LiveHandoverRolledBack:
		if record.Holder != nil && !record.Acknowledged && !record.Restarted &&
			(record.ConfirmsRecovery(record.Key, *record.Holder) || record.ConfirmsRollback(record.Key, *record.Holder)) {
			return record.Holder.Artifact, nil
		}
	}
	return remote.RelayArtifact{}, fmt.Errorf("%w: attempt %s is %s; inspect the stores and retain both binaries", ErrRecoveryRequired, record.Key.Attempt, record.Phase)
}

// ResumeLive recovers an interrupted attempt using a new namespace flock. Use
// the verified build selected by RecoveryArtifact, and confirm a running
// supervisor over the protocol before considering a further startup.
func ResumeLive(ctx context.Context, opts Options, key remote.LiveHandoverKey) (*Supervisor, error) {
	return recoverLive(ctx, opts, key, nil)
}

// beginRecovery consumes the startup budget before migration or reconciliation
// can write. A failed or dead target allows one verified source recovery. A
// failed source recovery requires operator intervention.
func (s *Supervisor) beginRecovery(ctx context.Context, j *journal.Journal, record remote.LiveHandoverResult, inherited bool) (remote.LiveHandoverResult, error) {
	artifact, err := RecoveryArtifact(record)
	if err != nil {
		return record, err
	}
	if inherited && record.Phase != remote.LiveHandoverReleased || artifact != artifactOf(s.opts) {
		return record, fmt.Errorf("%w: attempt %s requires verified build %s", ErrRecoveryRequired, record.Key.Attempt, artifact.Build)
	}
	verify := s.opts.LiveHandover.VerifyRecovery
	if !inherited && verify == nil {
		return record, fmt.Errorf("%w: no recovery artifact verifier", ErrRecoveryRequired)
	}
	starting := record
	switch record.Phase {
	case remote.LiveHandoverReleased:
		starting.Phase = remote.LiveHandoverStartingTarget
	case remote.LiveHandoverPrepared, remote.LiveHandoverStartingTarget:
		starting.Phase = remote.LiveHandoverStartingSource
	default:
		starting.Phase, starting.Restarted = remote.LiveHandoverRestarting, true
	}
	if err := j.ChangeHandover(ctx, record, starting); err != nil {
		return record, recoveryRequired("record recovery startup", err)
	}
	// The initial inherited target was verified immediately before release.
	// Recovery after loss of the original launcher re-verifies the selected
	// build independently, so a damaged target does not prevent rollback.
	if !inherited {
		if err := verify(ctx, artifact, record.Key.Format); err != nil {
			return record, recoveryRequired("verify recovery artifact", err)
		}
	}
	if err := s.checkRecoveryState(ctx, starting); err != nil {
		return record, s.blockRecovery(j, starting, err)
	}
	return starting, nil
}

// migrateRecoveryStores records the resulting state before reconciliation so
// the source can verify the migrated stores if the target fails later.
func (s *Supervisor) migrateRecoveryStores(ctx context.Context, j *journal.Journal, record remote.LiveHandoverResult) (remote.LiveHandoverResult, error) {
	if err := j.Initialize(ctx); err != nil {
		return record, err
	}
	if err := s.agents.openStores(ctx, true); err != nil {
		return record, fmt.Errorf("open recovery run store: %w", err)
	}
	state, err := liveState(ctx, s.opts.Layout, true)
	if err != nil {
		return record, recoveryRequired("fingerprint migrated stores", err)
	}
	if state == record.State {
		return record, nil
	}
	migrated := record
	migrated.State = state
	if err := j.ChangeHandover(ctx, record, migrated); err != nil {
		return record, recoveryRequired("record migrated store state", err)
	}
	return migrated, nil
}

func (s *Supervisor) checkRecoveryState(ctx context.Context, record remote.LiveHandoverResult) error {
	state, err := liveState(ctx, s.opts.Layout, len(s.opts.Adapters) != 0)
	if err == nil && (record.State == "" || state != record.State) {
		err = errors.New("database identity or schema changed since preparation")
	}
	if err != nil {
		return recoveryRequired("cannot establish bidirectional store compatibility", err)
	}
	return nil
}

func (s *Supervisor) blockRecovery(j *journal.Journal, record remote.LiveHandoverResult, cause error) error {
	blocked := record
	blocked.Phase, blocked.Holder = remote.LiveHandoverRecoveryRequired, nil
	ctx, cancel := context.WithTimeout(context.Background(), handoverGrace)
	defer cancel()
	if err := j.ChangeHandover(ctx, record, blocked); err != nil {
		return errors.Join(cause, recoveryRequired("record unsafe recovery", err))
	}
	return cause
}
