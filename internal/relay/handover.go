package relay

import (
	"context"
	"errors"
	"time"

	"github.com/apogeedev/lunar/internal/relay/journal"
	"github.com/apogeedev/lunar/internal/remote"
)

type liveDrain struct {
	remote.LiveHandoverReservation
	owner *remote.Conn

	ctx    context.Context
	cancel context.CancelFunc
	ready  chan struct{} // closes once prepare can be answered
	done   chan struct{} // closes once admission is restored
	// prepared and err are set before ready closes and remain immutable.
	prepared bool
	err      error
}

// admitLiveWork fences supervisor writes outside command, including background
// passes. A pass retains admission through all its local and remote side effects.
func (s *Supervisor) admitLiveWork() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drain != nil || s.closing {
		return false
	}
	s.drainingWork++
	return true
}

func (s *Supervisor) leaveLiveWork() {
	s.mu.Lock()
	s.drainingWork--
	s.mu.Unlock()
}

func (s *Supervisor) withLiveAdmission(work func() (remote.Reply, error)) (remote.Reply, error) {
	if !s.admitLiveWork() {
		return remote.Reply{}, errHandingOver
	}
	defer s.leaveLiveWork()
	return work()
}

// A refused duplicate can race the accepted copy's first journal write, or
// a retry of a previously refused operation. Neither is a safe retry signal.
func guardStarting(reply remote.Reply, err error, starting bool) (remote.Reply, error) {
	var refused *remote.Error
	if starting && errors.As(err, &refused) && refused.Outcome == remote.NotApplied {
		return remote.Reply{Pending: true}, nil
	}
	return reply, err
}

func (s *Supervisor) unconfirmedBoardWrite() {
	s.mu.Lock()
	s.boardUnconfirmed = true
	s.mu.Unlock()
}

func (s *Supervisor) abortLiveDrainLocked(owner *remote.Conn) {
	if d := s.drain; d != nil && (owner == nil || owner == d.owner) {
		d.cancel()
	}
}

// liveHandover is the internal source-side handler. The caller must supply an
// installation verifier for the exact target and rollback artifacts and their
// format. The production dispatcher does not route to it until replacement and
// recovery can enforce the reservation across supervisors.
func (c *session) liveHandover(ctx context.Context, call remote.Call, verify func(context.Context, remote.LiveHandoverKey) error) (remote.Reply, error) {
	args, err := remote.ParseLiveHandover(call)
	if err != nil {
		return remote.Reply{}, err
	}
	switch args.Action {
	case remote.LiveHandoverPrepare:
		return c.prepareLive(ctx, args, verify)
	case remote.LiveHandoverStatus:
		return c.s.liveStatus(ctx, args.Key)
	case remote.LiveHandoverCancel:
		s := c.s
		s.mu.Lock()
		d := s.drain
		if d == nil {
			s.mu.Unlock()
			return remote.Reply{}, errStaleDrain
		}
		err := d.CheckMutation(args, d.owner == c.conn, time.Now())
		if err == nil {
			d.cancel()
		}
		s.mu.Unlock()
		if err != nil {
			return remote.Reply{}, err
		}
		select {
		case <-d.done:
			return s.liveStatus(ctx, args.Key)
		case <-ctx.Done():
			return remote.Reply{}, ctx.Err()
		}
	default:
		return remote.Reply{}, remote.Errorf(remote.CodeUnsupportedOp, remote.NotApplied, "live release is unavailable")
	}
}

var (
	errStaleDrain   = remote.Errorf(remote.CodeHandoverStale, remote.NotApplied, "no matching live handover")
	errExpiredDrain = remote.Errorf(remote.CodeHandoverExpired, remote.NotApplied, "live handover deadline expired")
	errAbortedDrain = remote.Errorf(remote.CodeCancelled, remote.NotApplied, "live handover was cancelled")
)

func (s *Supervisor) liveStatus(ctx context.Context, key remote.LiveHandoverKey) (remote.Reply, error) {
	s.mu.Lock()
	d, last := s.drain, s.lastDrain
	if d != nil && d.Key.Attempt == key.Attempt {
		s.mu.Unlock()
		if d.Key != key {
			return remote.Reply{}, remote.Errorf(remote.CodeHandoverIdentity, remote.NotApplied, "attempt binding changed")
		}
		select {
		case <-d.ready:
			return d.preparationReply()
		default:
			return remote.Reply{}, remote.Errorf(remote.CodeBusy, remote.NotApplied, "live handover is preparing")
		}
	}
	s.mu.Unlock()
	if last.Key.Attempt != key.Attempt {
		j, err := s.Journal()
		if err != nil {
			return remote.Reply{}, failure(remote.CodeStorage, remote.NotApplied, err)
		}
		last, err = j.Handover(ctx, key.Attempt)
		if errors.Is(err, journal.ErrNotFound) {
			return remote.Reply{}, errStaleDrain
		}
		if err != nil {
			return remote.Reply{}, failure(remote.CodeStorage, remote.NotApplied, err)
		}
	}
	if last.Key != key {
		return remote.Reply{}, remote.Errorf(remote.CodeHandoverIdentity, remote.NotApplied, "attempt binding changed")
	}
	return marshalReply(last)
}

