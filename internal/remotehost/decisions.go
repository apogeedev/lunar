package remotehost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/connmgr"
	"github.com/apogeedev/lunar/internal/runs"
)

// abandoned is how old a decision is when the process that sent it must have died
// before it could say that it lost the answer.
const abandoned = 2 * time.Minute

// Act implements launch.RemoteHost. The decision is recorded before it is sent,
// and sent on a connection that there is now or that this process, which does not
// follow the runs, makes for it. It never waits for a lost connection to be back:
// what the user saw by then would be old.
func (h *Host) Act(ctx context.Context, run runs.Run, d runs.Decision) (runs.Run, error) {
	ctx, cancel := context.WithTimeout(ctx, h.cfg.ActWithin)
	defer cancel()
	key := h.key(run.Remote.Machine)
	snap, _ := h.cfg.Conns.Snapshot(key)
	if snap.UpgradeBlocked() {
		return run, connmgr.ErrRelayUpdating
	}
	if !snap.Connected && h.Demand(key) != (connmgr.Demand{}) {
		return run, launch.ErrRemoteUnavailable
	}
	conn, release, err := h.connect(ctx, run.Remote.Machine, run.Remote.Target, run.Remote.Identity)
	if err != nil {
		return run, err
	}
	defer release()
	if !conn.Peer().Has(remote.CapabilityInteraction) {
		return run, fmt.Errorf("it takes no decisions: %w", launch.ErrRemoteRelay)
	}
	operation, claimed, err := h.cfg.Runs.ClaimDecision(ctx, run.ID, d)
	switch {
	case errors.Is(err, runs.ErrDisconnected):
		return run, launch.ErrRemoteUnavailable
	case errors.Is(err, runs.ErrConflict):
		return run, launch.ErrStale
	case err != nil:
		return run, err
	case !claimed:
		return run, launch.ErrUnconfirmed
	}
	ref := run.Remote.Ref(run.ID)
	reply, err := conn.Call(ctx, remote.Call{Op: d.Op, Operation: operation, Run: &ref, Args: d.Args})
	for err == nil && reply.Pending {
		// It is being carried out.
		select {
		case <-ctx.Done():
			err = remote.ErrOutcomeUnknown
		case <-time.After(storeEvery):
			reply, err = conn.Call(ctx, operationCall(remote.OpOperation, operation))
			if err != nil && !settles(err) {
				err = remote.ErrOutcomeUnknown // of the decision, which was sent
			}
		}
	}
	// The store has to learn of it, however long it took.
	ctx = context.WithoutCancel(ctx)
	if known, err := h.settleDecision(ctx, operation, err); !known || err != nil {
		if !known {
			err = errors.Join(err, h.cfg.Runs.LoseDecision(ctx, operation))
		}
		return run, err
	}
	// What it waits for has changed: the page is not to see it as it was.
	if st, err := decode[remote.RunStatus](reply); err == nil && st.State != remote.RunEnded {
		if _, err := h.cfg.Runs.ObserveRemote(ctx, run.ID, conn.Peer().Instance, st); err != nil {
			h.report(fmt.Errorf("remote run %s: %w", run.ID, err))
		}
	}
	if d.Op == remote.OpTrust && cancels(d) {
		return h.await(ctx, run.ID, func(run runs.Run) bool { return !run.Live() })
	}
	return h.cfg.Runs.Run(ctx, run.ID)
}

func cancels(d runs.Decision) bool {
	var args remote.TrustArgs
	return json.Unmarshal(d.Args, &args) == nil && args.Decision == remote.DecisionCancel
}

func operationCall(op, operation string) remote.Call {
	args, _ := json.Marshal(remote.OperationArgs{Operation: operation}) // cannot fail
	return remote.Call{Op: op, Args: args}
}

// settles reports whether the error of a decision's call is its outcome.
func settles(err error) bool {
	var answer *remote.Error
	if errors.As(err, &answer) {
		return answer.Outcome == remote.NotApplied || answer.Outcome == remote.Failed
	}
	return !errors.Is(err, remote.ErrOutcomeUnknown)
}

// settleDecision records the outcome of a decision from the error, if any, of its
// call, unless that leaves it open: known is then false. The error is for the user.
func (h *Host) settleDecision(ctx context.Context, operation string, callErr error) (known bool, err error) {
	if callErr == nil {
		return true, h.cfg.Runs.SettleDecision(ctx, operation, "", "")
	}
	if !settles(callErr) {
		return false, fmt.Errorf("%w: %w", launch.ErrUnconfirmed, callErr)
	}
	state, reason := runs.Failed, "not_sent"
	var answer *remote.Error
	switch {
	case !errors.As(callErr, &answer):
		// It never left.
		err = fmt.Errorf("%w: %w", launch.ErrRemoteUnavailable, callErr)
		if errors.Is(callErr, remote.ErrFrameTooLarge) {
			err = fmt.Errorf("%w: %w", runs.ErrInvalid, callErr)
		}
	case answer.Code == remote.CodeWithdrawn:
		err = launch.ErrRemoteUnavailable
	case answer.Outcome == remote.Failed:
		state, reason = runs.Unknown, "send_failed"
		err = fmt.Errorf("%w: %w", launch.ErrUnconfirmed, callErr)
	default:
		err = fmt.Errorf("%w: %w", refusal(answer.Code), callErr)
	}
	return true, errors.Join(err, h.cfg.Runs.SettleDecision(ctx, operation, state, reason))
}

// refusal is the error that a local run would give for a relay's code.
func refusal(code string) error {
	switch code {
	case remote.CodeInvalidArgs:
		return runs.ErrInvalid
	case remote.CodeStale, remote.CodeNotFound, remote.CodeStaleGeneration:
		return launch.ErrStale
	case remote.CodeQueued:
		return launch.ErrQueued
	}
	// The relay could not take it now: busy, or its record cannot be written.
	return runs.ErrNotSent
}

// settleDecisions finds out what became of the decisions on a run whose answers
// were lost. None is sent again. One that never arrived never will from then on,
// so the user can safely decide anew.
func (s *session) settleDecisions(ctx context.Context, run runs.Run) error {
	if !s.conn.Peer().Has(remote.CapabilityInteraction) {
		return nil
	}
	sent, err := s.h.cfg.Runs.Decisions(ctx, run.ID)
	if err != nil {
		return err
	}
	for _, d := range sent {
		if !d.Lost && time.Since(d.SentAt) < abandoned {
			continue // its sender waits
		}
		reply, err := s.h.call(ctx, s.conn, operationCall(remote.OpWithdraw, d.Operation))
		if err == nil && reply.Pending {
			continue
		}
		var answer *remote.Error
		if err != nil && !errors.As(err, &answer) {
			return err // of this question, not of the decision
		}
		if known, _ := s.h.settleDecision(ctx, d.Operation, err); !known {
			s.note(run.ID, err)
		}
	}
	return nil
}
