package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/folderpick"
	"github.com/apogeedev/lunar/internal/sshtarget"
)

// registerSettings serves the registered folders and the global permission
// mode. A folder enters only through the native chooser: no request names a
// path.
func registerSettings(mux *http.ServeMux, store *board.Store, picker folderPicker) {
	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		settings, err := store.Settings(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, settings)
	})
	mux.HandleFunc("PUT /api/settings/permission-mode", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Mode board.PermissionMode `json:"mode"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes)).Decode(&in); err != nil {
			writeError(w, board.ErrInvalid)
			return
		}
		if err := store.SetPermissionMode(r.Context(), in.Mode); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	// Waits while the chooser is open. A cancelled choice is not an error.
	mux.HandleFunc("POST /api/folders/pick", func(w http.ResponseWriter, r *http.Request) {
		path, err := picker.Pick(r.Context())
		if errors.Is(err, folderpick.ErrCancelled) || errors.Is(err, context.Canceled) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err != nil {
			writeError(w, err)
			return
		}
		folder, err := store.AddFolder(r.Context(), path)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, folder)
	})
	// Suggestions for an SSH destination: only the literal Host aliases of
	// this server user's OpenSSH configuration, read locally on each request.
	// Nothing else from the configuration is sent, and nothing is run.
	mux.HandleFunc("GET /api/ssh/aliases", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string][]string{"aliases": sshtarget.UserAliases()})
	})
	mux.HandleFunc("DELETE /api/folders/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			writeError(w, board.ErrInvalid)
			return
		}
		if err := store.RemoveFolder(r.Context(), id); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
