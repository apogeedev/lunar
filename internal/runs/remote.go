package runs

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apogeedev/lunar/internal/remote"
)

// A remote run executes on an SSH machine, under the relay of this data root's
// installation there. Its card, history and transcript stay here, in the same
// tables as a local run's, so one live run per card holds across both. What
// only a remote run has is kept in remote_runs, a table of its own, so a store
// made before it stays valid as it is, every run in it local.
//
// A remote run has no local directory, socket or pane: its Cwd is empty, and
// tmux reconciliation, process checks, Terminal and End leave it alone. It is
// reserved here before its launch is sent, under an operation ID that the relay
// answers for even after a lost reply, and it holds its card until the relay
// reports it certainly never started or has ended, or the user orphans it. A
// lost connection only marks it disconnected.

const remoteSchema = `CREATE TABLE IF NOT EXISTS remote_runs(
	run_id TEXT PRIMARY KEY REFERENCES runs(id),
	installation TEXT NOT NULL,
	machine TEXT NOT NULL,
	target TEXT NOT NULL,
	target_label TEXT NOT NULL,
	remote_cwd TEXT NOT NULL,
	operation TEXT NOT NULL UNIQUE,
	generation INTEGER NOT NULL,
	relay_instance TEXT NOT NULL DEFAULT '',
	sync_cursor TEXT NOT NULL DEFAULT '',
	synced_seq INTEGER NOT NULL DEFAULT 0,
	remote_identity TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS remote_opening_launch(
	run_id TEXT PRIMARY KEY REFERENCES runs(id),
	wire TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS remote_trust(
	run_id TEXT PRIMARY KEY REFERENCES remote_runs(run_id),
	trust TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS remote_replay(
	run_id TEXT PRIMARY KEY REFERENCES remote_runs(run_id)
);
CREATE TABLE IF NOT EXISTS remote_prompts(
	run_id TEXT PRIMARY KEY REFERENCES remote_runs(run_id),
	prompts TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS remote_decisions(
	operation TEXT PRIMARY KEY,
	run_id TEXT NOT NULL REFERENCES remote_runs(run_id),
	op TEXT NOT NULL,
	request_id TEXT NOT NULL,
	sent_at INTEGER NOT NULL,
	lost INTEGER NOT NULL DEFAULT 0
)`

// remoteColumn reads a run's remote part, NULL for a local run, along with the
// run's other columns. It is correlated with a query of runs that has no alias.
const remoteColumn = `(SELECT json_object('installation', installation, 'machine', machine, 'target', target,
		'label', target_label, 'cwd', remote_cwd, 'operation', operation, 'generation', generation,
		'relay', relay_instance, 'cursor', sync_cursor, 'syncedSeq', synced_seq,
		'identity', remote_identity,
		'catchingUp', json(CASE WHEN EXISTS(SELECT 1 FROM remote_replay WHERE run_id = remote_runs.run_id)
			THEN 'true' ELSE 'false' END),
		'prompts', (SELECT json(prompts) FROM remote_prompts WHERE remote_prompts.run_id = remote_runs.run_id),
		'stop', (SELECT json_object('InitialUntil', initial_until, 'LastLinkSince', last_link_since, 'NextAt', next_at, 'Delay', delay,
			'acknowledged', json(CASE acknowledged WHEN 1 THEN 'true' ELSE 'false' END),
			'orphanOffered', json(CASE offered WHEN 1 THEN 'true' ELSE 'false' END))
			FROM remote_stops WHERE remote_stops.run_id = remote_runs.run_id),
		'trust', (SELECT trust FROM remote_trust WHERE remote_trust.run_id = remote_runs.run_id))
	FROM remote_runs WHERE remote_runs.run_id = runs.id)`

// notRemote limits a query of runs to local runs.
const notRemote = ` AND id NOT IN (SELECT run_id FROM remote_runs)`

