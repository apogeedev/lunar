package launch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

var ErrContinuationTarget = errors.New("a continuation must use its original target")

type remoteContinuationHost interface {
	CheckContinuation(context.Context, board.RemoteLaunch, remote.ContinuationArgs) error
	CheckHandoffLaunch(context.Context, board.RemoteLaunch, string, string, string) (string, error)
	ContinuationCatalog(context.Context, board.RemoteLaunch) (remote.Readiness, error)
}

func (c *Controller) continuationTarget(ctx context.Context, source runs.Run) (remoteContinuationHost, board.RemoteLaunch, error) {
	host, ok := c.opts.Remote.(remoteContinuationHost)
	if !ok {
		return nil, board.RemoteLaunch{}, ErrRemoteRelay
	}
	original := source.Remote
	where, err := c.opts.Remote.Prepare(ctx, board.TargetID(original.Target))
	if err != nil {
		return nil, where, err
	}
	switch {
	case original.Identity == "" || original.Identity != where.Identity ||
		original.Installation != string(where.Installation) || original.Machine != string(where.Machine) ||
		original.Target != string(where.Target):
		return nil, where, ErrRemoteChanged
	case original.Cwd != where.Dir:
		return nil, where, ErrRemoteDirectory
	}
	return host, where, nil
}

func continuationArgs(source runs.Run, runtime string, mode runs.StartMode) remote.ContinuationArgs {
	return remote.ContinuationArgs{Cwd: source.Remote.Cwd, Runtime: runtime, Start: string(mode),
		Source: remote.ContinuationSource{Run: source.Remote.Ref(source.ID),
			Operation: source.Remote.Operation, Session: source.RuntimeSession}}
}

func checkRemoteContinuation(ctx context.Context, host remoteContinuationHost, where board.RemoteLaunch,
	source runs.Run, runtime string, mode runs.StartMode) error {
	if mode == runs.StartNative && source.EndReason == runs.Orphaned {
		return remote.Errorf(remote.CodeNoSession, remote.NotApplied, "the source was released without its final transcript")
	}
	return host.CheckContinuation(ctx, where, continuationArgs(source, runtime, mode))
}

// ContinuationCatalog reads model choices on the original target's verified relay.
func (c *Controller) ContinuationCatalog(ctx context.Context, cardID, sourceID string) (remote.Readiness, board.PermissionMode, error) {
	source, err := c.runs.CardRun(ctx, cardID, sourceID)
	if err != nil {
		return remote.Readiness{}, "", err
	}
	if source.Remote == nil || source.Live() {
		return remote.Readiness{}, "", runs.ErrInvalid
	}
	host, where, err := c.continuationTarget(ctx, source)
	if err != nil {
		return remote.Readiness{}, "", err
	}
	if err := host.CheckContinuation(ctx, where, continuationArgs(source, source.Runtime, runs.StartHandoff)); err != nil {
		return remote.Readiness{}, "", err
	}
	catalog, err := host.ContinuationCatalog(ctx, where)
	return catalog, where.PermissionMode, err
}

func (c *Controller) continueRemote(ctx context.Context, req Continuation, source runs.Run) (runs.Run, error) {
	host, where, err := c.continuationTarget(ctx, source)
	if err != nil {
		return runs.Run{}, err
	}
	if req.Permission != "" && req.Permission != where.PermissionMode {
		return runs.Run{}, ErrModeChanged
	}
	runtime, model, effort := req.Runtime, req.Model, req.Effort
	if req.Mode == runs.StartNative {
		runtime, model, effort = source.Runtime, source.Model, source.Effort
	}
	if err := checkRemoteContinuation(ctx, host, where, source, runtime, req.Mode); err != nil {
		return runs.Run{}, err
	}
	check := c.opts.Remote.CheckLaunch
	if req.Mode == runs.StartHandoff {
		check = host.CheckHandoffLaunch
	}
	dir, err := check(ctx, where, runtime, model, effort)
	if err != nil {
		return runs.Run{}, err
	}
	if dir != where.Dir {
		return runs.Run{}, ErrRemoteDirectory
	}
	card, err := c.board.Card(ctx, req.CardID)
	if err != nil {
		return runs.Run{}, err
	}
	id, err := runs.NewRunID()
	if err != nil {
		return runs.Run{}, err
	}
	standing := RemoteKickoff(card)
	system := standing
	opening := runs.Opening{Mode: req.Mode, SourceID: source.ID, SourceSession: source.RuntimeSession}
	kickoff := runs.Kickstart{RunID: id, Opening: &opening}
	if req.Mode == runs.StartHandoff {
		history, cutoff, err := c.handoffContext(ctx, req, source)
		if err != nil {
			return runs.Run{}, fmt.Errorf("handoff context: %w", err)
		}
		opening.ContextDigest = contextDigest(history)
		system += "\n\n" + history
		if cutoff >= 0 {
			kickoff.SourceSeq = &cutoff
		}
	}
	opening.System = system + "\n" + RunMark(id)
	args := continuationArgs(source, runtime, req.Mode)
	wire, err := json.Marshal(remote.LaunchArgs{Cwd: dir, Runtime: runtime, Model: model, Effort: effort,
		Mode: string(where.PermissionMode), Start: args.Start, Source: &args.Source, System: system, Standing: standing})
	if err != nil {
		return runs.Run{}, err
	}
	kickoff.Input.Wire = string(wire)
	release := func() {}
	if c.opts.GuardRemoteReservation != nil {
		release, err = c.opts.GuardRemoteReservation(ctx, where)
		if err != nil {
			return runs.Run{}, err
		}
	}
	spec := runs.Spec{CardID: card.ID, Runtime: runtime, Model: model, Effort: effort, Mode: string(where.PermissionMode)}
	target := source.Remote.RemoteTarget
	target.Trust, target.Label = where.BoardTrust, where.Label
	run, err := c.runs.ReserveRemote(ctx, spec, target, req.Key, &kickoff)
	release()
	if errors.Is(err, runs.ErrConflict) || errors.Is(err, runs.ErrCardBusy) {
		if first, findErr := c.runs.ByKey(ctx, req.CardID, req.Key); findErr == nil {
			return c.confirmContinuation(ctx, first, req)
		}
	}
	if err != nil {
		return run, err
	}
	return c.confirmContinuation(ctx, run, req)
}

func (c *Controller) confirmContinuation(ctx context.Context, run runs.Run, req Continuation) (runs.Run, error) {
	if err := c.sameContinuation(ctx, run, req); err != nil {
		return run, err
	}
	if run.Remote != nil {
		if c.opts.Remote == nil {
			return run, ErrRemoteRelay
		}
		return c.opts.Remote.Confirm(ctx, run.ID)
	}
	return run, nil
}
