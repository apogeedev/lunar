package remotehost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/connmgr"
	"github.com/apogeedev/lunar/internal/remote/deploy"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/runsync"
)

// session follows the live runs of one machine over one connection.
type session struct {
	h       *Host
	machine string
	cancel  context.CancelFunc
	conn    *remote.Conn
	lease   *connmgr.Lease // that of conn

	// Only the session's loop uses these.
	subscribed map[string]bool
	// torn are runs some of whose events cannot be had any more.
	torn map[string]bool
	// leaving is until when the ends of runs wait for their agents' last notes.
	leaving map[string]time.Time
	// displaced are runs of another machine that are recorded as such.
	displaced map[string]bool

	// recorded is what was last stored of each run's follow-up, once that was all.
	recorded map[string]remote.InputStatus

	mu sync.Mutex
	// working are the runs with a launch or a follow-up under way.
	working  map[string]bool
	refusals map[string]refusals
	seen     map[string]remote.RunStatus // as last recorded
	reported map[string]string
	launches sync.WaitGroup
}

// serve starts a session on a connected machine, unless it has one. Tick calls it.
func (h *Host) serve(machine, dialIdentity string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sessions[machine] != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &session{h: h, machine: machine, cancel: cancel, subscribed: map[string]bool{}, torn: map[string]bool{}, displaced: map[string]bool{}, leaving: map[string]time.Time{},
		recorded: map[string]remote.InputStatus{}, refusals: map[string]refusals{},
		working: map[string]bool{}, seen: map[string]remote.RunStatus{}, reported: map[string]string{}}
	h.sessions[machine] = s
	h.serving.Go(func() {
		defer func() {
			cancel()
			h.mu.Lock()
			defer h.mu.Unlock()
			delete(h.sessions, machine)
		}()
		connect := ctx
		if dialIdentity != "" {
			snap, _ := h.cfg.Conns.Snapshot(h.key(machine))
			if snap.RemoteIdentity != dialIdentity {
				return
			}
			var cancel context.CancelFunc
			connect, cancel = context.WithTimeout(ctx, h.cfg.CallTimeout)
			defer cancel()
		}
		lease, err := h.cfg.Access.Lease(connect, board.MachineID(machine))
		if err != nil {
			if dialIdentity != "" && ctx.Err() == nil && !errors.Is(err, connmgr.ErrUnknown) &&
				!errors.Is(err, connmgr.ErrClosed) && !errors.Is(err, deploy.ErrIdentity) {
				snap, _ := h.cfg.Conns.Snapshot(h.key(machine))
				if snap.RemoteIdentity == dialIdentity {
					s.deferStops(ctx, dialIdentity)
				}
			}
			return
		}
		defer lease.Release()
		link, ok := lease.Link().(Link)
		if !ok {
			h.report(fmt.Errorf("a connector gave a %T", lease.Link()))
			return
		}
		s.conn, s.lease = link.Relay(), lease
		err = s.run(ctx)
		if err != nil && ctx.Err() == nil {
			h.report(fmt.Errorf("connection to machine %s: %w", machine, err))
		}
		// A run is subscribed to once per connection, so start afresh.
		if err != nil || ctx.Err() != nil && len(s.subscribed) > 0 {
			link.Close()
		}
	})
}

// run goes on until no run is live, or the connection or ctx ends.
func (s *session) run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	client := runsync.New(s.conn, s.lease.Remote().ID(), s.h.cfg.Runs)
	ended := make(chan error, 1)
	go func() { ended <- client.Run(ctx) }()
	running := true
	defer func() {
		cancel()
		if running {
			<-ended
		}
		s.launches.Wait()
	}()
	for {
		more, err := s.pass(ctx, client)
		if err != nil || !more {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-ended:
			running = false
			return err
		case <-time.After(s.h.cfg.Poll):
		}
	}
}

