// Package summaries makes background summaries using the backend chosen for
// each run's runtime. Disabled or unavailable backends have no fallback.
package summaries

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/runs"
)

const (
	// interval is how often live runs are checked.
	interval = 30 * time.Minute
	// threshold is how many new characters a live run must exceed to be
	// summarized again.
	threshold = 200
	// unavailableFor is how long a missing model is believed.
	unavailableFor = 5 * time.Minute
	// maxActive bounds the jobs at work. A backfill only starts alone, so that a
	// run that has just ended finds room.
	maxActive = 2
	// maxTries is how many failures in a row are retried unasked.
	maxTries = 6
)

// backoff is the wait after the given number of failures: 1 minute, 4, 16, and
// so on up to 6 hours.
func backoff(tries int) time.Duration {
	return min(time.Minute<<(2*min(tries-1, 5)), 6*time.Hour)
}

// ErrUnavailable means the selected backend or model cannot be used.
var ErrUnavailable = errors.New("no summary model is available")

// Request is one summary to make.
type Request struct {
	// Live says that the run has not ended.
	Live bool
	// Transcript is the record as JSON lines, to be read and never followed.
	Transcript string
}

// Model makes summaries.
type Model struct {
	ID       string
	Generate func(context.Context, Request) (string, error)
}

// Options configures a Worker.
type Options struct {
	// Select finds the model to use, or fails with ErrUnavailable.
	Select func(context.Context, board.SummaryTarget) (Model, error)
	Store  *board.Store
	// Lock is a file that lets one process per data root make summaries.
	Lock string
	// Now is the clock, time.Now by default.
	Now func() time.Time
}

// job is a summary being made of a run's record up to seq.
type job struct {
	runtime string
	target  board.SummaryTarget
	live    bool
	seq     int64
	cancel  context.CancelFunc
	// current means the run has since ended without adding anything.
	current bool
}

// Worker schedules and makes the summaries of one data root.
type Worker struct {
	runs *runs.Manager
	opts Options
	jobs sync.WaitGroup

	mu         sync.Mutex
	active     map[string]*job
	opened     []string // cards, the latest first
	models     map[board.SummaryTarget]*discovery
	retryLive  []string
	retrySpare bool
	failures   []error

	// Only Tick uses these.
	lock      *os.File
	nextCheck time.Time
	due       map[string]bool // live runs the last check has yet to look at
	spare     bool            // one backfill of a card nobody opened may start
	choices   board.Summarization
}

type discovery struct {
	model Model
	until time.Time
}

// New makes a Worker. It does nothing until Tick.
func New(agents *runs.Manager, opts Options) *Worker {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Worker{runs: agents, opts: opts, active: map[string]*job{}, due: map[string]bool{}, models: map[board.SummaryTarget]*discovery{}}
}

// Opened says that the user is looking at a card, whose older runs then come
// first among those to backfill.
func (w *Worker) Opened(cardID string) {
	ctx := context.Background()
	err := w.opts.Store.WithSummarization(ctx, func(choices board.Summarization) error {
		for _, runtime := range board.SummaryRuntimes() {
			if choices.Target(runtime).Backend != "" {
				if err := w.runs.RequestSummaries(ctx, cardID, runtime); err != nil {
					return err
				}
			}
		}
		return nil
	})
	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil {
		w.failures = append(w.failures, err)
	}
	w.opened = append([]string{cardID}, slices.DeleteFunc(w.opened, func(id string) bool { return id == cardID })...)
}

// Recheck says that a backend may have become available, or stopped being so.
func (w *Worker) Recheck() {
	w.mu.Lock()
	defer w.mu.Unlock()
	clear(w.models)
}

// Wait returns once no job is running. It must not overlap with Tick.
func (w *Worker) Wait() { w.jobs.Wait() }

