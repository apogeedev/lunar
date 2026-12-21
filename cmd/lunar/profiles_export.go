package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/folderpick"
	"github.com/apogeedev/lunar/internal/profile"
	"github.com/apogeedev/lunar/internal/profiletransfer"
)

// # Export command of the Mac app
//
//	POST /api/desktop/profiles/commands/export
//
// One endpoint with an "action", in three steps for Settings, and with the same
// headers and the same native panel as import: X-Lunar-Binding, X-Lunar-Session,
// no path in any request, and 409 picker_busy while another panel is open. The
// board exported is any board of the list that runs, the one of the page too.
//
//	{"action":"choose","profile":"<id>","saved":true}
//	  Opens the panel and waits for the person to choose the PARENT folder, in
//	  which Lunar makes a new one. The request is held while the panel is open; a
//	  page that gives up cancels it and the panel is dismissed.
//	  200 {"status":"cancelled"}
//	  200 {"status":"ready","selection":"…","expiresIn":120,
//	       "profile":{"id","name"},"parent":"/chosen/folder",
//	       "destination":"/chosen/folder/Lunar export - Work","notes":["…"]}
//	  The destination is a new, clearly named child, with " 2", " 3"… added if the
//	  name is taken. Nothing is created. Settings shows the destination and asks.
//	{"action":"confirm","selection":"…","saved":true}
//	  Holds the board back (see below), checks that it has no live run, copies its
//	  three databases and its saved desktop state into the new folder, and makes
//	  the folder appear in one step. Nothing existing is overwritten or merged.
//	  201 {"status":"exported","path":"<exact new folder>","profile":{"id","name"},
//	       "settings":{…as import},"notes":["…"]}
//	  The copy is not registered: no profile or folder is added.
//	{"action":"cancel","selection":"…"}
//	  204, whether or not the selection was still held.
//
// The folder holds board/db.sqlite, runs/db.sqlite, .bdd/bdd.sqlite and, as the
// board had it, desktop/db.sqlite, directly under the new folder, private to the
// person. It is what the command line serves with -data, and what Import takes.
//
// "saved" says the page has stored its unsent text and launcher choices: the
// page sends true only after the saved() of its desktop records resolved, which
// it does not when a save is pending, failed or too large. It is required when
// the board exported is the one of the page, and a request without it is
// refused 409 unsaved_changes, so a draft made just before is in the copy.
//
// The board exported is held back for the copy: requests to it answer 503
// maintenance (a page waits and retries), nothing is launched or driven in it,
// and its background work is paused until the copy is made or has failed, and
// then goes on, on the same session and with the same agents. Other boards and
// the board shown are never changed, selected or stopped.
//
// Refusals are {"error": code, "message": text for the person, "retry": bool},
// retry saying that the same selection, still held, may be confirmed again:
// 400 invalid; 404 profile_not_found; 409 picker_busy, export_busy,
// selection_expired, unsaved_changes, profile_unavailable, profile_busy,
// profile_live_runs, destination_changed, destination_exists, source_changed,
// cancelled; 422 destination_invalid, destination_managed,
// destination_not_writable; 500 export_failed; 501 picker_unsupported; 503
// shutting_down. A failed or cancelled step leaves nothing behind in the
// destination, in the board and in the catalog.

const (
	exportNoteCopy     = "The copy holds this profile's cards, conversations, settings, saved folder paths and unsent text. It can include private prompts and absolute paths."
	exportNoteLeft     = "Repositories, provider sign-ins and running sessions are not copied. This profile stays as it is."
	exportNoteIdentity = "The folder is independent of this profile: later changes to one never reach the other."
	// exportQuiesce bounds how long the board's own requests may take to end.
	maxBaseName = 100
)

// How long a board's requests and background work may take to end, which tests
// shorten.
var (
	exportQuiesce = 15 * time.Second
	exportPause   = 15 * time.Second
)

// exporter serves the export command.
type exporter struct {
	cat    *profile.Catalog
	layout profile.Layout
	boards *coordinator
	picker folderPicker
	now    func() time.Time

	// busy serializes the exports of the app: one panel, one copy.
	busy sync.Mutex
	// inCopy, if set, runs while the board is held back, before the copy. A test
	// uses it to interfere. Its error ends the export like the copy's would.
	inCopy func(ctx context.Context) error

	mu  sync.Mutex
	sel *exportSelection // at most one is held
}

