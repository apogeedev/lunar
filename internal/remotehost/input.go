package remotehost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

// refusals are the attempts in a row that a relay refused although it had said
// that the run accepts a message, as when someone types in its terminal.
type refusals struct {
	count int
	until time.Time // when to try again
}

// record stores what the relay says of the latest message it took for a run.
func (s *session) record(ctx context.Context, run runs.Run, st remote.RunStatus) error {
	if st.Input == nil || s.recorded[run.ID] == *st.Input {
		return nil
	}
	done, err := s.h.cfg.Runs.RecordRemoteInput(ctx, run.ID, *st.Input, s.torn[run.ID] || st.State == remote.RunEnded)
	if done {
		s.recorded[run.ID] = *st.Input
	}
	return err
}

// followUp finds out what became of the operation that open names, if any, or
// else sends the follow-up that waits in the queue, if the relay says that the run
// accepts one. It goes on in the background.
//
// The outcome of a sent message that was not answered for is asked for in a way
// that keeps it from arriving later, so a follow-up is never on its way twice.
func (s *session) followUp(ctx context.Context, run runs.Run, st remote.RunStatus, open *runs.RemoteInput) {
	ref := run.Remote.Ref(run.ID)
	if open != nil {
		s.background(ctx, run.ID, func() error {
			reply, err := s.h.call(ctx, s.conn, remote.Call{Op: remote.OpInputVoid, Operation: open.Operation, Run: &ref})
			var answer *remote.Error
			if errors.As(err, &answer) && answer.Outcome != remote.Failed {
				return fmt.Errorf("ask about a follow-up: %w", err)
			}
			return s.sent(ctx, run.ID, open.Operation, reply, err)
		})
		return
	}
	s.mu.Lock()
	wait := time.Now().Before(s.refusals[run.ID].until)
	s.mu.Unlock()
	if wait || !st.AcceptsInput || st.State != remote.RunReady || st.Disconnected || !s.conn.Peer().Has(remote.CapabilityInput) {
		return
	}
	in, err := s.h.cfg.Runs.Input(ctx, run.ID, runs.Queue)
	if err != nil {
		s.note(run.ID, err)
		return
	}
	if in == nil || in.State != runs.Queued {
		return
	}
	s.background(ctx, run.ID, func() error {
		// What waits now, which may have been replaced or withdrawn since.
		in, err := s.h.cfg.Runs.ClaimRemoteInput(ctx, run.ID)
		if err != nil || in == nil {
			return err
		}
		args, err := json.Marshal(remote.InputArgs{Text: in.Text})
		if err != nil {
			return err
		}
		reply, err := s.h.call(ctx, s.conn, remote.Call{Op: remote.OpInput, Operation: in.Operation, Run: &ref, Args: args})
		return s.sent(ctx, run.ID, in.Operation, reply, err)
	})
}

// sent stores the answer for a follow-up's operation. Without a definite one the
// operation stays open, to be asked about with the next status or connection.
func (s *session) sent(ctx context.Context, runID, operation string, reply remote.Reply, err error) error {
	var answer *remote.Error
	switch {
	case errors.As(err, &answer):
		// A refusal of the call itself is no word on copies of it, but one of its
		// contents holds for them all.
		invalid := answer.Outcome == remote.NotApplied && answer.Code == remote.CodeInvalidArgs
		if answer.Outcome != remote.Failed && !invalid {
			return err
		}
		if answer.Code != remote.CodeNotReady && answer.Code != remote.CodeCancelled {
			_, stored := s.h.cfg.Runs.RecordRemoteInput(ctx, runID,
				remote.InputStatus{Operation: operation, State: string(runs.Failed), Error: answer.Code}, true)
			return errors.Join(err, stored)
		}
		if answer.Code == remote.CodeNotReady {
			s.mu.Lock()
			r := s.refusals[runID]
			r.count++
			r.until = time.Now().Add(min(time.Duration(r.count)*time.Second, 30*time.Second))
			s.refusals[runID] = r
			s.mu.Unlock()
		}
		return s.h.cfg.Runs.ReturnRemoteInput(ctx, runID, operation)
	case err != nil:
		return err
	case reply.Pending:
		return nil
	}
	st, err := decode[remote.InputStatus](reply)
	if err != nil {
		return err
	}
	if st.Operation != operation {
		return fmt.Errorf("its relay answered for operation %q, not %q", st.Operation, operation)
	}
	s.mu.Lock()
	delete(s.refusals, runID)
	s.mu.Unlock()
	// The status brings the rest, along with the events.
	_, err = s.h.cfg.Runs.RecordRemoteInput(ctx, runID, st, false)
	return err
}
