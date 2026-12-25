package relay

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/apogeedev/lunar/internal/relay/journal"
	"github.com/apogeedev/lunar/internal/remote"
)

// Journal is the relay's record of its runs' events and of the outcomes of its
// commands. Whatever performs runs here appends to it, whether or not a
// controller is attached; subscribers are sent what is appended. It is closed
// when Run returns. An error means the record cannot be opened now, and asking
// again tries again.
func (s *Supervisor) Journal() (*journal.Journal, error) {
	s.journalMu.Lock()
	defer s.journalMu.Unlock()
	if s.stopped {
		return nil, errors.New("the relay supervisor has stopped")
	}
	if s.journal != nil {
		return s.journal, nil
	}
	// Made here, so that it is private and never a link, whatever the umask.
	f, err := openPrivateFile(s.opts.Layout.Journal, os.O_RDWR|os.O_CREATE, s.opts.Layout.UID)
	if err != nil {
		return nil, err
	}
	f.Close()
	j, err := journal.Open(context.Background(), s.opts.Layout.Journal, s.opts.Journal)
	if err != nil {
		return nil, err
	}
	s.journal = j
	return j, nil
}

func (s *Supervisor) closeJournal() {
	s.journalMu.Lock()
	defer s.journalMu.Unlock()
	s.stopped = true
	if s.journal != nil {
		s.journal.Close()
	}
}

// storage is what relay.status says of the journal.
func (s *Supervisor) storage(ctx context.Context) *remote.Storage {
	j, err := s.Journal()
	if err != nil {
		return &remote.Storage{State: remote.StorageFailed, Message: err.Error()}
	}
	h := j.Health(ctx)
	st := &remote.Storage{State: h.State, Message: h.Message, Unacked: h.Unacked}
	if !h.Since.IsZero() {
		since := h.Since.UTC()
		st.Since = &since
	}
	return st
}

// operation answers operation.status and operation.withdraw from the journal.
func (s *Supervisor) operation(ctx context.Context, call remote.Call) (remote.Reply, error) {
	var args remote.OperationArgs
	if json.Unmarshal(call.Args, &args) != nil || remote.ValidID(args.Operation) != nil {
		return remote.Reply{}, remote.Errorf(remote.CodeInvalidArgs, remote.Unknown, "%s needs an operation ID", call.Op)
	}
	admitted := s.admitLiveWork()
	if admitted {
		defer s.leaveLiveWork()
		if err := s.settleSetups(ctx); err != nil {
			s.opts.Logf("settle interrupted changes: %v", err)
		}
	}
	s.mu.Lock()
	starting := !admitted && s.starting[args.Operation] > 0
	s.mu.Unlock()
	missing := remote.Errorf(remote.CodeNotFound, remote.NotApplied, "that operation never arrived")
	if !admitted && call.Op == remote.OpWithdraw {
		missing = errHandingOver
	}
	reply, err := s.lookupOperation(ctx, args.Operation, missing, admitted && call.Op == remote.OpWithdraw)
	return guardStarting(reply, err, starting)
}

func (s *Supervisor) lookupOperation(ctx context.Context, id string, missing *remote.Error, withdraw bool) (remote.Reply, error) {
	j, err := s.Journal()
	if err != nil {
		return remote.Reply{}, remote.Errorf(remote.CodeStorage, remote.Unknown, "%v", err)
	}
	read := j.Operation
	if withdraw {
		read = j.Withdraw
	}
	reply, err := read(ctx, id)
	var own *remote.Error
	switch {
	case err == nil || errors.As(err, &own):
		return reply, err
	case errors.Is(err, journal.ErrNotFound):
		return remote.Reply{}, missing
	}
	// Never "not found": the operation may well have been performed.
	return remote.Reply{}, remote.Errorf(remote.CodeStorage, remote.Unknown, "%v", err)
}

// session is one controller's connection and its subscriptions.
type session struct {
	s *Supervisor
	// conn is set once ready is closed: a call may arrive before that.
	conn  *remote.Conn
	ready chan struct{}
	// staging is held by the one stream that has a page of events in memory
	// which the connection has not taken yet.
	staging chan struct{}

	mu sync.Mutex
	// subscribed holds every run generation streamed on this connection, on
	// which its events can only go forward from the first batch sent.
	subscribed map[remote.RunRef]bool
}

