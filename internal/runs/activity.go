package runs

import (
	"context"
	"database/sql"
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
//	request     {id, type: "question"|"permission"|"selection"|"plan", title?, questions?, command?, options?, plan?}
//	resolved    {id, outcome?, answers?: [{selected: [label], text}], error?}
//	status      {state: "working"|"idle", stalled?, error?}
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
	Since   *time.Time `json:"since,omitempty"`
	Stalled bool       `json:"stalled,omitempty"`
}

// Activity reads what a live run is doing from its record. Losing sight of the
// run comes first, then an outstanding request, then starting, then what the
// runtime last reported.
func (m *Manager) Activity(ctx context.Context, run Run) (Activity, error) {
	if run.Disconnected {
		return Activity{State: ActivityDisconnected}, nil
	}
	var pending bool
	// "settled" is every id answered, spread along replacements in both
	// directions, however long the chain.
	err := m.store.db.QueryRowContext(ctx, `WITH RECURSIVE
		pair(a, b) AS MATERIALIZED (
			SELECT json_extract(payload, '$.id'), json_extract(payload, '$.replaces') FROM events
			WHERE run_id = ?1 AND kind = ?2 AND json_extract(payload, '$.replaces') IS NOT NULL),
		link(a, b) AS MATERIALIZED (SELECT a, b FROM pair UNION ALL SELECT b, a FROM pair),
		settled(id) AS (
			SELECT json_extract(payload, '$.id') FROM events WHERE run_id = ?1 AND kind = ?3
			UNION SELECT link.b FROM settled JOIN link ON link.a = settled.id)
		SELECT EXISTS(SELECT 1 FROM events q WHERE q.run_id = ?1 AND q.kind = ?2
			AND NOT EXISTS(SELECT 1 FROM settled WHERE settled.id = json_extract(q.payload, '$.id')))`,
		run.ID, EventRequest, EventResolved).Scan(&pending)
	if err != nil {
		return Activity{}, fmt.Errorf("read activity: %w", err)
	}
	if pending {
		return Activity{State: ActivityAttention}, nil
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