// pass brings every live run of the machine up to date once. It reports false
// when there is none. Its error means that the connection is of no more use.
func (s *session) pass(ctx context.Context, client *runsync.Client) (more bool, err error) {
	if snap, _ := s.h.cfg.Conns.Snapshot(s.h.key(s.machine)); snap.UpgradeBlocked() {
		return true, nil // the transport watcher wakes this session on replacement
	}
	// Before the status: a run seen launched here is then one the relay knew.
	all, err := s.h.work(ctx)
	if err != nil {
		s.note("", err)
		return true, nil
	}
	if len(all[s.machine]) == 0 {
		return false, nil
	}
	// What this relay does not know of the runs of another says nothing, so it is
	// not even asked. A connection leads to one machine as long as it lasts.
	var live []runs.Run
	connectedAt := s.lease.ConnectedAt()
	for _, run := range all[s.machine] {
		matches := leadsTo(s.lease, run.Remote.Identity)
		if stop := run.Remote.Stop; matches && stop != nil {
			now := time.Now()
			if stop.Due(now, connectedAt) {
				current, claimed, err := s.h.cfg.Runs.ScheduleRemoteStop(ctx, run.ID, now, connectedAt)
				if err != nil {
					s.note(run.ID, err)
				} else {
					run = current
					if claimed {
						run = s.retryStop(ctx, run)
					}
				}
			}
		}
		if matches {
			if run.Live() || run.Remote.Stop != nil {
				live = append(live, run)
			}
			more = more || run.Live() || run.Remote.Stop != nil && run.Remote.Stop.Acknowledged
			continue
		}
		more = more || run.Live()
		s.note(run.ID, launch.ErrRemoteChanged)
		if !s.displaced[run.ID] {
			if _, err := s.h.cfg.Runs.RemoteDisplaced(ctx, run.ID); err != nil {
				s.note(run.ID, err)
				continue
			}
			s.displaced[run.ID] = true
		}
	}
	if len(live) == 0 {
		return more, nil
	}
	reply, err := s.h.call(ctx, s.conn, remote.Call{Op: remote.OpStatus})
	var refused *remote.Error
	if errors.As(err, &refused) {
		s.note("", err)
		return more, nil
	}
	if err != nil {
		return false, err
	}
	status, err := decode[remote.Status](reply)
	if err != nil {
		return false, err
	}
	known := map[string]remote.RunStatus{}
	for _, st := range status.Runs {
		known[st.Run.Run] = st
	}
	synced := true
	for _, run := range live {
		st, ok := known[run.ID]
		if !run.Live() {
			if ok && st.State == remote.RunEnded && st.Run == run.Remote.Ref(run.ID) && st.Operation == run.Remote.Operation {
				if _, err := s.h.cfg.Runs.ConfirmRemoteGone(ctx, run.ID); err != nil {
					s.note(run.ID, err)
				}
			}
			continue
		}
		err := s.advance(ctx, client, run, st, ok)
		if err == nil && ok {
			err = s.settleDecisions(ctx, run)
		}
		if err != nil {
			if s.conn.Err() != nil || errors.Is(err, remote.ErrOutcomeUnknown) && !errors.As(err, &refused) {
				return false, err
			}
			s.note(run.ID, err)
		}
		synced = synced && ok && run.Remote.SyncedSeq >= st.LastSeq
	}
	if snap, _ := s.h.cfg.Conns.Snapshot(s.h.key(s.machine)); synced && time.Since(snap.LastSync) > 10*time.Second {
		s.h.cfg.Conns.MarkSynced(s.h.key(s.machine))
	}
	return more, nil
}

// note reports a failure about a run once.
func (s *session) note(runID string, err error) {
	s.mu.Lock()
	again := s.reported[runID] == err.Error()
	s.reported[runID] = err.Error()
	s.mu.Unlock()
	if !again {
		if runID != "" {
			err = fmt.Errorf("remote run %s: %w", runID, err)
		}
		s.h.report(err)
	}
}