// RemoteTarget is where a remote run is launched, as the board named it when
// the run was reserved. It never changes afterwards, so history still names the
// target after it is relabeled or removed.
type RemoteTarget struct {
	// Installation is the data root's installation, which owns the relay.
	Installation string `json:"-"`
	Machine      string `json:"machine"`
	// Identity names the machine and account on which Cwd was found, as
	// deploy.Remote.ID does. The user can let Machine's SSH destination lead to
	// another one later; only this one can answer for the run. Empty, in a store
	// from before it was kept, is no machine.
	Identity string `json:"-"`
	Target   string `json:"target"`
	// Label is the target's label at the reservation.
	Label string `json:"label"`
	// Cwd is a directory on the remote machine, never one here.
	Cwd string `json:"cwd"`
	// Trust is the user's trust in the machine with the board that the run is
	// started under, board.RemoteLaunch.BoardTrust. The run has access to the board
	// for as long as that trust lasts, and never under another. Without one it has
	// none.
	Trust string `json:"-"`
}

// Remote is what Lunar keeps of a remote run.
type Remote struct {
	RemoteTarget
	// Operation is the durable ID of the run's launch, by which a launch whose
	// reply was lost is correlated with this reservation.
	Operation string `json:"-"`
	// Generation is the run's binding to the relay that its events belong to.
	Generation uint64 `json:"-"`
	// Relay is the relay instance that first reported the run, empty before.
	Relay string `json:"-"`
	// Cursor is the relay's cursor after the last stored event, from which the
	// events resume, and SyncedSeq that event's seq on the wire.
	Cursor    string `json:"-"`
	SyncedSeq uint64 `json:"-"`
	// Prompts are what the run waited for the user with when the relay last
	// reported it. They hold only while the run is live and not Disconnected.
	Prompts remote.Prompts `json:"-"`
	Stop    *RemoteStop    `json:"stop,omitempty"`
	// CatchingUp holds notifications while a subscription brings the backlog.
	CatchingUp bool `json:"-"`
}

// Source is the relay at the other end of a connection.
type Source struct {
	// Relay is what the relay calls itself. The relays of every machine that an
	// SSH destination has led to can have the same.
	Relay remote.Identity
	// Identity names the machine and account that the connection was verified to
	// lead to, as RemoteTarget.Identity does.
	Identity string
}

// At reports whether from is the relay the run was reserved at. Run IDs and
// generations can coincide across relays, so they do not tell. A run or a source
// without a verified machine matches none.
func (r Remote) At(from Source) bool {
	return r.Installation == from.Relay.Installation && r.Machine == from.Relay.Machine &&
		r.Identity != "" && r.Identity == from.Identity
}

// Ref names the run's events on the relay.
func (r Remote) Ref(runID string) remote.RunRef {
	return remote.RunRef{Run: runID, Generation: r.Generation}
}

func scanRemote(raw string) (*Remote, error) {
	var v struct {
		Installation, Machine, Target, Label, Cwd, Operation, Relay, Cursor, Identity, Trust string
		Generation, SyncedSeq                                                                uint64
		Prompts                                                                              remote.Prompts
		CatchingUp                                                                           bool
		Stop                                                                                 *struct {
			InitialUntil, LastLinkSince, NextAt, Delay int64
			Acknowledged                               bool
			Offered                                    bool `json:"orphanOffered"`
		}
	}
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return nil, fmt.Errorf("read remote run: %w", err)
	}
	var stop *RemoteStop
	if v.Stop != nil {
		stop = &RemoteStop{InitialUntil: v.Stop.InitialUntil, LastLinkSince: v.Stop.LastLinkSince, NextAt: v.Stop.NextAt, Delay: v.Stop.Delay,
			Acknowledged: v.Stop.Acknowledged, Offered: v.Stop.Offered}
	}
	return &Remote{
		Stop: stop,
		RemoteTarget: RemoteTarget{Installation: v.Installation, Machine: v.Machine, Identity: v.Identity,
			Target: v.Target, Label: v.Label, Cwd: v.Cwd, Trust: v.Trust},
		Operation: v.Operation, Generation: v.Generation, Relay: v.Relay, Cursor: v.Cursor, SyncedSeq: v.SyncedSeq,
		Prompts: v.Prompts, CatchingUp: v.CatchingUp,
	}, nil
}

