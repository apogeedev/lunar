package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/profile"
)

// # Deleting a board
//
// Only the Mac app deletes, and only through the "delete" profile command, in
// two steps that both name the board by its immutable ID and the name the page
// shows:
//
//	POST /api/desktop/profiles/commands/delete {"id", "name"}
//	  200 {"id", "name", "confirm": token, "expires_in": seconds, "orphan_cleanup": bool}
//	  The token is single use, short lived, and bound to the ID, the name and
//	  the page (board and generation) that asked. The board must be deletable
//	  now, so that the page learns why not before it asks the person.
//	  When orphan_cleanup is true, the user must also agree to abandon remote
//	  stop retries. Any remote sessions may keep running.
//	POST /api/desktop/profiles/commands/delete {"id", "name", "confirm": token, "abandon_orphans": bool}
//	  200 {"deleted": true, "id", "cleanup": "complete" | "incomplete"}
//	  "incomplete" means the board is gone from the catalog and the app but some
//	  of its files are still on disk, listed by Catalog.Detached and retried at
//	  every start.
//
// Refused, and nothing changed (the token, if any, is spent):
//
//	400 invalid             body is not {"id","name"[, "confirm"]}
//	404 profile_not_found   no such board
//	409 confirmation_invalid  absent, expired, used, or for another board, name or page
//	409 stale_profile       the board shown is not the page's any more
//	409 profile_active      the board is the one shown or selected
//	409 last_board          no other board would remain
//	409 profile_unavailable the board does not run (busy, damaged, missing, unsafe)
//	409 profile_busy        an agent is live on it: idle, working, waiting, starting
//	                        or disconnected. None is ever stopped.
//	409 orphan_cleanup_pending  pending retries need a warned, explicit opt-in
//	409 profile_changed     its name or folder is not what was confirmed
//	503 maintenance         the board is being exported or otherwise held
//	500 delete_failed       storage failed; the board is usually back as it was,
//	                        but if the catalog had started removing it, it may
//	                        be gone or stay down until the next start
//
// # Order
//
// The deletion holds the coordinator's operation lock, so it never overlaps a
// switch, a creation, a start or another deletion, takes the board's leases
// (which ends the requests it accepted, and lets no new one in, so no launch,
// notification click or export starts), and counts the live agents. Then, with
// the board's background work ended and its lock held, it counts again, stops
// the board's services alone, and asks the catalog to drop it. The catalog
// renames the folder out of the way before anything is deleted, so a crash
// leaves either the board or a detached folder that the next start finishes
// deleting, and never a catalog entry with half a folder.

var (
	// ErrConfirmation means the confirmation is missing, expired, used or not for
	// this board, name and page.
	ErrConfirmation = errors.New("the deletion is not confirmed")
	// ErrActiveBoard means the board is the one the window shows or last selected.
	ErrActiveBoard = errors.New("the board in use cannot be deleted")
	// ErrBoardBusy means an agent is live on the board, or the board cannot say.
	ErrBoardBusy = errors.New("the board has live agents")
	// ErrBoardChanged means the board is not what was confirmed.
	ErrBoardChanged  = errors.New("the board is not the one confirmed")
	ErrOrphanCleanup = errors.New("abandoning orphan cleanup requires explicit confirmation")
)

// confirmation is a pending deletion the person may confirm.
type confirmation struct {
	id, name      string
	page          Binding
	expires       time.Time
	orphanCleanup bool
}

// DeleteRequest is what the page sends. Name is the one the page shows.
type DeleteRequest struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Confirm        string `json:"confirm,omitempty"`
	AbandonOrphans bool   `json:"abandon_orphans,omitempty"`
}

// DeleteResult says what a deletion did.
type DeleteResult struct {
	Deleted bool   `json:"deleted"`
	ID      string `json:"id"`
	// Cleanup is "complete", or "incomplete" if files of the board remain.
	Cleanup string `json:"cleanup"`
}

