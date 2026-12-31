package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/folderpick"
	"github.com/apogeedev/lunar/internal/profile"
	"github.com/apogeedev/lunar/internal/profiletransfer"
)

// # Import command of the Mac app
//
//	POST /api/desktop/profiles/commands/import
//
// It is one endpoint with an "action", in three steps for Settings. Every call
// needs X-Lunar-Binding and X-Lunar-Session as the rest of the profiles API
// does. No request ever carries a path: the folder is chosen in the native
// panel, which is the one panel of the app that Add folder uses too, so a
// second panel of either kind answers 409 picker_busy.
//
//	{"action":"choose","name":"Work"}
//	  Checks the name, opens the panel and waits for the person, then inspects the
//	  chosen folder without changing it or starting anything. The request is held
//	  while the panel is open; a page that gives up cancels it and the panel is
//	  dismissed.
//	  200 {"status":"cancelled"}                   the panel was cancelled
//	  200 {"status":"ready","selection":"…","expiresIn":120,"name":"Work",
//	       "source":"/chosen/folder","settings":{"permissionMode":"auto|yolo",
//	       "yolo":false,"folders":n,"remoteTargets":n,"projects":n,"cards":n,"runs":n,"events":n,
//	       "desktopData":bool},"notes":["…"]}
//	  The selection is held by the app, bound to the board of the page, valid for
//	  expiresIn seconds and for one confirm. Nothing is activated or published.
//	  The person confirms the name, source and settings, YOLO above all.
//	{"action":"confirm","selection":"…"}
//	  Checks the selection and the source again, copies, validates and publishes
//	  an independent board, and starts it. The source is never changed.
//	  201 {"id","name","active":false,"available","reason","settings":{…}}
//	  The board is not selected: the shared switch controller activates the id.
//	  Cancelling the request before the board is published leaves nothing behind.
//	{"action":"cancel","selection":"…"}
//	  204, whether or not the selection was still held.
//
// Refusals are {"error": code, "message": text for the person}: 400 invalid,
// invalid_name; 409 name_exists, picker_busy, import_busy, selection_expired,
// source_changed, source_in_use, source_live_runs; 422 source_missing,
// source_not_lunar, source_incomplete, source_damaged, source_unsupported,
// source_unsafe, source_managed, source_nested; 500 import_failed; 501
// picker_unsupported; 503 shutting_down. A failed or cancelled choose or confirm
// leaves the catalog, the current board and the source as they were.

const (
	selectionTTL = 2 * time.Minute
	// importNotes are shown with every selection.
	noteTranscripts = "Conversation transcripts are copied. Imported conversations follow the imported profile’s Summarization choices."
	noteRemote      = "Saved SSH destinations, usernames, labels and remote paths can be included. A copy needs fresh approval to use SSH. SSH credentials, trust grants and pending remote cleanup stay with the source."
	noteIndependent = "The copy is independent of the source: later changes to one never reach the other."
)

// importer serves the import command.
type importer struct {
	cat    *profile.Catalog
	layout profile.Layout
	boards *coordinator
	picker folderPicker
	now    func() time.Time

	// busy serializes the steps that read or copy a source.
	busy sync.Mutex

	mu  sync.Mutex
	sel *selection // at most one is held
	// stuck are reservations whose rollback failed. Their names stay taken
	// until the rollback is retried, which happens before the next step.
	stuck []*profile.Reservation
}

// selection is a chosen source that waits for the person's confirmation.
type selection struct {
	token    string
	binding  Binding // the board and generation of the page that chose it
	name     string
	source   string
	root     string // the identity of the source folder when chosen
	identity string // the snapshot the person was shown, as the transfer names it
	expires  time.Time
}

// registerImport adds the import command to the coordinator.
func registerImport(c *coordinator, cat *profile.Catalog, layout profile.Layout, picker folderPicker) error {
	im := &importer{cat: cat, layout: layout, boards: c, picker: picker, now: time.Now}
	return c.Command("import", im.command)
}

type importRequest struct {
	Action    string `json:"action"`
	Name      string `json:"name"`
	Selection string `json:"selection"`
}

type importSettings struct {
	PermissionMode string `json:"permissionMode"`
	YOLO           bool   `json:"yolo"`
	Folders        int    `json:"folders"`
	RemoteTargets  int    `json:"remoteTargets"`
	Projects       int    `json:"projects"`
	Cards          int    `json:"cards"`
	Runs           int    `json:"runs"`
	Events         int    `json:"events"`
	DesktopData    bool   `json:"desktopData"`
}