// sameTarget reports whether a run was reserved at where: both remote at the
// same target and directory of the same machine, or both local.
func sameTarget(r *Remote, where *RemoteTarget) bool {
	if r == nil || where == nil {
		return r == nil && where == nil
	}
	return r.Installation == where.Installation && r.Machine == where.Machine &&
		r.Identity == where.Identity && r.Target == where.Target && r.Cwd == where.Cwd
}

func (t RemoteTarget) validate() error {
	for _, id := range []string{t.Installation, t.Machine, t.Target} {
		if remote.ValidID(id) != nil {
			return fmt.Errorf("remote run needs an installation, a machine and a target: %w", ErrInvalid)
		}
	}
	if !utf8.ValidString(t.Label) || !utf8.ValidString(t.Cwd) || strings.ContainsRune(t.Cwd, 0) ||
		!path.IsAbs(t.Cwd) || path.Clean(t.Cwd) != t.Cwd {
		return fmt.Errorf("remote run needs a clean absolute remote directory: %w", ErrInvalid)
	}
	return nil
}

// recordRemote stores a reserved run's remote part with a new launch operation.
func recordRemote(ctx context.Context, tx *sql.Tx, runID string, where RemoteTarget) (*Remote, error) {
	op, err := NewRunID()
	if err != nil {
		return nil, err
	}
	r := &Remote{RemoteTarget: where, Operation: "launch-" + op, Generation: 1}
	if _, err := tx.ExecContext(ctx, `INSERT INTO remote_runs
		(run_id, installation, machine, target, target_label, remote_cwd, operation, generation, remote_identity)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		runID, r.Installation, r.Machine, r.Target, r.Label, r.Cwd, r.Operation, r.Generation, r.Identity); err != nil {
		return nil, fmt.Errorf("reserve remote run: %w", err)
	}
	if r.Trust != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO remote_trust (run_id, trust) VALUES (?, ?)`, runID, r.Trust); err != nil {
			return nil, fmt.Errorf("reserve remote run: %w", err)
		}
	}
	return r, nil
}

// RemoteLaunchWire reads the original launch payload, including for empty-composer continuations.
func (m *Manager) RemoteLaunchWire(ctx context.Context, runID string) (string, error) {
	var wire string
	err := m.store.db.QueryRowContext(ctx, `SELECT wire FROM remote_opening_launch WHERE run_id = ?
		UNION ALL SELECT wire FROM inputs WHERE run_id = ? AND slot = ?`, runID, runID, Kickoff).Scan(&wire)
	if err == sql.ErrNoRows {
		err = ErrNotFound
	}
	return wire, err
}

