package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/profile"
)

// # Profiles API of the Mac app
//
// Served by the board a page is bound to (see binding.go), so every call needs
// X-Lunar-Binding and X-Lunar-Session, and only the Mac app has it: a browser
// answers 404 (GET) or 405 (POST), as for any unknown route.
//
//	GET  /api/desktop/profiles
//	  200 {"active": id, "generation": n, "profiles": [
//	        {"id", "name", "active", "available", "reason", "liveAgents"}]}
//	  reason is "" when the board runs, else one of opening, busy, missing,
//	  damaged, unsafe, failed, maintenance, quitting. No path is ever returned.
//	  liveAgents is true if a running board has a run that has not ended, idle
//	  ones included, so that it can be neither exported nor deleted. It only
//	  advises the page; both commands check again.
//	POST /api/desktop/profiles {"name": "..."}
//	  201 {"id", "name", "active": false, "available", "reason"}   created
//	  400 invalid | invalid_name   409 name_exists   503 shutting_down
//	  The name is checked as the catalog checks names. The board is created
//	  empty and its services start; it is not activated. If it was created but
//	  did not start, 201 says available false and why, and the board is in the
//	  list for a retry. A failed request creates nothing, and the same name sent
//	  again is 409 name_exists, so a repeat never makes a second board.
//	POST /api/desktop/profiles/commands/{name}      name: switch, delete, import, export
//	  404 not_found until a command is registered with coordinator.Command.
//
// A command runs on the board of the request, under its lease, with the page's
// binding; it is the later cards' to implement.

// ProfileInfo is one board as the API lists it.
type ProfileInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Active    bool   `json:"active"`
	Available bool   `json:"available"`
	Reason    string `json:"reason"`
	// LiveAgents is only set by the list.
	LiveAgents bool `json:"liveAgents"`
}

// ProfileList is the answer of GET /api/desktop/profiles.
type ProfileList struct {
	Active     string        `json:"active"`
	Generation uint64        `json:"generation"`
	Profiles   []ProfileInfo `json:"profiles"`
}

// ProfileCall is what a profile command gets.
type ProfileCall struct {
	// Binding is the board and generation of the page that sent it. Activate with
	// Binding.Generation so that a page that has fallen behind changes nothing.
	Binding Binding
	// Lease is the request's lease on its board. A command that wants
	// maintenance on any board calls Lease.Quiesce for its own board, or
	// coordinator.Quiesce for another.
	Lease *Lease
	// Body is the request's JSON, at most maxRequestBytes.
	Body json.RawMessage
	// Boards is the coordinator.
	Boards *coordinator
}

// ProfileCommand answers a command with the status and body to send, or an
// error, which is sent as writeError sends it.
type ProfileCommand func(ctx context.Context, call ProfileCall) (status int, result any, err error)

// profilesService is what the app's page API needs of the coordinator.
type profilesService interface {
	Profiles() ProfileList
	CreateProfile(ctx context.Context, name string) (ProfileInfo, error)
	command(name string) ProfileCommand
}

// Command registers the implementation of one of the commands switch, delete,
// import and export. It is for the host to call once, before the window opens.
func (c *coordinator) Command(name string, fn ProfileCommand) error {
	switch name {
	case "switch", "delete", "import", "export":
	default:
		return fmt.Errorf("no profile command %q", name)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmds == nil {
		c.cmds = map[string]ProfileCommand{}
	}
	c.cmds[name] = fn
	return nil
}

func (c *coordinator) command(name string) ProfileCommand {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cmds[name]
}

// reasonOf says in a word why a board does not run, without any path.
func reasonOf(st BoardStatus) string {
	switch {
	case st.State == string(stateRunning) && st.Quiesced:
		return "maintenance"
	case st.State == string(stateRunning):
		return ""
	case st.State == string(stateOpening):
		return "opening"
	case errors.Is(st.Err, ErrClosing):
		return "quitting"
	case errors.Is(st.Err, profile.ErrInUse):
		return "busy"
	case errors.Is(st.Err, errFolderMissing):
		return "missing"
	case errors.Is(st.Err, profile.ErrCorrupt):
		return "damaged"
	case errors.Is(st.Err, profile.ErrUnsafe):
		return "unsafe"
	}
	return "failed"
}

func infoOf(st BoardStatus) ProfileInfo {
	reason := reasonOf(st)
	return ProfileInfo{ID: st.ID, Name: st.Name, Active: st.Active, Available: reason == "", Reason: reason}
}

// Profiles lists the boards in creation order.
func (c *coordinator) Profiles() ProfileList {
	out := ProfileList{Profiles: []ProfileInfo{}}
	for _, st := range c.Status() {
		info := infoOf(st)
		info.LiveAgents = info.Available && c.hasLiveAgents(st.ID)
		out.Profiles = append(out.Profiles, info)
		if st.Active {
			out.Active = st.ID
		}
	}
	c.mu.Lock()
	c.viewLocked()
	out.Generation = c.gen
	c.mu.Unlock()
	return out
}

// hasLiveAgents says whether the board counts a run that has not ended. A board
// that cannot be asked now says false: export and delete check for themselves.
func (c *coordinator) hasLiveAgents(id string) bool {
	lease, err := c.Acquire(id)
	if err != nil {
		return false
	}
	defer lease.Release()
	if lease.Service.Live == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	n, err := lease.Service.Live(ctx)
	return err == nil && n > 0
}

// CreateProfile adds an empty board named name and starts it. Once the board is
// in the catalog the answer is its info, whether or not it started.
func (c *coordinator) CreateProfile(ctx context.Context, name string) (ProfileInfo, error) {
	b, err := c.Add(ctx, name)
	if b.ID == "" {
		return ProfileInfo{}, err
	}
	return infoOf(status1(c, b.ID)), nil
}

func status1(c *coordinator, id string) BoardStatus {
	for _, st := range c.Status() {
		if st.ID == id {
			return st
		}
	}
	return BoardStatus{ID: id, State: string(stateFailed), Err: ErrUnknownBoard}
}

// registerProfiles serves the profiles API in the Mac app only.
func registerProfiles(mux *http.ServeMux, app appSession, mac *macApp) {
	if mac == nil || mac.Profiles == nil {
		return
	}
	svc := mac.Profiles
	mux.HandleFunc("GET /api/desktop/profiles", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, svc.Profiles())
	}))
	mux.HandleFunc("POST /api/desktop/profiles", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name *string `json:"name"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes)).Decode(&in); err != nil || in.Name == nil {
			writeError(w, board.ErrInvalid)
			return
		}
		// Not tied to the request: a page that gives up must not leave a board
		// that was created and never started.
		info, err := svc.CreateProfile(context.WithoutCancel(r.Context()), *in.Name)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, info)
	}))
	mux.HandleFunc("POST /api/desktop/profiles/commands/{name}", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		fn := svc.command(r.PathValue("name"))
		p := pinOf(r.Context())
		if fn == nil || p == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
		if err != nil {
			writeError(w, board.ErrInvalid)
			return
		}
		boards, _ := svc.(*coordinator)
		status, result, err := fn(r.Context(), ProfileCall{Binding: p.Binding, Lease: p.Lease, Body: body, Boards: boards})
		if err != nil {
			writeError(w, err)
			return
		}
		if result == nil {
			w.WriteHeader(status)
			return
		}
		writeJSON(w, status, result)
	}))
}
