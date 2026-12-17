package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"

	"github.com/apogeedev/lunar/internal/desktopstate"
	"github.com/apogeedev/lunar/internal/notify"
)

// maxStateBytes bounds a change of the desktop state: a text at its limit, whose
// characters JSON may escape with up to six bytes each, and what goes with it.
const maxStateBytes = 6*desktopstate.MaxText + 64<<10

// registerDesktopState serves the page of the Mac app, and only that, its
// records, the notification preferences and the system's permission for them. A
// browser has no state.
func registerDesktopState(mux *http.ServeMux, app appSession, state *desktopstate.Store, mac *macApp) {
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
	var notifier notify.Notifier
	if mac != nil {
		notifier = mac.Notifier
	}
	// What the system allows. Asked only on the person's click, by POST.
	permission := func(r *http.Request, ask bool) notify.Permission {
		if notifier == nil {
			return notify.Unsupported
		}
		read := notifier.Permission
		if ask {
			read = notifier.Request
		}
		p, err := read(r.Context())
		if err != nil {
			// Unknown: the page shows the switches as they are stored, and says
			// that the system does not allow them.
			fmt.Fprintln(os.Stderr, "lunar: notification permission:", err)
			return notify.Undecided
		}
		return p
	}
	mux.HandleFunc("GET /api/desktop/notifications", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		prefs, err := state.Notifications(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			desktopstate.Notifications
			Permission notify.Permission `json:"permission"`
		}{prefs, permission(r, false)})
	}))
	// Asks the system for permission, which may show its question, and answers
	// with what it allows then. The page calls it on the click of a switch only.
	mux.HandleFunc("POST /api/desktop/notifications/permission", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"permission": permission(r, true)})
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
