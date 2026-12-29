package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

// isDecision reports whether op is a decision of the user on a live run. Such a
// command is never performed twice, not even to find out what became of it.
func isDecision(op string) bool {
	return op == remote.OpTrust || op == remote.OpRespond || op == remote.OpInterrupt
}

// errInterrupted is the cause of a decision whose outcome this process did not see.
var errInterrupted = errors.New("the relay stopped while it was carrying this out")

// uncertain is a failure that may have come after something was written.
type uncertain struct{ error }

func (u uncertain) Unwrap() error { return u.error }

// decide serves run.trust, run.respond and run.interrupt. The controller of the
// runs does it as for a local one: it reads the pane again under the run's lock,
// and writes only to the frame it read.
func (a *agents) decide(ctx context.Context, call remote.Call) (remote.Reply, error) {
	if err := checkTarget(call); err != nil {
		return a.invalid(ctx, call, err)
	}
	if ctx.Err() != nil {
		// The connection it came on is gone, and with it whoever decided.
		return a.refuse(context.WithoutCancel(ctx), call, remote.CodeCancelled, ctx.Err())
	}
	id := call.Run.Run
	var do func(ctx context.Context) error
	var err error
	switch call.Op {
	case remote.OpTrust:
		var args remote.TrustArgs
		err = json.Unmarshal(call.Args, &args)
		switch {
		case err != nil:
		case args.Request == "":
			err = errors.New("no dialog is named")
		case args.Decision == remote.DecisionTrust:
			do = func(ctx context.Context) error { return a.control.Trust(ctx, id, args.Request) }
		case args.Decision == remote.DecisionCancel:
			do = func(ctx context.Context) error {
				_, err := a.control.CancelLaunch(ctx, id, args.Request)
				return err
			}
		default:
			err = errors.New("the decision must be trust or cancel")
		}
	case remote.OpRespond:
		var args remote.RespondArgs
		var answer launch.Answer
		if err = json.Unmarshal(call.Args, &args); err == nil {
			err = json.Unmarshal(args.Answer, &answer)
		}
		if err == nil && args.Request == "" {
			err = errors.New("no request is named")
		}
		do = func(ctx context.Context) error { return a.respond(ctx, id, args.Request, answer) }
	case remote.OpInterrupt:
		var args remote.InterruptArgs
		if len(call.Args) > 0 {
			err = json.Unmarshal(call.Args, &args)
		}
		do = func(ctx context.Context) error {
			return a.control.InterruptTurn(ctx, id, args.Request, turnOf(args.Turn), args.UnlessQueued)
		}
	}
	if err != nil {
		return a.invalid(ctx, call, fmt.Errorf("arguments: %w", err))
	}
	return a.perform(ctx, call, do)
}

// turnOf is the turn, as runs.Manager.Turn has it, that the source key of a
// status event names, or one that no run is ever in.
func turnOf(key string) int64 {
	if key == "" {
		return 0
	}
	seq, err := strconv.ParseInt(strings.TrimPrefix(key, "e"), 10, 64)
	if err != nil || seq <= 0 || sourceKey(seq) != key {
		return -1
	}
	return seq
}

// respond answers a request, and tells from what the run store has of the answer
// whether a failure was before anything was written.
func (a *agents) respond(ctx context.Context, runID, request string, answer launch.Answer) error {
	err := a.control.Respond(ctx, runID, request, answer)
	if err == nil || errors.Is(err, runs.ErrNotFound) {
		return err
	}
	if state, _, readErr := a.runs.Answer(ctx, runID, request); readErr != nil || state != "" && state != runs.Failed {
		return uncertain{err}
	}
	return err
}

// decided tells the outcome of a decision that failed for cause, if any.
func (a *agents) decided(ctx context.Context, call remote.Call, cause error) (run runs.Run, refused *remote.Error, settled bool, err error) {
	run, err = a.runs.Run(ctx, call.Run.Run)
	if errors.Is(err, runs.ErrNotFound) {
		return run, failure(remote.CodeNotFound, remote.NotApplied, errors.New("this relay has no such run")), true, nil
	}
	if err != nil {
		return run, nil, false, err
	}
	if cause != nil {
		return run, decisionFailure(cause), true, nil
	}
	return run, nil, true, nil
}

func decisionFailure(err error) *remote.Error {
	var maybe uncertain
	notSent := errors.Is(err, runs.ErrNotSent)
	code := ""
	switch {
	case errors.As(err, &maybe), errors.Is(err, launch.ErrUnconfirmed) && !notSent:
	case errors.Is(err, runs.ErrInvalid):
		code = remote.CodeInvalidArgs
	case errors.Is(err, launch.ErrStale):
		code = remote.CodeStale
	case errors.Is(err, launch.ErrQueued):
		code = remote.CodeQueued
	case notSent:
		code = remote.CodeNotSent
	}
	if code == "" {
		return failure(remote.CodeUnconfirmed, remote.Failed, err)
	}
	return failure(code, remote.NotApplied, err)
}

// prompts are what a live run waits for the user with, as last observed.
func (a *agents) prompts(ctx context.Context, runID string) (p remote.Prompts, err error) {
	v, err := a.control.View(ctx, runID)
	if err != nil {
		return p, err
	}
	if v.Trust != nil {
		p.Trust = remote.TrustPrompt{ID: v.Trust.ID, Dir: v.Trust.Dir}
	}
	state := v.Awaiting
	if v.Request != nil {
		state, p.Request = v.Request, v.Request.ID
	}
	if state != nil && state.Answer != "" {
		p.Answered, p.Answer = state.ID, string(state.Answer)
	}
	var questions []remote.AsyncQuestion
	for _, q := range v.Questions {
		questions = append(questions, remote.AsyncQuestion{ID: q.ID, Answer: string(q.Answer), Error: q.Error})
	}
	if len(questions) > 0 {
		raw, err := json.Marshal(questions)
		if err != nil {
			return p, err
		}
		p.Questions = string(raw)
	}
	p.Blocked, p.Slow = clip(v.Blocked), v.Slow
	return p, nil
}
