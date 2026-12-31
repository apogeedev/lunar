package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/notify"
	"github.com/apogeedev/lunar/internal/runs"
)

// registerRuns serves the runs to the app page only. Every call about one run
// names it, so a stale page never reaches a later run of the same card.
// Starting a run and acting on one are in registerInteraction. opened is called
// with the card whose history is read.
func registerRuns(mux *http.ServeMux, app appSession, store *board.Store, agents *runs.Manager, control *launch.Controller, opened func(cardID string)) {
	mux.HandleFunc("GET /api/runs", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		out, err := liveRuns(r.Context(), store, agents, control)
		if err != nil {
			writeError(w, err)
			return
		}
		interrupted, err := agents.Interrupted(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Runs        []liveRun  `json:"runs"`
			Interrupted []runs.Run `json:"interrupted,omitempty"`
		}{out, interrupted})
	}))
	// The card's latest run, for reading its record after it has ended; null if
	// it never had one. With ?key=, the run that launch key made instead, so a
	// page that lost a launch's response can learn what became of it.
	mux.HandleFunc("GET /api/cards/{id}/run", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var run runs.Run
		var err error
		if key := r.URL.Query().Get("key"); key != "" {
			run, err = agents.ByKey(r.Context(), r.PathValue("id"), key)
		} else {
			run, err = agents.Latest(r.Context(), r.PathValue("id"))
		}
		if errors.Is(err, runs.ErrNotFound) {
			writeJSON(w, http.StatusOK, nil)
			return
		}
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, run)
	}))
	events := func(w http.ResponseWriter, r *http.Request) {
		page, err := eventPage(r)
		if err != nil {
			writeError(w, runs.ErrInvalid)
			return
		}
		events, err := agents.Events(r.Context(), r.PathValue("run"), page)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"events": events})
	}
	mux.HandleFunc("GET /api/runs/{run}/events", app.guarded(events))
	// A card's history, a page at a time: ?limit= ended runs, those following
	// ?before=, which is the next of an earlier page.
	mux.HandleFunc("GET /api/cards/{id}/runs", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		query, limit := r.URL.Query(), 0
		if query.Has("limit") {
			n, err := strconv.Atoi(query.Get("limit"))
			if err != nil || n <= 0 {
				writeError(w, runs.ErrInvalid)
				return
			}
			limit = n
		}
		history, err := agents.History(r.Context(), r.PathValue("id"), query.Get("before"), limit)
		if err != nil {
			writeError(w, err)
			return
		}
		if history.Total > 0 {
			opened(r.PathValue("id"))
		}
		choices, err := store.Summarization(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}
		type entry struct {
			runs.Entry
			SummaryDisabled bool `json:"summaryDisabled,omitempty"`
		}
		out := make([]entry, len(history.Runs))
		for i, run := range history.Runs {
			out[i].Entry = run
			if slices.Contains(board.SummaryRuntimes(), run.Runtime) {
				out[i].SummaryDisabled = choices.Target(run.Runtime).Backend == ""
			}
		}
		writeJSON(w, http.StatusOK, struct {
			Runs []entry `json:"runs"`
			runs.History
		}{out, history})
	}))
	// One exact run of a card with the segments it descends from. An unknown run
	// and another card's are both not found. A broken ancestry leaves the run
	// itself readable. An ancestor's inherited events are those before through+1.
	mux.HandleFunc("GET /api/cards/{id}/runs/{run}", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		run, err := agents.CardRun(r.Context(), r.PathValue("id"), r.PathValue("run"))
		if err != nil {
			writeError(w, err)
			return
		}
		ancestry, err := agents.Ancestry(r.Context(), run.CardID, run.ID)
		broken := errors.Is(err, runs.ErrLineage)
		if err != nil && !broken {
			writeError(w, err)
			return
		}
		if broken {
			ancestry = []runs.Segment{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"run": run, "ancestry": ancestry, "ancestryBroken": broken})
	}))
	mux.HandleFunc("GET /api/cards/{id}/runs/{run}/events", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		if _, err := agents.CardRun(r.Context(), r.PathValue("id"), r.PathValue("run")); err != nil {
			writeError(w, err)
			return
		}
		events(w, r)
	}))

}

// liveRun is a live run as the page reads it.
type liveRun struct {
	runs.Run
	runs.Activity
	QuestionIDs  []string          `json:"questionIds,omitempty"`
	Notification *notify.RemoteRun `json:"notification,omitempty"`
}

// liveRuns are the live runs with what each is doing, as /api/runs serves them
// and the Mac app's notifications follow them.
func liveRuns(ctx context.Context, store *board.Store, agents *runs.Manager, control *launch.Controller) ([]liveRun, error) {
	live, err := agents.Live(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]liveRun, len(live))
	var machineNames map[string]string
	for i, run := range live {
		activity, err := agents.Activity(ctx, run)
		if err != nil {
			return nil, err
		}
		// A launch waiting at folder trust, or at a screen Lunar has no
		// control for, needs the user.
		blocked, _ := control.Blocked(run)
		trust := control.TrustOf(run)
		if trust != nil || blocked != "" && activity.State == runs.ActivityStarting {
			activity.State = runs.ActivityAttention
		}
		var notice *notify.RemoteRun
		var questionIDs []string
		if run.Remote != nil {
			if machineNames == nil {
				machineNames, err = notificationMachineNames(ctx, store)
				if err != nil {
					return nil, err
				}
			}
			notice, err = remoteNotification(ctx, agents, run, activity, trust, machineNames[run.Remote.Machine])
			if err != nil {
				return nil, err
			}
			for _, question := range run.Remote.Prompts.AsyncQuestions() {
				questionIDs = append(questionIDs, question.ID)
			}
		} else {
			open, err := agents.Questions(ctx, run.ID)
			if err != nil {
				return nil, err
			}
			for _, question := range open {
				var payload struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal(question.Payload, &payload); err != nil {
					return nil, err
				}
				if payload.ID != "" {
					questionIDs = append(questionIDs, payload.ID)
				}
			}
		}
		out[i] = liveRun{Run: run, Activity: activity, QuestionIDs: questionIDs, Notification: notice}
	}
	return out, nil
}

// eventPage reads the optional after, before and limit query parameters.
func eventPage(r *http.Request) (runs.Page, error) {
	var page runs.Page
	query := r.URL.Query()
	for _, name := range []string{"after", "from", "before", "limit"} {
		if !query.Has(name) {
			continue
		}
		n, err := strconv.ParseInt(query.Get(name), 10, 64)
		if err != nil || n < 0 {
			return page, runs.ErrInvalid
		}
		switch name {
		case "after":
			page.After = &n
		case "from":
			page.From = n
		case "before":
			page.Before = n
		case "limit":
			page.Limit = int(min(n, runs.MaxPage))
		}
	}
	return page, nil
}
