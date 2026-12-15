package launch

import (
	"context"
	"errors"

	"github.com/apogeedev/lunar/internal/runs"
)

// ResumeOptions is what an ended run of a card can be continued with, from the
// state of the card and the run's own session now. Reading it starts nothing.
type ResumeOptions struct {
	Run runs.Run `json:"run"`
	// Live is the run that holds the card, if any. While one does, neither
	// continuation can be reserved.
	Live *runs.Run `json:"live,omitempty"`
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
	adapter := c.opts.Adapters[source.Runtime]
	if _, ok := adapter.(Forker); !ok {
		out.NativeReason = "no_fork"
		return out, nil
	}
	switch err := c.forkable(ctx, adapter, source); {
	case err == nil:
		out.Native = true
	case errors.Is(err, ErrNativeUnavailable):
		out.NativeReason = "no_session"
		if opening, oerr := c.runs.Opening(ctx, source.ID); oerr == nil && opening != nil && opening.ContextPending {
			out.NativeReason = "pending_context"
		}
	default:
		return out, err
	}
	return out, nil
}