// exportSelection is a destination that waits for the person's confirmation.
type exportSelection struct {
	token       string
	binding     Binding // the board and generation of the page that chose it
	profile     string  // the ID of the board
	name        string
	parent      string // resolved
	parentID    string // device and inode of parent
	base        string
	destination string
	expires     time.Time
}

// registerExport adds the export command to the coordinator.
func registerExport(c *coordinator, cat *profile.Catalog, layout profile.Layout, picker folderPicker) error {
	return c.Command("export", newExporter(c, cat, layout, picker).command)
}

func newExporter(c *coordinator, cat *profile.Catalog, layout profile.Layout, picker folderPicker) *exporter {
	return &exporter{cat: cat, layout: layout, boards: c, picker: picker, now: time.Now}
}

type exportRequest struct {
	Action    string `json:"action"`
	Profile   string `json:"profile"`
	Selection string `json:"selection"`
	Saved     bool   `json:"saved"`
}

type exportRefusal struct {
	Error   string `json:"error"`
	Message string `json:"message"`
	Retry   bool   `json:"retry"`
}

func refuseExport(status int, code, msg string, retry bool) (int, any, error) {
	return status, exportRefusal{code, msg, retry}, nil
}

func (ex *exporter) command(ctx context.Context, call ProfileCall) (int, any, error) {
	var in exportRequest
	if err := json.Unmarshal(call.Body, &in); err != nil {
		return 0, nil, board.ErrInvalid
	}
	switch in.Action {
	case "choose":
		return ex.choose(ctx, call, in)
	case "confirm":
		return ex.confirm(ctx, call, in)
	case "cancel":
		ex.drop(in.Selection, call.Binding)
		return http.StatusNoContent, nil, nil
	}
	return 0, nil, board.ErrInvalid
}

// target finds the board to export and checks it can be.
func (ex *exporter) target(call ProfileCall, in exportRequest) (BoardStatus, *exportRefusal, int) {
	if in.Profile == "" {
		return BoardStatus{}, &exportRefusal{Error: "invalid", Message: "No profile was named."}, http.StatusBadRequest
	}
	for _, st := range ex.boards.Status() {
		if st.ID != in.Profile {
			continue
		}
		if reason := reasonOf(st); reason == "maintenance" || reason == "opening" {
			return st, &exportRefusal{Error: "profile_busy", Message: "This profile is in use by another operation. Try again in a moment.", Retry: true}, http.StatusConflict
		} else if reason != "" {
			return st, &exportRefusal{Error: "profile_unavailable", Message: "This profile does not run (" + reason + "), so it cannot be exported now."}, http.StatusConflict
		}
		if in.Profile == call.Binding.Board && !in.Saved {
			return st, &exportRefusal{Error: "unsaved_changes", Message: "Lunar could not save your latest unsent text or launcher choices. Fix that, then export again.", Retry: true}, http.StatusConflict
		}
		return st, nil, 0
	}
	return BoardStatus{}, &exportRefusal{Error: "profile_not_found", Message: "This profile no longer exists."}, http.StatusNotFound
}

