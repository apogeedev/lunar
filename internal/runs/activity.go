package runs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// The event kinds a transcript is read from. Every payload is a JSON object, and
// events are never rewritten: a later event with the same "id" completes or
// replaces an earlier one, and "replaces" names a temporary id it supersedes.
//
//	message     {id, role: "user"|"assistant", text | delta | content: [{type: "text", text} | {type: "image"}], partial?}
//	tool_call   {id, name, input}
//	tool_result {id, output: string | content, error?}
//	notice      {text}
//	plan        {id, text, status?: "approved"|"declined"}
//	request     {id, type: "question"|"permission"|"selection"|"plan", title?, async?, questions?, command?, options?, plan?}
//	resolved    {id, outcome?, async?, answers?: [{selected: [label], text?} | null], error?}
//	status      {state: "working"|"idle", stalled?, error?}
//
// The answers are those to the questions of a request, in order, or the one choice
// that Lunar is known to have made in a permission. A permission that was answered,
// with no proof yet of how, has the outcome "answered" and no answers.
//
// An async question does not block the run. A withdrawn request can carry
// partial answers, with null for unanswered questions.
//
// A request is outstanding until a resolved event names it, by its id or any
// other linked to it through "replaces". "stalled" is only ever what the runtime
// itself reported.
const (
	EventStatus   = "status"
	EventRequest  = "request"
	EventResolved = "resolved"
)

// Activity states, as shown for a live run.
const (
	ActivityStarting     = "starting"
	ActivityIdle         = "idle"
	ActivityWorking      = "working"
	ActivityAttention    = "attention"
	ActivityDisconnected = "disconnected"
)

// Activity is what a live run is doing.
type Activity struct {
	State string `json:"activity"`
	// Since is when the current stretch of work began.
	Since     *time.Time `json:"since,omitempty"`
	Stalled   bool       `json:"stalled,omitempty"`
	RequestID string     `json:"-"`
}

// Activity reads what a live run is doing from its record. Losing sight of the
// run comes first, then an outstanding request, then starting, then what the
// runtime last reported.
func (m *Manager) Activity(ctx context.Context, run Run) (Activity, error) {
	if run.Disconnected {
		return Activity{State: ActivityDisconnected}, nil
	}
	pending, err := m.Pending(ctx, run.ID)
	if err != nil {
		return Activity{}, err
	}
	if pending != nil {
		var request struct{ ID string }
		_ = json.Unmarshal(pending.Payload, &request)
		return Activity{State: ActivityAttention, RequestID: request.ID}, nil
	}
	if run.State != Ready {
		return Activity{State: ActivityStarting}, nil
	}
	// One statement, so a report arriving meanwhile cannot come between the
	// latest status and the start of its stretch.
	var working, stalled bool
	var since sql.NullInt64
	err = m.store.db.QueryRowContext(ctx, `SELECT
		COALESCE(json_extract(payload, '$.state') = 'working', 0), COALESCE(json_extract(payload, '$.stalled'), 0),
		(SELECT created_at FROM events WHERE run_id = ?1 AND kind = ?2 AND seq >
			COALESCE((SELECT MAX(seq) FROM events WHERE run_id = ?1 AND kind = ?2
				AND json_extract(payload, '$.state') IS NOT 'working'), 0)
			ORDER BY seq LIMIT 1)
		FROM events WHERE run_id = ?1 AND kind = ?2 ORDER BY seq DESC LIMIT 1`,
		run.ID, EventStatus).Scan(&working, &stalled, &since)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !working {
		return Activity{State: ActivityIdle}, nil
	}
	if err != nil {
		return Activity{}, fmt.Errorf("read activity: %w", err)
	}
	t := time.UnixMilli(since.Int64).UTC()
	return Activity{State: ActivityWorking, Since: &t, Stalled: stalled}, nil
}

// LastSeq returns the seq of a run's last event, or 0 if it has none.
func (m *Manager) LastSeq(ctx context.Context, runID string) (int64, error) {
	var seq int64
	err := m.store.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events WHERE run_id = ?`, runID).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("read last event: %w", err)
	}
	return seq, nil
}

// Turn identifies the turn a run is in: it changes with every report that one
// is over.
func (m *Manager) Turn(ctx context.Context, runID string) (int64, error) {
	var seq int64
	err := m.store.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events
		WHERE run_id = ? AND kind = ? AND json_extract(payload, '$.state') IS NOT 'working'`,
		runID, EventStatus).Scan(&seq)
	if err != nil {
		return 0, fmt.Errorf("read turn: %w", err)
	}
	return seq, nil
}

// outstandingRequests excludes resolutions linked along replacements in either
// direction, however long the chain.
const outstandingRequests = `WITH RECURSIVE
		pair(a, b) AS MATERIALIZED (
			SELECT json_extract(payload, '$.id'), json_extract(payload, '$.replaces') FROM events
			WHERE run_id = ?1 AND kind = ?2 AND json_extract(payload, '$.replaces') IS NOT NULL),
		link(a, b) AS MATERIALIZED (SELECT a, b FROM pair UNION ALL SELECT b, a FROM pair),
		settled(id) AS (
			SELECT json_extract(payload, '$.id') FROM events WHERE run_id = ?1 AND kind = ?3
			UNION SELECT link.b FROM settled JOIN link ON link.a = settled.id)
		SELECT q.seq, q.kind, q.payload, q.created_at FROM events q WHERE q.run_id = ?1 AND q.kind = ?2
			AND NOT EXISTS(SELECT 1 FROM settled WHERE settled.id = json_extract(q.payload, '$.id'))`

// Pending returns the latest outstanding blocking request of a run, or nil.
func (m *Manager) Pending(ctx context.Context, runID string) (*Event, error) {
	ev, err := scanEvent(m.store.db.QueryRowContext(ctx, outstandingRequests+`
		AND json_extract(q.payload, '$.async') IS NOT 1 ORDER BY q.seq DESC LIMIT 1`,
		runID, EventRequest, EventResolved))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read pending request: %w", err)
	}
	return &ev, nil
}

// Questions returns the outstanding async requests in queue order.
func (m *Manager) Questions(ctx context.Context, runID string) ([]Event, error) {
	rows, err := m.store.db.QueryContext(ctx, outstandingRequests+`
		AND json_extract(q.payload, '$.async') = 1 ORDER BY q.seq`,
		runID, EventRequest, EventResolved)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		ev, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}
