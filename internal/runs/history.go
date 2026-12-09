package runs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ResumeKind says how a run continues its parent.
type ResumeKind string

const (
	// Native continues a fork of the parent's own runtime session.
	Native ResumeKind = "native"
	// Handoff continues from the parent's recorded transcript.
	Handoff ResumeKind = "handoff"
)

// Continuation asks for a run that continues an ended one of the same card.
type Continuation struct {
	ParentID string
	Kind     ResumeKind
}

// Lineage is what a continuation was made from, fixed when it was reserved. A
// run started afresh has none.
type Lineage struct {
	ParentID string     `json:"parentId"`
	Kind     ResumeKind `json:"kind"`
	// SourceSeq is the parent's last event at the reservation; 0 if it had
	// none. Events the parent gains later are not inherited.
	SourceSeq int64 `json:"sourceSeq"`
}

// Summary is the latest outcome summary of a run's record up to event Seq.
type Summary struct {
	Text  string `json:"text"`
	Model string `json:"model"`
	Seq   int64  `json:"seq"`
}

// ErrLineage means a run's recorded ancestry cannot be trusted.
var ErrLineage = errors.New("run ancestry is broken")

// StartContinuation is Start for a run that continues another. It has no first
// turn. The parent must be an ended run of the same card, and a Native
// continuation keeps its runtime. A parent whose own ancestry is broken is
// ErrLineage, and nothing is reserved. A retry with the same requestKey must name the
// same parent and kind.
func (m *Manager) StartContinuation(ctx context.Context, spec Spec, requestKey string, from Continuation,
	build func(Run) (Command, error)) (Run, error) {
	return m.start(ctx, spec, requestKey, nil, &from, build)
}

// lineageOf checks a continuation within the reservation's transaction and
// freezes the parent's record.
func lineageOf(ctx context.Context, tx *sql.Tx, spec Spec, from Continuation) (*Lineage, error) {
	if from.Kind != Native && from.Kind != Handoff {
		return nil, fmt.Errorf("unknown resume kind %q: %w", from.Kind, ErrInvalid)
	}
	parent, err := scanRun(tx.QueryRowContext(ctx,
		`SELECT `+columns+` FROM runs WHERE id = ? AND card_id = ?`, from.ParentID, spec.CardID))
	if err != nil {
		return nil, err
	}
	if parent.Live() {
		return nil, fmt.Errorf("the parent run has not ended: %w", ErrConflict)
	}
	if from.Kind == Native && parent.Runtime != spec.Runtime {
		return nil, fmt.Errorf("a native resume keeps its runtime: %w", ErrInvalid)
	}
	if _, err := ancestry(ctx, tx, parent); err != nil {
		return nil, err
	}
	l := &Lineage{ParentID: parent.ID, Kind: from.Kind}
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events WHERE run_id = ?`, parent.ID).Scan(&l.SourceSeq)
	if err != nil {
		return nil, fmt.Errorf("reserve run: %w", err)
	}
	return l, nil
}

// SetSummary records a run's summary. One covering less of the record than the
// summary already held is refused with ErrConflict.
func (m *Manager) SetSummary(ctx context.Context, id string, s Summary) error {
	if s.Text == "" || s.Model == "" || s.Seq <= 0 {
		return fmt.Errorf("summary needs a text, a model and a position: %w", ErrInvalid)
	}
	ok, err := m.store.change(ctx, `UPDATE runs SET summary_text = ?1, summary_model = ?2, summary_seq = ?3
		WHERE id = ?4 AND COALESCE(summary_seq, 0) <= ?3
		AND EXISTS (SELECT 1 FROM events WHERE run_id = ?4 AND seq = ?3)`, s.Text, s.Model, s.Seq, id)
	return m.allowed(ctx, id, ok, err)
}

// CardRun returns a run only if it belongs to the card. Another card's run is
// as unknown as one that does not exist.
func (m *Manager) CardRun(ctx context.Context, cardID, id string) (Run, error) {
	return scanRun(m.store.db.QueryRowContext(ctx,
		`SELECT `+columns+` FROM runs WHERE id = ? AND card_id = ?`, id, cardID))
}

// Segment is an ancestor and how much of its record its child inherited: the
// events up to Through.
type Segment struct {
	Run     Run   `json:"run"`
	Through int64 `json:"through"`
}

// Ancestry returns the segments a run of the card descends from, root first,
// and none for a run started afresh. A parent that is missing, of another card,
// not reserved before its child, still live, cut off past its record or of
// another runtime than its native child is ErrLineage.
func (m *Manager) Ancestry(ctx context.Context, cardID, id string) ([]Segment, error) {
	run, err := m.CardRun(ctx, cardID, id)
	if err != nil {
		return nil, err
	}
	return ancestry(ctx, m.store.db, run)
}

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// ancestry walks up from run. Every step goes to an earlier insertion, which
// also rules out cycles.
func ancestry(ctx context.Context, q querier, run Run) ([]Segment, error) {
	out := []Segment{}
	for l := run.Lineage; l != nil; l = run.Lineage {
		if l.Kind != Native && l.Kind != Handoff {
			return nil, ErrLineage
		}
		parent, err := scanRun(q.QueryRowContext(ctx, `SELECT `+columns+` FROM runs
			WHERE id = ? AND card_id = ? AND rowid < (SELECT rowid FROM runs WHERE id = ?)`,
			l.ParentID, run.CardID, run.ID))
		if errors.Is(err, ErrNotFound) {
			return nil, ErrLineage
		}
		if err != nil {
			return nil, err
		}
		var last int64
		err = q.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events WHERE run_id = ?`, parent.ID).Scan(&last)
		if err != nil {
			return nil, fmt.Errorf("read ancestry: %w", err)
		}
		if parent.Live() || l.SourceSeq < 0 || l.SourceSeq > last ||
			l.Kind == Native && parent.Runtime != run.Runtime {
			return nil, ErrLineage
		}
		out = append(out, Segment{parent, l.SourceSeq})
		run = parent
	}
	slices.Reverse(out)
	return out, nil
}

