package relay

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/apogeedev/lunar/internal/relay/journal"
	"github.com/apogeedev/lunar/internal/remote"
)

type liveDrain struct {
	remote.LiveHandoverReservation
	owner     *remote.Conn
	state     string
	rootGuard *os.File // held from release until the replacement takes ownership

	ctx    context.Context
	cancel context.CancelFunc
	ready  chan struct{} // closes once prepare can be answered
	done   chan struct{} // closes once the drain goroutine has finished
	// prepared and err are set before ready closes and remain immutable.
	prepared bool
	err      error
}

// admitLiveWork fences supervisor writes outside command, including background
// passes. A pass retains admission through all its local and remote side effects.
func (s *Supervisor) admitLiveWork() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drain != nil || s.closing || s.recovering {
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
// format. Only explicitly configured supervisors route the operation.
func (c *session) liveHandover(ctx context.Context, call remote.Call, verify func(context.Context, remote.LiveHandoverKey) error) (remote.Reply, error) {
	args, err := remote.ParseLiveHandover(call)
	if err != nil {
		return remote.Reply{}, err
	}
	switch args.Action {
	case remote.LiveHandoverPrepare:
		return c.prepareLive(ctx, args, verify)
	case remote.LiveHandoverConfirm:
		return c.s.acknowledgeRecovery(ctx, args.Key)
	case remote.LiveHandoverStatus:
		return c.s.liveStatus(ctx, args.Key)
	case remote.LiveHandoverRelease:
		return c.releaseLive(ctx, args, verify)
	case remote.LiveHandoverCancel:
		s := c.s
		s.mu.Lock()
		d := s.drain
		if d == nil || s.released != nil {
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
		return remote.Reply{}, remote.Errorf(remote.CodeUnsupportedOp, remote.NotApplied, "unknown live handover action")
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
	if s.released == nil && d != nil && d.Key.Attempt == key.Attempt {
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
	return remote.LiveHandoverResult{Key: d.Key, Deadline: d.Deadline, Phase: phase, State: d.state}
}

func (c *session) prepareLive(ctx context.Context, args remote.LiveHandoverArgs, verify func(context.Context, remote.LiveHandoverKey) error) (remote.Reply, error) {
	if err := args.CheckPreparationDeadline(time.Now()); err != nil {
		return remote.Reply{}, err
	}
	s := c.s
	key := args.Key
	source := remote.LiveHandoverSupervisor{Identity: s.opts.Layout.Identity, Instance: s.instance, Artifact: artifactOf(s.opts)}
	if err := key.CheckSource(source); err != nil {
		return remote.Reply{}, err
	}
	if err := remote.CheckLiveHandoverCompatibility(verify != nil, source.Artifact, key.Target, remote.LiveHandoverFormatV1, key.Format); err != nil {
		return remote.Reply{}, err
	}
	verification, stopVerification := context.WithDeadline(ctx, *args.Deadline)
	defer stopVerification()

	err := verify(verification, key)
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
	if s.released != nil {
		s.mu.Unlock()
		return remote.Reply{}, errStaleDrain
	}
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
	if s.recoveryPending {
		s.mu.Unlock()
		return remote.Reply{}, errHandingOver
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
	go s.drainLive(ctx, d, stop, args.RetryFailed)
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
func (s *Supervisor) drainLive(request context.Context, d *liveDrain, stop func() bool, retryFailed bool) {
	defer d.cancel()
	defer stop()
	ctx := d.ctx
	j, err := s.Journal()
	reusedAttempt := false
	prepareUncertain := false
	saved := false
	if err == nil {
		_, err = j.Handover(ctx, d.Key.Attempt)
		switch {
		case err == nil:
			reusedAttempt, err = true, errStaleDrain
		case errors.Is(err, journal.ErrNotFound):
			err = nil
			if !retryFailed {
				var rolledBack bool
				rolledBack, err = j.RolledBack(ctx, d.Key)
				if err != nil {
					err = failure(remote.CodeStorage, remote.NotApplied, err)
				} else if rolledBack {
					reusedAttempt = true
					err = remote.Errorf(remote.CodeHandoverRetry, remote.NotApplied, "this build pair was rolled back; an explicit retry is required")
				}
			}
			if err == nil {
				err = s.checkpointLive(ctx, j)
			}
		default:
			err = failure(remote.CodeStorage, remote.NotApplied, err)
		}
	} else {
		err = failure(remote.CodeStorage, remote.NotApplied, err)
	}
	if err == nil {
		d.state, err = liveState(ctx, s.opts.Layout, s.agents != nil)
	}
	if err == nil {
		err = markLiveRecovery(s.opts.Layout)
	}
	if err == nil {
		prepared := d.result(remote.LiveHandoverPrepared)
		err = j.PrepareHandover(ctx, prepared)
		switch {
		case err == nil:
			saved = true
		case errors.Is(err, journal.ErrReused):
			reusedAttempt, err = true, errStaleDrain
		default:
			// A failed commit can still have persisted the reservation.
			// Check independently of the request before reopening admission.
			read, cancel := context.WithTimeout(context.Background(), handoverGrace)
			actual, readErr := j.Handover(read, d.Key.Attempt)
			cancel()
			saved = readErr == nil && actual.Key == d.Key && actual.Phase == remote.LiveHandoverPrepared
			prepareUncertain = !saved && !errors.Is(readErr, journal.ErrNotFound)
			err = failure(remote.CodeStorage, remote.NotApplied, err)
		}
	}

	if err == nil && saved && s.publishPrepared(request, d, stop) {
		<-ctx.Done()
	}

	s.mu.Lock()
	released := s.released == d
	s.mu.Unlock()
	if released {
		close(d.done)
		return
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
	if prepareUncertain || saved && recordErr != nil {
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

// LiveHandoverOptions wires the explicit source path. Verify must attest the
// installed artifacts and state format. StartTarget launches the verified
// artifact with an inherited copy of lock at a known descriptor, and returns
// only after it reports readiness from RecoverLive. The caller owns lock.
type LiveHandoverOptions struct {
	// Verify checks both installed binaries, architecture, protocol and format.
	Verify         func(context.Context, remote.LiveHandoverKey) error
	VerifyRecovery func(context.Context, remote.RelayArtifact, remote.LiveHandoverFormat) error
	StartTarget    func(context.Context, remote.LiveHandoverKey, *os.File) error
}

// ErrRecoveryRequired means a plain startup would bypass an unresolved attempt.
var ErrRecoveryRequired = errors.New("relay has an unresolved live handover")

func (c *session) releaseLive(ctx context.Context, args remote.LiveHandoverArgs, verify func(context.Context, remote.LiveHandoverKey) error) (remote.Reply, error) {
	s := c.s
	if verify == nil || s.opts.LiveHandover == nil || s.opts.LiveHandover.StartTarget == nil {
		return remote.Reply{}, remote.Errorf(remote.CodeUnsupportedOp, remote.NotApplied, "live release is unavailable")
	}
	s.mu.Lock()
	d := s.drain
	if d == nil || s.released != nil {
		s.mu.Unlock()
		return remote.Reply{}, errStaleDrain
	}
	if err := d.CheckMutation(args, d.owner == c.conn, time.Now()); err != nil {
		s.mu.Unlock()
		return remote.Reply{}, err
	}
	if !d.prepared || d.ctx.Err() != nil {
		s.mu.Unlock()
		return remote.Reply{}, errHandingOver
	}
	s.mu.Unlock()

	check, cancel := context.WithDeadline(ctx, d.Deadline)
	defer cancel()
	if err := verify(check, d.Key); err != nil {
		return remote.Reply{}, err
	}
	j, err := s.Journal()
	if err != nil {
		return remote.Reply{}, failure(remote.CodeStorage, remote.NotApplied, err)
	}
	guard, err := s.opts.Layout.lockRoot(false)
	if err != nil {
		return remote.Reply{}, failure(remote.CodeBusy, remote.NotApplied, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		if d.rootGuard != guard {
			guard.Close()
		}
	}()
	if err := d.CheckMutation(args, d.owner == c.conn, time.Now()); err != nil {
		return remote.Reply{}, err
	}
	if s.drain != d || d.ctx.Err() != nil || c.conn.Err() != nil || s.pending != 0 || len(s.conns) != 1 || s.closing || check.Err() != nil {
		return remote.Reply{}, errHandingOver
	}
	prepared := d.result(remote.LiveHandoverPrepared)
	released := d.result(remote.LiveHandoverReleased)
	err = j.ChangeHandover(check, prepared, released)
	if err != nil {
		// If the commit is ambiguous, only a confirmed prepared row permits
		// the source to resume. The target itself requires a released row.
		read, cancel := context.WithTimeout(context.Background(), handoverGrace)
		actual, readErr := j.Handover(read, d.Key.Attempt)
		cancel()
		if readErr == nil && actual.Key == d.Key && actual.Phase == remote.LiveHandoverPrepared {
			return remote.Reply{}, failure(remote.CodeStorage, remote.NotApplied, err)
		}
	}
	d.rootGuard = guard
	s.released = d
	d.cancel()
	s.unlinkOwn()
	// Give the owner time to receive the release receipt and detach.
	time.AfterFunc(handoverGrace, s.wakeHandover)
	if err != nil {
		return remote.Reply{}, failure(remote.CodeStorage, remote.Unknown, err)
	}
	return marshalReply(released)
}

// RecoverLive starts the target under the namespace flock inherited from its
// source. It consumes lock even on failure. Callers report readiness only after
// this returns a supervisor. Ordinary Start cannot recover a released attempt.
func RecoverLive(ctx context.Context, opts Options, key remote.LiveHandoverKey, lock *os.File) (*Supervisor, error) {
	if lock == nil {
		return nil, errors.New("live replacement requires the inherited relay lock")
	}
	return recoverLive(ctx, opts, key, lock)
}

func recoverLive(ctx context.Context, opts Options, key remote.LiveHandoverKey, lock *os.File) (*Supervisor, error) {
	ctx, cancel := context.WithTimeout(ctx, DefaultStartTimeout)
	defer cancel()
	s, err := func() (*Supervisor, error) {
		artifact := artifactOf(opts)
		if opts.Layout.Identity != key.Source.Identity || (artifact != key.Target && (lock != nil || artifact != key.Source.Artifact)) {
			return nil, errors.New("live replacement does not match the prepared target or recovery source")
		}
		if err := remote.CheckLiveHandoverCompatibility(true, key.Source.Artifact, key.Target, remote.LiveHandoverFormatV1, key.Format); err != nil {
			return nil, err
		}
		if len(opts.Adapters) == 0 {
			return nil, errors.New("live replacement requires runtime adapters")
		}
		if opts.LiveHandover == nil {
			opts.LiveHandover = &LiveHandoverOptions{} // serve attempt status
		}
		return start(ctx, opts, &key, lock)
	}()
	if err != nil && lock != nil {
		lock.Close()
	}
	return s, err
}

func artifactOf(opts Options) remote.RelayArtifact {
	var build string
	if opts.Build != nil {
		build = opts.Build()
	}
	return remote.RelayArtifact{Software: opts.Software, Build: build}
}

func (s *Supervisor) confirmRecovery(ctx context.Context, j *journal.Journal, released remote.LiveHandoverResult) error {
	if health := j.Health(ctx); health.State != remote.StorageOK {
		return fmt.Errorf("recover relay journal: %s", health.Message)
	}
	holder := remote.LiveHandoverSupervisor{Identity: s.opts.Layout.Identity, Instance: s.instance, Artifact: artifactOf(s.opts)}
	recovered := released
	recovered.Phase, recovered.Holder = remote.LiveHandoverRecovered, &holder
	if holder.Artifact == released.Key.Source.Artifact {
		recovered.Phase = remote.LiveHandoverRolledBack
	}
	if !recovered.ConfirmsRecovery(released.Key, holder) && !recovered.ConfirmsRollback(released.Key, holder) {
		return errors.New("live replacement could not confirm its identity")
	}
	return j.ChangeHandover(ctx, released, recovered)
}

// acknowledgeRecovery retires the startup reservation only on the confirmed
// serving instance. A lost response can safely be retried on that instance.
func (s *Supervisor) acknowledgeRecovery(ctx context.Context, key remote.LiveHandoverKey) (remote.Reply, error) {
	j, err := s.Journal()
	if err != nil {
		return remote.Reply{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	result, err := j.Handover(ctx, key.Attempt)
	if errors.Is(err, journal.ErrNotFound) {
		return remote.Reply{}, errStaleDrain
	}
	if err != nil {
		return remote.Reply{}, failure(remote.CodeStorage, remote.NotApplied, err)
	}
	holder := remote.LiveHandoverSupervisor{Identity: s.opts.Layout.Identity, Instance: s.instance, Artifact: artifactOf(s.opts)}
	if !result.ConfirmsRecovery(key, holder) && !result.ConfirmsRollback(key, holder) {
		return remote.Reply{}, errStaleDrain
	}
	if !result.Acknowledged {
		ack := result
		ack.Acknowledged = true
		if err := j.ChangeHandover(ctx, result, ack); err != nil {
			return remote.Reply{}, failure(remote.CodeStorage, remote.Unknown, err)
		}
		result = ack
	}
	s.recoveryPending = false
	return marshalReply(result)
}
