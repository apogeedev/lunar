// Package runsync brings the events of remote runs from their relay into the
// local run store. The local store decides where to resume and what is new, and
// the relay is told to forget events only once they are committed here, so a
// connection may break at any point without an event lost, repeated or moved.
package runsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

// Limits are what a controller should connect with (remote.Config.Limits), so
// that every event a relay records can be sent to it.
var Limits = remote.Limits{MaxFrame: remote.MaxFrameLimit}

// Store is the part of runs.Manager that a Client uses.
type Store interface {
	Run(ctx context.Context, id string) (runs.Run, error)
	// IngestRemote returns only once the batch is committed, or has failed
	// and changed nothing. It refuses events of a run that is not reserved at
	// the relay they are from.
	IngestRemote(ctx context.Context, from runs.Source, b remote.Batch) (remote.Ack, error)
}

// RunError is a failure to store events of one run.
type RunError struct {
	RunID string
	Err   error
}

func (e *RunError) Error() string { return fmt.Sprintf("store events of run %s: %v", e.RunID, e.Err) }
func (e *RunError) Unwrap() error { return e.Err }

// Client syncs runs over one connection. After it ends, for any reason, connect
// again and use a new Client: Subscribe resumes from what is stored.
type Client struct {
	conn  *remote.Conn
	from  runs.Source
	store Store
}

// New makes a client for conn, whose events it alone receives. Identity names the
// machine and account that conn was verified to lead to (deploy.Remote.ID): only
// events of runs reserved there are stored.
func New(conn *remote.Conn, identity string, store Store) *Client {
	return &Client{conn: conn, from: runs.Source{Relay: conn.Peer().Identity, Identity: identity}, store: store}
}

// Subscribe asks for a remote run's events after the last one stored here. Run
// must be receiving, or be started soon: events may arrive before Subscribe
// returns. A run is subscribed to once per connection. One reserved at another
// relay, machine or account than the connection's is remote.ErrWrongProfile, and nothing is sent:
// that relay may have a run of the same ID, and the cursor would acknowledge
// its events.
//
// A refusal is a *remote.Error. CodeHistoryGone and CodeUnknownCursor mean that
// the relay's record and the local one no longer fit together, and that events
// are missing which asking again will not bring.
func (c *Client) Subscribe(ctx context.Context, runID string) error {
	run, err := c.store.Run(ctx, runID)
	if err != nil {
		return err
	}
	for {
		if run.Remote == nil {
			return fmt.Errorf("run %s is local: %w", runID, runs.ErrInvalid)
		}
		if !run.Remote.At(c.from) {
			return fmt.Errorf("subscribe to run %s: %w", runID, remote.ErrWrongProfile)
		}
		args, err := json.Marshal(remote.SubscribeArgs{After: run.Remote.Cursor})
		if err != nil {
			return err
		}
		ref := run.Remote.Ref(runID)
		_, err = c.conn.Call(ctx, remote.Call{Op: remote.OpSubscribe, Run: &ref, Args: args})
		var re *remote.Error
		if !errors.As(err, &re) || re.Code != remote.CodeHistoryGone {
			return err
		}
		// Another process syncing the same store may have stored more, and
		// acknowledged it, since the cursor was read. If so, resume there.
		now, rerr := c.store.Run(ctx, runID)
		if rerr != nil || now.Remote == nil || now.Remote.Cursor == run.Remote.Cursor {
			return err
		}
		run = now
	}
}

// Run stores the events of the subscribed runs as they arrive and acknowledges
// each batch once it is committed. It returns when ctx or the connection ends,
// with why, or with a *RunError when a batch could not be stored. That batch is
// not acknowledged, so the relay keeps it, and Run closes the connection, on
// which nothing after the batch could be stored either: runs.ErrConflict means
// that events before it are missing here, and a new subscription brings them;
// remote.ErrWrongProfile that the run belongs to another relay.
func (c *Client) Run(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case b, ok := <-c.conn.Events():
			if !ok {
				return c.conn.Err()
			}
			ack, err := c.store.IngestRemote(ctx, c.from, b)
			if err != nil {
				c.conn.Close()
				return &RunError{RunID: b.Run.Run, Err: err}
			}
			if err := c.conn.Ack(ack); err != nil {
				// The events are stored; the next subscription says so.
				return err
			}
		}
	}
}