// ReserveRemote holds the card for a run at a remote target before its launch
// is sent, as Start does for a local run, and spawns nothing. spec.Cwd must be
// empty: the directory is where.Cwd, on the remote machine. A kickoff is stored
// with the reservation, or an opening and its relay launch arguments.
//
// A retry with the same non-empty requestKey returns the first attempt's run,
// whatever became of it. A card with a live run, local or remote, returns that
// run with ErrCardBusy. The caller launches a run returned Reserved under its
// LaunchIdentity, and repeats that same launch, never a new one, until the relay
// answers for its operation.
func (m *Manager) ReserveRemote(ctx context.Context, spec Spec, where RemoteTarget, requestKey string, kickoff *Kickstart) (Run, error) {
	if spec.CardID == "" || spec.Runtime == "" || spec.Cwd != "" {
		return Run{}, fmt.Errorf("remote run needs a card, a runtime and no local directory: %w", ErrInvalid)
	}
	if err := where.validate(); err != nil {
		return Run{}, err
	}
	var from *Continuation
	if kickoff != nil && kickoff.Opening != nil {
		opening := kickoff.Opening
		if !json.Valid([]byte(kickoff.Input.Wire)) {
			return Run{}, fmt.Errorf("a remote continuation needs relay launch arguments: %w", ErrInvalid)
		}
		from = &Continuation{ParentID: opening.SourceID, Kind: ResumeKind(opening.Mode)}
	}
	ctx = context.WithoutCancel(ctx)
	var run Run
	err := m.exclusive(func() error {
		// Finalize a dead local run of this card, so that it does not block.
		if err := m.reconcile(ctx, spec.CardID); err != nil {
			return err
		}
		var err error
		run, _, err = m.store.reserveAt(ctx, spec, &where, requestKey, "", kickoff, from)
		return err
	})
	return run, err
}

// LaunchIdentity is what the relay is asked to launch a remote run under.
func (r Run) LaunchIdentity() (remote.LaunchIdentity, error) {
	if r.Remote == nil {
		return remote.LaunchIdentity{}, fmt.Errorf("run %s is local: %w", r.ID, ErrInvalid)
	}
	id := remote.LaunchIdentity{
		Identity:  remote.Identity{Installation: r.Remote.Installation, Machine: r.Remote.Machine},
		RunRef:    r.Remote.Ref(r.ID),
		Operation: r.Remote.Operation,
	}
	return id, id.Validate()
}

// LaunchArgs are what the relay is asked to start a remote run with, apart from
// its first message and Lunar's context, which the caller adds: the same ones
// every time the launch is sent.
func (r Run) LaunchArgs() remote.LaunchArgs {
	var cwd string
	if r.Remote != nil {
		cwd = r.Remote.Cwd
	}
	return remote.LaunchArgs{Cwd: cwd, Runtime: r.Runtime, Model: r.Model, Effort: r.Effort, Mode: r.Mode}
}

// RemoteByOperation returns the remote run launched under operation.
func (m *Manager) RemoteByOperation(ctx context.Context, operation string) (Run, error) {
	return scanRun(m.store.db.QueryRowContext(ctx, `SELECT `+columns+` FROM runs
		WHERE id = (SELECT run_id FROM remote_runs WHERE operation = ?)`, operation))
}

// RemoteLive returns the remote runs that hold their cards, oldest first, with
// those of one installation and machine together: what a connection to that
// machine has to account for.
func (m *Manager) RemoteLive(ctx context.Context) ([]Run, error) {
	return m.store.runs(ctx, `state <> ? AND id IN (SELECT run_id FROM remote_runs)`, Ended)
}

// remoteTx runs fn on a remote run within one transaction.
func (m *Manager) remoteTx(ctx context.Context, runID string, fn func(tx *sql.Tx, run Run) error) (Run, error) {
	tx, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		return Run{}, fmt.Errorf("update remote run: %w", err)
	}
	defer tx.Rollback()
	run, err := scanRun(tx.QueryRowContext(ctx, `SELECT `+columns+` FROM runs WHERE id = ?`, runID))
	if err != nil {
		return Run{}, err
	}
	if run.Remote == nil {
		return Run{}, fmt.Errorf("run %s is local: %w", runID, ErrInvalid)
	}
	if err := fn(tx, run); err != nil {
		return Run{}, err
	}
	if run, err = scanRun(tx.QueryRowContext(ctx, `SELECT `+columns+` FROM runs WHERE id = ?`, runID)); err != nil {
		return Run{}, err
	}
	if err := tx.Commit(); err != nil {
		return Run{}, fmt.Errorf("update remote run: %w", err)
	}
	return run, nil
}