// ConfirmDelete checks that the board can be deleted now and issues the
// confirmation for page, valid for the TTL, to be given to DeleteProfile.
func (c *coordinator) ConfirmDelete(page Binding, id, name string) (token string, ttl time.Duration, err error) {
	token, ttl, _, err = c.confirmDelete(context.Background(), page, id, name)
	return
}

func (c *coordinator) confirmDelete(ctx context.Context, page Binding, id, name string) (string, time.Duration, bool, error) {
	if err := c.deletable(page, id, name, false); err != nil {
		return "", 0, false, err
	}
	lease, err := c.Acquire(id)
	if err != nil {
		return "", 0, false, err
	}
	defer lease.Release()
	orphanCleanup, err := pendingOrphanCleanup(ctx, lease.Service)
	if err != nil {
		return "", 0, false, err
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", 0, false, err
	}
	token := hex.EncodeToString(raw[:])
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.confirm == nil {
		c.confirm = map[string]confirmation{}
	}
	for k, v := range c.confirm {
		if !now.Before(v.expires) {
			delete(c.confirm, k)
		}
	}
	if len(c.confirm) >= 64 {
		return "", 0, false, fmt.Errorf("too many deletions awaiting confirmation: %w", ErrConfirmation)
	}
	c.confirm[token] = confirmation{id: id, name: name, page: page, expires: now.Add(c.confirmTL), orphanCleanup: orphanCleanup}
	return token, c.confirmTL, orphanCleanup, nil
}

// spend consumes the confirmation, whether or not it fits.
func (c *coordinator) spend(token string, page Binding, id, name string) (confirmation, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.confirm[token]
	delete(c.confirm, token)
	if !ok || token == "" || !c.now().Before(v.expires) || v.id != id || v.name != name || v.page != page {
		return confirmation{}, ErrConfirmation
	}
	return v, nil
}

// deletable is every check that does not need the board to be held. Callers
// that act on its answer repeat it, with held set, once they own the board.
func (c *coordinator) deletable(page Binding, id, name string, held bool) error {
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return ErrClosing
	}
	s := c.slots[id]
	shown := c.viewLocked()
	stale := shown == nil || shown.board.ID != page.Board || c.gen != page.Generation
	var state slotState
	var quiesced bool
	if s != nil {
		state, quiesced = s.state, s.quiesced
	}
	selected := c.active
	c.mu.Unlock()

	if stale {
		return ErrStaleProfile
	}
	if s == nil {
		return fmt.Errorf("board %q: %w", id, ErrUnknownBoard)
	}
	fresh, err := c.cat.Get(id)
	if err != nil {
		return err
	}
	if id == shown.board.ID || id == selected {
		return ErrActiveBoard
	}
	if fresh.Name != name {
		return fmt.Errorf("the name is not the board's: %w", ErrBoardChanged)
	}
	all, err := c.cat.List()
	if err != nil {
		return err
	}
	others := 0
	for _, b := range all {
		if b.ID != id && b.Status == profile.StatusReady {
			others++
		}
	}
	if others == 0 {
		return profile.ErrLastBoard
	}
	switch {
	case fresh.Status != profile.StatusReady:
		return fmt.Errorf("the folder of board %q is not safe to remove: %w", name, profile.ErrUnsafe)
	case state != stateRunning:
		return fmt.Errorf("board %q: %w", name, ErrNotRunning)
	case quiesced && !held:
		return fmt.Errorf("board %q: %w", name, ErrQuiesced)
	}
	return nil
}

// DeleteProfile deletes the board, if the confirmation fits and the board has
// no agent. See the notes above. page is the binding of the page that asks.
func (c *coordinator) DeleteProfile(ctx context.Context, page Binding, req DeleteRequest) (DeleteResult, error) {
	confirmed, err := c.spend(req.Confirm, page, req.ID, req.Name)
	if err != nil {
		return DeleteResult{}, err
	}
	if confirmed.orphanCleanup && !req.AbandonOrphans {
		return DeleteResult{}, ErrOrphanCleanup
	}
	// Not tied to the request: a page that gives up halfway must not leave the
	// board half removed, which is what a cancelled context could do.
	ctx = context.WithoutCancel(ctx)

	removed, res, err := c.deleteExclusive(ctx, page, req, confirmed.orphanCleanup && req.AbandonOrphans)
	if err != nil {
		return DeleteResult{}, err
	}
	// Without the operation lock, so that the host may call back into the
	// coordinator, as a switch or a new board does.
	if c.onRemoved != nil {
		c.onRemoved(removed)
	}
	return res, nil
}