func settingsOf(s profiletransfer.Summary) importSettings {
	return importSettings{PermissionMode: s.PermissionMode, YOLO: s.PermissionMode == "yolo", Folders: s.Folders, RemoteTargets: s.RemoteTargets,
		Projects: s.Projects, Cards: s.Cards, Runs: s.Runs, Events: s.Events, DesktopData: s.DesktopData}
}

type importRefusal struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

func refuse(status int, code, msg string) (int, any, error) {
	return status, importRefusal{code, msg}, nil
}

func (im *importer) command(ctx context.Context, call ProfileCall) (int, any, error) {
	var in importRequest
	if err := json.Unmarshal(call.Body, &in); err != nil {
		return 0, nil, board.ErrInvalid
	}
	switch in.Action {
	case "choose":
		return im.choose(ctx, call, in)
	case "confirm":
		return im.confirm(ctx, call, in)
	case "cancel":
		im.drop(in.Selection, call.Binding)
		return http.StatusNoContent, nil, nil
	}
	return 0, nil, board.ErrInvalid
}

// choose is the first step.
func (im *importer) choose(ctx context.Context, call ProfileCall, in importRequest) (int, any, error) {
	im.settle()
	if err := im.cat.CheckName(in.Name); err != nil {
		return 0, nil, err
	}
	if !im.busy.TryLock() {
		return refuse(http.StatusConflict, "import_busy", "Another import is in progress.")
	}
	defer im.busy.Unlock()
	// A new choice replaces the one that waits.
	im.clear()
	// The request's lease is not held while the panel waits: a board in
	// maintenance would otherwise wait for the person.
	if call.Lease != nil {
		call.Lease.Release()
	}
	path, err := im.picker.Pick(ctx)
	switch {
	case errors.Is(err, folderpick.ErrCancelled), errors.Is(err, context.Canceled):
		return http.StatusOK, map[string]string{"status": "cancelled"}, nil
	case err != nil:
		return 0, nil, err
	}
	source, err := im.inspect(ctx, path)
	if err != nil {
		return im.refusal(ctx, err)
	}
	sum, identity, err := im.preview(ctx, source)
	if err != nil {
		return im.refusal(ctx, err)
	}
	token, err := newToken()
	if err != nil {
		return 0, nil, err
	}
	name, _ := profile.NormalizeName(in.Name)
	sel := &selection{token: token, binding: call.Binding, name: name, source: source.path, root: source.id,
		identity: identity, expires: im.now().Add(selectionTTL)}
	im.mu.Lock()
	im.sel = sel
	im.mu.Unlock()
	return http.StatusOK, map[string]any{"status": "ready", "selection": token, "expiresIn": int(selectionTTL.Seconds()),
		"name": name, "source": source.path, "settings": settingsOf(sum), "notes": []string{noteTranscripts, noteRemote, noteIndependent}}, nil
}

// confirm is the second step.
func (im *importer) confirm(ctx context.Context, call ProfileCall, in importRequest) (int, any, error) {
	if !im.busy.TryLock() {
		return refuse(http.StatusConflict, "import_busy", "Another import is in progress.")
	}
	defer im.busy.Unlock()
	im.settle()
	sel := im.take(in.Selection, call.Binding)
	if sel == nil {
		return refuse(http.StatusConflict, "selection_expired", "The folder choice is no longer held. Choose the folder again.")
	}
	if !im.now().Before(sel.expires) {
		return refuse(http.StatusConflict, "selection_expired", "The folder choice expired. Choose the folder again.")
	}
	if call.Lease != nil {
		call.Lease.Release()
	}
	// The source must be what the person confirmed.
	source, err := im.inspect(ctx, sel.source)
	if err != nil {
		return im.refusal(ctx, err)
	}
	if source.id != sel.root {
		return refuse(http.StatusConflict, "source_changed", "The folder changed or was replaced after you chose it. Choose it again.")
	}

	res, err := im.cat.Reserve(sel.name)
	if err != nil {
		return im.refusal(ctx, err)
	}
	published := false
	defer func() {
		if !published {
			im.rollback(res)
		}
	}()
	staged, err := profiletransfer.StageExternal(ctx, source.root, res.Root())
	if err != nil {
		return im.refusal(ctx, err)
	}
	defer func() {
		if !published {
			if derr := staged.Discard(); derr != nil {
				fmt.Fprintf(im.boards.log, "lunar: discard import copy: %v\n", derr)
			}
		}
	}()
	// What is published is the snapshot that was validated just now, and it
	// must be the one the person saw: same source state, same settings.
	if staged.Identity() != sel.identity {
		return refuse(http.StatusConflict, "source_changed", "The folder changed after you chose it. Choose it again.")
	}
	// The source is read only up to here. From the last check on, the request's
	// end no longer matters: the board is published or it is not.
	if err := ctx.Err(); err != nil {
		return im.refusal(ctx, err)
	}
	// Quit before publication is a refusal that leaves nothing behind. Past this
	// point the board is published, and it is registered even while quitting.
	if im.boards.isClosing() {
		return im.refusal(ctx, ErrClosing)
	}
	b, err := res.Place(func(string) error { return staged.Publish() })
	if err != nil {
		return im.refusal(ctx, err)
	}
	published = true
	if err := im.boards.Adopt(context.WithoutCancel(ctx), b); err != nil && !errors.Is(err, ErrClosing) {
		fmt.Fprintf(im.boards.log, "lunar: imported board %q did not start: %v\n", b.Name, err)
	}
	info := im.boards.ProfileInfo(b.ID)
	return http.StatusCreated, map[string]any{"id": info.ID, "name": info.Name, "active": info.Active,
		"available": info.Available, "reason": info.Reason, "settings": settingsOf(staged.Summary())}, nil
}

