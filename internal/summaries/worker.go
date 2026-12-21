// Package summaries keeps a short outcome summary of every run, made by the
// newest Codex Luna model in the background. Nothing else waits for it: without
// Codex there are only no new summaries.
package summaries

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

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

// ErrUnavailable means there is no model to summarize with: Codex is missing,
// unsupported or signed out, or offers no suitable Luna.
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
	Select func(context.Context) (Model, error)
	// Lock is a file that lets one process per data root make summaries.
	Lock string
	// Now is the clock, time.Now by default.
	Now func() time.Time
}

// job is a summary being made of a run's record up to seq.
type job struct {
	live   bool
	seq    int64
	cancel context.CancelFunc
	// current means the run has since ended without adding anything.
	current bool
}

// Worker schedules and makes the summaries of one data root.
type Worker struct {
	runs *runs.Manager
	opts Options
	jobs sync.WaitGroup

	mu       sync.Mutex
	active   map[string]*job
	opened   []string // cards, the latest first
	recheck  bool
	failures []error

	// Only Tick uses these.
	lock      *os.File
	nextCheck time.Time
	due       map[string]bool // live runs the last check has yet to look at
	spare     bool            // one backfill of a card nobody opened may start
	model     *Model          // nil while none is available
	modelTill time.Time       // when to look for a model again
}

// New makes a Worker. It does nothing until Tick.
func New(agents *runs.Manager, opts Options) *Worker {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Worker{runs: agents, opts: opts, active: map[string]*job{}, due: map[string]bool{}}
}

// Opened says that the user is looking at a card, whose older runs then come
// first among those to backfill.
func (w *Worker) Opened(cardID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.opened = append([]string{cardID}, slices.DeleteFunc(w.opened, func(id string) bool { return id == cardID })...)
}

