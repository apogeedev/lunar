package launch

import (
	"context"
	"errors"
	"fmt"

	"github.com/apogeedev/lunar/internal/runs"
)

// ErrNotReady means that a run was not waiting for a message, so none was written.
var ErrNotReady = errors.New("the agent is not waiting for a message")

func (c *Controller) setComposer(runID string, shown bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if shown {
		c.composer[runID] = true
	} else {
		delete(c.composer, runID)
	}
}

// Accepts reports whether SendNow would write a message to run, as far as its
// latest observation tells. An earlier message that failed or is in doubt does not
// count against it: whoever sends another has dealt with that one.
func (c *Controller) Accepts(ctx context.Context, run runs.Run) (bool, error) {
	c.mu.Lock()
	shown := c.composer[run.ID]
	c.mu.Unlock()
	if !shown || run.State != runs.Ready {
		return false, nil
	}
	for _, slot := range []runs.Slot{runs.Kickoff, runs.Queue} {
		in, err := c.runs.Input(ctx, run.ID, slot)
		if err != nil {
			return false, err
		}
		if in != nil && (in.State == runs.Queued || in.State == runs.Sending) {
			return false, nil
		}
	}
	return c.idle(ctx, run)
}

// SendNow writes a follow-up to a run that waits for one, and never queues it: if
// the run is busy, or shows anything but its composer, nothing is written and the
// error is ErrNotReady. It is for a queue that is kept elsewhere, as Lunar keeps
// that of a remote run. id names the message, and is used once: repeating it
// writes nothing. SentNow tells what became of it, also after an error.
func (c *Controller) SendNow(ctx context.Context, runID, id, text string) error {
	text, err := clean(text)
	if err != nil {
		return err
	}
	if id == "" {
		return runs.ErrInvalid
	}
	defer c.lock(runID)()
	if known, err := c.runs.WasQueued(ctx, runID, id); err != nil || known {
		return err
	}
	run, err := c.runs.Run(ctx, runID)
	if err != nil {
		return err
	}
	adapter := c.opts.Adapters[run.Runtime]
	if adapter == nil {
		return ErrUnsupported
	}
	if err := check(adapter, trimEnd(adapter, text)); err != nil {
		return err
	}
	if err := c.refresh(ctx, runID); err != nil {
		return err
	}
	if run, err = c.runs.Run(ctx, runID); err != nil {
		return err
	}
	if ok, err := c.Accepts(ctx, run); err != nil || !ok {
		return errors.Join(err, ErrNotReady)
	}
	for _, slot := range []runs.Slot{runs.Kickoff, runs.Queue} {
		in, err := c.runs.Input(ctx, runID, slot)
		if err != nil {
			return err
		}
		if in != nil && (in.State == runs.Failed || in.State == runs.Unknown) {
			if _, err := c.runs.CancelInput(ctx, runID, in.ID, id); err != nil {
				return err
			}
		}
	}
	if err := c.runs.PutQueued(ctx, runID, id, "", text); err != nil {
		return err
	}
	// It reads the screen again and claims the message before it writes.
	sent := c.step(ctx, runID, true)
	in, err := c.sentNow(ctx, runID, id)
	if err == nil && in.State == runs.Cancelled {
		err = ErrNotReady
	}
	return errors.Join(sent, err)
}

// SentNow returns what became of a message given to SendNow, or runs.ErrNotFound
// for one that was never accepted. One that was accepted but not written, as when
// the process stopped in between, is withdrawn, and Cancelled.
func (c *Controller) SentNow(ctx context.Context, runID, id string) (runs.Input, error) {
	defer c.lock(runID)()
	return c.sentNow(ctx, runID, id)
}

func (c *Controller) sentNow(ctx context.Context, runID, id string) (runs.Input, error) {
	known, err := c.runs.WasQueued(ctx, runID, id)
	if err != nil {
		return runs.Input{}, err
	}
	if !known {
		return runs.Input{}, fmt.Errorf("message %s: %w", id, runs.ErrNotFound)
	}
	in, err := c.runs.Input(ctx, runID, runs.Queue)
	if err != nil {
		return runs.Input{}, err
	}
	if in == nil || in.ID != id {
		// Another took its place, which only one that was dealt with leaves.
		return runs.Input{ID: id, State: runs.Unknown}, nil
	}
	if in.State != runs.Queued {
		return *in, nil
	}
	withdrawn, err := c.runs.CancelInput(ctx, runID, id, id)
	if errors.Is(err, runs.ErrConflict) {
		// The run has ended, so nothing writes it any more.
		return runs.Input{ID: id, State: runs.Cancelled}, nil
	}
	return withdrawn, err
}