// deleteExclusive is DeleteProfile while the coordinator's operations are held.
func (c *coordinator) deleteExclusive(ctx context.Context, page Binding, req DeleteRequest, abandon bool) (profile.Board, DeleteResult, error) {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	if err := c.deletable(page, req.ID, req.Name, false); err != nil {
		return profile.Board{}, DeleteResult{}, err
	}
	hold, cancel := context.WithTimeout(ctx, 10*time.Second)
	m, err := c.Quiesce(hold, req.ID)
	cancel()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("requests to the board did not end: %w", ErrQuiesced)
		}
		return profile.Board{}, DeleteResult{}, err
	}
	// Everything again, now that nothing else can use or change the board.
	if err := c.deletable(page, req.ID, req.Name, true); err != nil {
		m.Resume()
		return profile.Board{}, DeleteResult{}, err
	}
	c.mu.Lock()
	svc := m.s.svc
	c.mu.Unlock()
	if err := checkIdle(ctx, svc); err != nil {
		m.Resume()
		return profile.Board{}, DeleteResult{}, err
	}

	if err := checkOrphanAbandonment(ctx, svc, abandon); err != nil {
		m.Resume()
		return profile.Board{}, DeleteResult{}, err
	}

	var removed profile.Board
	var pin profile.Pin
	err = m.RetireChecked(ctx, func(ctx context.Context, svc *boardService) error {
		// Nothing can launch any more.
		if err := checkIdle(ctx, svc); err != nil {
			return err
		}
		if err := checkOrphanAbandonment(ctx, svc, abandon); err != nil {
			return err
		}
		// No registered working folder, of this board or another, may be inside
		// what is about to move: it would go with the board.
		if err := c.checkNoWorkspaceInside(ctx, req.ID, svc); err != nil {
			return err
		}
		// The folder the board runs on is the one its lock is on, and the one
		// the catalog lists. The catalog moves that directory and no other.
		fresh, err := c.cat.Get(req.ID)
		if err != nil {
			return err
		}
		if fresh.Status != profile.StatusReady || fresh.Name != req.Name {
			return fmt.Errorf("the folder of the board changed: %w", ErrBoardChanged)
		}
		p, err := svc.Lock.Pin(fresh.Root)
		if err != nil {
			return fmt.Errorf("%w: %w", errKeepClosed, err)
		}
		pin, removed = p, fresh
		return nil
	}, func(root string) error {
		err := c.cat.RemovePinned(req.ID, pin, c.survivor)
		if err != nil {
			// A failure that left the catalog no longer listing the board, and
			// recording where its files are, has finished the removal, which is
			// also what recovery does. One that is not on record as detached is
			// not known to have: it stays an error, and the board stays down.
			if _, getErr := c.cat.Get(req.ID); errors.Is(getErr, profile.ErrNotFound) {
				if left, lerr := c.cat.Detached(); lerr == nil && slices.Contains(left, req.ID) {
					return nil
				}
			}
			if errors.Is(err, profile.ErrUnsafe) {
				err = fmt.Errorf("%w: %w", errKeepClosed, err)
			}
		}
		return err
	})
	if err != nil {
		if errors.Is(err, ErrBoardBusy) || errors.Is(err, ErrOrphanCleanup) || errors.Is(err, ErrBoardChanged) || errors.Is(err, ErrClosing) ||
			errors.Is(err, profile.ErrLastBoard) || errors.Is(err, profile.ErrUnsafe) || errors.Is(err, ErrNestedWorkspace) {
			return profile.Board{}, DeleteResult{}, err
		}
		fmt.Fprintf(c.log, "lunar: delete board %q: %v\n", req.Name, err)
		return profile.Board{}, DeleteResult{}, fmt.Errorf("%w: %w", errDeleteFailed, err)
	}

	c.mu.Lock()
	for k, v := range c.confirm {
		if v.id == req.ID {
			delete(c.confirm, k)
		}
	}
	c.mu.Unlock()

	res := DeleteResult{Deleted: true, ID: req.ID, Cleanup: "complete"}
	if err := c.cat.CleanupDetached(req.ID); err != nil {
		res.Cleanup = "incomplete"
		fmt.Fprintf(c.log, "lunar: the files of deleted board %q remain and will be removed at the next start: %v\n", req.Name, err)
	}
	return removed, res, nil
}

