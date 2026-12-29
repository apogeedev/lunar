package launch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

var (
	// ErrRemoteUnavailable means the machine could not be reached now. Nothing is
	// known to have changed there.
	ErrRemoteUnavailable = errors.New("the remote machine cannot be reached")
	// ErrRemoteDirectory means the machine has no usable directory where the
	// target says.
	ErrRemoteDirectory = errors.New("the remote directory is not available")
	// ErrRemoteChanged means the SSH destination leads to another machine or
	// account than the run's, or than a moment ago. That one cannot say anything
	// about the run, and nothing was asked of it.
	ErrRemoteChanged = errors.New("the SSH destination now leads to another machine")
	// ErrRemoteRelay means the relay that runs on the machine cannot give agents
	// the board, which RemoteKickoff counts on.
	ErrRemoteRelay = errors.New("the relay running on the remote machine cannot give agents access to the board")
	// ErrRemoteLaunch means the machine refused a launch, or its process never
	// started. The run's record says why.
	ErrRemoteLaunch = errors.New("the remote run did not start")
	// ErrRemoteNotAllowed is wrapped by every error that says the user does not,
	// or no longer, allow launches on a machine.
	ErrRemoteNotAllowed = errors.New("launches on the remote machine are not allowed")
)

// OrphanOffer means a stop is pending and its target did not acknowledge it.
type OrphanOffer struct {
	RunID string `json:"runId"`
	Cause error  `json:"-"`
}

func (e *OrphanOffer) Error() string { return "the remote stop is pending without acknowledgement" }
func (e *OrphanOffer) Unwrap() error { return errors.Join(ErrRemoteUnavailable, e.Cause) }

// ResolveOrphanOffer applies a decision to the original run, even if its card
// has since been taken by another run.
func (c *Controller) ResolveOrphanOffer(ctx context.Context, runID string, release bool) (runs.Run, error) {
	return c.runs.ResolveRemoteStop(ctx, runID, release, time.Now())
}

// RemoteHost is all a Controller needs of remote execution; package remotehost
// has it. Local adapters, tmux and the board stay out of it: a remote run is a
// reservation in the run store, which the host launches, follows and ends on its
// machine.
type RemoteHost interface {
	// Prepare gives what a launch in a directory starts with, if the user allows
	// launches there; otherwise the error wraps ErrRemoteNotAllowed. It contacts
	// nothing. The host asks again itself before it sends a launch.
	Prepare(ctx context.Context, id board.TargetID) (board.RemoteLaunch, error)
	// CheckLaunch checks the directory and runtime selection on the machine
	// named by where.Identity and returns the canonical remote directory.
	CheckLaunch(ctx context.Context, where board.RemoteLaunch, runtime, model, effort string) (string, error)
	// Confirm waits a short time for the machine's word on a reserved run and
	// returns the run. One that is still Reserved may be starting: its launch
	// goes on being reconciled, and it must not be launched as another run. One
	// that certainly did not start is ErrRemoteLaunch.
	Confirm(ctx context.Context, runID string) (runs.Run, error)
	// End durably requests a graceful stop on the run's original relay. It
	// returns after acknowledgement, so the run may still be live while its
	// final events sync. If the relay cannot be reached, End returns an
	// OrphanOffer and leaves cleanup pending. Repeating End is safe.
	End(ctx context.Context, run runs.Run) (runs.Run, error)
	// Act sends one decision of the user to a live run's machine, once, and
	// returns the run. What the machine refused, or what was certainly not sent, is
	// the error that a local run would give, or ErrRemoteUnavailable; one whose
	// outcome is not known is ErrUnconfirmed, and is found out later without being
	// sent again. A second answer to a request is refused as for a local run. After
	// remote.DecisionCancel it waits a short time for the end.
	Act(ctx context.Context, run runs.Run, d runs.Decision) (runs.Run, error)
}

// RemoteRequest asks for a run on a card in a remote directory.
type RemoteRequest struct {
	// Key makes retries of one launch return its run.
	Key      string         `json:"key"`
	CardID   string         `json:"cardId"`
	TargetID board.TargetID `json:"targetId"`
	Runtime  string         `json:"runtime"`
	Model    string         `json:"model"`
	Effort   string         `json:"effort"`
	Prompt   string         `json:"prompt"`
	// Mode, if set, is the permission mode the user was shown, as in Request.
	Mode board.PermissionMode `json:"mode"`
}

