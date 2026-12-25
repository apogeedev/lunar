package remotehost

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/connmgr"
	"github.com/apogeedev/lunar/internal/remote/deploy"
	"github.com/apogeedev/lunar/internal/remote/openssh"
	"github.com/apogeedev/lunar/internal/runs"
)

const stopAttempt = 200 * time.Millisecond
const stopAttempts = 2

type stopDelivery struct {
	done chan struct{}
	run  runs.Run
	err  error
}

// End waits only for acknowledgement. The follower confirms exit and syncs
// the final events independently of the request.
func (h *Host) End(ctx context.Context, run runs.Run) (runs.Run, error) {
	if snap, _ := h.cfg.Conns.Snapshot(h.key(run.Remote.Machine)); snap.UpgradeBlocked() {
		return run, connmgr.ErrRelayUpdating
	}
	h.mu.Lock()
	if delivery := h.stopping[run.ID]; delivery != nil {
		h.mu.Unlock()
		select {
		case <-delivery.done:
			return delivery.run, delivery.err
		case <-ctx.Done():
			return run, ctx.Err()
		}
	}
	if h.stopping == nil {
		h.stopping = make(map[string]*stopDelivery)
	}
	delivery := &stopDelivery{done: make(chan struct{})}
	h.stopping[run.ID] = delivery
	h.mu.Unlock()

	delivery.run, delivery.err = h.end(ctx, run.ID)
	h.mu.Lock()
	delete(h.stopping, run.ID)
	close(delivery.done)
	h.mu.Unlock()
	return delivery.run, delivery.err
}

func (h *Host) end(ctx context.Context, id string) (runs.Run, error) {
	for {
		run, deliver, err := h.cfg.Runs.RequestRemoteStop(ctx, id, time.Now(), stopAttempts*stopAttempt)
		if err != nil || !run.Live() || run.Remote.Stop.Acknowledged {
			return run, err
		}
		if run.Remote.Stop.Offered {
			return run, &launch.OrphanOffer{RunID: run.ID}
		}
		if deliver {
			return h.deliverStop(ctx, run)
		}
		// Another process holds the reservation. Recheck the store for its
		// outcome, or take over if it quit before settling the reservation.
		until := time.UnixMilli(run.Remote.Stop.InitialUntil)
		select {
		case <-ctx.Done():
			return run, ctx.Err()
		case <-time.After(min(storeEvery, time.Until(until))):
		}
	}
}

func (h *Host) deliverStop(ctx context.Context, run runs.Run) (runs.Run, error) {
	var last error
	var lastLink time.Time
	for range stopAttempts {
		attempt, cancel := context.WithTimeout(ctx, stopAttempt)
		ack, gone, link, err := h.requestStop(attempt, run)
		last = err
		if link.After(lastLink) {
			lastLink = link
		}
		cancel()
		if gone {
			return h.cfg.Runs.ConfirmRemoteGone(context.WithoutCancel(ctx), run.ID)
		}
		if ack {
			return h.cfg.Runs.RecordRemoteStop(context.WithoutCancel(ctx), run.ID, true, false, lastLink)
		}
		if ctx.Err() != nil || !stopUnreachable(last) {
			updated, err := h.cfg.Runs.RecordRemoteStop(context.WithoutCancel(ctx), run.ID, false, false, lastLink)
			if err == nil {
				if !updated.Live() || updated.Remote.Stop.Acknowledged {
					return updated, nil
				}
				if updated.Remote.Stop.Offered {
					return updated, &launch.OrphanOffer{RunID: run.ID, Cause: last}
				}
			}
			return updated, errors.Join(last, err)
		}
	}
	run, err := h.cfg.Runs.RecordRemoteStop(context.WithoutCancel(ctx), run.ID, false, true, lastLink)
	if err != nil || !run.Live() || run.Remote.Stop.Acknowledged {
		return run, err
	}
	return run, &launch.OrphanOffer{RunID: run.ID, Cause: last}
}

func stopUnreachable(err error) bool {
	if errors.Is(err, remote.ErrMalformed) || errors.Is(err, remote.ErrWrongProfile) {
		return false
	}
	return errors.Is(err, launch.ErrRemoteUnavailable) || errors.Is(err, remote.ErrTransport) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, remote.ErrClosed)
}