// Tick starts what is due. Call it often, from one goroutine: the end of a run
// is found here, however it came about, and so is one from before a restart. The
// jobs run in the background under ctx, and what fails there is returned by a
// later Tick.
func (w *Worker) Tick(ctx context.Context) error {
	if held, err := w.acquire(ctx); !held {
		return err
	}
	w.mu.Lock()
	failures := w.failures
	w.failures = nil
	for _, id := range w.retryLive {
		w.due[id] = true
	}
	w.retryLive = nil
	w.spare = w.spare || w.retrySpare
	w.retrySpare = false
	w.mu.Unlock()
	return errors.Join(append(failures, w.schedule(ctx))...)
}

// Close lets another process make the summaries. Call it after Wait.
func (w *Worker) Close() {
	if w.lock != nil {
		w.lock.Close()
		w.lock = nil
	}
}

func (w *Worker) acquire(ctx context.Context) (bool, error) {
	if w.lock != nil {
		return true, nil
	}
	if err := os.MkdirAll(filepath.Dir(w.opts.Lock), 0o700); err != nil {
		return false, fmt.Errorf("lock summaries: %w", err)
	}
	f, err := os.OpenFile(w.opts.Lock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false, fmt.Errorf("lock summaries: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false, nil
		}
		return false, fmt.Errorf("lock summaries: %w", err)
	}
	if err := w.runs.ResetSummaries(ctx); err != nil {
		f.Close()
		return false, err
	}
	w.lock, w.nextCheck = f, w.opts.Now().Add(interval)
	return true, nil
}

func (w *Worker) schedule(ctx context.Context) error {
	choices, err := w.opts.Store.Summarization(ctx)
	if err != nil {
		return err
	}
	changed := map[string]bool{}
	if w.choices != choices {
		w.mu.Lock()
		for _, j := range w.active {
			if choices.Target(j.runtime) != j.target {
				j.cancel()
			}
		}
		w.mu.Unlock()
		if w.choices != (board.Summarization{}) {
			for _, runtime := range board.SummaryRuntimes() {
				target := choices.Target(runtime)
				if target != w.choices.Target(runtime) {
					changed[runtime] = true
					w.mu.Lock()
					delete(w.models, target)
					delete(w.models, w.choices.Target(runtime))
					w.mu.Unlock()
					if err := w.runs.ResetSummaryRetries(ctx, runtime); err != nil {
						return err
					}
				}
			}
		}
	}

	now := w.opts.Now()
	// Taken before the runs are read: a job that finishes meanwhile leaves what is
	// read of its run out of date.
	w.mu.Lock()
	busy := map[string]bool{}
	for id := range w.active {
		busy[id] = true
	}
	opened := slices.Clone(w.opened)
	w.mu.Unlock()
	live, err := w.runs.Live(ctx)
	if err != nil {
		return err
	}
	ended, err := w.runs.Unsummarized(ctx)
	if err != nil {
		return err
	}
	// Synced conversations are read from history without starting a local model.
	live = slices.DeleteFunc(live, func(run runs.Run) bool { return run.Remote != nil })
	ended = slices.DeleteFunc(ended, func(run runs.Run) bool { return run.Remote != nil })
	if !now.Before(w.nextCheck) {
		w.nextCheck, w.spare = now.Add(interval), true
		w.Recheck()
		clear(w.due)
		for _, run := range live {
			w.due[run.ID] = true
		}
	}
	for _, run := range ended {
		if choices.Target(run.Runtime).Backend == "" {
			continue
		}
		if err := w.supersede(ctx, run); err != nil {
			return err
		}
	}

	w.choices = choices
	var queue, asked, rest []runs.Run
	skipped := map[string]bool{}
	for _, run := range ended {
		if choices.Target(run.Runtime).Backend == "" {
			if !skipped[run.Runtime] {
				// An enabling PUT and card open may have happened since
				// the queue was read. Never undo that request.
				err := w.opts.Store.WithSummarization(ctx, func(current board.Summarization) error {
					if current.Target(run.Runtime).Backend != "" {
						return nil
					}
					return w.runs.SkipSummaries(ctx, run.Runtime)
				})
				if err != nil {
					return err
				}
				skipped[run.Runtime] = true
			}
			continue
		}
		switch {
		case run.SummaryWork.Stage == "" && run.SummaryWork.Tries < maxTries:
			queue = append(queue, run)
		case slices.Contains(opened, run.CardID):
			asked = append(asked, run)
		case run.SummaryWork.Tries < maxTries:
			rest = append(rest, run)
		}
	}
	for _, run := range live {
		retry := run.SummaryStatus == runs.SummaryFailed && run.SummaryWork.Tries < maxTries
		if choices.Target(run.Runtime).Backend == "" {
			delete(w.due, run.ID)
			continue
		}
		if changed[run.Runtime] {
			w.due[run.ID] = true
		}
		if w.due[run.ID] || retry {
			queue = append(queue, run)
		}
	}
	urgent := len(queue)
	// The newest runs of the card opened last come first.
	slices.Reverse(asked)
	slices.SortStableFunc(asked, func(a, b runs.Run) int {
		return slices.Index(opened, a.CardID) - slices.Index(opened, b.CardID)
	})
	queue = append(queue, asked...)
	wanted := len(queue)
	if len(opened) > 0 && w.spare {
		slices.Reverse(rest)
		queue = append(queue, rest...)
	}
	var errs []error
	for i, run := range queue {
		limit := maxActive
		if i >= urgent {
			limit = 1
		}
		if w.working() >= limit {
			break
		}
		if busy[run.ID] || now.Before(run.SummaryWork.RetryAt) {
			continue
		}
		target := choices.Target(run.Runtime)
		// One pending lookup per target. A slow or missing CLI must
		// leave room for work on another backend.
		w.mu.Lock()
		cached := w.models[target]
		if cached != nil && !cached.until.IsZero() && !now.Before(cached.until) {
			cached = nil
		}
		blocked := cached != nil && cached.model.Generate == nil
		w.mu.Unlock()
		if blocked {
			continue
		}
		started, err := w.begin(ctx, run, target, cached, i >= wanted)
		if err != nil {
			errs = append(errs, err)
		}
		if started {
			busy[run.ID] = true
			if i >= wanted {
				w.spare = false
				break
			}
		}
	}
	return errors.Join(errs...)
}