// Entry is a run as a card's history lists it.
type Entry struct {
	Run
	// ParentRuntime is the runtime of the run this one continues, if that is a
	// run of the same card.
	ParentRuntime string `json:"parentRuntime,omitempty"`
}

// History is a page of a card's runs.
type History struct {
	Runs []Entry `json:"runs"`
	// Next is what to ask for the following page before, or empty at the end.
	Next string `json:"next,omitempty"`
	// Total counts all of the card's runs.
	Total int `json:"total"`
}

// MaxHistory is the largest page of a history, and DefaultHistory the usual one.
const (
	MaxHistory     = 100
	DefaultHistory = 20
)

// History lists a card's runs: the live one first, then up to limit ended ones,
// newest first by start and then by insertion. before is the Next of an earlier
// page, which brings the ended runs that follow it. It also names the run that
// led the first page as live, so that no later page repeats it once ended.
func (m *Manager) History(ctx context.Context, cardID, before string, limit int) (History, error) {
	if limit <= 0 {
		limit = DefaultHistory
	}
	limit = min(limit, MaxHistory)
	// One transaction, so that a run ending meanwhile is neither lost nor listed twice.
	tx, err := m.store.db.BeginTx(ctx, nil)
	if err != nil {
		return History{}, fmt.Errorf("read history: %w", err)
	}
	defer tx.Rollback()
	h := History{Runs: []Entry{}}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs WHERE card_id = ?`, cardID).Scan(&h.Total); err != nil {
		return History{}, fmt.Errorf("read history: %w", err)
	}
	add := func(query string, args ...any) error {
		found, err := scanRuns(tx.QueryContext(ctx, `SELECT `+columns+` FROM runs WHERE `+query, args...))
		for _, run := range found {
			h.Runs = append(h.Runs, Entry{Run: run})
		}
		return err
	}
	older := `card_id = ? AND state = 'ended'`
	args := []any{cardID}
	// A cursor is the last run listed, then "." and the run that was live.
	last, shown, _ := strings.Cut(before, ".")
	if before == "" {
		if err := add(`card_id = ? AND state <> 'ended'`, cardID); err != nil {
			return History{}, err
		}
		if len(h.Runs) > 0 {
			shown = h.Runs[0].ID
		}
	} else {
		var created, row int64
		err := tx.QueryRowContext(ctx, `SELECT created_at, rowid FROM runs WHERE id = ? AND card_id = ?`,
			last, cardID).Scan(&created, &row)
		if errors.Is(err, sql.ErrNoRows) {
			return History{}, ErrNotFound
		}
		if err != nil {
			return History{}, fmt.Errorf("read history: %w", err)
		}
		older += ` AND (created_at, rowid) < (?, ?)`
		args = append(args, created, row)
	}
	if shown != "" {
		older += ` AND id <> ?`
		args = append(args, shown)
	}
	live := len(h.Runs)
	// One more than asked tells whether another page follows.
	if err := add(older+` ORDER BY created_at DESC, rowid DESC LIMIT ?`, append(args, limit+1)...); err != nil {
		return History{}, err
	}
	if len(h.Runs) > live+limit {
		h.Runs = h.Runs[:live+limit]
		h.Next = h.Runs[len(h.Runs)-1].ID
		if shown != "" {
			h.Next += "." + shown
		}
	}
	for i := range h.Runs {
		l := h.Runs[i].Lineage
		if l == nil {
			continue
		}
		err := tx.QueryRowContext(ctx, `SELECT runtime FROM runs WHERE id = ? AND card_id = ?`,
			l.ParentID, cardID).Scan(&h.Runs[i].ParentRuntime)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return History{}, fmt.Errorf("read history: %w", err)
		}
	}
	return h, nil
}