// LaunchRemote starts a run on a card in a remote directory. It fails before
// anything is reserved while the machine cannot confirm the directory. From then
// on the card is held, and what is sent to the machine is stored with the
// reservation, so that a launch whose answer was lost is only ever repeated as it
// was, and only to the machine and account that confirmed the directory. Like
// Launch, it returns the run along with an error when one was reserved.
func (c *Controller) LaunchRemote(ctx context.Context, req RemoteRequest) (runs.Run, error) {
	prompt, err := clean(req.Prompt)
	if err != nil {
		return runs.Run{}, err
	}
	if req.Key == "" || req.Runtime == "" {
		return runs.Run{}, fmt.Errorf("launch needs a request key and a runtime: %w", runs.ErrInvalid)
	}
	if c.opts.Remote == nil {
		return runs.Run{}, ErrUnsupported
	}
	again := func(run runs.Run) (runs.Run, error) {
		if err := c.sameRemoteLaunch(ctx, run, req, prompt); err != nil {
			return run, err
		}
		return c.opts.Remote.Confirm(ctx, run.ID)
	}
	if run, err := c.runs.ByKey(ctx, req.CardID, req.Key); err == nil {
		return again(run)
	} else if !errors.Is(err, runs.ErrNotFound) {
		return runs.Run{}, err
	}
	// Whoever holds the card is named before the machine is asked anything; the
	// reservation below stays the judge of a race.
	holder, err := c.runs.Latest(ctx, req.CardID)
	if err == nil && holder.Remote == nil && holder.Live() {
		// A local run whose process is gone does not hold it. What cannot be found
		// out of other runs does not matter here.
		_ = c.runs.Reconcile(ctx)
		holder, err = c.runs.Latest(ctx, req.CardID)
	}
	if err == nil && holder.Live() {
		// Unless the same request has reserved it since.
		if run, err := c.runs.ByKey(ctx, req.CardID, req.Key); err == nil {
			return again(run)
		}
		return holder, runs.ErrCardBusy
	}
	if err != nil && !errors.Is(err, runs.ErrNotFound) {
		return runs.Run{}, err
	}
	card, err := c.board.Card(ctx, req.CardID)
	if err != nil {
		return runs.Run{}, err
	}
	prepared, err := c.opts.Remote.Prepare(ctx, req.TargetID)
	if err != nil {
		return runs.Run{}, err
	}
	if req.Mode != "" && req.Mode != prepared.PermissionMode {
		return runs.Run{}, ErrModeChanged
	}
	dir, err := c.opts.Remote.CheckLaunch(ctx, prepared, req.Runtime, req.Model, req.Effort)
	if err != nil {
		return runs.Run{}, err
	}
	current, err := c.opts.Remote.Prepare(ctx, req.TargetID)
	if err != nil {
		return runs.Run{}, err
	}
	if prepared.Identity != current.Identity || prepared.Machine != current.Machine ||
		prepared.Installation != current.Installation || prepared.Dir != current.Dir ||
		prepared.BoardTrust != current.BoardTrust {
		return runs.Run{}, ErrRemoteChanged
	}
	if req.Mode != "" && req.Mode != current.PermissionMode {
		return runs.Run{}, ErrModeChanged
	}
	runID, err := runs.NewRunID()
	if err != nil {
		return runs.Run{}, err
	}
	spec := runs.Spec{CardID: card.ID, Runtime: req.Runtime, Model: req.Model, Effort: req.Effort, Mode: string(current.PermissionMode)}
	wire, err := json.Marshal(remote.LaunchArgs{Cwd: dir, Runtime: spec.Runtime, Model: spec.Model, Effort: spec.Effort,
		Mode: spec.Mode, System: RemoteKickoff(card), Prompt: prompt})
	if err != nil {
		return runs.Run{}, err
	}
	release := func() {}
	if c.opts.GuardRemoteReservation != nil {
		release, err = c.opts.GuardRemoteReservation(ctx, current)
		if err != nil {
			return runs.Run{}, err
		}
	}
	run, err := c.runs.ReserveRemote(ctx, spec, runs.RemoteTarget{Installation: string(prepared.Installation),
		Machine: string(prepared.Machine), Identity: prepared.Identity, Target: string(prepared.Target), Label: prepared.Label, Cwd: dir, Trust: prepared.BoardTrust},
		req.Key, &runs.Kickstart{RunID: runID, Input: runs.Input{Text: prompt, Wire: string(wire)}})
	release()
	if run.ID == "" && errors.Is(err, runs.ErrConflict) {
		if first, findErr := c.runs.ByKey(ctx, req.CardID, req.Key); findErr == nil {
			return again(first)
		}
	}
	if err != nil {
		return run, err
	}
	return again(run)
}