func (d *liveDrain) result(phase remote.LiveHandoverPhase) remote.LiveHandoverResult {
	return remote.LiveHandoverResult{Key: d.Key, Deadline: d.Deadline, Phase: phase}
}

func (c *session) prepareLive(ctx context.Context, args remote.LiveHandoverArgs, verify func(context.Context, remote.LiveHandoverKey) error) (remote.Reply, error) {
	if err := args.CheckPreparationDeadline(time.Now()); err != nil {
		return remote.Reply{}, err
	}
	s := c.s
	key := args.Key
	var build string
	if s.opts.Build != nil {
		build = s.opts.Build()
	}
	source := remote.LiveHandoverSupervisor{Identity: s.opts.Layout.Identity, Instance: s.instance,
		Artifact: remote.RelayArtifact{Software: s.opts.Software, Build: build}}
	if err := key.CheckSource(source); err != nil {
		return remote.Reply{}, err
	}
	if err := remote.CheckLiveHandoverCompatibility(verify != nil, source.Artifact, key.Target, remote.LiveHandoverFormatV1, key.Format); err != nil {
		return remote.Reply{}, err
	}
	verification, stopVerification := context.WithDeadline(ctx, *args.Deadline)
	err := verify(verification, key)
	stopVerification()
	if deadlineErr := args.CheckPreparationDeadline(time.Now()); deadlineErr != nil {
		return remote.Reply{}, deadlineErr
	}
	if err != nil {
		return remote.Reply{}, err
	}
	if ctx.Err() != nil {
		return remote.Reply{}, ctx.Err()
	}
	s.mu.Lock()
	if d := s.drain; d != nil {
		err := d.CheckMutation(args, d.owner == c.conn, time.Now())
		s.mu.Unlock()
		if err != nil {
			return remote.Reply{}, err
		}
		return d.answer(ctx)
	}
	if _, attached := s.conns[c.conn]; !attached || s.closing || s.handingOver || s.pending > 0 || len(s.conns) != 1 {
		s.mu.Unlock()
		return remote.Reply{}, remote.Errorf(remote.CodeBusy, remote.NotApplied, "live handover needs one attached controller")
	}
	if s.drainStorageFailed {
		s.mu.Unlock()
		return remote.Reply{}, remote.Errorf(remote.CodeStorage, remote.NotApplied, "the previous prepared handover could not be closed")
	}
	if s.lastDrain.Key.Attempt == key.Attempt {
		s.mu.Unlock()
		return remote.Reply{}, errStaleDrain
	}
	work, cancel := context.WithDeadline(context.Background(), *args.Deadline)
	d := &liveDrain{
		LiveHandoverReservation: remote.LiveHandoverReservation{Key: key, Deadline: *args.Deadline},
		owner:                   c.conn, ctx: work, cancel: cancel, ready: make(chan struct{}), done: make(chan struct{}),
	}
	s.drain = d
	s.mu.Unlock()

	stop := context.AfterFunc(ctx, cancel)
	go s.drainLive(ctx, d, stop)
	return d.answer(ctx)
}

func (d *liveDrain) answer(ctx context.Context) (remote.Reply, error) {
	select {
	case <-ctx.Done():
		return remote.Reply{}, ctx.Err()
	case <-d.ready:
		return d.preparationReply()
	}
}

// preparationReply requires ready to be closed. Cancellation can invalidate
// a prepared reservation before its terminal phase is recorded.
func (d *liveDrain) preparationReply() (remote.Reply, error) {
	if d.err != nil {
		return remote.Reply{}, d.err
	}
	if d.ctx.Err() != nil {
		return remote.Reply{}, remote.Errorf(remote.CodeBusy, remote.NotApplied, "live handover is ending")
	}
	return marshalReply(d.result(remote.LiveHandoverPrepared))
}

// publishPrepared checks connection ownership again after the disk write.
// An attach that raced the checkpoint must not receive a prepared phase.
func (s *Supervisor) publishPrepared(request context.Context, d *liveDrain, stop func() bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !stop() || request.Err() != nil || d.ctx.Err() != nil || !time.Now().Before(d.Deadline) ||
		s.pending != 0 || len(s.conns) != 1 || s.closing {
		d.cancel()
		return false
	}
	select {
	case <-d.owner.Done():
		d.cancel()
		return false
	default:
	}
	d.prepared = true
	close(d.ready)
	return true
}