// survivor says whether one of the boards that would remain runs, and so can
// be shown. The catalog asks while it holds its lock, after the board's own
// work has ended, so that a board lost meanwhile stops the deletion.
func (c *coordinator) survivor(others []profile.Board) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, b := range others {
		if s := c.slots[b.ID]; s != nil && s.state == stateRunning && !s.retire && b.Status == profile.StatusReady {
			return nil
		}
	}
	return fmt.Errorf("no other board is usable: %w", profile.ErrLastBoard)
}

// registeredFolders lists the working folders registered on every board, for
// the cleanup of removed folders, which never enters one. A board that is not
// running, or cannot list its folders, makes the list unknown, and the cleanup
// is kept for later; a board that is being removed is not asked.
func (c *coordinator) registeredFolders() ([]string, error) {
	type ask struct {
		id  string
		svc *boardService
	}
	var asks []ask
	c.mu.Lock()
	for id, s := range c.slots {
		switch {
		case s.retire:
		case s.state != stateRunning || s.svc == nil:
			c.mu.Unlock()
			return nil, fmt.Errorf("board %q is not running, so its working folders are not known: %w", s.board.Name, ErrNotRunning)
		default:
			asks = append(asks, ask{id, s.svc})
		}
	}
	c.mu.Unlock()
	var out []string
	for _, a := range asks {
		if a.svc.Folders == nil {
			return nil, fmt.Errorf("board %s cannot list its working folders", a.id)
		}
		paths, err := a.svc.Folders(context.Background())
		if err != nil {
			return nil, err
		}
		out = append(out, paths...)
	}
	return out, nil
}

// ErrNestedWorkspace means a working folder is registered inside the board's
// folder, which would be moved with it.
var ErrNestedWorkspace = errors.New("a working folder is inside the board's folder")

// checkNoWorkspaceInside fails if a working folder registered on svc, or on any
// other running board, is the folder of the board id or lies physically within
// it, whatever path it is registered under. A board that cannot list its
// folders is not removed.
func (c *coordinator) checkNoWorkspaceInside(ctx context.Context, id string, svc *boardService) error {
	root, err := c.cat.Get(id)
	if err != nil {
		return err
	}
	rootInfo, err := os.Stat(root.Root)
	if err != nil {
		return fmt.Errorf("the board's folder cannot be checked: %w", errors.Join(profile.ErrUnsafe, err))
	}
	if nested, err := profile.FindNestedRoot(root.Root); err != nil {
		return fmt.Errorf("the board's folder cannot be checked for data roots inside it: %w", errors.Join(ErrBoardBusy, err))
	} else if nested != "" {
		return fmt.Errorf("%q is a data root of its own: %w", nested, ErrNestedWorkspace)
	}
	services := []*boardService{svc}
	c.mu.Lock()
	for sid, s := range c.slots {
		if sid != id && s.svc != nil {
			services = append(services, s.svc)
		}
	}
	c.mu.Unlock()
	for _, s := range services {
		if s.Folders == nil {
			return fmt.Errorf("a board cannot say which working folders it has: %w", ErrBoardBusy)
		}
		paths, err := s.Folders(ctx)
		if err != nil {
			return fmt.Errorf("the working folders could not be listed: %w", ErrBoardBusy)
		}
		for _, p := range paths {
			inside, err := within(p, rootInfo)
			if err != nil {
				return fmt.Errorf("the working folder %q cannot be checked: %w", p, errors.Join(ErrBoardBusy, err))
			}
			if inside {
				return fmt.Errorf("%q: %w", p, ErrNestedWorkspace)
			}
		}
	}
	return nil
}