// advance takes a live run on from what the relay says of it, if it knows it.
func (s *session) advance(ctx context.Context, client *runsync.Client, run runs.Run, st remote.RunStatus, known bool) error {
	if run.State == runs.Reserved {
		// Only the operation tells what became of the launch. The relay lists a run
		// as starting before there is a process, which may still fail to start.
		s.launch(ctx, run, known)
		return nil
	}
	if !known {
		// It was there. The relay's record is gone, which does not say that the
		// agent is.
		if !run.Disconnected {
			if _, err := s.h.cfg.Runs.RemoteDisconnected(ctx, run.ID); err != nil {
				return err
			}
		}
		return errors.New("its relay has no record of it any more")
	}
	if st.Run != run.Remote.Ref(run.ID) {
		return fmt.Errorf("its relay reports generation %d of it: %w", st.Run.Generation, runs.ErrConflict)
	}
	open, err := s.h.cfg.Runs.OpenRemoteInput(ctx, run.ID)
	if err != nil {
		return err
	}
	ending := st.State == remote.RunEnded
	if ending {
		// Its card is released once its transcript is here: after that nothing
		// would bring the rest. Nor would anything tell what became of a follow-up.
		if !s.torn[run.ID] && (!st.Complete || run.Remote.SyncedSeq < st.LastSeq) || open != nil || s.notesLeft(run.ID, st) {
			st.State, st.EndReason = remote.RunStarting, ""
			st.AcceptsInput = false
		}
	}
	// A status read after subscribing covers the backlog at the time the
	// subscription started. Keep notifications frozen until that backlog is
	// committed and its status is observed, including a deferred end.
	wait := !s.subscribed[run.ID] || ending && st.State != remote.RunEnded ||
		run.Remote.CatchingUp && (st.Disconnected || run.Remote.SyncedSeq < st.LastSeq)
	if wait && !run.Remote.CatchingUp {
		if err := s.h.cfg.Runs.SetRemoteCatchingUp(ctx, run.ID, true); err != nil {
			return err
		}
	}
	if err := s.record(ctx, run, st); err != nil {
		return err
	}
	if err := s.observe(ctx, run, st); err != nil {
		return err
	}
	if st.State == remote.RunEnded {
		return nil
	}
	if !wait && run.Remote.CatchingUp {
		if err := s.h.cfg.Runs.SetRemoteCatchingUp(ctx, run.ID, false); err != nil {
			return err
		}
	}
	s.followUp(ctx, run, st, open)
	if s.subscribed[run.ID] || s.torn[run.ID] {
		return nil
	}
	return s.subscribe(ctx, client, run, st)
}

// notesLeft reports whether the end of a run has to wait for notes that the relay
// is sending: once it is recorded here they are refused.
func (s *session) notesLeft(runID string, st remote.RunStatus) bool {
	if st.PendingNotes == 0 {
		return false
	}
	until, ok := s.leaving[runID]
	if !ok {
		until = time.Now().Add(s.h.cfg.NotesWithin)
		s.leaving[runID] = until
	}
	return time.Now().Before(until)
}

// observe records a status, unless it says nothing new.
func (s *session) observe(ctx context.Context, run runs.Run, st remote.RunStatus) error {
	news := st
	news.LastSeq, news.Complete, news.PendingNotes = 0, false, 0
	news.AcceptsInput, news.Input = false, nil
	s.mu.Lock()
	same := s.seen[run.ID] == news
	s.mu.Unlock()
	// What it waits for is also recorded by Act, so the store is compared with too.
	if same && run.State != runs.Reserved && run.Disconnected == st.Disconnected && run.Remote.Prompts == st.Prompts {
		return nil
	}
	if _, err := s.h.cfg.Runs.ObserveRemote(ctx, run.ID, s.conn.Peer().Instance, st); err != nil {
		return err
	}
	s.mu.Lock()
	s.seen[run.ID] = news
	s.mu.Unlock()
	return nil
}

