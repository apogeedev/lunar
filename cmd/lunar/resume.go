package main

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

// registerResume serves continuing an ended run of a card, to the app page
// only. Every call names the card and the run, and the server checks that the
// run is that card's: another card's run is as unknown as one that does not
// exist, and none of these reads or starts anything for it.
func registerResume(mux *http.ServeMux, app appSession, agents *runs.Manager, control *launch.Controller) {
	// What the run can be continued with now.
	mux.HandleFunc("GET /api/cards/{id}/runs/{run}/resume", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		options, err := control.Resumable(r.Context(), r.PathValue("id"), r.PathValue("run"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, options)
	}))
	mux.HandleFunc("GET /api/cards/{id}/runs/{run}/resume/catalog", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		catalog, permission, err := control.ContinuationCatalog(r.Context(), r.PathValue("id"), r.PathValue("run"))
		if err != nil {
			writeResumeError(w, r, agents, r.PathValue("id"), runs.Run{}, err)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			remote.Readiness
			Permission board.PermissionMode `json:"permission"`
		}{catalog, permission})
	}))
	// Which earlier conversation a handoff to ?runtime= would make available,
	// without its text: the segments, their size and what the budget leaves out.
	mux.HandleFunc("GET /api/cards/{id}/runs/{run}/briefing", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		runtime := r.URL.Query().Get("runtime")
		if runtime == "" {
			writeError(w, runs.ErrInvalid)
			return
		}
		b, err := control.Briefing(r.Context(), r.PathValue("id"), r.PathValue("run"), runtime)
		if err != nil {
			writeResumeError(w, r, agents, r.PathValue("id"), runs.Run{}, err)
			return
		}
		writeJSON(w, http.StatusOK, b)
	}))
	mux.HandleFunc("POST /api/cards/{id}/runs/{run}/resume", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			TargetID board.TargetID `json:"targetId"`
			Key      string         `json:"key"`
			Mode     string         `json:"mode"`
			Runtime  string         `json:"runtime"`
			Model    string         `json:"model"`
			Effort   string         `json:"effort"`
			// Permission is the permission mode the page showed.
			Permission board.PermissionMode `json:"permission"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&in); err != nil {
			writeError(w, runs.ErrInvalid)
			return
		}
		req := launch.Continuation{Key: in.Key, CardID: r.PathValue("id"), SourceID: r.PathValue("run"),
			Runtime: in.Runtime, Model: in.Model, Effort: in.Effort, Permission: in.Permission, TargetID: in.TargetID}
		switch in.Mode {
		case "recovery":
			if in.TargetID != "" || in.Runtime != "" || in.Model != "" || in.Effort != "" || in.Permission != "" {
				writeError(w, runs.ErrInvalid)
				return
			}
			run, err := control.RecoverInterrupted(r.Context(), req.CardID, req.SourceID, req.Key)
			if err != nil {
				writeResumeError(w, r, agents, req.CardID, run, err)
				return
			}
			writeJSON(w, http.StatusOK, run)
			return
		case "native":
			req.Mode = runs.StartNative
		case "handoff":
			req.Mode = runs.StartHandoff
			if in.Runtime == "" || in.Model == "" {
				writeError(w, runs.ErrInvalid)
				return
			}
		default:
			writeError(w, runs.ErrInvalid)
			return
		}
		run, err := control.Continue(r.Context(), req)
		if err != nil {
			writeResumeError(w, r, agents, req.CardID, run, err)
			return
		}
		writeJSON(w, http.StatusOK, run)
	}))
}

// writeResumeError answers a failed continuation with a code the page can act
// on. run is the one Continue returned with the error, if any.
func writeResumeError(w http.ResponseWriter, r *http.Request, agents *runs.Manager, cardID string, run runs.Run, err error) {
	var refusal *remote.Error
	switch {
	case errors.Is(err, launch.ErrContinuationTarget):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "continuation_target_changed"})
	case errors.As(err, &refusal) && (refusal.Code == remote.CodeNoSession ||
		refusal.Code == remote.CodeNoFork || refusal.Code == remote.CodePendingContext):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": refusal.Code})
	case errors.Is(err, runs.ErrCardBusy):
		// The run that holds the card, so that the page can jump to it. A
		// reservation lost to another tab names none, so it is looked up.
		if run.ID == "" || !run.Live() {
			if latest, lerr := agents.Latest(r.Context(), cardID); lerr == nil && latest.Live() {
				run = latest
			}
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": "card_busy", "run": run})
	case errors.Is(err, runs.ErrNotInterrupted):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "not_interrupted"})
	case errors.Is(err, launch.ErrTranscriptUnsettled):
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "transcript_unsettled"})
	case errors.Is(err, launch.ErrRecoveryFailed):
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "launch_failed", "run": run})
	case errors.Is(err, launch.ErrNativeUnavailable):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "native_unavailable"})
	case errors.Is(err, launch.ErrNoContext):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "no_context"})
	case errors.Is(err, runs.ErrLineage):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "lineage_broken"})
	case errors.Is(err, runs.ErrNoDirectory):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "folder_unavailable"})
	case err != nil && run.ID != "" && !errors.Is(err, runs.ErrConflict):
		// A run was reserved but did not start; the source is intact.
		log.Print("lunar: resume: ", err)
		status, code := http.StatusBadGateway, "launch_failed"
		switch {
		case errors.Is(err, runs.ErrNoRuntime):
			status, code = http.StatusUnprocessableEntity, "runtime_missing"
		case errors.Is(err, runs.ErrNoTmux):
			status, code = http.StatusServiceUnavailable, "tmux_missing"
		}
		writeJSON(w, status, map[string]any{"error": code, "run": run})
	default:
		writeError(w, err)
	}
}