// finishTx ends a run and settles its inputs as CloseInteraction does. A run
// that has already ended is left as it is.
func finishTx(ctx context.Context, tx *sql.Tx, runID string, reason EndReason) error {
	res, err := tx.ExecContext(ctx, `UPDATE runs SET state = ?, end_reason = ?, disconnected = 0, ended_at = ?,
		summary_tries = NULL, summary_retry_at = NULL
		WHERE id = ? AND state <> ?`, Ended, reason, time.Now().UnixMilli(), runID, Ended)
	if err != nil {
		return fmt.Errorf("end run: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if reason != Orphaned {
		if _, err := tx.ExecContext(ctx, `DELETE FROM remote_stops WHERE run_id = ?`, runID); err != nil {
			return err
		}
	}
	for _, q := range closeQueries {
		if _, err := tx.ExecContext(ctx, q, runID); err != nil {
			return fmt.Errorf("end run: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM remote_replay WHERE run_id = ?`, runID); err != nil {
		return fmt.Errorf("end run: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM remote_decisions WHERE run_id = ?`, runID); err != nil {
		return fmt.Errorf("end run: %w", err)
	}
	return nil
}

// SetRemoteCatchingUp records whether notifications should wait for the remote
// transcript to catch up. The supervising host sets it before subscribing.
func (m *Manager) SetRemoteCatchingUp(ctx context.Context, runID string, waiting bool) error {
	if waiting {
		_, err := m.store.db.ExecContext(ctx, `INSERT OR IGNORE INTO remote_replay (run_id)
			SELECT remote_runs.run_id FROM remote_runs JOIN runs ON runs.id = remote_runs.run_id
			WHERE runs.id = ? AND runs.state <> ?`, runID, Ended)
		return err
	}
	_, err := m.store.db.ExecContext(ctx, `DELETE FROM remote_replay WHERE run_id = ?`, runID)
	return err
}

// ObserveRemote records what the relay instance reports of a remote run, in a
// launch's reply, an operation.status answer or relay.status. A reserved run is
// thereby confirmed as started, so for one report only the outcome of its launch
// operation: neither a pending reply nor relay.status, which lists a run as
// starting before its process exists, is one. The report must name the run's own
// generation and launch operation. It reconnects the run, unless the relay itself
// has lost sight of it, and can move it forward only: an ended run, orphaned ones
// included, stays as it is. The kickoff gets the delivery the relay reports, unless
// the user has dismissed it.
// Remote.Prompts records what the relay says the run waits for.
//
// An ended run is no longer synced after a restart, so report the end once its
// events are stored.
func (m *Manager) ObserveRemote(ctx context.Context, runID, instance string, st remote.RunStatus) (Run, error) {
	if remote.ValidID(instance) != nil {
		return Run{}, fmt.Errorf("relay instance: %w", ErrInvalid)
	}
	var to State
	switch st.State {
	case remote.RunStarting:
		to = Starting
	case remote.RunReady:
		to = Ready
	case remote.RunEnded:
		to = Ended
	default:
		return Run{}, fmt.Errorf("unknown remote run state %q: %w", st.State, ErrInvalid)
	}
	return m.remoteTx(ctx, runID, func(tx *sql.Tx, run Run) error {
		if st.Run != run.Remote.Ref(run.ID) || st.Operation != run.Remote.Operation {
			return fmt.Errorf("status of another launch: %w", ErrConflict)
		}
		if !run.Live() {
			return nil
		}
		// The first relay instance to report the run is the one that launched it.
		if _, err := tx.ExecContext(ctx, `UPDATE remote_runs SET relay_instance = ? WHERE run_id = ? AND relay_instance = ''`,
			instance, runID); err != nil {
			return fmt.Errorf("bind remote run: %w", err)
		}
		if st.RuntimeSession != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE runs SET runtime_session = ? WHERE id = ? AND runtime_session = ''`,
				st.RuntimeSession, runID); err != nil {
				return fmt.Errorf("bind remote run: %w", err)
			}
		}
		// Before the end, which settles a kickoff not known to have been sent.
		switch d := Delivery(st.Kickoff); d {
		case Sending, Delivered, Unknown, Failed:
			if _, err := tx.ExecContext(ctx, `UPDATE inputs SET state = ? WHERE run_id = ? AND slot = ? AND state NOT IN (?, ?)`,
				d, runID, Kickoff, Delivered, Cancelled); err != nil {
				return fmt.Errorf("bind remote run: %w", err)
			}
		}
		if err := keepPrompts(ctx, tx, run, st.Prompts); err != nil {
			return err
		}
		if to == Ended {
			reason := EndReason(st.EndReason)
			if reason != Stopped && reason != SpawnFailed {
				reason = Exited
			}
			return finishTx(ctx, tx, runID, reason)
		}
		// Ready never goes back to starting.
		if _, err := tx.ExecContext(ctx, `UPDATE runs SET disconnected = ?,
			state = CASE WHEN state = ? THEN state ELSE ? END WHERE id = ?`, st.Disconnected, Ready, to, runID); err != nil {
			return fmt.Errorf("bind remote run: %w", err)
		}
		if to == Ready {
			return retireInterruption(ctx, tx, runID)
		}
		return nil
	})
}

// FailRemoteLaunch ends a remote run whose launch certainly did not happen: the
// relay answered its operation with a not_applied or failed outcome, or does
// not know it at all. An unknown outcome is not a failure, and must not be
// reported here. A run the relay has already reported is ErrConflict; an ended
// one is returned as it is.
func (m *Manager) FailRemoteLaunch(ctx context.Context, runID, why string) (Run, error) {
	return m.remoteTx(ctx, runID, func(tx *sql.Tx, run Run) error {
		switch {
		case !run.Live():
			return nil
		case run.State != Reserved || run.Remote.Relay != "":
			return fmt.Errorf("the remote run has started: %w", ErrConflict)
		}
		if err := finishTx(ctx, tx, runID, SpawnFailed); err != nil {
			return err
		}
		text := "Lunar could not start the runtime on " + run.Remote.Label + "."
		if why != "" {
			text += " " + why
		}
		payload, err := json.Marshal(map[string]string{"text": text})
		if err != nil {
			return err
		}
		_, _, err = appendTx(ctx, tx, runID, "lunar:not-started", "notice", payload)
		return err
	})
}

// RemoteDisconnected records that a live remote run cannot be reached. It never
// ends the run: only the relay can say that it has.
func (m *Manager) RemoteDisconnected(ctx context.Context, runID string) (Run, error) {
	return m.remoteTx(ctx, runID, func(tx *sql.Tx, run Run) error {
		_, err := tx.ExecContext(ctx, `UPDATE runs SET disconnected = 1 WHERE id = ? AND state <> ?`, runID, Ended)
		return err
	})
}

// OrphanRemote ends a live remote run at the user's explicit word, freeing its
// card, although its remote session may still be running. Its history and
// identity stay, so that the session can still be named and stopped. Orphaning
// an ended run changes nothing.
func (m *Manager) OrphanRemote(ctx context.Context, runID string) (Run, error) {
	return m.remoteTx(ctx, runID, func(tx *sql.Tx, run Run) error {
		return finishTx(ctx, tx, runID, Orphaned)
	})
}

// RemoteDisplaced records that the SSH destination of a live remote run leads to
// another machine or account than the run's, so that nothing can be learned of it
// there: it is disconnected, whatever its state, and its record says why, once.
func (m *Manager) RemoteDisplaced(ctx context.Context, runID string) (Run, error) {
	return m.remoteTx(ctx, runID, func(tx *sql.Tx, run Run) error {
		if !run.Live() {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE runs SET disconnected = 1 WHERE id = ?`, runID); err != nil {
			return fmt.Errorf("disconnect remote run: %w", err)
		}
		payload, err := json.Marshal(map[string]string{"text": "The SSH destination of " + run.Remote.Label +
			" now leads to another machine or account than the one this session was started on. " +
			"Lunar cannot tell what became of the session until the destination leads there again and is authorized."})
		if err != nil {
			return err
		}
		_, _, err = appendTx(ctx, tx, runID, "lunar:machine-changed", "notice", payload)
		return err
	})
}

// IngestRemote stores a batch of a remote run's events, received from the relay
// from, and the relay's cursor after it, all in one transaction or not at all,
// and returns the Ack to send once it has. A run reserved at another relay, or on
// another machine or account behind the same SSH destination, is
// remote.ErrWrongProfile, even if the batch names its ID. The batch must
// continue the stored events: a repeat, whole or in part, adds only what is new,
// never moves the cursor back and is acknowledged again; a gap is ErrConflict.
// Events of an ended run are stored too, since its transcript may end after it
// does.
func (m *Manager) IngestRemote(ctx context.Context, from Source, b remote.Batch) (remote.Ack, error) {
	if len(b.Events) == 0 || b.Cursor == "" || !utf8.ValidString(b.Cursor) {
		return remote.Ack{}, fmt.Errorf("event batch needs events and a cursor: %w", ErrInvalid)
	}
	first := b.Events[0].Seq
	for i, ev := range b.Events {
		var obj map[string]json.RawMessage
		if ev.Seq != first+uint64(i) || ev.Seq == 0 || ev.SourceKey == "" || ev.Kind == "" ||
			json.Unmarshal(ev.Payload, &obj) != nil || obj == nil {
			return remote.Ack{}, fmt.Errorf("event batch needs consecutive events with a source key, a kind and an object: %w", ErrInvalid)
		}
	}
	last := b.Events[len(b.Events)-1].Seq
	_, err := m.remoteTx(ctx, b.Run.Run, func(tx *sql.Tx, run Run) error {
		r := run.Remote
		if !r.At(from) {
			return fmt.Errorf("events of a run on another relay: %w", remote.ErrWrongProfile)
		}
		if b.Run != r.Ref(run.ID) {
			return fmt.Errorf("events of another generation: %w", ErrConflict)
		}
		if first > r.SyncedSeq+1 {
			return fmt.Errorf("events %d to %d are missing: %w", r.SyncedSeq+1, first-1, ErrConflict)
		}
		if last <= r.SyncedSeq {
			return nil
		}
		var changed bool
		for _, ev := range b.Events[r.SyncedSeq+1-first:] {
			_, added, err := appendTx(ctx, tx, run.ID, ev.SourceKey, ev.Kind, ev.Payload)
			if err != nil {
				return err
			}
			if added && ev.Kind != "notice" && ev.Kind != "status" {
				changed = true
			}
		}
		// Recheck a settled transcript, leaving skipped runs for a card open.
		// The worker folds the events to decide whether content actually grew.
		if changed && run.SummaryWork.Stage == SummaryFinal {
			if _, err := tx.ExecContext(ctx, `UPDATE runs SET summary_stage = NULL WHERE id = ?`, run.ID); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE remote_runs SET sync_cursor = ?, synced_seq = ? WHERE run_id = ?`,
			b.Cursor, last, run.ID)
		if err != nil {
			return fmt.Errorf("store events: %w", err)
		}
		if ingestHook != nil {
			return ingestHook()
		}
		return nil
	})
	if err != nil {
		return remote.Ack{}, err
	}
	return remote.Ack{Run: b.Run, Seq: last, Cursor: b.Cursor}, nil
}

// ingestHook, if set by a test, runs just before a batch would be committed.
var ingestHook func() error

// errRemoteRun is the error of a local operation asked of a remote run.
func errRemoteRun(id string) error {
	return fmt.Errorf("run %s: %w", id, ErrRemote)
}