// preview learns what a copy of the source would hold, from a copy that is
// discarded at once. Nothing is read from the source in place.
func (im *importer) preview(ctx context.Context, src sourceDir) (profiletransfer.Summary, string, error) {
	var tag [8]byte
	if _, err := rand.Read(tag[:]); err != nil {
		return profiletransfer.Summary{}, "", err
	}
	dest := filepath.Join(im.layout.Profiles, ".preview-"+hex.EncodeToString(tag[:]))
	staged, err := profiletransfer.StageExternal(ctx, src.root, dest)
	if err != nil {
		return profiletransfer.Summary{}, "", err
	}
	sum, identity := staged.Summary(), staged.Identity()
	if err := staged.Discard(); err != nil {
		fmt.Fprintf(im.boards.log, "lunar: discard import preview: %v\n", err)
	}
	return sum, identity, nil
}

// rollback discards a reservation. If that fails, the reservation is kept to
// be discarded again by the next step, once writes work: it can no longer be
// published.
func (im *importer) rollback(res *profile.Reservation) {
	if err := res.Abort(); err != nil {
		fmt.Fprintf(im.boards.log, "lunar: discard import reservation: %v\n", err)
		im.mu.Lock()
		im.stuck = append(im.stuck, res)
		im.mu.Unlock()
	}
}

// settle retries the rollbacks that failed.
func (im *importer) settle() {
	im.mu.Lock()
	stuck := im.stuck
	im.stuck = nil
	im.mu.Unlock()
	for _, res := range stuck {
		im.rollback(res)
	}
}

// clear forgets the held selection, whoever chose it.
func (im *importer) clear() {
	im.mu.Lock()
	im.sel = nil
	im.mu.Unlock()
}

func (im *importer) drop(token string, b Binding) {
	im.mu.Lock()
	defer im.mu.Unlock()
	if im.sel == nil {
		return
	}
	if token != "" && equal(im.sel.token, token) && im.sel.binding == b {
		im.sel = nil
	}
}

// take removes and returns the held selection if token is it and the page, board
// and generation, is the one that chose.
func (im *importer) take(token string, b Binding) *selection {
	im.mu.Lock()
	defer im.mu.Unlock()
	s := im.sel
	if s == nil || !equal(s.token, token) || s.binding != b {
		return nil
	}
	im.sel = nil
	return s
}

func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func newToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// sourceDir is a chosen folder that passed the checks that need no copy.
type sourceDir struct {
	path string // as chosen
	root string // resolved, what is read
	id   string // device and inode of root
}

// inspect resolves the chosen folder and refuses what is no source: the app's
// own folders and anything around or inside them.
func (im *importer) inspect(ctx context.Context, path string) (sourceDir, error) {
	if !filepath.IsAbs(path) {
		return sourceDir{}, fmt.Errorf("%q: %w", path, profiletransfer.ErrInvalid)
	}
	root, err := filepath.EvalSymlinks(path)
	if err != nil {
		return sourceDir{}, fmt.Errorf("%w: %w", errMissing, err)
	}
	fi, err := os.Stat(root)
	if err != nil || !fi.IsDir() {
		return sourceDir{}, fmt.Errorf("%w: not a folder", errMissing)
	}
	if err := im.refuseManaged(root, fi); err != nil {
		return sourceDir{}, err
	}
	if err := profiletransfer.CheckExternal(ctx, root); err != nil {
		return sourceDir{}, err
	}
	return sourceDir{path: path, root: root, id: identity(fi)}, nil
}

