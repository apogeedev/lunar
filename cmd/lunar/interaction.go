package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

// registerInteraction serves launching a run and acting on one, to the app page
// only.
func registerInteraction(mux *http.ServeMux, app appSession, control *launch.Controller) {
	// read decodes a bounded body, which may carry a whole prompt.
	read := func(w http.ResponseWriter, r *http.Request, v any) bool {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCardBytes)).Decode(v); err != nil {
			writeError(w, runs.ErrInvalid)
			return false
		}
		return true
	}
	view := func(w http.ResponseWriter, ctx context.Context, runID string) {
		v, err := control.View(ctx, runID)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, v)
	}
	mux.HandleFunc("POST /api/cards/{id}/run", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in launch.Request
		if !read(w, r, &in) {
			return
		}
		in.CardID = r.PathValue("id")
		run, err := control.Launch(r.Context(), in)
		// The card's live run is told apart from the one asked for.
		if errors.Is(err, runs.ErrCardBusy) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "card_busy", "run": run})
			return
		}
		// A run was reserved but did not start; the card and prompt are intact.
		if err != nil && run.ID != "" &&
			(errors.Is(err, launch.ErrRemoteLaunch) || run.Remote == nil && !errors.Is(err, runs.ErrConflict)) {
			log.Print("lunar: launch: ", err)
			status, code := http.StatusBadGateway, "launch_failed"
			switch {
			case errors.Is(err, runs.ErrNoDirectory):
				status, code = http.StatusUnprocessableEntity, "folder_unavailable"
			case errors.Is(err, runs.ErrNoRuntime):
				status, code = http.StatusUnprocessableEntity, "runtime_missing"
			case errors.Is(err, runs.ErrNoTmux):
				status, code = http.StatusServiceUnavailable, "tmux_missing"
			}
			writeJSON(w, status, map[string]any{"error": code, "run": run})
			return
		}
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, run)
	}))
	mux.HandleFunc("POST /api/runs/{run}/end", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		run, err := control.End(r.Context(), r.PathValue("run"))
		var offer *launch.OrphanOffer
		var refusal *remote.Error
		switch {
		case errors.As(err, &offer):
			writeJSON(w, http.StatusConflict, map[string]any{"error": "remote_orphan_offer", "offer": offer, "run": run})
		case errors.As(err, &refusal):
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "remote_stop_refused", "code": refusal.Code, "run": run})
		case err != nil:
			writeError(w, err)
		default:
			writeJSON(w, http.StatusOK, run)
		}
	}))
	mux.HandleFunc("POST /api/runs/{run}/end/orphan", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Decision string `json:"decision"`
		}
		if !read(w, r, &in) {
			return
		}
		switch in.Decision {
		case "yes", "no", "dismiss":
			run, err := control.ResolveOrphanOffer(r.Context(), r.PathValue("run"), in.Decision == "yes")
			if err != nil {
				writeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, run)
		default:
			writeError(w, runs.ErrInvalid)
		}
	}))
	mux.HandleFunc("GET /api/runs/{run}/interaction", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		view(w, r.Context(), r.PathValue("run"))
	}))
	mux.HandleFunc("POST /api/runs/{run}/trust", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Request  string `json:"request"`
			Decision string `json:"decision"`
		}
		if !read(w, r, &in) {
			return
		}
		var err error
		switch in.Decision {
		case "trust":
			err = control.Trust(r.Context(), r.PathValue("run"), in.Request)
		case "cancel":
			_, err = control.CancelLaunch(r.Context(), r.PathValue("run"), in.Request)
		default:
			err = runs.ErrInvalid
		}
		if err != nil {
			writeError(w, err)
			return
		}
		view(w, r.Context(), r.PathValue("run"))
	}))
	mux.HandleFunc("PUT /api/runs/{run}/queue", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in launch.Input
		if !read(w, r, &in) {
			return
		}
		if err := control.Send(r.Context(), r.PathValue("run"), in); err != nil {
			writeError(w, err)
			return
		}
		view(w, r.Context(), r.PathValue("run"))
	}))
	// Withdraws a queued input, or dismisses an unresolved one, returning its
	// text for the composer. The op parameter makes a retry safe.
	mux.HandleFunc("DELETE /api/runs/{run}/inputs/{input}", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		in, err := control.Cancel(r.Context(), r.PathValue("run"), r.PathValue("input"), r.URL.Query().Get("op"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, in)
	}))
	mux.HandleFunc("POST /api/runs/{run}/interrupt", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Request      string `json:"request"`
			UnlessQueued bool   `json:"unlessQueued"`
		}
		if !read(w, r, &in) {
			return
		}
		interrupt := control.Interrupt
		if in.UnlessQueued {
			interrupt = control.InterruptUnlessQueued
		}
		if err := interrupt(r.Context(), r.PathValue("run"), in.Request); err != nil {
			writeError(w, err)
			return
		}
		view(w, r.Context(), r.PathValue("run"))
	}))
	mux.HandleFunc("POST /api/runs/{run}/requests/{request}", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in launch.Answer
		if !read(w, r, &in) {
			return
		}
		if err := control.Respond(r.Context(), r.PathValue("run"), r.PathValue("request"), in); err != nil {
			writeError(w, err)
			return
		}
		view(w, r.Context(), r.PathValue("run"))
	}))
}