func (c *Controller) sameRemoteLaunch(ctx context.Context, run runs.Run, req RemoteRequest, prompt string) error {
	first, err := c.runs.Input(ctx, run.ID, runs.Kickoff)
	if err != nil {
		return err
	}
	if run.Remote == nil || run.Remote.Target != string(req.TargetID) || run.Runtime != req.Runtime ||
		run.Model != req.Model || run.Effort != req.Effort || first == nil || first.Text != prompt {
		return fmt.Errorf("request key reused with other selections: %w", runs.ErrConflict)
	}
	return nil
}

// remoteRun returns the run if it is remote, and nil if it is local.
func (c *Controller) remoteRun(ctx context.Context, runID string) (*runs.Run, error) {
	if c.opts.Remote == nil {
		return nil, nil
	}
	run, err := c.runs.Run(ctx, runID)
	if err != nil || run.Remote == nil {
		return nil, err
	}
	return &run, nil
}

// TrustOf returns the trust dialog a run is waiting at, or nil: PendingTrust for a
// local run, and for a remote one what its relay reports while it is in sight.
func (c *Controller) TrustOf(run runs.Run) *TrustRequest {
	if run.Remote == nil {
		return c.PendingTrust(run.ID)
	}
	p := run.Remote.Prompts.Trust
	if !run.Live() || run.Disconnected || p.ID == "" {
		return nil
	}
	return &TrustRequest{ID: p.ID, Runtime: run.Runtime, Dir: p.Dir}
}

// act sends a decision on a remote run. The relay judges it against its pane: what
// was checked here only spares it what is stale already.
func (c *Controller) act(ctx context.Context, run runs.Run, op, request string, args any) (runs.Run, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return run, err
	}
	return c.opts.Remote.Act(context.WithoutCancel(ctx), run, runs.Decision{Op: op, Request: request, Args: raw})
}

// decidable checks that a remote run is in sight and can take a decision.
func decidable(run *runs.Run) error {
	switch {
	case !run.Live() || run.State == runs.Reserved:
		return ErrStale
	case run.Disconnected:
		return ErrRemoteUnavailable
	}
	return nil
}

func (c *Controller) trustRemote(ctx context.Context, run *runs.Run, requestID, decision string, err error) (runs.Run, error) {
	if err != nil {
		return runs.Run{}, err
	}
	if err := decidable(run); err != nil {
		return *run, err
	}
	shown := c.TrustOf(*run)
	if shown == nil || shown.ID != requestID || decision == remote.DecisionCancel && run.State == runs.Ready {
		return *run, ErrStale
	}
	return c.act(ctx, *run, remote.OpTrust, requestID, remote.TrustArgs{Request: requestID, Decision: decision})
}

func (c *Controller) respondRemote(ctx context.Context, run *runs.Run, requestID string, a Answer, err error) error {
	if err != nil {
		return err
	}
	if err := decidable(run); err != nil {
		return err
	}
	if requestID == "" {
		return ErrStale
	}
	if _, err := c.responseRequest(ctx, *run, requestID); err != nil {
		return err
	}
	answer, err := json.Marshal(a)
	if err != nil {
		return err
	}
	_, err = c.act(ctx, *run, remote.OpRespond, requestID, remote.RespondArgs{Request: requestID, Answer: answer})
	return err
}

// interruptRemote interrupts the turn that is stored here, which is the one the
// user can have seen.
func (c *Controller) interruptRemote(ctx context.Context, run *runs.Run, requestID string, unlessQueued bool, err error) error {
	if err != nil {
		return err
	}
	if err := decidable(run); err != nil {
		return err
	}
	if _, err := c.current(ctx, run.ID, requestID); err != nil {
		return err
	}
	turn, err := c.runs.RemoteTurn(ctx, run.ID)
	if err != nil {
		return err
	}
	_, err = c.act(ctx, *run, remote.OpInterrupt, requestID,
		remote.InterruptArgs{Request: requestID, Turn: turn, UnlessQueued: unlessQueued})
	return err
}