func (s *session) subscribe(ctx context.Context, client *runsync.Client, run runs.Run, st remote.RunStatus) error {
	ctx, cancel := context.WithTimeout(ctx, s.h.cfg.CallTimeout)
	defer cancel()
	err := client.Subscribe(ctx, run.ID)
	var refused *remote.Error
	if errors.As(err, &refused) {
		switch refused.Code {
		case remote.CodeHistoryGone, remote.CodeUnknownCursor, remote.CodeEventTooLarge:
			// Asking again brings the same answer. The run goes on without.
			s.torn[run.ID] = true
			text, _ := json.Marshal(map[string]string{"text": "Part of this session's record on " + run.Remote.Label +
				" can no longer be brought here. The rest of its transcript is missing."})
			_, _, noted := s.h.cfg.Runs.Append(ctx, run.ID, "lunar:record-lost", "notice", text)
			return errors.Join(err, noted)
		}
		// As when its record is not there yet: with the next status.
		return err
	}
	s.subscribed[run.ID] = err == nil
	return err
}

// launch finds out what became of a reserved run's launch, and sends it if it
// never arrived. known is whether the relay lists the run. It goes on in the
// background: other runs do not wait for it.
func (s *session) launch(ctx context.Context, run runs.Run, known bool) {
	s.background(ctx, run.ID, func() error { return s.settle(ctx, run, known) })
}

// background does work on a run, unless some is under way.
func (s *session) background(ctx context.Context, runID string, work func() error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.working[runID] {
		return
	}
	s.working[runID] = true
	s.launches.Go(func() {
		err := work()
		s.mu.Lock()
		delete(s.working, runID)
		s.mu.Unlock()
		if err != nil && ctx.Err() == nil && s.conn.Err() == nil {
			s.note(runID, err)
		}
	})
}

// settle asks for the launch's operation and records its outcome, if it has one.
// Anything short of a definite answer leaves the run reserved, to be asked about
// again.
func (s *session) settle(ctx context.Context, run runs.Run, known bool) error {
	id, err := run.LaunchIdentity()
	if err != nil {
		return err
	}
	args, err := json.Marshal(remote.OperationArgs{Operation: id.Operation})
	if err != nil {
		return err
	}
	reply, err := s.h.call(ctx, s.conn, remote.Call{Op: remote.OpOperation, Args: args})
	var answer *remote.Error
	if errors.As(err, &answer) && answer.Code == remote.CodeNotFound && answer.Outcome == remote.NotApplied {
		if known {
			// It did arrive, so it is neither sent again nor given up.
			return errors.New("its relay lists the run but has no record of its launch")
		}
		reply, err = s.send(ctx, id)
		if err == errNotLive {
			return nil
		}
	}
	answer = nil
	var given *notSent
	switch {
	case errors.As(err, &given):
		_, err = s.h.cfg.Runs.FailRemoteLaunch(ctx, run.ID, "It was not sent: "+given.Error()+".")
		return err
	case errors.As(err, &answer):
		definite := answer.Outcome == remote.NotApplied || answer.Outcome == remote.Failed
		if !definite || answer.Code == remote.CodeBusy || answer.Code == remote.CodeCancelled {
			return err
		}
		why := answer.Message
		if why == "" {
			why = answer.Code
		}
		_, err = s.h.cfg.Runs.FailRemoteLaunch(ctx, run.ID, "The machine answered: "+why)
		return err
	case err != nil:
		return err
	case reply.Pending:
		// Not recorded as started: it can still turn out to have had no effect.
		return nil
	}
	st, err := decode[remote.RunStatus](reply)
	if err != nil {
		return err
	}
	if st.State == remote.RunEnded {
		// The end is recorded with the transcript, from the relay's status.
		st.State, st.EndReason = remote.RunStarting, ""
	}
	return s.observe(ctx, run, st)
}

// errNotLive means a run was given up before its launch was sent.
var errNotLive = errors.New("the run is not live")