func (w *Worker) working() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.active)
}

// supersede stops a periodic summary of a run that has since ended with more to
// say. The final one then takes its place.
func (w *Worker) supersede(ctx context.Context, run runs.Run) error {
	w.mu.Lock()
	j := w.active[run.ID]
	w.mu.Unlock()
	if j == nil || !j.live || j.current {
		return nil
	}
	c, err := w.read(ctx, run.ID, j.seq)
	if err != nil {
		return err
	}
	j.current = true
	if c.fresh > 0 {
		j.cancel()
	}
	return nil
}

// read folds a run's own record, counting what came after mark.
func (w *Worker) read(ctx context.Context, runID string, mark int64) (conversation, error) {
	f := newFolder(mark)
	for {
		after := f.seq
		events, err := w.runs.Events(ctx, runID, runs.Page{After: &after})
		if err != nil {
			return conversation{}, err
		}
		for _, ev := range events {
			f.add(ev)
		}
		if len(events) < runs.MaxPage {
			return f.done(), nil
		}
	}
}

// begin starts a run's summary if it needs one, and otherwise settles it.
func (w *Worker) begin(ctx context.Context, run runs.Run, target board.SummaryTarget, cached *discovery, spare bool) (bool, error) {
	var mark int64
	if run.Summary != nil {
		mark = run.Summary.Seq
	}
	c, err := w.read(ctx, run.ID, mark)
	if err != nil {
		return false, err
	}
	if run.Live() && c.fresh <= threshold {
		delete(w.due, run.ID)
		return false, w.runs.SetSummaryStatus(ctx, run.ID, "")
	}
	// An empty run has no summary, and one that is up to date keeps it.
	if c.fresh == 0 {
		return false, w.runs.FinishSummary(ctx, run.ID)
	}
	// What a live run adds meanwhile waits for the next check.
	delete(w.due, run.ID)
	jobCtx, cancel := context.WithCancel(ctx)
	j := &job{runtime: run.Runtime, target: target, live: run.Live(), seq: c.seq, cancel: cancel}
	w.mu.Lock()
	w.active[run.ID] = j
	lookup := cached == nil
	if lookup {
		cached = &discovery{}
		w.models[target] = cached
	}
	w.mu.Unlock()
	w.jobs.Go(func() {
		defer cancel()
		var err error
		if lookup {
			err = w.discover(jobCtx, target, cached)
		}
		if err == nil {
			err = w.generate(jobCtx, run, j, cached.model, c.transcript())
		} else {
			w.mu.Lock()
			if j.live {
				w.retryLive = append(w.retryLive, run.ID)
			}
			w.retrySpare = w.retrySpare || spare
			w.mu.Unlock()
			if errors.Is(err, ErrUnavailable) || jobCtx.Err() != nil {
				err = nil
			}
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(w.active, run.ID)
		if err != nil {
			w.failures = append(w.failures, fmt.Errorf("run %s: %w", run.ID, err))
		}
	})
	return true, nil
}

// discover publishes a model or a negative result. An entry with no expiry
// is still being looked up. A recheck can detach it while the CLI runs.
func (w *Worker) discover(ctx context.Context, target board.SummaryTarget, entry *discovery) error {
	model, err := w.opts.Select(ctx, target)
	now := w.opts.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	if ctx.Err() != nil {
		if w.models[target] == entry {
			delete(w.models, target)
		}
		return ctx.Err()
	}
	if err != nil {
		entry.until = now.Add(unavailableFor)
		return err
	}
	entry.model, entry.until = model, now.Add(interval)
	return nil
}

// generate makes and stores one summary. A failure keeps the last good one.
func (w *Worker) generate(ctx context.Context, run runs.Run, j *job, model Model, transcript string) error {
	// Discovery may have outlasted the choice that requested it.
	var current bool
	err := w.opts.Store.WithSummarization(ctx, func(choices board.Summarization) error {
		current = choices.Target(run.Runtime) == j.target
		if !current {
			return nil
		}
		return w.runs.SetSummaryStatus(ctx, run.ID, runs.SummaryGenerating)
	})
	if ctx.Err() != nil {
		return w.runs.SetSummaryStatus(context.WithoutCancel(ctx), run.ID, "")
	}
	if err != nil || !current {
		return err
	}
	text, err := model.Generate(ctx, Request{Live: j.live, Transcript: transcript})
	// What is recorded now must outlast a shutdown.
	store := context.WithoutCancel(ctx)
	return w.opts.Store.WithSummarization(store, func(choices board.Summarization) error {
		if ctx.Err() != nil || choices.Target(j.runtime) != j.target {
			return w.runs.SetSummaryStatus(store, run.ID, "")
		}
		return w.record(store, run, j, model, text, err)
	})
}

func (w *Worker) record(store context.Context, run runs.Run, j *job, model Model, text string, err error) error {
	if err == nil {
		text, err = clean(text)
	}
	if err != nil {
		w.mu.Lock()
		delete(w.models, j.target)
		w.mu.Unlock()
		retry := w.opts.Now().Add(backoff(run.SummaryWork.Tries + 1))
		return errors.Join(err, w.runs.FailSummary(store, run.ID, j.live, retry))
	}
	err = w.runs.SetSummary(store, run.ID, runs.Summary{Text: text, Model: model.ID, Seq: j.seq})
	if errors.Is(err, runs.ErrConflict) {
		// A summary of more of the record is already there.
		return w.runs.SetSummaryStatus(store, run.ID, "")
	}
	if err != nil || j.live {
		return err
	}
	return w.runs.FinishSummary(store, run.ID)
}