// drainLive owns the reservation until its checkpoint and any cancellation
// writes have finished. An attempt never cancels admitted work.
func (s *Supervisor) drainLive(request context.Context, d *liveDrain, stop func() bool) {
	defer d.cancel()
	defer stop()
	ctx := d.ctx
	j, err := s.Journal()
	reusedAttempt := false
	if err == nil {
		_, err = j.Handover(ctx, d.Key.Attempt)
		switch {
		case err == nil:
			reusedAttempt, err = true, errStaleDrain
		case errors.Is(err, journal.ErrNotFound):
			err = s.checkpointLive(ctx, j)
		default:
			err = failure(remote.CodeStorage, remote.NotApplied, err)
		}
	} else {
		err = failure(remote.CodeStorage, remote.NotApplied, err)
	}
	prepared := d.result(remote.LiveHandoverPrepared)
	if err == nil {
		err = j.PrepareHandover(ctx, prepared)
		if errors.Is(err, journal.ErrReused) {
			reusedAttempt, err = true, errStaleDrain
		} else if err != nil {
			err = failure(remote.CodeStorage, remote.NotApplied, err)
		}
	}
	saved := err == nil
	if saved && s.publishPrepared(request, d, stop) {
		<-ctx.Done()
	}

	phase := remote.LiveHandoverBlocked
	switch {
	case reusedAttempt:
	case !time.Now().Before(d.Deadline):
		phase, err = remote.LiveHandoverExpired, errExpiredDrain
	case ctx.Err() != nil || request.Err() != nil && !d.prepared:
		phase, err = remote.LiveHandoverCancelled, errAbortedDrain
	}
	terminal := d.result(phase)
	var recordErr error
	if j != nil && !reusedAttempt {
		cleanup, cancel := context.WithTimeout(context.Background(), handoverGrace)
		recordErr = j.EndPreparation(cleanup, terminal, saved)
		cancel()
		if recordErr != nil {
			s.opts.Logf("end live handover preparation: %v", recordErr)
			terminal.Phase = remote.LiveHandoverBlocked
			err = failure(remote.CodeStorage, remote.NotApplied, recordErr)
		}
	}

	s.mu.Lock()
	if !reusedAttempt {
		s.lastDrain = terminal
	}
	if saved && recordErr != nil {
		s.drainStorageFailed = true
	}
	s.drain = nil
	s.mu.Unlock()
	if !d.prepared {
		d.err = err
		close(d.ready)
	}
	if s.agents != nil {
		select {
		case s.agents.kick <- struct{}{}:
		default:
		}
	}
	if s.board != nil {
		s.board.syncNow()
	}
	close(d.done)
}

func (s *Supervisor) checkpointLive(ctx context.Context, j *journal.Journal) error {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		s.mu.Lock()
		quiet := s.serving == 0 && s.drainingWork == 0
		unconfirmed := s.boardUnconfirmed
		s.mu.Unlock()
		if unconfirmed {
			return remote.Errorf(remote.CodeBusy, remote.NotApplied, "a board write could not be confirmed")
		}
		if quiet {
			if s.signIns.busy() {
				return remote.Errorf(remote.CodeBusy, remote.NotApplied, "a sign-in is in progress")
			}
			if !s.setups.busy() && (s.agents == nil || !s.agents.working()) {
				break
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
	if health := j.Health(ctx); health.State != remote.StorageOK {
		return remote.Errorf(remote.CodeStorage, remote.NotApplied, "%s", health.Message)
	}
	pending, err := j.Pending(ctx)
	if err != nil {
		return failure(remote.CodeStorage, remote.NotApplied, err)
	}
	for _, call := range pending {
		if s.agents == nil || !recoverableRunCommand(call) {
			return remote.Errorf(remote.CodeBusy, remote.NotApplied, "operation %s cannot be checkpointed", call.Operation)
		}
	}
	if a := s.agents; a != nil {
		if err := a.checkpoint(ctx); err != nil {
			return failure(remote.CodeStorage, remote.NotApplied, err)
		}
	}
	return ctx.Err()
}

func recoverableRunCommand(call remote.Call) bool {
	if checkTarget(call) != nil {
		return false
	}
	switch call.Op {
	case remote.OpLaunch, remote.OpStop, remote.OpInput, remote.OpInputVoid, remote.OpTrust, remote.OpRespond, remote.OpInterrupt:
		// Startup settlement uses the durable run binding, send claims or
		// decision evidence. It never resends input or repeats a decision.
		return true
	}
	return false
}
