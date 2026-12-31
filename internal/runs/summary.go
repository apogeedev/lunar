package runs

import (
	"context"
	"fmt"
	"time"
)

// Summary is the latest outcome summary of a run's record up to event Seq.
type Summary struct {
	Text  string `json:"text"`
	Model string `json:"model"`
	Seq   int64  `json:"seq"`
}

// SummaryStatus says how the making of a run's next summary is going.
type SummaryStatus string

const (
	SummaryGenerating SummaryStatus = "generating"
	// SummaryFailed means the last attempt failed. An earlier summary stays.
	SummaryFailed SummaryStatus = "failed"
)

// SummaryStage says how far a run is from its last summary. It is empty for a
// run whose end has not been summarized.
type SummaryStage string

const (
	// SummaryBackfill is a run that ended before Lunar made summaries.
	SummaryBackfill SummaryStage = "backfill"
	// SummarySkipped ended while generation was disabled.
	SummarySkipped SummaryStage = "skipped"
	// SummaryFinal needs no further summary, and has none if it was empty.
	SummaryFinal SummaryStage = "final"
)

// SummaryWork is what the summary worker keeps about a run across restarts.
type SummaryWork struct {
	Stage SummaryStage
	// Tries counts the failures since the last success, or since the run ended.
	Tries int
	// RetryAt is when the next attempt may be made.
	RetryAt time.Time
}

// Unsummarized returns the ended runs eligible for a summary, once their
// record is complete, oldest first.
func (m *Manager) Unsummarized(ctx context.Context) ([]Run, error) {
	return m.store.runs(ctx, `state = ? AND COALESCE(summary_stage, '') NOT IN (?,?)
		AND id NOT IN (SELECT run_id FROM interactions WHERE closed = 0)`, Ended, SummaryFinal, SummarySkipped)
}

// SetSummary records a run's summary. One covering less of the record than the
// summary already held is refused with ErrConflict.
func (m *Manager) SetSummary(ctx context.Context, id string, s Summary) error {
	if s.Text == "" || s.Model == "" || s.Seq <= 0 {
		return fmt.Errorf("summary needs a text, a model and a position: %w", ErrInvalid)
	}
	ok, err := m.store.change(ctx, `UPDATE runs SET summary_text = ?1, summary_model = ?2, summary_seq = ?3,
		summary_status = NULL, summary_tries = NULL, summary_retry_at = NULL
		WHERE id = ?4 AND COALESCE(summary_seq, 0) <= ?3
		AND EXISTS (SELECT 1 FROM events WHERE run_id = ?4 AND seq = ?3)`, s.Text, s.Model, s.Seq, id)
	return m.allowed(ctx, id, ok, err)
}

// StartSummary checks for replay in the same write that starts generation.
// A subscription can start while the worker is discovering a model.
func (m *Manager) StartSummary(ctx context.Context, id string) (bool, error) {
	return m.store.change(ctx, `UPDATE runs SET summary_status = ? WHERE id = ?
		AND COALESCE(summary_stage, '') <> ?
		AND NOT EXISTS (SELECT 1 FROM remote_replay WHERE run_id = runs.id)`, SummaryGenerating, id, SummarySkipped)
}

// SetSummaryStatus records what is happening to a run's summary; empty for nothing.
func (m *Manager) SetSummaryStatus(ctx context.Context, id string, status SummaryStatus) error {
	_, err := m.store.change(ctx, `UPDATE runs SET summary_status = NULLIF(?, '') WHERE id = ?`, status, id)
	return err
}

// FailSummary records a failed attempt, made while the run was live or ended. An
// attempt from before the end does not delay the final summary.
func (m *Manager) FailSummary(ctx context.Context, id string, live bool, retryAt time.Time) error {
	ok, err := m.store.change(ctx, `UPDATE runs SET summary_status = ?, summary_retry_at = ?,
		summary_tries = COALESCE(summary_tries, 0) + 1 WHERE id = ? AND (state <> ?) = ?`,
		SummaryFailed, retryAt.UnixMilli(), id, Ended, live)
	if err != nil || ok {
		return err
	}
	return m.SetSummaryStatus(ctx, id, "")
}

// FinishSummary settles an ended run unless more events arrived while its
// record through seq was being summarized. In that case the next pass checks
// for fresh content. Never undo a concurrent decision to skip the run.
func (m *Manager) FinishSummary(ctx context.Context, id string, seq int64) error {
	ok, err := m.store.change(ctx, `UPDATE runs SET summary_stage = CASE
		WHEN summary_stage = ? OR EXISTS (SELECT 1 FROM events WHERE run_id = runs.id AND seq > ?)
		THEN summary_stage ELSE ? END, summary_status = NULL,
		summary_tries = NULL, summary_retry_at = NULL WHERE id = ? AND state = ?`, SummarySkipped, seq, SummaryFinal, id, Ended)
	return m.allowed(ctx, id, ok, err)
}

// ResetSummaries forgets the attempts that an earlier worker left unfinished.
func (m *Manager) ResetSummaries(ctx context.Context) error {
	_, err := m.store.change(ctx, `UPDATE runs SET summary_status = NULL WHERE summary_status = ?`, SummaryGenerating)
	return err
}

// SkipSummaries sets aside unfinished runs of a disabled runtime,
// including backfill and runs still waiting for interactions to close.
func (m *Manager) SkipSummaries(ctx context.Context, runtime string) error {
	_, err := m.store.change(ctx, `UPDATE runs SET summary_stage = ?, summary_status = NULL,
		summary_tries = NULL, summary_retry_at = NULL WHERE runtime = ? AND state = ?
		AND COALESCE(summary_stage, '') NOT IN (?, ?)`, SummarySkipped, runtime, Ended, SummaryFinal, SummarySkipped)
	return err
}

// RequestSummaries admits skipped runs to backfill only on an explicit open
// while their runtime is enabled.
func (m *Manager) RequestSummaries(ctx context.Context, card, runtime string) error {
	_, err := m.store.change(ctx, `UPDATE runs SET summary_stage = ?
		WHERE card_id = ? AND runtime = ? AND summary_stage = ?`, SummaryBackfill, card, runtime, SummarySkipped)
	return err
}

// ResetSummaryRetries lets a new backend try immediately.
func (m *Manager) ResetSummaryRetries(ctx context.Context, runtime string) error {
	_, err := m.store.change(ctx, `UPDATE runs SET summary_status = NULL, summary_tries = NULL, summary_retry_at = NULL
		WHERE runtime = ? AND (summary_tries IS NOT NULL OR summary_status = ?)`, runtime, SummaryFailed)
	return err
}
