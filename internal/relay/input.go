package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/relay/journal"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

// A follow-up's operation ID is also its input ID in the run store, which claims
// it before it is written. Every refusal is recorded as Failed, never NotApplied:
// the journal would begin that again for a copy of the call that arrives late,
// when the controller may have sent the message anew, or the user changed it.

// errVoided is the outcome of an operation that was voided before it arrived.
var errVoided = remote.Errorf(remote.CodeCancelled, remote.Failed, "the message never arrived and was withdrawn")

// input serves run.input.
func (a *agents) input(ctx context.Context, call remote.Call) (remote.Reply, error) {
	if err := checkTarget(call); err != nil {
		return a.invalid(ctx, call, err)
	}
	var args remote.InputArgs
	if err := json.Unmarshal(call.Args, &args); err != nil {
		return a.invalid(ctx, call, fmt.Errorf("message: %w", err))
	}
	return a.perform(ctx, call, func(ctx context.Context) error {
		return a.control.SendNow(ctx, call.Run.Run, call.Operation, args.Text)
	})
}

// voidInput serves run.input.void. Whichever of the message and this begins the
// operation first decides, so the other never takes effect.
func (a *agents) voidInput(ctx context.Context, call remote.Call) (remote.Reply, error) {
	if err := checkTarget(call); err != nil {
		return a.invalid(ctx, call, err)
	}
	j, err := a.journal()
	if err != nil {
		return a.earlier(ctx, call, err)
	}
	reply, err := j.Operation(ctx, call.Operation)
	if errors.Is(err, journal.ErrNotFound) {
		reply, err = a.perform(ctx, call, func(context.Context) error { return nil })
		var own *remote.Error
		if errors.As(err, &own) && own.Code == remote.CodeOperationReused {
			reply, err = j.Operation(ctx, call.Operation) // it has just arrived
		}
	}
	if errors.Is(err, journal.ErrStorage) {
		return remote.Reply{}, failure(remote.CodeStorage, remote.Unknown, err)
	}
	return reply, err
}

// sent tells what became of a message from the run store. One in doubt is settled
// too: it is never written again, and the run's status has what is learned later.
func (a *agents) sent(ctx context.Context, call remote.Call, cause error) (*remote.InputStatus, *remote.Error, bool, error) {
	in, err := a.control.SentNow(ctx, call.Run.Run, call.Operation)
	if errors.Is(err, runs.ErrNotFound) {
		var why *remote.Error
		switch {
		case cause == nil:
			why = failure(remote.CodeNotReady, remote.Failed, errors.New("the relay stopped before the message was written"))
		case errors.Is(cause, launch.ErrUnsupportedInput):
			return &remote.InputStatus{Operation: call.Operation, State: string(runs.Failed), Error: launch.UnsupportedCode(cause)}, nil, true, nil
		case errors.Is(cause, runs.ErrNotFound):
			why = failure(remote.CodeNotFound, remote.Failed, errors.New("this relay has no such run"))
		case errors.Is(cause, runs.ErrInvalid):
			why = failure(remote.CodeInvalidArgs, remote.Failed, cause)
		case errors.Is(cause, launch.ErrUnsupported):
			why = failure(remote.CodeUnsupportedRuntime, remote.Failed, cause)
		default:
			why = failure(remote.CodeNotReady, remote.Failed, cause)
		}
		return nil, why, true, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	if in.State == runs.Cancelled {
		return nil, failure(remote.CodeNotReady, remote.Failed, launch.ErrNotReady), true, nil
	}
	got := inputStatus(in)
	return &got, nil, true, nil
}

func inputStatus(in runs.Input) remote.InputStatus {
	st := remote.InputStatus{Operation: in.ID, State: string(in.State), Error: in.Error}
	if in.AckSeq != nil {
		st.Ack = sourceKey(*in.AckSeq)
	}
	return st
}