// subscribe starts streaming a run generation's events after a cursor.
func (c *session) subscribe(ctx context.Context, call remote.Call) (remote.Reply, error) {
	refuse := func(code string, err error) (remote.Reply, error) {
		return remote.Reply{}, remote.Errorf(code, remote.NotApplied, "%v", err)
	}
	var args remote.SubscribeArgs
	if len(call.Args) > 0 {
		if err := json.Unmarshal(call.Args, &args); err != nil {
			return refuse(remote.CodeInvalidArgs, err)
		}
	}
	if call.Run == nil {
		return refuse(remote.CodeInvalidArgs, errors.New("run.subscribe needs a run generation"))
	}
	ref := *call.Run
	select {
	case <-c.ready:
	case <-ctx.Done():
		return remote.Reply{}, ctx.Err()
	}
	j, err := c.s.Journal()
	if err != nil {
		return refuse(remote.CodeStorage, err)
	}
	// Checked before answering, so that a cursor or an event that cannot be
	// served is refused rather than found out later.
	if err := j.Check(ctx, ref, args.After, c.conn.Limits()); err != nil {
		code := remote.CodeStorage
		switch {
		case errors.Is(err, journal.ErrNotFound):
			code = remote.CodeNotFound
			if known, err := j.HasRun(ctx, ref.Run); err == nil && known {
				code = remote.CodeStaleGeneration
			}
		case errors.Is(err, journal.ErrCompacted):
			code = remote.CodeHistoryGone
		case errors.Is(err, journal.ErrCursor):
			code = remote.CodeUnknownCursor
		case errors.Is(err, journal.ErrTooLarge):
			code = remote.CodeEventTooLarge
		}
		return refuse(code, err)
	}
	c.mu.Lock()
	again := c.subscribed[ref]
	c.subscribed[ref] = true
	c.mu.Unlock()
	if again {
		return refuse(remote.CodeInvalidArgs, errors.New("already subscribed on this connection; connect again to resume elsewhere"))
	}
	if args.After != "" && c.s.admitLiveWork() {
		// The controller has stored everything up to its cursor, though the
		// ack that said so may have been lost.
		c.ack(j, ref, args.After)
		c.s.leaveLiveWork()
	}
	return remote.Reply{Sent: func() { go c.stream(j, ref, args.After) }}, nil
}

// stream sends a run generation's events after cursor, page by page and then
// as they are appended, until its record is complete or the connection ends.
// When the next event cannot be sent, the connection is closed rather than the
// event left out: the controller subscribes again and is told why.
func (c *session) stream(j *journal.Journal, ref remote.RunRef, cursor string) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-c.conn.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	for {
		more, err := j.Wait(ctx, ref, cursor)
		if err == nil && more {
			cursor, err = c.sendPage(ctx, j, ref, cursor)
		}
		if err != nil {
			if ctx.Err() == nil {
				c.s.opts.Logf("stream of run %s generation %d stopped: %v", ref.Run, ref.Generation, err)
				c.conn.Close()
			}
			return
		}
		if !more {
			return
		}
	}
}

// sendPage sends the page of events after cursor and returns the cursor after
// it. SendEvents waits while the controller has not acknowledged enough, and
// other streams wait here before they read theirs, so that however many there
// are, one page is held for the connection beyond its window.
func (c *session) sendPage(ctx context.Context, j *journal.Journal, ref remote.RunRef, cursor string) (string, error) {
	select {
	case c.staging <- struct{}{}:
		defer func() { <-c.staging }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	b, err := j.Read(ctx, ref, cursor, c.conn.Limits())
	if err != nil {
		return "", err
	}
	return b.Cursor, c.conn.SendEvents(ctx, b)
}

// recordAcks records what the controller acknowledges until the connection
// ends. An ack that cannot be recorded is not lost history: the events stay,
// and are acknowledged again by a later ack or the next subscription.
func (c *session) recordAcks() {
	for {
		a, err := c.conn.NextAck(context.Background())
		if err != nil {
			return
		}
		if !c.waitToRecordAck() {
			return
		}
		if j, err := c.s.Journal(); err == nil {
			c.ack(j, a.Run, a.Cursor)
		}
		c.s.leaveLiveWork()
	}
}

// Keep the ack across cancellation. Conn coalesces newer acks while this
// recorder is parked. A disconnect leaves the durable floor where it was.
func (c *session) waitToRecordAck() bool {
	s := c.s
	for {
		s.mu.Lock()
		d, closing := s.drain, s.closing || s.released != nil
		if !closing && d == nil {
			s.drainingWork++
			s.mu.Unlock()
			return true
		}
		s.mu.Unlock()
		if closing {
			return false
		}
		select {
		case <-c.conn.Done():
			return false
		case <-d.done:
		}
	}
}

func (c *session) ack(j *journal.Journal, ref remote.RunRef, cursor string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := j.Ack(ctx, ref, cursor); err != nil {
		c.s.opts.Logf("acknowledgement of run %s generation %d not recorded: %v", ref.Run, ref.Generation, err)
	}
}
