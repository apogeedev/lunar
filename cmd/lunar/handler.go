package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/desktopstate"
	"github.com/apogeedev/lunar/internal/fileopen"
	"github.com/apogeedev/lunar/internal/folderpick"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/onboarding"
	"github.com/apogeedev/lunar/internal/profile"
	"github.com/apogeedev/lunar/internal/remote/connmgr"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/runtimes"
)

// maxRequestBytes bounds a request body, and maxCardBytes that of a new card,
// which carries a whole prompt.
const (
	maxRequestBytes = 4 << 10
	maxCardBytes    = 1 << 20
)

// embeddedWeb is the page built into the executable.
func embeddedWeb() (fs.FS, error) { return fs.Sub(webFiles, "web") }

// newHandler is newWebHandler with the embedded page.
func newHandler(store *board.Store, detect func(context.Context) runtimes.Snapshot, flows *onboarding.Controller, opts runtimes.Options, agents *runs.Manager, picker folderPicker, opener *fileopen.Opener, control *launch.Controller, opened func(cardID string), titles *titler) (http.Handler, error) {
	web, err := embeddedWeb()
	if err != nil {
		return nil, err
	}
	return newWebHandler(web, store, detect, flows, opts, agents, picker, opener, control, opened, titles, nil, nil, nil)
}

