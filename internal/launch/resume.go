package launch

import (
	"context"
	"errors"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

// ResumeOptions is what an ended run of a card can be continued with, from the
// state of the card and the run's own session now. Reading it starts nothing.
type ResumeOptions struct {
	Run runs.Run `json:"run"`
	// Live is the run that holds the card, if any. While one does, neither
	// continuation can be reserved.
	Live *runs.Run `json:"live,omitempty"`
	// Permission is the current mode offered for a remote continuation.
	Permission board.PermissionMode `json:"permission,omitempty"`
	// RemoteBlocked gives the reason the original target could not be checked.
	RemoteBlocked string `json:"remoteBlocked,omitempty"`
	// Native says the run's own session can be forked, and NativeReason, if
	// not, why: "no_fork" for a runtime that cannot, "no_session" for a
	// session that is gone or has drifted, "pending_context" for a handoff
	// that never delivered its context.
	Native       bool   `json:"native"`
	NativeReason string `json:"nativeReason,omitempty"`
}

// Resumable reports how the ended run of the card can be continued. A run that
// is not the card's is as unknown as one that does not exist. A run that has not
// ended offers nothing.
func (c *Controller) Resumable(ctx context.Context, cardID, runID string) (ResumeOptions, error) {
	source, err := c.runs.CardRun(ctx, cardID, runID)
	if err != nil {
		return ResumeOptions{}, err
	}
	out := ResumeOptions{Run: source}
	holder, err := c.runs.Latest(ctx, cardID)
	if err != nil && !errors.Is(err, runs.ErrNotFound) {
		return out, err
	}
	if err == nil && holder.Live() {
		out.Live = &holder
	}
	if source.Live() {
		out.NativeReason = "live"
		return out, nil
	}
	if source.Remote == nil {
		out.NativeReason, err = c.ProbeNative(ctx, source)
		out.Native = err == nil && out.NativeReason == ""
		return out, err
	}
	if out.Live != nil {
		return out, nil
	}
	host, where, err := c.continuationTarget(ctx, source)
	if err == nil {
		out.Permission = where.PermissionMode
		err = checkRemoteContinuation(ctx, host, where, source, source.Runtime, runs.StartNative)
	}
	var refusal *remote.Error
	switch {
	case err == nil:
		out.Native = true
	case errors.As(err, &refusal) && (refusal.Code == remote.CodeNoSession ||
		refusal.Code == remote.CodeNoFork || refusal.Code == remote.CodePendingContext):
		out.NativeReason = refusal.Code
	case errors.Is(err, board.ErrTargetNotFound), errors.Is(err, board.ErrMachineNotFound):
		out.RemoteBlocked = "target_not_found"
	case errors.Is(err, ErrRemoteChanged):
		out.RemoteBlocked = "remote_machine_changed"
	case errors.Is(err, ErrRemoteDirectory):
		out.RemoteBlocked = "remote_directory_unavailable"
	case errors.Is(err, ErrRemoteRelay):
		out.RemoteBlocked = "remote_relay_unsupported"
	case errors.Is(err, ErrRemoteNotAllowed):
		out.RemoteBlocked = "remote_authorization_required"
	default:
		out.RemoteBlocked = "remote_unreachable"
	}
	return out, nil
}
