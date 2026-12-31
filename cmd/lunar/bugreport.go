package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"text/template"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/desktop"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/summaries"
)

//go:embed bug_report.md
var bugReportText string

var bugReportPrompt = template.Must(template.New("bug_report").Parse(bugReportText))

// bugReport is what the prompt is made of. App is the name of the Mac app, whose
// PageURL is a desktop.Route, and empty for a browser.
type bugReport struct{ App, PageURL, Version, Commit, Description string }

// debugPrefix marks the cards of bug reports on the board. It comes on top of
// board.MaxTitle.
const debugPrefix = "[debug] "

// debugTitle puts debugPrefix before a title that does not start with it. A
// blank title stays as it is, for the store to refuse.
func debugTitle(title string) string {
	if strings.TrimSpace(title) == "" || strings.HasPrefix(title, debugPrefix) {
		return title
	}
	return debugPrefix + title
}

// registerBugReports serves, to the app page only, the making of a card from a
// bug report. The page then starts an agent on the card with the returned prompt,
// as it starts any other run.
func registerBugReports(mux *http.ServeMux, app appSession, store *board.Store, control *launch.Controller, titles *titler, mac *macApp) {
	mux.HandleFunc("POST /api/bug-reports", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Report  string `json:"report"`
			URL     string `json:"url"`
			Runtime string `json:"runtime"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCardBytes)).Decode(&in)
		if tooLarge := new(http.MaxBytesError); errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "too_large"})
			return
		}
		if err != nil || strings.TrimSpace(in.Report) == "" {
			writeError(w, board.ErrInvalid)
			return
		}
		about := bugReport{PageURL: in.URL, Version: Version, Commit: buildCommit(), Description: in.Report}
		if mac != nil {
			about.App, about.PageURL = mac.Name, desktop.Route(in.URL)
		}
		if about.PageURL == "" {
			about.PageURL = "<unknown>"
		}
		from := about.PageURL
		if mac != nil {
			from += " in the Mac app " + mac.Name
		}
		var text strings.Builder
		if err := bugReportPrompt.Execute(&text, about); err != nil {
			writeError(w, err)
			return
		}
		// Whatever the launch would refuse is refused before there is a card.
		prompt, err := control.Prompt(in.Runtime, text.String())
		if err != nil {
			writeError(w, err)
			return
		}
		// The page sends the prompt back to start the run, under the same limit.
		if !launchFits(prompt) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "too_large"})
			return
		}
		card, err := store.CreateCard(r.Context(), "", debugTitle(board.Title(in.Report)),
			fmt.Sprintf("%s\n\nReported from %s on lunar %s (commit %s).", in.Report, from, about.Version, about.Commit))
		if err != nil {
			writeError(w, err)
			return
		}
		titles.start(card, in.Runtime, in.Report)
		writeJSON(w, http.StatusCreated, map[string]any{"card": card, "prompt": prompt})
	}))
}

// launchFits reports whether a run request carrying prompt fits in the body
// limit of POST /api/cards/{id}/run. The prompt is counted as JSON encodes it,
// which escapes at least as much as the page's JSON.stringify, and the other
// fields, a key and a selection, are given maxRequestBytes: the page keeps them
// within it (LAUNCH_FIELDS in bug-report.js), before this and on every retry.
func launchFits(prompt string) bool {
	encoded, err := json.Marshal(prompt)
	return err == nil && len(encoded)+maxRequestBytes <= maxCardBytes
}

type makeTitle func(context.Context, board.SummaryTarget, string) (string, error)

// titler replaces the first titles of bug report cards with generated ones, in
// the background. One that cannot be made is not tried again.
type titler struct {
	store *board.Store
	make  makeTitle

	ctx  context.Context
	stop context.CancelFunc
	mu   sync.Mutex // orders start and Close
	jobs sync.WaitGroup
}

func newTitler(store *board.Store, make makeTitle) *titler {
	ctx, stop := context.WithCancel(context.Background())
	return &titler{store: store, make: make, ctx: ctx, stop: stop}
}

// start makes a title from the report for its card, unless the card has been
// given another one by then.
func (t *titler) start(card board.Card, runtime, report string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ctx.Err() != nil {
		return
	}
	choices, err := t.store.Summarization(t.ctx)
	if err != nil {
		log.Print("lunar: read title settings: ", err)
		return
	}
	target := choices.Target(runtime)
	if target.Backend == "" {
		return
	}
	t.jobs.Go(func() {
		title, err := t.make(t.ctx, target, report)
		if err == nil {
			err = t.store.Retitle(t.ctx, card.ID, card.Title, debugTitle(title))
		}
		if err != nil && t.ctx.Err() == nil && !errors.Is(err, summaries.ErrUnavailable) {
			log.Print("lunar: title of a bug report: ", err)
		}
	})
}

// Close stops the titles being made and waits until nothing of them runs.
func (t *titler) Close() {
	t.mu.Lock()
	t.stop()
	t.mu.Unlock()
	t.jobs.Wait()
}