// choose is the first step.
func (ex *exporter) choose(ctx context.Context, call ProfileCall, in exportRequest) (int, any, error) {
	st, refusal, code := ex.target(call, in)
	if refusal != nil {
		return code, *refusal, nil
	}
	if !ex.busy.TryLock() {
		return refuseExport(http.StatusConflict, "export_busy", "Another export is in progress.", false)
	}
	defer ex.busy.Unlock()
	// A new choice replaces the one that waits.
	ex.clear()
	// The request's lease is not held while the panel waits: the board would
	// otherwise be held by the person's thinking time.
	if call.Lease != nil {
		call.Lease.Release()
	}
	path, err := ex.picker.Pick(ctx)
	switch {
	case errors.Is(err, folderpick.ErrCancelled), errors.Is(err, context.Canceled):
		return http.StatusOK, map[string]string{"status": "cancelled"}, nil
	case err != nil:
		return 0, nil, err
	}
	parent, id, err := ex.inspect(path)
	if err != nil {
		return ex.refusal(err)
	}
	base, err := freeName(parent, "Lunar export - "+st.Name)
	if err != nil {
		return ex.refusal(err)
	}
	token, err := newToken()
	if err != nil {
		return 0, nil, err
	}
	dest := filepath.Join(parent, base)
	sel := &exportSelection{token: token, binding: call.Binding, profile: st.ID, name: st.Name, parent: parent,
		parentID: id, base: base, destination: dest, expires: ex.now().Add(selectionTTL)}
	ex.mu.Lock()
	ex.sel = sel
	ex.mu.Unlock()
	return http.StatusOK, map[string]any{"status": "ready", "selection": token, "expiresIn": int(selectionTTL.Seconds()),
		"profile": map[string]string{"id": st.ID, "name": st.Name}, "parent": parent, "destination": dest,
		"notes": []string{exportNoteCopy, exportNoteLeft, noteRemote, exportNoteIdentity}}, nil
}

// confirm is the second step.
func (ex *exporter) confirm(ctx context.Context, call ProfileCall, in exportRequest) (int, any, error) {
	if !ex.busy.TryLock() {
		return refuseExport(http.StatusConflict, "export_busy", "Another export is in progress.", false)
	}
	defer ex.busy.Unlock()
	sel := ex.take(in.Selection, call.Binding)
	if sel == nil {
		return refuseExport(http.StatusConflict, "selection_expired", "The folder choice is no longer held. Choose the folder again.", false)
	}
	if !ex.now().Before(sel.expires) {
		return refuseExport(http.StatusConflict, "selection_expired", "The folder choice expired. Choose the folder again.", false)
	}
	// What can be wrong without the person doing anything is kept for a retry.
	retry := func(code, msg string, status int) (int, any, error) {
		sel.expires = ex.now().Add(selectionTTL)
		ex.mu.Lock()
		ex.sel = sel
		ex.mu.Unlock()
		return refuseExport(status, code, msg, true)
	}
	in.Profile = sel.profile
	st, refusal, code := ex.target(call, in)
	if refusal != nil {
		if refusal.Retry {
			return retry(refusal.Error, refusal.Message, code)
		}
		return code, *refusal, nil
	}
	parent, id, err := ex.inspect(sel.parent)
	if err != nil {
		return ex.refusal(err)
	}
	if parent != sel.parent || id != sel.parentID {
		return refuseExport(http.StatusConflict, "destination_changed", "The folder you chose was replaced. Choose it again.", false)
	}
	if _, err := os.Lstat(sel.destination); err == nil {
		return refuseExport(http.StatusConflict, "destination_exists", "A folder named "+strconv.Quote(sel.base)+" appeared in the chosen folder. Nothing was overwritten. Choose the folder again.", false)
	}

	// Hold the board back. The request's own lease is given up for it.
	qctx, stop := context.WithTimeout(ctx, exportQuiesce)
	defer stop()
	var m *Maintenance
	if sel.profile == call.Binding.Board && call.Lease != nil {
		m, err = call.Lease.Quiesce(qctx)
	} else {
		m, err = ex.boards.Quiesce(qctx, sel.profile)
	}
	switch {
	case errors.Is(err, ErrQuiesced):
		return retry("profile_busy", "This profile is in use by another operation. Try again in a moment.", http.StatusConflict)
	case errors.Is(err, ErrNotRunning):
		return refuseExport(http.StatusConflict, "profile_unavailable", "This profile does not run, so it cannot be exported now.", false)
	case errors.Is(err, ErrClosing):
		return refuseExport(http.StatusServiceUnavailable, "shutting_down", "Lunar is quitting.", false)
	case errors.Is(err, ErrUnknownBoard):
		return refuseExport(http.StatusNotFound, "profile_not_found", "This profile no longer exists.", false)
	case err != nil:
		return retry("profile_busy", "Requests of this profile did not end in time. Try again in a moment.", http.StatusConflict)
	}
	// A run may have started since the page last looked.
	if live := ex.live(ctx, m); live != nil {
		m.Resume()
		if errors.Is(live, profiletransfer.ErrLiveRuns) {
			return retry("profile_live_runs", liveRunsText, http.StatusConflict)
		}
		return ex.refusal(live)
	}
	var staged *profiletransfer.Staged
	err = m.Paused(ctx, exportPause, func(run context.Context, root string, lock *profile.Lock) (err error) {
		// The copy ends with the page's request, and with the app.
		if ex.inCopy != nil {
			if err := ex.inCopy(run); err != nil {
				return err
			}
		}
		staged, err = profiletransfer.StageManaged(run, profiletransfer.Managed{Root: root, Lock: lock}, sel.destination)
		if err != nil {
			return err
		}
		defer func() {
			if err != nil {
				if derr := staged.Discard(); derr != nil {
					fmt.Fprintf(ex.boards.log, "lunar: discard export copy: %v\n", derr)
				}
			}
		}()
		// Past the last check the copy is made, or it is not.
		if err := run.Err(); err != nil {
			return err
		}
		return staged.Publish()
	})
	if err != nil {
		return ex.failed(err, retry)
	}
	return http.StatusCreated, map[string]any{"status": "exported", "path": staged.Dest(),
		"profile": map[string]string{"id": st.ID, "name": st.Name}, "settings": settingsOf(staged.Summary()),
		"notes": []string{exportNoteIdentity}}, nil
}