// within says whether path is the directory root, or below it, going by what
// the files are and not how they are spelled. A path that is gone is not.
func within(path string, root os.FileInfo) (bool, error) {
	p, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for {
		fi, err := os.Stat(p)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return false, nil
			}
			return false, err
		}
		if os.SameFile(fi, root) {
			return true, nil
		}
		parent := filepath.Dir(p)
		if parent == p {
			return false, nil
		}
		p = parent
	}
}

var errDeleteFailed = errors.New("the board could not be deleted")

// checkIdle fails unless the board says that no agent is live on it.
func checkIdle(ctx context.Context, svc *boardService) error {
	if svc == nil || svc.Live == nil {
		return fmt.Errorf("the board cannot say whether agents are live: %w", ErrBoardBusy)
	}
	n, err := svc.Live(ctx)
	if err != nil {
		return fmt.Errorf("the live agents could not be counted: %w", ErrBoardBusy)
	}
	if n > 0 {
		return ErrBoardBusy
	}
	return nil
}

func pendingOrphanCleanup(ctx context.Context, svc *boardService) (bool, error) {
	if svc == nil || svc.OrphanCleanup == nil {
		return false, nil
	}
	return svc.OrphanCleanup(ctx)
}

func checkOrphanAbandonment(ctx context.Context, svc *boardService, abandon bool) error {
	pending, err := pendingOrphanCleanup(ctx, svc)
	if err == nil && pending && !abandon {
		return ErrOrphanCleanup
	}
	return err
}

// CleanupDetached deletes what earlier removals left in the catalog's detached
// folders, and reports what remains. The app calls it once at start.
func (c *coordinator) CleanupDetached() []string {
	ids, err := c.cat.Detached()
	if err != nil {
		fmt.Fprintf(c.log, "lunar: list removed boards: %v\n", err)
		return nil
	}
	var left []string
	if un, err := c.cat.Unresolved(); err != nil {
		fmt.Fprintf(c.log, "lunar: list removals that were not verified: %v\n", err)
	} else {
		for _, u := range un {
			fmt.Fprintf(c.log, "lunar: board %q was removed from the list, but what became of its folder was not verified; nothing was deleted (profile id %s)\n", u.Name, u.ID)
			left = append(left, u.ID)
		}
	}
	for _, id := range ids {
		if err := c.cat.CleanupDetached(id); err != nil {
			fmt.Fprintf(c.log, "lunar: the files of a deleted board remain: %v\n", err)
			left = append(left, id)
		}
	}
	return left
}

// deleteCommand is the "delete" profile command.
func deleteCommand(ctx context.Context, call ProfileCall) (int, any, error) {
	var req DeleteRequest
	// A deletion request may carry the explicit orphan cleanup opt-in.
	// Unknown fields, including paths, are refused.
	dec := json.NewDecoder(bytes.NewReader(call.Body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.ID == "" || req.Name == "" || dec.More() {
		return 0, nil, board.ErrInvalid
	}
	c := call.Boards
	if c == nil {
		return http.StatusNotFound, map[string]string{"error": "not_found"}, nil
	}
	if req.Confirm == "" {
		token, ttl, orphanCleanup, err := c.confirmDelete(ctx, call.Binding, req.ID, req.Name)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, map[string]any{"id": req.ID, "name": req.Name, "confirm": token, "expires_in": int(ttl.Seconds()), "orphan_cleanup": orphanCleanup}, nil
	}
	res, err := c.DeleteProfile(ctx, call.Binding, req)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, res, nil
}

// registerDelete makes the Mac app serve the delete command.
func registerDelete(c *coordinator) error { return c.Command("delete", deleteCommand) }