// Recheck says that Codex may have become available, or stopped being so.
func (w *Worker) Recheck() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.recheck = true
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
	if w.recheck {
		w.recheck, w.modelTill = false, time.Time{}
	}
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
		w.nextCheck, w.spare, w.modelTill = now.Add(interval), true, time.Time{}
		clear(w.due)
		for _, run := range live {
			w.due[run.ID] = true
		}
	}
	for _, run := range ended {
		if err := w.supersede(ctx, run); err != nil {
			return err
		}
	}

	var queue, asked, rest []runs.Run
	for _, run := range ended {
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
		if w.working() >= limit || w.model == nil && now.Before(w.modelTill) {
			break
		}
		if busy[run.ID] || now.Before(run.SummaryWork.RetryAt) {
			continue
		}
		started, err := w.begin(ctx, run)
		if err != nil && !errors.Is(err, ErrUnavailable) {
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
func (w *Worker) begin(ctx context.Context, run runs.Run) (bool, error) {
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
	model, err := w.choose(ctx)
	if err != nil {
		return false, err
	}
	if err := w.runs.SetSummaryStatus(ctx, run.ID, runs.SummaryGenerating); err != nil {
		return false, err
	}
	// What a live run adds meanwhile waits for the next check.
	delete(w.due, run.ID)
	jobCtx, cancel := context.WithCancel(ctx)
	j := &job{live: run.Live(), seq: c.seq, cancel: cancel}
	w.mu.Lock()
	w.active[run.ID] = j
	w.mu.Unlock()
	w.jobs.Go(func() {
		defer cancel()
		err := w.generate(jobCtx, run, j, model, c.transcript())
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(w.active, run.ID)
		if err != nil {
			w.failures = append(w.failures, fmt.Errorf("run %s: %w", run.ID, err))
		}
	})
	return true, nil
}

// choose returns the model in use, looking for the newest at each check, after a
// failure and when Codex may have changed.
func (w *Worker) choose(ctx context.Context) (Model, error) {
	now := w.opts.Now()
	if now.Before(w.modelTill) {
		if w.model == nil {
			return Model{}, ErrUnavailable
		}
		return *w.model, nil
	}
	model, err := w.opts.Select(ctx)
	if err != nil {
		w.model, w.modelTill = nil, now.Add(unavailableFor)
		return Model{}, err
	}
	w.model, w.modelTill = &model, now.Add(interval)
	return model, nil
}

// generate makes and stores one summary. A failure keeps the last good one.
func (w *Worker) generate(ctx context.Context, run runs.Run, j *job, model Model, transcript string) error {
	text, err := model.Generate(ctx, Request{Live: j.live, Transcript: transcript})
	// What is recorded now must outlast a shutdown.
	store := context.WithoutCancel(ctx)
	if ctx.Err() != nil {
		// Superseded or shutting down, which is no failure of the run's.
		return w.runs.SetSummaryStatus(store, run.ID, "")
	}
	if err == nil {
		text, err = clean(text)
	}
	if err != nil {
		w.Recheck()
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

// The shape the prompt asks for: up to three lines, each under 25 words.
const (
	maxLines = 3
	maxLine  = 240
	maxWords = 24
)

var errMalformed = errors.New("the summary is not one to three short lines of plain text")

// clean checks a model's answer and returns it with one sentence per line.
func clean(text string) (string, error) {
	if !utf8.ValidString(text) {
		return "", errMalformed
	}
	var lines []string
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		for _, bullet := range []string{"- ", "* ", "• "} {
			line = strings.TrimPrefix(line, bullet)
		}
		if line == "" {
			continue
		}
		if utf8.RuneCountInString(line) > maxLine || len(strings.Fields(line)) > maxWords ||
			strings.ContainsFunc(line, unicode.IsControl) || strings.HasSuffix(line, ":") ||
			!strings.ContainsFunc(line, unicode.IsLetter) || wrapped(line) || sentences(line) > 1 {
			return "", errMalformed
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 || len(lines) > maxLines {
		return "", errMalformed
	}
	return strings.Join(lines, "\n"), nil
}

// abbreviations end in a full stop without ending the sentence, because they
// introduce or join what follows. Words that can also close a sentence, such as
// "etc.", "a.m.", "U.S." or an initial, are left out: a stop after them is
// treated as a sentence boundary, so a valid answer may be rejected and retried
// rather than an answer with too many sentences accepted.
var abbreviations = map[string]bool{
	"approx": true, "cf": true, "dr": true, "e.g": true, "eg": true, "i.e": true, "ie": true,
	"mr": true, "mrs": true, "ms": true, "vs": true, "viz": true,
}

// numbered abbreviations join only a number that follows, as in "no. 5".
var numbered = map[string]bool{"no": true, "nos": true}

// sentences counts the sentences in a line. Every run of . ! ? … (and any
// closing quotes or brackets) followed by a space and more text ends one,
// whatever case the next word starts in, since summaries name commands such as
// "npm" or "git" at the start of a sentence. A ! ? or … directly followed by
// a letter or digit ends one too (see exclaims). A full stop inside a word, as in
// "v1.2.3" or "config.go", or at the end of a path such as "./...", ends
// nothing, nor does a full stop after one of the abbreviations above.
//
// Scripts written without spaces between sentences, such as Chinese or
// Japanese, end one at an ideographic or fullwidth stop like 。！？ whether or
// not a space follows, and at any stop directly followed by such a script's
// text, as in "完成了.测试通过". Other scripts' own terminators, such as । ؟ ။,
// count the same way.
func sentences(line string) int {
	rs := []rune(line)
	n := 1
	for i := 0; i < len(rs); i++ {
		wide := strings.ContainsRune(wideStops, rs[i])
		if !wide && !strings.ContainsRune(stops, rs[i]) {
			continue
		}
		stop := i
		end := i
		for end+1 < len(rs) && strings.ContainsRune(stops+wideStops+closers, rs[end+1]) {
			end++
			wide = wide || strings.ContainsRune(wideStops, rs[end])
		}
		i = end
		next := end + 1
		for next < len(rs) && unicode.IsSpace(rs[next]) {
			next++
		}
		if next >= len(rs) {
			continue
		}
		if !wide && next == end+1 && !unspaced(rs[next]) && !exclaims(rs, stop, next) {
			continue // a stop inside a word
		}
		if stop > 0 && rs[stop-1] == '/' {
			continue
		}
		if rs[stop] == '.' && stop == end && next > end+1 {
			word := strings.ToLower(string(rs[wordStart(rs, stop):stop]))
			if abbreviations[word] || numbered[word] && unicode.IsDigit(rs[next]) {
				continue
			}
		}
		n++
	}
	return n
}

const (
	// stops end a sentence when a space follows.
	stops = ".!?…"
	// wideStops end a sentence even with no space after them.
	wideStops = "。．！？｡︒﹒﹗﹖।॥؟۔።፧፨။།"
	// closers may follow a stop within the same sentence end.
	closers = ")]\"'’”」』）】》〉〕］｝＂＇"
)

// exclaims tells whether a ! ? or … at rs[stop], directly followed by
// rs[next], ends a sentence, as in "Build fixed!Tests pass". Unlike a full
// stop, these do not appear inside version numbers or filenames, so a letter or
// digit straight after one starts the next sentence. A query string such as
// "page?id=3", whose word goes on to carry = or &, is not a boundary.
func exclaims(rs []rune, stop, next int) bool {
	if rs[stop] == '.' || !unicode.IsLetter(rs[next]) && !unicode.IsDigit(rs[next]) {
		return false
	}
	for _, r := range rs[next:] {
		if unicode.IsSpace(r) {
			break
		}
		if r == '=' || r == '&' {
			return false
		}
	}
	return true
}

// unspaced tells whether r belongs to a script that does not separate
// sentences with spaces, so a stop directly before it ends a sentence.
func unspaced(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana)
}

// wordStart finds where the word ending before rs[stop] begins, counting inner
// full stops as part of it, as in "e.g".
func wordStart(rs []rune, stop int) int {
	start := stop
	for start > 0 && (unicode.IsLetter(rs[start-1]) || rs[start-1] == '.') {
		start--
	}
	return start
}

// wrapped tells whether a line carries structure or Markdown around its text,
// such as a JSON array, a quoted string, a tag, a heading, a quote, a table row,
// a code fence or emphasis. Such an answer did not follow the prompt, so what it
// says is not trusted either.
func wrapped(line string) bool {
	// A bullet "* " is already gone, so a leading * or _ opens emphasis.
	for _, start := range []string{"#", ">", "|", "`", "[", "{", "<", `"`, "*", "_"} {
		if strings.HasPrefix(line, start) {
			return true
		}
	}
	// Emphasis may close before or after the sentence's last stop.
	for _, end := range []string{"`", "]", "}", ">", "|", "*", "_"} {
		if strings.HasSuffix(line, end) || strings.HasSuffix(strings.TrimRight(line, ".!?"), end) {
			return true
		}
	}
	return strings.Contains(line, "```") || strings.Contains(line, "**")
}