// newWebHandler serves the web assets, with the Overview at "/", and the
// board and runtime APIs under /api/. Requests must name a loopback host, and cross-origin
// writes are refused. opened is told which card's history is being read, and titles
// names the cards of bug reports. mac and state are nil in a browser.
// Without ssh there are no SSH machines.
func newWebHandler(web fs.FS, store *board.Store, detect func(context.Context) runtimes.Snapshot, flows *onboarding.Controller, opts runtimes.Options, agents *runs.Manager, picker folderPicker, opener *fileopen.Opener, control *launch.Controller, opened func(cardID string), titles *titler, mac *macApp, state *desktopstate.Store, ssh *sshAccess) (http.Handler, error) {
	// Without it, "/" would list the files.
	if _, err := fs.Stat(web, "index.html"); err != nil {
		return nil, fmt.Errorf("web page: %w", err)
	}

	mux := http.NewServeMux()
	mux.Handle("GET /", pageHandler(web))
	mux.HandleFunc("GET /api/board", func(w http.ResponseWriter, r *http.Request) {
		b, err := store.Read(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, b)
	})
	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"version": Version, "commit": buildCommit()})
	})
	// Runtime probes run per request and are bounded by their timeout, so a
	// slow CLI never delays the board, which is a separate endpoint.
	mux.HandleFunc("GET /api/runtimes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, detect(r.Context()))
	})
	app := newAppSession()
	registerOnboarding(mux, app, flows, opts, mac)
	registerRuns(mux, app, store, agents, control, opened)
	registerInteraction(mux, app, control)
	registerBugReports(mux, app, store, control, titles, mac)
	registerResume(mux, app, agents, control)
	registerSettings(mux, store, agents, picker)
	registerSSH(mux, app, ssh, mac)
	registerFiles(mux, app, store, agents, opener)
	registerRemoteFiles(mux, app, agents, ssh, homeDownloads)
	registerDesktopState(mux, app, state, mac)
	registerProfiles(mux, app, mac)
	registerUpdates(mux, app, mac)
	mux.HandleFunc("POST /api/projects", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes)).Decode(&in); err != nil {
			writeError(w, board.ErrInvalid)
			return
		}
		p, err := store.CreateProject(r.Context(), in.Name)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]string{"slug": p.Slug, "name": p.Label})
	})
	mux.HandleFunc("DELETE /api/projects/{slug}", func(w http.ResponseWriter, r *http.Request) {
		if err := store.RemoveProject(r.Context(), r.PathValue("slug")); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/projects/{slug}/move", func(w http.ResponseWriter, r *http.Request) {
		// An empty before means last, so a missing one is refused.
		var in struct {
			Before *string `json:"before"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes)).Decode(&in); err != nil || in.Before == nil {
			writeError(w, board.ErrInvalid)
			return
		}
		if err := store.MoveProject(r.Context(), r.PathValue("slug"), *in.Before); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	mux.HandleFunc("POST /api/cards", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Project string `json:"project"`
			Prompt  string `json:"prompt"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxCardBytes)).Decode(&in); err != nil {
			writeError(w, board.ErrInvalid)
			return
		}
		// A blank prompt gives a blank title, which CreateCard refuses.
		card, err := store.CreateCard(r.Context(), in.Project, board.Title(in.Prompt), in.Prompt)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, card)
	})
	mux.HandleFunc("POST /api/cards/{id}/move", func(w http.ResponseWriter, r *http.Request) {
		// An empty project means Unassigned, so a missing one is refused.
		var in struct {
			Project *string      `json:"project"`
			Column  board.Column `json:"column"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes)).Decode(&in); err != nil || in.Project == nil {
			writeError(w, board.ErrInvalid)
			return
		}
		if err := store.Move(r.Context(), r.PathValue("id"), *in.Project, in.Column); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /api/cards/search", func(w http.ResponseWriter, r *http.Request) {
		results, err := store.Search(r.Context(), r.URL.Query().Get("q"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"results": results})
	})
	mux.HandleFunc("GET /api/cards/{id}", func(w http.ResponseWriter, r *http.Request) {
		card, err := store.CardForDisplay(r.Context(), r.PathValue("id"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, card)
	})
	mux.HandleFunc("POST /api/cards/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		if err := store.Archive(r.Context(), r.PathValue("id")); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /api/cards/{id}/unarchive", func(w http.ResponseWriter, r *http.Request) {
		if err := store.Unarchive(r.Context(), r.PathValue("id")); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	protected := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A page on another name can be rebound to this address; only
		// loopback names may reach the board.
		if !loopbackHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		// Embedded files carry no modification time; avoid stale pages
		// after a rebuild. Board data must not be cached either.
		w.Header().Set("Cache-Control", "no-store")
		protected.ServeHTTP(w, r)
	}), nil
}

// deliverJSON writes a JSON response and flushes it so that buffered write
// failures surface. It reports whether the body reached the connection.
func deliverJSON(w http.ResponseWriter, status int, v any) bool {
	body, err := json.Marshal(v)
	if err != nil {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(append(body, '\n')); err != nil {
		return false
	}
	if err := http.NewResponseController(w).Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return false
	}
	return true
}

// loopbackHost reports whether a Host header names this machine's loopback.
func loopbackHost(host string) bool {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	} else if len(host) > 1 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// A failed write means the client has gone.
	_ = json.NewEncoder(w).Encode(v)
}

// writeError answers with a stable code; unexpected errors are only logged.
func writeError(w http.ResponseWriter, err error) {
	status, code := http.StatusInternalServerError, "internal"
	if s, c := sshErrorCode(err); c != "" {
		writeJSON(w, s, map[string]string{"error": c})
		return
	}
	switch {
	case errors.Is(err, board.ErrInvalid):
		status, code = http.StatusBadRequest, "invalid"
	case errors.Is(err, desktopstate.ErrInvalid):
		status, code = http.StatusBadRequest, "invalid"
	case errors.Is(err, desktopstate.ErrTooLarge):
		status, code = http.StatusRequestEntityTooLarge, "too_large"
	case errors.Is(err, desktopstate.ErrStale):
		status, code = http.StatusConflict, "stale"
	case errors.Is(err, ErrStaleProfile):
		status, code = http.StatusConflict, "stale_profile"
	case errors.Is(err, profile.ErrInvalidName):
		status, code = http.StatusBadRequest, "invalid_name"
	case errors.Is(err, profile.ErrDuplicate):
		status, code = http.StatusConflict, "name_exists"
	case errors.Is(err, ErrConfirmation):
		status, code = http.StatusConflict, "confirmation_invalid"
	case errors.Is(err, ErrActiveBoard):
		status, code = http.StatusConflict, "profile_active"
	case errors.Is(err, ErrOrphanCleanup):
		status, code = http.StatusConflict, "orphan_cleanup_pending"
	case errors.Is(err, ErrBoardBusy):
		status, code = http.StatusConflict, "profile_busy"
	case errors.Is(err, ErrBoardChanged):
		status, code = http.StatusConflict, "profile_changed"
	case errors.Is(err, ErrNestedWorkspace):
		status, code = http.StatusConflict, "workspace_inside"
	case errors.Is(err, errDeleteFailed):
		status, code = http.StatusInternalServerError, "delete_failed"
	case errors.Is(err, profile.ErrUnsafe):
		status, code = http.StatusConflict, "profile_unavailable"
	case errors.Is(err, profile.ErrLastBoard):
		status, code = http.StatusConflict, "last_board"
	case errors.Is(err, ErrUnknownBoard), errors.Is(err, profile.ErrNotFound):
		status, code = http.StatusNotFound, "profile_not_found"
	case errors.Is(err, ErrNotRunning):
		status, code = http.StatusConflict, "profile_unavailable"
	case errors.Is(err, ErrQuiesced):
		status, code = http.StatusServiceUnavailable, "maintenance"
	case errors.Is(err, ErrClosing):
		status, code = http.StatusServiceUnavailable, "shutting_down"
	case errors.Is(err, board.ErrCardNotFound):
		status, code = http.StatusNotFound, "card_not_found"
	case errors.Is(err, board.ErrProjectNotFound):
		status, code = http.StatusNotFound, "project_not_found"
	case errors.Is(err, board.ErrProjectExists):
		status, code = http.StatusConflict, "project_exists"
	case errors.Is(err, onboarding.ErrUnknownAction), errors.Is(err, onboarding.ErrUnknownFlow):
		status, code = http.StatusNotFound, "not_found"
	case errors.Is(err, onboarding.ErrBadNonce):
		status, code = http.StatusForbidden, "wrong_attempt"
	case errors.Is(err, onboarding.ErrNotReady):
		status, code = http.StatusConflict, "not_ready"
	case errors.Is(err, onboarding.ErrBusy), errors.Is(err, onboarding.ErrNotExpecting):
		status, code = http.StatusConflict, "conflict"
	case errors.Is(err, onboarding.ErrClosed):
		status, code = http.StatusServiceUnavailable, "shutting_down"
	case errors.Is(err, board.ErrCardNotDone):
		status, code = http.StatusConflict, "card_not_done"
	case errors.Is(err, runs.ErrInvalid):
		status, code = http.StatusBadRequest, "invalid"
	case errors.Is(err, runs.ErrNotFound):
		status, code = http.StatusNotFound, "run_not_found"
	case errors.Is(err, runs.ErrNoTmux):
		status, code = http.StatusServiceUnavailable, "tmux_missing"
	case errors.Is(err, runs.ErrUncertain):
		status, code = http.StatusServiceUnavailable, "tmux_unreachable"
	case errors.Is(err, runs.ErrConflict):
		status, code = http.StatusConflict, "conflict"
	case errors.Is(err, runs.ErrRemote):
		status, code = http.StatusConflict, "remote_run"
	case errors.Is(err, connmgr.ErrRelayUpdating):
		status, code = http.StatusConflict, "relay_updating"
	case errors.Is(err, launch.ErrRemoteUnavailable):
		status, code = http.StatusServiceUnavailable, "remote_unreachable"
	case errors.Is(err, launch.ErrRemoteChanged):
		status, code = http.StatusConflict, "remote_machine_changed"
	case errors.Is(err, launch.ErrRemoteRelay):
		status, code = http.StatusConflict, "remote_relay_unsupported"
	case errors.Is(err, launch.ErrRemoteDirectory):
		status, code = http.StatusUnprocessableEntity, "remote_directory_unavailable"
	case errors.Is(err, launch.ErrUnsupportedInput):
		status, code = http.StatusBadRequest, launch.UnsupportedCode(err)
	case errors.Is(err, launch.ErrQueued):
		status, code = http.StatusConflict, "queued"
	// Before not_sent: a write refused for a changed screen is both.
	case errors.Is(err, launch.ErrStale):
		status, code = http.StatusConflict, "stale"
	case errors.Is(err, runs.ErrNotSent):
		status, code = http.StatusConflict, "not_sent"
	case errors.Is(err, launch.ErrUnconfirmed):
		status, code = http.StatusConflict, "unconfirmed"
	case errors.Is(err, launch.ErrModeChanged):
		status, code = http.StatusConflict, "mode_changed"
	case errors.Is(err, launch.ErrUnsupported):
		status, code = http.StatusUnprocessableEntity, "runtime_unsupported"
	case errors.Is(err, board.ErrFolderNotFound):
		status, code = http.StatusNotFound, "folder_not_found"
	case errors.Is(err, board.ErrFolderUnavailable):
		status, code = http.StatusUnprocessableEntity, "folder_unavailable"
	case errors.Is(err, folderpick.ErrBusy):
		status, code = http.StatusConflict, "picker_busy"
	case errors.Is(err, folderpick.ErrUnsupported):
		status, code = http.StatusNotImplemented, "picker_unsupported"
	case errors.Is(err, fileopen.ErrInvalid):
		status, code = http.StatusBadRequest, "invalid"
	case errors.Is(err, fileopen.ErrNotAllowed):
		status, code = http.StatusForbidden, "file_not_allowed"
	case errors.Is(err, fileopen.ErrNotFound):
		status, code = http.StatusNotFound, "file_not_found"
	case errors.Is(err, fileopen.ErrUnsupported):
		status, code = http.StatusNotImplemented, "open_unsupported"
	default:
		log.Print("lunar: ", err)
	}
	writeJSON(w, status, map[string]string{"error": code})
}