// errTrustRenewed means the trust in the machine is not the one that a run was
// reserved under, though launches are allowed.
var errTrustRenewed = errors.New("the trust in the machine with the board was taken back and given again since")

// notSent is why a launch that never arrived will not be sent either.
type notSent struct{ err error }

func (e *notSent) Error() string { return e.err.Error() }
func (e *notSent) Unwrap() error { return e.err }

// send sends the launch stored with the reservation, always the same one.
func (s *session) send(ctx context.Context, id remote.LaunchIdentity) (remote.Reply, error) {
	run, err := s.h.cfg.Runs.Run(ctx, id.Run)
	if err != nil {
		return remote.Reply{}, err
	}
	if run.State != runs.Reserved {
		return remote.Reply{}, errNotLive
	}
	wire, err := s.h.cfg.Runs.RemoteLaunchWire(ctx, id.Run)
	if errors.Is(err, runs.ErrNotFound) {
		return remote.Reply{}, remote.Errorf(remote.CodeInvalidArgs, remote.NotApplied, "the run has no launch arguments")
	}
	if err != nil {
		return remote.Reply{}, err
	}
	if err := s.checkLaunchTarget(ctx, run); err != nil {
		return remote.Reply{}, err
	}
	check := s.h.cfg.CheckRuntime
	if run.Lineage != nil && run.Lineage.Kind == runs.Handoff && s.h.cfg.CheckHandoffRuntime != nil {
		check = s.h.cfg.CheckHandoffRuntime
	}
	if check != nil {
		err := check(ctx, board.MachineID(run.Remote.Machine), s.lease, run.Runtime, run.Model, run.Effort)
		if errors.Is(err, launch.ErrRemoteUnavailable) {
			return remote.Reply{}, err
		}
		if err != nil {
			return remote.Reply{}, &notSent{err}
		}
	}
	if _, err := s.h.directory(ctx, s.conn, run.Remote.Cwd); err != nil {
		if errors.Is(err, launch.ErrRemoteDirectory) {
			err = &notSent{err}
		}
		return remote.Reply{}, err
	}
	if err := s.checkLaunchTarget(ctx, run); err != nil {
		return remote.Reply{}, err
	}
	return s.h.call(ctx, s.conn, remote.Call{Op: remote.OpLaunch, Operation: id.Operation, Run: &id.RunRef, Args: json.RawMessage(wire)})
}

func (s *session) checkLaunchTarget(ctx context.Context, run runs.Run) error {
	// The user may have changed their mind since the reservation, here or in
	// another process. The launch never arrived, so refusing it now is definite.
	l, err := s.h.Prepare(ctx, board.TargetID(run.Remote.Target))
	switch {
	case errors.Is(err, launch.ErrRemoteNotAllowed) || errors.Is(err, board.ErrTargetNotFound):
		return &notSent{err}
	case err != nil:
		return err
	case string(l.Installation) != run.Remote.Installation || string(l.Machine) != run.Remote.Machine:
		return &notSent{launch.ErrRemoteChanged}
	case l.Identity != run.Remote.Identity:
		// Agreed to in another process: this connection is about to be replaced.
		return launch.ErrRemoteChanged
	case l.BoardTrust == "" || l.BoardTrust != run.Remote.Trust:
		// Its agent would never be let to the board.
		return &notSent{errTrustRenewed}
	case l.Dir != run.Remote.Cwd:
		return &notSent{launch.ErrRemoteDirectory}
	case run.Lineage != nil && string(l.PermissionMode) != run.Mode:
		return &notSent{launch.ErrModeChanged}
	case run.Lineage != nil && !s.conn.Peer().Has(remote.CapabilityContinuation):
		return &notSent{launch.ErrRemoteRelay}
	case !s.conn.Peer().Has(remote.CapabilityBoard):
		// Another relay than the one that confirmed the directory. The agent would
		// be told of a bdd command that it does not have.
		return &notSent{launch.ErrRemoteRelay}
	}
	return nil
}