const liveRunsText = "Some agents of this profile are still running or not ended, idle ones included. End them, then export again."

// live is nil if the quiesced board has no run that has not ended.
func (ex *exporter) live(ctx context.Context, m *Maintenance) error {
	svc := m.s.svc
	if svc == nil || svc.Live == nil {
		return nil
	}
	n, err := svc.Live(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%d runs have not ended: %w", n, profiletransfer.ErrLiveRuns)
	}
	return nil
}

// failed turns the error of the copy into an answer. A failure the person may
// repeat keeps the selection.
func (ex *exporter) failed(err error, retry func(code, msg string, status int) (int, any, error)) (int, any, error) {
	switch {
	case errors.Is(err, ErrNotIdle):
		return retry("profile_busy", "Work of this profile is still ending. Try again in a moment.", http.StatusConflict)
	case errors.Is(err, profiletransfer.ErrLiveRuns):
		return retry("profile_live_runs", liveRunsText, http.StatusConflict)
	case errors.Is(err, profiletransfer.ErrChanged):
		return retry("source_changed", "The profile changed while it was copied. Nothing was left behind. Try again.", http.StatusConflict)
	case errors.Is(err, profiletransfer.ErrDestinationExists):
		return refuseExport(http.StatusConflict, "destination_exists", "A folder of that name appeared. Nothing was overwritten. Choose the folder again.", false)
	case errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.EROFS):
		return retry("destination_not_writable", "Lunar cannot write to the chosen folder. Choose another folder, or allow Lunar to write to it.", http.StatusUnprocessableEntity)
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return retry("export_failed", "The disk is full. Nothing was left behind. Free some space and try again.", http.StatusInternalServerError)
	}
	return ex.refusalFor(err, retry)
}

// refusal answers what ends a choice before any copy.
func (ex *exporter) refusal(err error) (int, any, error) {
	return ex.refusalFor(err, func(code, msg string, status int) (int, any, error) {
		return refuseExport(status, code, msg, false)
	})
}

