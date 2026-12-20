package main

import (
	"encoding/json"
	"net/http"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/fileopen"
	"github.com/apogeedev/lunar/internal/runs"
)

// registerFiles opens the local files that Markdown links to, for the app page
// only. The page names the link's target and the run it is from, if any, never a
// folder: the run's own and the registered ones are allowed, and a relative target
// starts from the run's own. A remote run's links name files on its machine, so
// none of them is opened here, not even one under a registered folder.
func registerFiles(mux *http.ServeMux, app appSession, store *board.Store, agents *runs.Manager, opener *fileopen.Opener) {
	mux.HandleFunc("POST /api/files/open", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Target string `json:"target"`
			Run    string `json:"run"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes)).Decode(&in); err != nil {
			writeError(w, board.ErrInvalid)
			return
		}
		var base string
		var roots []string
		if in.Run != "" {
			run, err := agents.Run(r.Context(), in.Run)
			if err != nil {
				writeError(w, err)
				return
			}
			if run.Remote != nil {
				writeError(w, runs.ErrRemote)
				return
			}
			base = run.Cwd
			roots = append(roots, base)
		}
		settings, err := store.Settings(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}
		for _, folder := range settings.Folders {
			if folder.Available {
				roots = append(roots, folder.Path)
			}
		}
		if err := opener.Open(r.Context(), in.Target, base, roots); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
}
