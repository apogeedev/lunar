package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/folderpick"
	"github.com/apogeedev/lunar/internal/runs"
)

// registerSettings serves profile settings and registered folders.
// A folder enters only through the native chooser: no request names a
// path. Directories on SSH machines are apart from them, in ssh_api.go.
func registerSettings(mux *http.ServeMux, store *board.Store, agents *runs.Manager, picker folderPicker) {
	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		settings, err := store.Settings(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, settings)
	})
	mux.HandleFunc("PUT /api/settings/summarization", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Summarization board.Summarization `json:"summarization"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
		if dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF {
			writeError(w, board.ErrInvalid)
			return
		}
		// A run can end between worker ticks, even in another process.
		ctx := r.Context()
		err := store.SetSummarization(ctx, in.Summarization, func(old board.Summarization) error {
			for _, runtime := range board.SummaryRuntimes() {
				before, after := old.Target(runtime), in.Summarization.Target(runtime)
				if before == after {
					continue
				}
				if before.Backend == "" || after.Backend == "" {
					if err := agents.SkipSummaries(ctx, runtime); err != nil {
						return err
					}
				}
				if err := agents.ResetSummaryRetries(ctx, runtime); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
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
