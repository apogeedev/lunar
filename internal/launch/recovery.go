package launch

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/apogeedev/lunar/internal/runs"
)

var (
	ErrTranscriptUnsettled = errors.New("the interrupted transcript has not finished saving")
	ErrRecoveryFailed      = errors.New("the recovery attempt ended before it was ready")
)

// RecoverInterrupted continues the exact interruption with its saved settings.
// The two launch keys belong to one action, but each names a distinct run.
func (c *Controller) RecoverInterrupted(ctx context.Context, cardID, sourceID, key string) (runs.Run, error) {
	if key == "" {
		return runs.Run{}, runs.ErrInvalid
	}
	source, err := c.runs.CardRun(ctx, cardID, sourceID)
	if err != nil {
		return runs.Run{}, err
	}
	if source.Remote != nil {
		return runs.Run{}, runs.ErrNotInterrupted
	}
	unlock := c.lock(sourceID)
	defer unlock()
	nativeKey := recoveryKey(sourceID, key, runs.StartNative)
	fallbackKey := recoveryKey(sourceID, key, runs.StartHandoff)
	native := Continuation{CardID: cardID, SourceID: sourceID, Key: nativeKey, Mode: runs.StartNative, recoveryPeerKey: fallbackKey}
	fallback := Continuation{CardID: cardID, SourceID: sourceID, Key: fallbackKey, Mode: runs.StartHandoff, recoveryPeerKey: nativeKey,
		Runtime: source.Runtime, Model: source.Model, Effort: source.Effort}

	// Resolve a repeat before checking whether the source is still eligible.
	if made, err := c.recoveryRun(ctx, fallback); !errors.Is(err, runs.ErrNotFound) {
		return made, err
	}
	made, nativeErr := c.recoveryRun(ctx, native)
	if nativeErr != nil && !errors.Is(nativeErr, runs.ErrNotFound) && !errors.Is(nativeErr, ErrRecoveryFailed) {
		return made, nativeErr
	}
	if made.ID != "" && !made.ForkRefused {
		return made, nativeErr
	}

	// Refresh after taking the lock. Reservation checks again atomically with
	// End, readiness, and other requests.
	source, err = c.runs.CardRun(ctx, cardID, sourceID)
	if err != nil {
		return runs.Run{}, err
	}
	if !source.Interrupted {
		return runs.Run{}, runs.ErrNotInterrupted
	}
	if _, err := c.board.Card(ctx, cardID); err != nil {
		return runs.Run{}, err
	}
	if holder, err := c.runs.Latest(ctx, cardID); err != nil {
		return runs.Run{}, err
	} else if holder.Live() {
		return holder, runs.ErrCardBusy
	}
	if c.opts.Adapters[source.Runtime] == nil {
		return runs.Run{}, ErrUnsupported
	}
	// Tick also settles the transcript. Finish that work under the same lock
	// before checking the saved provider boundary or building a briefing.
	if err := c.step(ctx, sourceID, false); err != nil {
		return runs.Run{}, fmt.Errorf("%w: %w", ErrTranscriptUnsettled, err)
	}
	if made.ID == "" {
		made, err = c.Continue(ctx, native)
		switch {
		case err == nil:
			return made, nil
		case made.ForkRefused:
			// Spawn was refused before a process could start.
		case made.ID == "" && definitiveForkRefusal(err):
			// The source is definitively unavailable at the probe.
		default:
			return made, err
		}
	}
	return c.Continue(ctx, fallback)
}

func recoveryKey(source, key string, mode runs.StartMode) string {
	return fmt.Sprintf("recovery:%s:%s:%s", source, mode, key)
}

func (c *Controller) recoveryRun(ctx context.Context, req Continuation) (runs.Run, error) {
	run, err := c.runs.ByKey(ctx, req.CardID, req.Key)
	if err != nil {
		return run, err
	}
	if err := c.sameContinuation(ctx, run, req); err != nil {
		return run, err
	}
	if !run.Live() && !run.RecoveryReady {
		// Settle a child whose provider may have reported a definitive refusal
		// at exit. This child has already been fenced by reconciliation.
		if unreadyNativeRecovery(run) && !run.ForkRefused && run.EndReason == runs.Exited {
			if err := c.Step(ctx, run.ID); err != nil {
				return run, fmt.Errorf("%w: %w", ErrTranscriptUnsettled, err)
			}
			run, err = c.runs.Run(ctx, run.ID)
			if err != nil {
				return run, err
			}
		}
		return run, ErrRecoveryFailed
	}
	return run, nil
}

func unreadyNativeRecovery(run runs.Run) bool {
	return run.Recovery && !run.RecoveryReady && run.Lineage != nil && run.Lineage.Kind == runs.Native
}

// A joined error may include an independent failure, such as a failed export
// command or a changed folder. Only the adapter's definitive refusal qualifies.
func definitiveForkRefusal(err error) bool {
	for err != nil {
		if err == ErrNativeUnavailable {
			return true
		}
		// A successful export with no document also tells us that there
		// is no usable session. A command failure or partial read is uncertain.
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			parts := joined.Unwrap()
			return len(parts) == 2 && parts[0] == ErrNativeUnavailable && errors.Is(parts[1], io.EOF)
		}
		err = errors.Unwrap(err)
	}
	return false
}

func (c *Controller) recoveryCommand(ctx context.Context, adapter Adapter, source runs.Run, start Start) func(runs.Run) (runs.Command, error) {
	ctx = context.WithoutCancel(ctx)
	return func(run runs.Run) (runs.Command, error) {
		// Recheck at the spawn boundary. Keep a typed refusal from the adapter
		// separate from unrelated environment or folder setup errors.
		err := c.forkable(ctx, adapter, source)
		if err == nil {
			start.Run = run
			command, commandErr := adapter.Command(ctx, start)
			if commandErr == nil {
				return c.commandEnvironment(run, command)
			}
			err = commandErr
		}
		if definitiveForkRefusal(err) {
			return runs.Command{}, runs.ErrForkRefused
		}
		return runs.Command{}, err
	}
}
