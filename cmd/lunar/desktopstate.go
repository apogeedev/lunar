package main

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/apogeedev/lunar/internal/desktopstate"
)

// maxStateBytes bounds a change of the desktop state: a text at its limit, whose
// characters JSON may escape with up to six bytes each, and what goes with it.
const maxStateBytes = 6*desktopstate.MaxText + 64<<10

// registerDesktopState serves the page of the Mac app, and only that, its
// records and the notification preferences. A browser has no state.
func registerDesktopState(mux *http.ServeMux, app appSession, state *desktopstate.Store) {
	if state == nil {
		return
	}
	decode := func(w http.ResponseWriter, r *http.Request, v any) bool {
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxStateBytes)).Decode(v)
		if tooLarge := new(http.MaxBytesError); errors.As(err, &tooLarge) {
			writeError(w, desktopstate.ErrTooLarge)
			return false
		}
		if err != nil {
			writeError(w, desktopstate.ErrInvalid)
			return false
		}
		return true
	}
	// Not a GET: it ends the saving of an earlier page.
	mux.HandleFunc("POST /api/desktop/state/open", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		page, records, err := state.OpenPage(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"page": page, "records": records})
	}))
	mux.HandleFunc("PUT /api/desktop/state", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var change desktopstate.Change
		if !decode(w, r, &change) {
			return
		}
		if err := state.Save(r.Context(), change); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("GET /api/desktop/notifications", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		prefs, err := state.Notifications(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, prefs)
	}))
	mux.HandleFunc("PUT /api/desktop/notifications", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		// Both are named, so that a missing one is not taken for off.
		var in struct{ Input, Finish *bool }
		if !decode(w, r, &in) {
			return
		}
		if in.Input == nil || in.Finish == nil {
			writeError(w, desktopstate.ErrInvalid)
			return
		}
		if err := state.SetNotifications(r.Context(), desktopstate.Notifications{Input: *in.Input, Finish: *in.Finish}); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
}