func (ex *exporter) refusalFor(err error, retry func(code, msg string, status int) (int, any, error)) (int, any, error) {
	switch {
	case errors.Is(err, errManaged):
		return refuseExport(422, "destination_managed", "This folder belongs to Lunar's own profiles. Choose another folder.", false)
	case errors.Is(err, profiletransfer.ErrOverlap):
		return refuseExport(422, "destination_managed", "The new folder would lie inside the profile it copies. Choose another folder.", false)
	case errors.Is(err, errMissing), errors.Is(err, profiletransfer.ErrInvalid):
		return refuseExport(422, "destination_invalid", "The chosen folder does not exist or is not a usable folder. Choose another folder.", false)
	case errors.Is(err, fs.ErrPermission):
		return refuseExport(422, "destination_not_writable", "Lunar cannot write to the chosen folder. Choose another folder.", false)
	case errors.Is(err, profiletransfer.ErrNotLocked), errors.Is(err, profiletransfer.ErrInUse):
		return retry("profile_busy", "This profile is in use by something else. Try again in a moment.", http.StatusConflict)
	case errors.Is(err, ErrClosing):
		return refuseExport(503, "shutting_down", "Lunar is quitting.", false)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return refuseExport(409, "cancelled", "The export was cancelled. Nothing was copied.", false)
	case errors.Is(err, profiletransfer.ErrNotLunar), errors.Is(err, profiletransfer.ErrIncomplete),
		errors.Is(err, profiletransfer.ErrCorrupt), errors.Is(err, profiletransfer.ErrUnsupported),
		errors.Is(err, profiletransfer.ErrUnsafePath):
		fmt.Fprintf(ex.boards.log, "lunar: export refused: %v\n", err)
		return refuseExport(500, "export_failed", "This profile's data cannot be copied safely. Nothing was copied.", false)
	}
	fmt.Fprintf(ex.boards.log, "lunar: export failed: %v\n", err)
	return retry("export_failed", "The copy could not be made. Nothing was left behind. You can try again.", http.StatusInternalServerError)
}

// inspect resolves the chosen parent folder and refuses what is not one the new
// folder may be made in: not a folder, or the application's own folders, any
// profile's folder, and anything inside them, aliases included.
func (ex *exporter) inspect(path string) (string, string, error) {
	if !filepath.IsAbs(path) {
		return "", "", fmt.Errorf("%q: %w", path, profiletransfer.ErrInvalid)
	}
	root, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", "", fmt.Errorf("%w: %w", errMissing, err)
	}
	fi, err := os.Stat(root)
	if err != nil || !fi.IsDir() {
		return "", "", fmt.Errorf("%w: not a folder", errMissing)
	}
	managed := []string{ex.layout.Dir, ex.layout.Profiles, ex.layout.Legacy}
	boards, err := ex.cat.List()
	if err != nil {
		return "", "", err
	}
	for _, b := range boards {
		managed = append(managed, b.Root)
	}
	for _, m := range managed {
		mi, err := os.Stat(m)
		if err != nil {
			continue
		}
		// Only the parent itself and what is inside a managed folder: a folder
		// above them may hold a new one without touching them.
		if os.SameFile(fi, mi) || inside(root, mi) {
			return "", "", errManaged
		}
	}
	return root, identity(fi), nil
}

// freeName is a clear name for a new folder in parent that no entry has, made
// from want: letters, digits and a few signs, never hidden, never empty.
func freeName(parent, want string) (string, error) {
	base := safeName(want)
	for n := 1; n < 1000; n++ {
		name := base
		if n > 1 {
			name = base + " " + strconv.Itoa(n)
		}
		if _, err := os.Lstat(filepath.Join(parent, name)); errors.Is(err, fs.ErrNotExist) {
			return name, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("no free name in %q: %w", parent, profiletransfer.ErrInvalid)
}

// safeName keeps letters, digits, spaces and . - _ ( ), maps anything else to
// a hyphen, and bounds the length. It has no separator, no leading dot or space
// and no "..".
func safeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		case r == ' ' || r == '.' || r == '-' || r == '_' || r == '(' || r == ')':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	for strings.Contains(out, "..") {
		out = strings.ReplaceAll(out, "..", ".")
	}
	out = strings.TrimLeft(out, ". -")
	if utf8.RuneCountInString(out) > maxBaseName {
		out = string([]rune(out)[:maxBaseName])
	}
	out = strings.TrimRight(out, ". ")
	if out == "" {
		out = "Lunar export"
	}
	return out
}

func (ex *exporter) clear() {
	ex.mu.Lock()
	ex.sel = nil
	ex.mu.Unlock()
}

func (ex *exporter) drop(token string, b Binding) {
	ex.mu.Lock()
	defer ex.mu.Unlock()
	if ex.sel != nil && token != "" && equal(ex.sel.token, token) && ex.sel.binding == b {
		ex.sel = nil
	}
}

func (ex *exporter) take(token string, b Binding) *exportSelection {
	ex.mu.Lock()
	defer ex.mu.Unlock()
	s := ex.sel
	if s == nil || !equal(s.token, token) || s.binding != b {
		return nil
	}
	ex.sel = nil
	return s
}