func (h *Host) requestStop(ctx context.Context, run runs.Run) (ack, gone bool, connectedAt time.Time, err error) {
	if err := h.followMachine(ctx, run.Remote.Machine); err != nil {
		return false, false, time.Time{}, err
	}
	conn, lease, err := h.lease(ctx, run.Remote.Machine, run.Remote.Identity)
	if err != nil {
		switch {
		case errors.Is(err, deploy.ErrIdentity):
			err = launch.ErrRemoteChanged
		case errors.Is(err, launch.ErrRemoteChanged), errors.Is(err, connmgr.ErrNeedsAction), errors.Is(err, connmgr.ErrRelayUpdating),
			errors.Is(err, openssh.ErrAuthentication), errors.Is(err, openssh.ErrChangedHostKey),
			errors.Is(err, openssh.ErrUnknownHostKey), errors.Is(err, openssh.ErrUnsupportedPlatform),
			errors.Is(err, openssh.ErrSSHMissing), errors.Is(err, openssh.ErrRemote):
		default:
			var failure *deploy.Error
			if !errors.As(err, &failure) {
				err = fmt.Errorf("%w: %w", launch.ErrRemoteUnavailable, err)
			}
		}
		return false, false, time.Time{}, err
	}
	defer lease.Release()
	ack, gone, err = stopOn(ctx, conn, run)
	return ack, gone, lease.ConnectedAt(), err
}

func stopOn(ctx context.Context, conn *remote.Conn, run runs.Run) (ack, gone bool, err error) {
	r := run.Remote
	if conn.Peer().Identity != (remote.Identity{Installation: r.Installation, Machine: r.Machine}) {
		return false, false, launch.ErrRemoteChanged
	}
	ref := r.Ref(run.ID)
	call := remote.Call{Op: remote.OpStop, Operation: remote.BoundStopOperation(r.Operation), Run: &ref}
	reply, err := conn.Call(ctx, call)
	var refusal *remote.Error
	// A connection can already be serving this operation for another caller.
	// Wait within this attempt's budget for the bound operation's own result.
	for errors.As(err, &refusal) && refusal.Code == remote.CodeOperationPending && refusal.Outcome == remote.StillPending {
		select {
		case <-ctx.Done():
			return false, false, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
		reply, err = conn.Call(ctx, call)
	}
	switch {
	case errors.As(err, &refusal) && refusal.Code == remote.CodeNotFound && refusal.Outcome == remote.NotApplied:
		return true, true, nil
	case err != nil:
		return false, false, err
	case reply.Pending:
		return true, false, nil
	}
	st, err := decode[remote.RunStatus](reply)
	if err != nil {
		return false, false, err
	}
	if st.Run != ref || st.Operation != r.Operation || st.State != remote.RunEnded {
		return false, false, fmt.Errorf("stop acknowledgement does not match the launch: %w", runs.ErrConflict)
	}
	return true, !run.Live(), nil
}

func stopDue(list []runs.Run, identity string, now, connectedAt time.Time) bool {
	for _, run := range list {
		if identity != "" && run.Remote.Identity == identity && run.Remote.Stop.Due(now, connectedAt) {
			return true
		}
	}
	return false
}

// deferStops records a failed scheduled dial for each due stop on the machine.
func (s *session) deferStops(ctx context.Context, identity string) {
	work, err := s.h.work(ctx)
	if err != nil {
		s.note("", err)
		return
	}
	now := time.Now()
	for _, run := range work[s.machine] {
		if run.Remote.Identity == identity && run.Remote.Stop != nil {
			if _, _, err := s.h.cfg.Runs.ScheduleRemoteStop(ctx, run.ID, now, time.Time{}); err != nil {
				s.note(run.ID, err)
			}
		}
	}
}

func (s *session) retryStop(ctx context.Context, run runs.Run) runs.Run {
	attempt, cancel := context.WithTimeout(ctx, stopAttempt)
	defer cancel()
	ack, gone, err := stopOn(attempt, s.conn, run)
	var updated runs.Run
	switch {
	case gone:
		updated, err = s.h.cfg.Runs.ConfirmRemoteGone(ctx, run.ID)
	case ack:
		updated, err = s.h.cfg.Runs.RecordRemoteStop(ctx, run.ID, true, false, s.lease.ConnectedAt())
	}
	if err != nil {
		s.note(run.ID, err)
	}
	if err == nil && ack {
		return updated
	}
	return run
}