var (
	errMissing = errors.New("the folder does not exist")
	errManaged = errors.New("the folder belongs to the app")
)

// refuseManaged refuses the application's folders, every board root of the
// catalog included, and any folder that contains or lies inside one.
func (im *importer) refuseManaged(root string, fi os.FileInfo) error {
	managed := []string{im.layout.Dir, im.layout.Profiles, im.layout.Legacy}
	boards, err := im.cat.List()
	if err != nil {
		return err
	}
	for _, b := range boards {
		managed = append(managed, b.Root)
	}
	for _, m := range managed {
		mi, err := os.Stat(m)
		if err != nil {
			continue
		}
		if os.SameFile(fi, mi) || inside(root, mi) || inside(m, fi) {
			return errManaged
		}
	}
	return nil
}

// inside reports whether path is inside dir, or an alias of a folder inside it.
func inside(path string, dir os.FileInfo) bool {
	for p := path; ; p = filepath.Dir(p) {
		if fi, err := os.Stat(p); err == nil && os.SameFile(fi, dir) {
			return true
		}
		if p == filepath.Dir(p) {
			return false
		}
	}
}

func identity(fi os.FileInfo) string { return fmt.Sprintf("%v", fileKey(fi)) }

// refusal turns what the transfer says into an answer for the person.
func (im *importer) refusal(ctx context.Context, err error) (int, any, error) {
	switch {
	case errors.Is(err, errMissing):
		return refuse(422, "source_missing", "The folder no longer exists or is not a folder.")
	case errors.Is(err, errManaged):
		return refuse(422, "source_managed", "This folder belongs to Lunar's own profiles or contains them. Choose a separate folder.")
	case errors.Is(err, profiletransfer.ErrOverlap):
		return refuse(422, "source_nested", "The folder overlaps the place profiles are kept. Choose a separate folder.")
	case errors.Is(err, profiletransfer.ErrInUse):
		return refuse(409, "source_in_use", "A Lunar command line or app is using this folder. Quit it, then choose the folder again.")
	case errors.Is(err, profiletransfer.ErrLiveRuns):
		return refuse(409, "source_live_runs", "Some agents in this folder have not ended, or their state is uncertain. End them in the Lunar that owns the folder, then choose it again.")
	case errors.Is(err, profiletransfer.ErrChanged):
		return refuse(409, "source_changed", "The folder changed while it was read. Make sure nothing uses it, then choose it again.")
	case errors.Is(err, profiletransfer.ErrNotLunar):
		return refuse(422, "source_not_lunar", "This is not a Lunar folder. Choose the folder that holds board/, runs/ and .bdd/ (the one passed with -data).")
	case errors.Is(err, profiletransfer.ErrIncomplete):
		return refuse(422, "source_incomplete", "This Lunar folder is incomplete: a database is missing.")
	case errors.Is(err, profiletransfer.ErrCorrupt):
		return refuse(422, "source_damaged", "A database in this folder is damaged, so it cannot be copied safely.")
	case errors.Is(err, profiletransfer.ErrUnsupported):
		return refuse(422, "source_unsupported", "This folder holds data this version of Lunar does not recognize. Update Lunar, or choose another folder.")
	case errors.Is(err, profiletransfer.ErrUnsafePath):
		return refuse(422, "source_unsafe", "This folder contains links or unusual files where Lunar keeps its data.")
	case errors.Is(err, profiletransfer.ErrInvalid):
		return refuse(400, "invalid", "The folder is not usable.")
	case errors.Is(err, ErrClosing):
		return refuse(503, "shutting_down", "Lunar is quitting.")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return refuse(409, "cancelled", "The import was cancelled. Nothing was changed.")
	case errors.Is(err, profile.ErrDuplicate), errors.Is(err, profile.ErrInvalidName):
		return 0, nil, err
	}
	fmt.Fprintf(im.boards.log, "lunar: import failed: %v\n", err)
	return refuse(500, "import_failed", "The copy could not be made, for instance because the disk is full. Nothing was changed.")
}
