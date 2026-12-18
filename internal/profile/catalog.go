package profile

// The catalog is the private list of named boards of the Mac app. It is storage
// only: it says which data roots exist, what they are called and which one was
// used last. It never opens a board, takes a profile lock, starts an agent or
// decides when a board may be copied or deleted; the desktop coordinator does,
// and calls the catalog to record the outcome.
//
// # Layout
//
//	<Application Support>/Lunar[ Dev]/
//	    catalog.json            the manifest, replaced atomically, mode 0600
//	    catalog.json.prev       the manifest before its last replacement
//	    catalog.bootstrapped    durable marker: the catalog has been created
//	    catalog.lock            serializes every operation, across processes
//	    .reserve-<id>.lock      held by the owner of an unpublished board
//	    profiles/default        the board adopted from before the catalog
//	    profiles/<id>           every later board, named after its opaque ID
//	    profiles/.staging-<id>  a board being created or imported
//	    profiles/.detached-<id> a deleted board waiting for CleanupDetached
//
// Production and Lunar Dev have separate application directories and so
// separate catalogs. A fixture passes a temporary base to LayoutIn.
//
// # Rules for dependents
//
//   - Use Board.Root of a board whose Status is StatusReady, and no other path.
//     Roots are never derived from a name, an ID alone or a request path, and
//     are returned with symbolic links in place, as the tmux address of a board
//     hashes the cleaned path.
//   - Acquire the profile lock of a root (AcquireDesktop) before Remove and keep
//     it until the removal returns, so that no store is open on it.
//   - Names are validated by NormalizeName; callers send raw text and show
//     Board.Name.
//   - IDs are 32 lowercase hex digits, never reused, and never "default".
//
// # First launch
//
// With no catalog and no bootstrap marker, Open adopts profiles/default as the
// board named Default if it is a real directory, leaving its contents alone, and
// otherwise creates it empty. It writes the catalog and then the marker. Nothing
// else is ever adopted: directories in profiles/ that the catalog does not list
// are ignored, never scanned for boards.
//
// # Recovery
//
// Every operation runs under catalog.lock, reads the manifest again and first
// finishes what an interrupted operation left:
//
//   - A board still being staged whose owner is gone (its .reserve lock is free)
//     is discarded, removing only directories the reservation provably made.
//     It is promoted only if a .reserve-<id>.done commit mark exists, which is
//     written after the board was recorded as ready; no other evidence counts,
//     in the current manifest or one restored from catalog.json.prev. An
//     aborted or rejected reservation leaves no mark, so it is never promoted.
//   - A board being removed is detached (its root renamed to .detached-<id>) and
//     dropped from the catalog. A removed board's directory is deleted only by
//     CleanupDetached, never by recovery.
//   - If Publish renamed the staging directory but could not record it, the
//     reservation stays valid: Publish may be retried, and Abort discards the
//     renamed directory as well. If the process dies instead, the rule above
//     completes the publish.
//   - The application and profiles directories are bound at Open. If either is
//     renamed or replaced afterwards, every operation fails with ErrUnsafe
//     before reading or changing anything.
//   - A board whose root is gone is kept, with StatusMissing. It is never
//     recreated; remove it to forget it.
//   - A board whose root is a symbolic link or not a directory has StatusUnsafe.
//   - Metadata that does not parse, fails validation, or is missing while the
//     marker exists, or with catalog.json.prev or .corrupt still there,
//     makes every operation fail with ErrCorrupt. Nothing is
//     overwritten and Default is not recreated. A manifest with no published
//     board is damaged. Recover restores
//     catalog.json.prev if it is valid, setting the damaged file aside as
//     catalog.json.corrupt. Boards published before that copy was written
//     are listed by it; a board created after it keeps its directory but is
//     not in the catalog, and is never adopted.
//   - Deleting Default is an ordinary removal. As the marker stays, it is not
//     recreated by a later launch.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

var (
	ErrCorrupt     = errors.New("board catalog is damaged")
	ErrUnsafe      = errors.New("unsafe board directory")
	ErrNotFound    = errors.New("no such board")
	ErrDuplicate   = errors.New("a board with this name already exists")
	ErrInvalidName = errors.New("invalid board name")
	ErrLastBoard   = errors.New("the last board cannot be removed")
	ErrNotReserved = errors.New("board reservation is no longer valid")
	// ErrRemoving means a removal failed after it began to change storage and the
	// catalog cannot tell whether the board is still there. The board must not be
	// used until a later operation of the catalog has finished or undone it.
	ErrRemoving = errors.New("the removal of the board is unfinished")
	// errPinMismatch means a directory is not the one a removal was asked for.
	errPinMismatch = errors.New("the directory is not the one being removed")
	// errUnverified means that a directory was moved and then could not be
	// found or checked. It is not put back; the removal stays recorded, for
	// recovery to complete.
	errUnverified = errors.New("the detached directory cannot be verified")
)

const (
	catalogFile    = "catalog.json"
	prevFile       = "catalog.json.prev"
	corruptFile    = "catalog.json.corrupt"
	markerFile     = "catalog.bootstrapped"
	catalogLock    = "catalog.lock"
	legacyKey      = "default"
	defaultName    = "Default"
	stagingPrefix  = ".staging-"
	detachedPrefix = ".detached-"
	maxNameRunes   = 64
)

const (
	stateStaging  = "staging"
	stateReady    = "ready"
	stateRemoving = "removing"
)

var (
	idPattern  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	keyPattern = regexp.MustCompile(`^(default|[0-9a-f]{32})$`)
)

// Layout says where a catalog and its boards live.
type Layout struct {
	// Dir is the application directory that holds the catalog.
	Dir string
	// Profiles holds every board root.
	Profiles string
	// Legacy is the root of the board that existed before the catalog.
	Legacy string
	// outside is set by FixtureLayout only: Legacy is then a directory of its
	// own, not profiles/default.
	outside bool
}

// FixtureLayout is the layout of a fixture build whose board must stay at root,
// as its QA harness expects. root is checked as DisposableRoot does and becomes
// the board named Default. The catalog and every later board live in a private
// sibling directory, root + ".catalog", so that they are neither inside the
// board, which can be deleted, nor in the page's storage under it. The sibling
// is as disposable as root, inside the same temporary directory.
func FixtureLayout(root string) (Layout, error) {
	root, err := DisposableRoot(root)
	if err != nil {
		return Layout{}, err
	}
	dir := root + ".catalog"
	return Layout{Dir: dir, Profiles: filepath.Join(dir, "profiles"), Legacy: root, outside: true}, nil
}

// rootOf is the directory of the board with the root key.
func (c *Catalog) rootOf(key string) string {
	if key == legacyKey {
		return c.layout.Legacy
	}
	return filepath.Join(c.layout.Profiles, key)
}

// DefaultLayout is the layout of the current user's app of variant v. It fails
// with ErrUnsupported away from macOS.
func DefaultLayout(v Variant) (Layout, error) {
	legacy, err := Root(v)
	if err != nil {
		return Layout{}, err
	}
	return layoutOf(legacy), nil
}

// LayoutIn is DefaultLayout with base in place of Application Support, on any
// system. base must be an absolute path to an existing directory.
func LayoutIn(base string, v Variant) (Layout, error) {
	legacy, err := RootIn(base, v)
	if err != nil {
		return Layout{}, err
	}
	return layoutOf(legacy), nil
}

func layoutOf(legacy string) Layout {
	profiles := filepath.Dir(legacy)
	return Layout{Dir: filepath.Dir(profiles), Profiles: profiles, Legacy: legacy}
}

// Status is the condition of the directory of a board.
type Status string

const (
	StatusReady   Status = "ready"
	StatusMissing Status = "missing"
	StatusUnsafe  Status = "unsafe"
)

// Board is one entry of the catalog.
type Board struct {
	ID     string
	Name   string
	Root   string
	Seq    int // creation order; never reused
	Status Status
}

// Catalog gives access to the catalog of one layout. It holds no state besides
// the layout, so any number of Catalogs, in any processes, may share one.
type Catalog struct {
	layout Layout
	mu     sync.Mutex
	// dir and profiles are the directories validated by check. Every
	// transaction confirms that the paths still lead to them.
	dir, profiles os.FileInfo
	// guard lists the working folders that cleanup must not enter.
	guard func() ([]string, error)
}

type entry struct {
	ID    string `json:"id"`
	Key   string `json:"key"`
	Name  string `json:"name"`
	Seq   int    `json:"seq"`
	State string `json:"state"`
	// Pin is the identity of the directory a removal was asked for, kept while
	// the board is being removed so that recovery moves that directory and no
	// other.
	Pin *Pin `json:"pin,omitempty"`
	// WasActive is set while a removal is pending on the board that was the
	// selected one, so that backing the removal out selects it again.
	WasActive bool `json:"was_active,omitempty"`
}

type manifest struct {
	Version    int      `json:"version"`
	NextSeq    int      `json:"next_seq"`
	LastActive string   `json:"last_active,omitempty"`
	Boards     []entry  `json:"boards"`
	Retired    []string `json:"retired,omitempty"`  // IDs and keys never to be reused
	Detached   []string `json:"detached,omitempty"` // IDs of directories to clean up
	// DetachedDirs is the identity of each detached directory, which cleanup
	// deletes only while it is still that one.
	DetachedDirs map[string]FileID `json:"detached_dirs,omitempty"`
	// DetachedFrom is the path each detached directory was moved from, which
	// cleanup uses to find the working folders registered inside it.
	DetachedFrom map[string]string `json:"detached_from,omitempty"`
	// Unresolved records removals that were asked for on a pinned directory and
	// whose outcome is not known: the board is gone from the catalog, but what
	// became of its directory could not be established, so nothing was deleted.
	Unresolved map[string]Unresolved `json:"unresolved,omitempty"`
}

// Unresolved is a removal whose outcome could not be verified. Nothing of it was
// deleted; the person is told, and the directory, which may be under the
// profiles directory as the board's key or as a detached directory, is theirs
// to look at.
type Unresolved struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Key  string `json:"key"`
	Pin  Pin    `json:"pin"`
}

// Open returns the catalog of layout, creating it on the first launch as
// described in the package documentation, and recovering from interrupted
// operations.
func Open(layout Layout) (*Catalog, error) {
	c := &Catalog{layout: layout}
	if err := c.check(); err != nil {
		return nil, err
	}
	err := c.run(true, true, func(*manifest) error { return nil })
	if err != nil {
		return nil, err
	}
	return c, nil
}

// NormalizeName returns the stored form of a board name: outer white space
// trimmed, Unicode NFC, 1 to 64 code points, no control or line separator
// characters. Internal spaces and case are kept.
func NormalizeName(name string) (string, error) {
	if !utf8.ValidString(name) {
		return "", fmt.Errorf("name is not valid UTF-8: %w", ErrInvalidName)
	}
	name = strings.TrimSpace(norm.NFC.String(name))
	n := utf8.RuneCountInString(name)
	if n < 1 || n > maxNameRunes {
		return "", fmt.Errorf("name must have 1 to %d characters, not %d: %w", maxNameRunes, n, ErrInvalidName)
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return "", fmt.Errorf("name must not contain control characters: %w", ErrInvalidName)
		}
	}
	return name, nil
}

var folder = cases.Fold()

// nameKey is what two names are compared by.
func nameKey(name string) string { return norm.NFC.String(folder.String(norm.NFC.String(name))) }

// List returns every published board in creation order.
func (c *Catalog) List() ([]Board, error) {
	var out []Board
	err := c.tx(false, func(m *manifest) error {
		for _, e := range sorted(m) {
			if e.State == stateReady {
				out = append(out, c.board(e))
			}
		}
		return nil
	})
	return out, err
}

// Get returns the board with the ID.
func (c *Catalog) Get(id string) (Board, error) {
	var b Board
	err := c.tx(false, func(m *manifest) error {
		e := find(m, id, stateReady)
		if e == nil {
			return fmt.Errorf("board %q: %w", id, ErrNotFound)
		}
		b = c.board(*e)
		return nil
	})
	return b, err
}

// Active returns the board selected last, or the oldest one if none was
// selected or the selected one is gone.
func (c *Catalog) Active() (Board, error) {
	var b Board
	err := c.tx(false, func(m *manifest) error {
		e := find(m, m.LastActive, stateReady)
		if e == nil {
			for _, o := range sorted(m) {
				if o.State == stateReady {
					e = &o
					break
				}
			}
		}
		if e == nil {
			return ErrNotFound
		}
		b = c.board(*e)
		return nil
	})
	return b, err
}

// SetActive records id as the board selected last.
func (c *Catalog) SetActive(id string) error {
	return c.tx(true, func(m *manifest) error {
		if find(m, id, stateReady) == nil {
			return fmt.Errorf("board %q: %w", id, ErrNotFound)
		}
		m.LastActive = id
		return nil
	})
}

// Reservation is a board that is being created or imported. Its name and ID are
// taken, and Dir is a private empty directory to fill. Publish makes it a board
// by moving Dir to the final root; Abort discards it. A process that dies
// holding one leaves it for recovery.
type Reservation struct {
	c    *Catalog
	id   string
	dir  string
	lock *os.File
	// info identifies the staging directory, which keeps its identity when
	// renamed. Publish and Abort only move or delete a directory that is it.
	info os.FileInfo
	// mu serializes Publish and Abort, and guards done and renamed.
	mu   sync.Mutex
	done bool
	// renamed is set once Publish moved Dir to the final root. If recording it
	// then failed, Publish may be retried and Abort discards the final root.
	renamed bool
	// aborting is set when Abort is first tried. From then on the reservation
	// can no longer be published, even if Abort failed and is to be retried.
	aborting bool
	// recorded is set when the lock file holds the identity of the directory
	// that is now at the final root, which recovery needs to remove it.
	recorded bool
}

// ID is the ID the board will have.
func (r *Reservation) ID() string { return r.id }

// Dir is where to build the board. It is not its final root: do not start
// anything there whose address depends on the path, such as tmux sessions.
func (r *Reservation) Dir() string { return r.dir }

// Reserve takes a validated name and a fresh ID, and creates the staging
// directory.
func (c *Catalog) Reserve(name string) (*Reservation, error) {
	name, err := NormalizeName(name)
	if err != nil {
		return nil, err
	}
	var r *Reservation
	err = c.tx(true, func(m *manifest) error {
		r = nil
		if err := checkName(m, "", name); err != nil {
			return err
		}
		id, err := newID(m)
		if err != nil {
			return err
		}
		lock, err := c.holdReservation(id)
		if err != nil {
			return err
		}
		dir := filepath.Join(c.layout.Profiles, stagingPrefix+id)
		if err := os.Mkdir(dir, 0o700); err != nil {
			lock.Close()
			os.Remove(lock.Name())
			return fmt.Errorf("stage board: %w", err)
		}
		info, err := os.Lstat(dir)
		if err != nil {
			lock.Close()
			os.Remove(lock.Name())
			os.Remove(dir)
			return fmt.Errorf("stage board: %w", err)
		}
		if err := recordOwned(lock, info); err != nil {
			lock.Close()
			os.Remove(lock.Name())
			os.Remove(dir)
			return fmt.Errorf("stage board: %w", err)
		}
		m.Boards = append(m.Boards, entry{ID: id, Key: id, Name: name, Seq: m.NextSeq, State: stateStaging})
		m.NextSeq++
		r = &Reservation{c: c, id: id, dir: dir, lock: lock, info: info, recorded: true}
		return nil
	})
	if err != nil {
		if r != nil {
			// The reservation could not be recorded: take back what was made.
			// The directory is empty and ours, so a plain Remove suffices.
			r.lock.Close()
			os.Remove(r.lock.Name())
			if r.owns(r.dir) {
				os.Remove(r.dir)
			}
		}
		return nil, err
	}
	return r, nil
}

// Root is the final root of the board: where Publish moves Dir, and where Place
// has its callback create the board.
func (r *Reservation) Root() string { return r.c.rootOf(r.id) }

// CheckName reports whether name is valid and free now, as Reserve would find
// it. It reserves nothing, so the answer can be out of date at once.
func (c *Catalog) CheckName(name string) error {
	name, err := NormalizeName(name)
	if err != nil {
		return err
	}
	return c.tx(false, func(m *manifest) error { return checkName(m, "", name) })
}

// Place publishes a board that is built at its final root rather than moved
// from Dir, such as a copy that was staged beside it. place must create Root
// in one atomic step that does not replace anything, and leave nothing there
// if it fails: then the reservation is as before and Place may be repeated, or
// the reservation aborted. If place succeeds the board is recorded. If that
// fails, Publish may be retried and Abort discards the board.
func (r *Reservation) Place(place func(root string) error) (Board, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var b Board
	if r.done || r.aborting {
		return b, ErrNotReserved
	}
	if !r.renamed {
		if !r.owns(r.dir) {
			return b, fmt.Errorf("staging directory %q was replaced: %w", r.dir, ErrUnsafe)
		}
		final := r.Root()
		if _, err := os.Lstat(final); err == nil {
			return b, fmt.Errorf("root %q already exists: %w", final, ErrCorrupt)
		}
		// Only the empty directory of this reservation is taken away. With it gone,
		// a crash after the board is placed is the case that recovery finishes:
		// published, not recorded.
		if err := os.Remove(r.dir); err != nil {
			return b, fmt.Errorf("place board: %w", err)
		}
		if err := place(final); err != nil {
			if merr := os.Mkdir(r.dir, 0o700); merr != nil {
				return b, errors.Join(err, merr)
			}
			if info, ierr := os.Lstat(r.dir); ierr == nil {
				r.info = info
			}
			return b, err
		}
		info, err := os.Lstat(final)
		if err != nil || !info.IsDir() {
			return b, fmt.Errorf("placed board %q: %w", final, ErrUnsafe)
		}
		r.info = info
		r.renamed = true
		r.recorded = false
		syncDir(r.c.layout.Profiles)
	}
	return r.publishLocked()
}

// Publish moves the staged directory to the final root of the board and adds
// the board to the catalog.
func (r *Reservation) Publish() (Board, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.publishLocked()
}

func (r *Reservation) publishLocked() (Board, error) {
	var b Board
	if r.done || r.aborting {
		return b, ErrNotReserved
	}
	if r.renamed && !r.recorded {
		// A board placed at its root is a new directory. Until its identity is
		// durably recorded, recovery cannot tell it from one that is not ours.
		if err := recordOwned(r.lock, r.info); err != nil {
			return b, fmt.Errorf("record placed board: %w", err)
		}
		r.recorded = true
	}
	err := r.c.tx(true, func(m *manifest) error {
		e := find(m, r.id, stateStaging)
		if e == nil {
			return fmt.Errorf("board %q: %w", r.id, ErrNotReserved)
		}
		final := r.c.rootOf(e.Key)
		if r.renamed {
			// A previous Publish moved the directory but could not record it:
			// finish by recording it, once the final root is confirmed ours.
			if !r.owns(final) {
				return fmt.Errorf("root %q is not the board that was staged: %w", final, ErrUnsafe)
			}
		} else {
			if !r.owns(r.dir) {
				return fmt.Errorf("staging directory %q was replaced: %w", r.dir, ErrUnsafe)
			}
			if _, err := os.Lstat(final); err == nil {
				return fmt.Errorf("root %q already exists: %w", final, ErrCorrupt)
			}
			if err := os.Rename(r.dir, final); err != nil {
				return fmt.Errorf("publish board: %w", err)
			}
			r.renamed = true
			syncDir(r.c.layout.Profiles)
		}
		e.State = stateReady
		b = r.c.board(*e)
		return nil
	})
	if err == nil {
		r.release(true)
	}
	return b, err
}

// owns reports whether path is the directory this reservation staged.
func (r *Reservation) owns(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.IsDir() && os.SameFile(fi, r.info)
}

// discard deletes path if it is the staged directory, and leaves a different
// directory there alone.
func (r *Reservation) discard(path string) error {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if !r.owns(path) {
		return fmt.Errorf("%q is not the board that was staged, left in place: %w", path, ErrUnsafe)
	}
	return os.RemoveAll(path)
}

// Abort discards the reservation and its directory. It does nothing after
// Publish or a previous Abort. If it fails, the reservation can no longer be
// published and Abort may be called again once writes work. If a directory other than the staged one is
// found where the board was, it is left alone and Abort fails with ErrUnsafe.
func (r *Reservation) Abort() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.done {
		return nil
	}
	r.aborting = true
	err := r.c.tx(true, func(m *manifest) error {
		e := find(m, r.id, stateStaging)
		if e == nil {
			return nil
		}
		if r.renamed {
			// Publish moved the board but could not record it. It was never
			// published, so the reservation owner discards it too.
			if err := r.discard(r.c.rootOf(e.Key)); err != nil {
				return err
			}
		} else if err := r.discard(r.dir); err != nil {
			return err
		}
		drop(m, e.ID)
		return nil
	})
	if err == nil {
		r.release(false)
	}
	return err
}

// release ends the reservation. A committed one leaves a durable .done mark in
// place of its lock file, which is the only evidence recovery accepts that a
// staged entry in an older manifest (restored from catalog.json.prev) was
// published. An aborted one leaves nothing, so it can never be promoted.
func (r *Reservation) release(committed bool) {
	r.done = true
	if committed {
		if err := r.c.markCommitted(r.id, r.lock); err != nil {
			// The manifest already lists the board as ready. Without the mark a
			// restored older manifest drops it, which leaves its directory alone.
			r.lock.Close()
			os.Remove(r.lock.Name())
			return
		}
	}
	r.lock.Close()
	if !committed {
		os.Remove(r.lock.Name())
	}
}

func (c *Catalog) donePath(id string) string {
	return filepath.Join(c.layout.Dir, ".reserve-"+id+".done")
}

// markCommitted turns the held lock file into the durable commit mark.
func (c *Catalog) markCommitted(id string, lock *os.File) error {
	if err := lock.Sync(); err != nil {
		return err
	}
	if err := os.Rename(lock.Name(), c.donePath(id)); err != nil {
		return err
	}
	syncDir(c.layout.Dir)
	return nil
}

// pruneCommitMarks removes commit marks that no older manifest can need: those
// of boards that catalog.json.prev, if readable, no longer lists as staged.
func (c *Catalog) pruneCommitMarks() {
	marks, _ := filepath.Glob(filepath.Join(c.layout.Dir, ".reserve-*.done"))
	if len(marks) == 0 {
		return
	}
	prev, err := c.read(prevFile)
	if err != nil {
		return
	}
	for _, mark := range marks {
		id := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(mark), ".reserve-"), ".done")
		if find(prev, id, stateStaging) == nil {
			os.Remove(mark)
		}
	}
}

// Create reserves name, runs initialize on the staging directory and publishes.
// If initialize fails or panics the board is discarded, and nothing of it is
// left in the catalog. Concurrent calls are safe; they never share a name.
func (c *Catalog) Create(name string, initialize func(dir string) error) (b Board, err error) {
	r, err := c.Reserve(name)
	if err != nil {
		return Board{}, err
	}
	ok := false
	defer func() {
		if !ok {
			if aerr := r.Abort(); aerr != nil {
				err = errors.Join(err, aerr)
			}
		}
	}()
	if initialize != nil {
		if err := initialize(r.Dir()); err != nil {
			return Board{}, fmt.Errorf("initialize board %q: %w", name, err)
		}
	}
	b, err = r.Publish()
	ok = err == nil
	return b, err
}

// Remove drops a board from the catalog and detaches its directory, renaming it
// out of the way without deleting anything. The ID is retired. It fails with
// ErrLastBoard if no other published board would remain. The caller decides
// that the board may go, and holds its profile lock. Call CleanupDetached with
// the ID to delete the files; until then they remain, and are listed by
// Detached.
func (c *Catalog) Remove(id string) error { return c.remove(id, nil, nil) }

// RemovePinned is Remove for a caller that holds the profile lock of the board
// and has pinned its directory with Lock.Pin. It moves the directory only if it
// is still the pinned one, at the start and again once moved (a directory moved
// by mistake is put back), and keeps the pin until the removal is complete, so
// that recovery and cleanup after a crash touch that directory and no other.
//
// survivors is called, under the catalog's lock and before anything changes,
// with the other published boards, and must return nil only if one of them is
// usable; its error refuses the removal.
//
// If the removal fails with ErrRemoving the caller must not use the board again.
func (c *Catalog) RemovePinned(id string, pin Pin, survivors func(others []Board) error) error {
	return c.remove(id, &pin, survivors)
}

// testHook, if set by a test, is called at points of a removal where storage can
// be made to fail.
var testHook func(stage string)

func hook(stage string) {
	if testHook != nil {
		testHook(stage)
	}
}

func (c *Catalog) remove(id string, pin *Pin, survivors func([]Board) error) error {
	// Set once the root has been renamed, or if recording the failure of the
	// removal failed: from then on the board's state is not known to the caller.
	uncertain := false
	err := c.tx(true, func(m *manifest) error {
		e := find(m, id, stateReady)
		if e == nil {
			return fmt.Errorf("board %q: %w", id, ErrNotFound)
		}
		var others []Board
		for _, o := range sorted(m) {
			if o.State == stateReady && o.ID != id {
				others = append(others, c.board(o))
			}
		}
		if len(others) == 0 {
			return ErrLastBoard
		}
		if survivors != nil {
			if err := survivors(others); err != nil {
				return err
			}
		}
		root := c.rootOf(e.Key)
		if fi, err := os.Lstat(root); err == nil && !fi.IsDir() {
			return fmt.Errorf("root of board %q is not a directory: %w", id, ErrUnsafe)
		}
		if pin != nil && !pin.matches(root) {
			return fmt.Errorf("the folder of board %q is not the one that was held: %w", id, ErrUnsafe)
		}
		if nested, err := FindNestedRoot(root); err != nil {
			return fmt.Errorf("the folder of board %q cannot be checked for data roots inside it: %w", id, errors.Join(ErrUnsafe, err))
		} else if nested != "" {
			return fmt.Errorf("%q is a data root of its own inside the folder of board %q, which would be moved with it: %w", nested, id, ErrUnsafe)
		}
		last := m.LastActive
		e.State, e.Pin = stateRemoving, pin
		e.WasActive = m.LastActive == id
		if m.LastActive == id {
			m.LastActive = ""
		}
		// Saved in this state first, so a crash before the rename completes it.
		if err := c.save(m); err != nil {
			e.State, e.Pin, e.WasActive, m.LastActive = stateReady, nil, false, last
			return err
		}
		hook("saved")
		if err := c.detach(m, e); err != nil {
			if errors.Is(err, errUnverified) {
				// Moved, and not known to be the pinned directory any more:
				// the file says "removing", which is what recovery completes.
				uncertain = true
				return err
			}
			// Nothing was moved, or what was moved is back: the board is as it
			// was, not left half removed for the next operation to finish under a
			// board that runs on.
			if errors.Is(err, errPinMismatch) {
				err = fmt.Errorf("the folder of board %q is not the one that was held: %w", id, errors.Join(ErrUnsafe, err))
			}
			e.State, e.Pin, e.WasActive, m.LastActive = stateReady, nil, false, last
			if saveErr := c.save(m); saveErr != nil {
				// The file says "removing" while the board may run on.
				uncertain = true
				return errors.Join(err, saveErr)
			}
			return err
		}
		uncertain = true // moved: only the final save is left
		hook("detached")
		return nil
	})
	if err != nil && uncertain {
		err = fmt.Errorf("%w: %w", ErrRemoving, err)
	}
	return err
}

// Detached lists the IDs of removed boards whose directories remain.
func (c *Catalog) Detached() ([]string, error) {
	var out []string
	err := c.tx(false, func(m *manifest) error {
		out = slices.Clone(m.Detached)
		return nil
	})
	return out, err
}

// Unresolved lists the removals whose outcome could not be verified, oldest
// first by ID. Their directories were not deleted.
func (c *Catalog) Unresolved() ([]Unresolved, error) {
	var out []Unresolved
	err := c.tx(false, func(m *manifest) error {
		for _, u := range m.Unresolved {
			out = append(out, u)
		}
		slices.SortFunc(out, func(a, b Unresolved) int { return strings.Compare(a.ID, b.ID) })
		return nil
	})
	return out, err
}

// ResolveRemoval forgets an unresolved removal, once the person has looked at
// the directory. It deletes nothing.
func (c *Catalog) ResolveRemoval(id string) error {
	return c.tx(true, func(m *manifest) error {
		if _, ok := m.Unresolved[id]; !ok {
			return fmt.Errorf("removal of %q: %w", id, ErrNotFound)
		}
		delete(m.Unresolved, id)
		if len(m.Unresolved) == 0 {
			m.Unresolved = nil
		}
		return nil
	})
}

// CleanupDetached deletes the directory of a removed board, and forgets it.
func (c *Catalog) CleanupDetached(id string) error {
	return c.tx(true, func(m *manifest) error {
		i := slices.Index(m.Detached, id)
		if i < 0 {
			return fmt.Errorf("detached board %q: %w", id, ErrNotFound)
		}
		if err := c.removeDetachedDir(id, m.DetachedDirs[id], m.DetachedFrom[id]); err != nil {
			return err
		}
		m.Detached = slices.Delete(m.Detached, i, i+1)
		delete(m.DetachedDirs, id)
		if len(m.DetachedDirs) == 0 {
			m.DetachedDirs = nil
		}
		delete(m.DetachedFrom, id)
		if len(m.DetachedFrom) == 0 {
			m.DetachedFrom = nil
		}
		return nil
	})
}

// Recover restores the previous manifest when the current one is damaged or
// missing while the bootstrap marker exists. It sets the damaged file aside as
// catalog.json.corrupt, and does nothing if the catalog is fine. It fails with
// ErrCorrupt if there is no valid previous manifest.
func Recover(layout Layout) error {
	c := &Catalog{layout: layout}
	if err := c.check(); err != nil {
		return err
	}
	unlock, err := c.flock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := c.verify(); err != nil {
		return err
	}
	if _, err := c.read(catalogFile); err == nil {
		return nil
	}
	prev, err := c.read(prevFile)
	if err != nil {
		return fmt.Errorf("no usable previous catalog: %w", ErrCorrupt)
	}
	path := filepath.Join(layout.Dir, catalogFile)
	if _, err := os.Lstat(path); err == nil {
		os.Remove(filepath.Join(layout.Dir, corruptFile))
		if err := os.Rename(path, filepath.Join(layout.Dir, corruptFile)); err != nil {
			return err
		}
	}
	return writeAtomic(path, encode(prev), false)
}

// ---- transactions ----

// tx runs fn on the manifest under the catalog lock, after recovery, and saves
// it if recovery or fn changed it. A write transaction bootstraps a missing
// catalog; a read one fails on it.
func (c *Catalog) tx(write bool, fn func(*manifest) error) error {
	return c.run(write, false, fn)
}

// run is tx; only Open passes boot, so an open catalog that loses its metadata
// reports ErrCorrupt and never writes a new manifest or root.
func (c *Catalog) run(write, boot bool, fn func(*manifest) error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.verify(); err != nil {
		return err
	}
	unlock, err := c.flock()
	if err != nil {
		return err
	}
	defer unlock()
	if err := c.verify(); err != nil {
		return err
	}
	m, err := c.load(boot)
	if err != nil {
		return err
	}
	before := encode(m)
	if err := c.recover(m); err != nil {
		return err
	}
	if err := fn(m); err != nil {
		// Keep recovery done even when fn fails, if it can be kept.
		if write && !slices.Equal(before, encode(m)) {
			_ = c.save(m)
		}
		return err
	}
	if slices.Equal(before, encode(m)) {
		return nil
	}
	return c.save(m)
}

// load reads the manifest, or bootstraps the first one.
func (c *Catalog) load(allowBootstrap bool) (*manifest, error) {
	m, err := c.read(catalogFile)
	if err == nil {
		if _, serr := os.Lstat(filepath.Join(c.layout.Dir, markerFile)); serr != nil {
			if !errors.Is(serr, fs.ErrNotExist) {
				return nil, serr
			}
			if err := writeAtomic(filepath.Join(c.layout.Dir, markerFile), []byte("1\n"), true); err != nil {
				return nil, err
			}
		}
		return m, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if _, serr := os.Lstat(filepath.Join(c.layout.Dir, markerFile)); serr == nil {
		return nil, fmt.Errorf("catalog is missing but was created before (run Recover): %w", ErrCorrupt)
	} else if !errors.Is(serr, fs.ErrNotExist) {
		return nil, serr
	}
	for _, f := range []string{prevFile, corruptFile} {
		if _, serr := os.Lstat(filepath.Join(c.layout.Dir, f)); serr == nil {
			return nil, fmt.Errorf("catalog is missing but %s survives (run Recover): %w", f, ErrCorrupt)
		} else if !errors.Is(serr, fs.ErrNotExist) {
			return nil, serr
		}
	}
	if !allowBootstrap {
		return nil, fmt.Errorf("catalog metadata vanished while the catalog was open: %w", ErrCorrupt)
	}
	return c.bootstrap()
}

func (c *Catalog) bootstrap() (*manifest, error) {
	l := c.layout
	fi, err := os.Lstat(l.Legacy)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Mkdir(l.Legacy, 0o700); err != nil {
			return nil, fmt.Errorf("create the Default board: %w", err)
		}
	case err != nil:
		return nil, err
	case !fi.IsDir():
		return nil, fmt.Errorf("existing root %q is a symbolic link or not a directory: %w", l.Legacy, ErrUnsafe)
	}
	id, err := newID(&manifest{})
	if err != nil {
		return nil, err
	}
	m := &manifest{
		Version: 1, NextSeq: 2,
		Boards: []entry{{ID: id, Key: legacyKey, Name: defaultName, Seq: 1, State: stateReady}},
	}
	if err := c.save(m); err != nil {
		return nil, err
	}
	if err := writeAtomic(filepath.Join(l.Dir, markerFile), []byte("1\n"), true); err != nil {
		return nil, err
	}
	return m, nil
}

func (c *Catalog) read(name string) (*manifest, error) {
	data, err := os.ReadFile(filepath.Join(c.layout.Dir, name))
	if err != nil {
		return nil, err
	}
	m, err := decode(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %v: %w", name, err, ErrCorrupt)
	}
	return m, nil
}

func (c *Catalog) save(m *manifest) error {
	path := filepath.Join(c.layout.Dir, catalogFile)
	return writeAtomic(path, encode(m), true)
}

func encode(m *manifest) []byte {
	data, _ := json.MarshalIndent(m, "", "  ")
	return append(data, '\n')
}

func decode(data []byte) (*manifest, error) {
	var m manifest
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data")
	}
	if m.Version != 1 {
		return nil, fmt.Errorf("unsupported version %d", m.Version)
	}
	ids, keys, names, seqs := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[int]bool{}
	for _, e := range m.Boards {
		if !idPattern.MatchString(e.ID) || !keyPattern.MatchString(e.Key) {
			return nil, fmt.Errorf("bad id or root key in %+v", e)
		}
		if e.Key != e.ID && (e.Key != legacyKey || e.State == stateStaging || e.Name != "Default") {
			return nil, fmt.Errorf("root key %q of board %s is not its own", e.Key, e.ID)
		}
		if e.State != stateStaging && e.State != stateReady && e.State != stateRemoving {
			return nil, fmt.Errorf("bad state %q", e.State)
		}
		if n, err := NormalizeName(e.Name); err != nil || n != e.Name {
			return nil, fmt.Errorf("bad name %q", e.Name)
		}
		if e.Seq < 1 || e.Seq >= m.NextSeq || seqs[e.Seq] {
			return nil, fmt.Errorf("bad sequence %d", e.Seq)
		}
		if ids[e.ID] || keys[e.Key] || (e.State != stateRemoving && names[nameKey(e.Name)]) {
			return nil, fmt.Errorf("duplicate board %q", e.ID)
		}
		if slices.Contains(m.Retired, e.ID) || slices.Contains(m.Retired, e.Key) {
			return nil, fmt.Errorf("board %s is retired", e.ID)
		}
		ids[e.ID], keys[e.Key], seqs[e.Seq] = true, true, true
		if e.State != stateRemoving {
			names[nameKey(e.Name)] = true
		}
	}
	if !slices.ContainsFunc(m.Boards, func(e entry) bool { return e.State == stateReady }) {
		return nil, errors.New("no published board remains")
	}
	for _, id := range m.Detached {
		if !idPattern.MatchString(id) || ids[id] {
			return nil, fmt.Errorf("bad detached id %q", id)
		}
	}
	for id := range m.DetachedDirs {
		if !slices.Contains(m.Detached, id) {
			return nil, fmt.Errorf("identity of %q, which is not detached", id)
		}
	}
	for id := range m.Unresolved {
		if !idPattern.MatchString(id) || ids[id] || slices.Contains(m.Detached, id) {
			return nil, fmt.Errorf("bad unresolved removal %q", id)
		}
	}
	for _, e := range m.Boards {
		if e.Pin != nil && e.State != stateRemoving {
			return nil, fmt.Errorf("board %s is pinned but not being removed", e.ID)
		}
	}
	for _, r := range m.Retired {
		if !keyPattern.MatchString(r) {
			return nil, fmt.Errorf("bad retired entry %q", r)
		}
	}
	// A removing board may still be named: recovery detaches it and drop
	// clears the selection.
	if m.LastActive != "" && find(&m, m.LastActive, stateReady) == nil && find(&m, m.LastActive, stateRemoving) == nil {
		return nil, fmt.Errorf("last active board %q is not a ready board in the catalog", m.LastActive)
	}
	return &m, nil
}

// recover finishes interrupted operations, in memory and on disk, and leaves m
// to be saved.
func (c *Catalog) recover(m *manifest) error {
	for i := 0; i < len(m.Boards); i++ {
		e := &m.Boards[i]
		switch e.State {
		case stateRemoving:
			if c.backOut(m, e) {
				continue
			}
			if err := c.detach(m, e); errors.Is(err, errPinMismatch) {
				// What is there is not what the removal was asked for. Nothing is
				// deleted; the board leaves the catalog, and the removal stays on
				// record as unresolved, with the identity that was pinned, to be
				// reported until it is looked at.
				if m.Unresolved == nil {
					m.Unresolved = map[string]Unresolved{}
				}
				u := Unresolved{ID: e.ID, Name: e.Name, Key: e.Key}
				if e.Pin != nil {
					u.Pin = *e.Pin
				}
				m.Unresolved[e.ID] = u
				drop(m, e.ID)
			} else if err != nil {
				return err
			}
			i--
		case stateStaging:
			id, key := e.ID, e.Key
			held, owned, _, err := c.reservationHeld(id)
			if err != nil {
				return err
			}
			if held {
				continue
			}
			if _, serr := os.Lstat(c.donePath(id)); serr == nil {
				// The reservation committed: its commit mark is durable evidence
				// that the board was recorded as ready, so this manifest is the
				// older one, as when it was restored from its previous copy.
				// Complete the publish.
				if _, err := os.Lstat(c.rootOf(key)); err == nil {
					e.State = stateReady
				} else {
					drop(m, id)
					i--
				}
				continue
			}
			// A reservation that ends without being recorded as ready was never
			// published, whatever the state of its directories: its owner got no
			// success. Only a directory proven to be the one the reservation made
			// is removed; anything else at the path is left for the user.
			staging := filepath.Join(c.layout.Profiles, stagingPrefix+id)
			final := c.rootOf(key)
			for _, path := range []string{staging, final} {
				fi, err := os.Lstat(path)
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				if err != nil {
					return err
				}
				if fi.IsDir() && owned != "" && ownedBy(fi) == owned {
					if err := removeTree(path); err != nil {
						return err
					}
				}
			}
			drop(m, id)
			i--
			os.Remove(filepath.Join(c.layout.Dir, ".reserve-"+id+".lock"))
		}
	}
	c.pruneCommitMarks()
	return nil
}

// backOut cancels a removal that was asked for on a held, pinned directory and
// was interrupted before anything moved: the directory is still in its place,
// and the process that held it is gone, so whoever owns it now may have changed
// it since. The board stays, and the removal is asked for again. It reports
// whether it did.
func (c *Catalog) backOut(m *manifest, e *entry) bool {
	if e.Pin == nil {
		return false
	}
	if fi, err := os.Lstat(c.rootOf(e.Key)); err != nil || !fi.IsDir() {
		return false
	}
	if _, err := os.Lstat(filepath.Join(c.layout.Profiles, detachedPrefix+e.ID)); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if e.WasActive && m.LastActive == "" {
		m.LastActive = e.ID
	}
	e.State, e.Pin, e.WasActive = stateReady, nil, false
	return true
}

// detach renames the root of e, which is being removed, and drops it. It saves
// m, which must hold e as removing.
func (c *Catalog) detach(m *manifest, e *entry) error {
	root := c.rootOf(e.Key)
	det := filepath.Join(c.layout.Profiles, detachedPrefix+e.ID)
	fi, err := os.Lstat(root)
	moved := false
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case !fi.IsDir():
		return fmt.Errorf("root of board %s is not a directory: %w", e.ID, ErrUnsafe)
	default:
		if e.Pin != nil && !e.Pin.matches(root) {
			return fmt.Errorf("%q: %w", root, errPinMismatch)
		}
		if _, err := os.Lstat(det); err == nil {
			return fmt.Errorf("%q already exists: %w", det, ErrCorrupt)
		}
		if err := os.Rename(root, det); err != nil {
			return fmt.Errorf("detach board: %w", err)
		}
		syncDir(c.layout.Profiles)
		moved = true
		hook("moved")
		if e.Pin != nil {
			dfi, derr := os.Lstat(det)
			if derr != nil {
				return fmt.Errorf("%q: %w: %w", det, errUnverified, derr)
			}
			if !dfi.IsDir() || !e.Pin.matches(det) {
				// Something else took the place of root between the check and the
				// rename. Put it back, if its place is still free.
				err := fmt.Errorf("%q: %w", root, errPinMismatch)
				if _, serr := os.Lstat(root); errors.Is(serr, fs.ErrNotExist) {
					if rerr := os.Rename(det, root); rerr != nil {
						err = errors.Join(err, rerr)
					}
					syncDir(c.layout.Profiles)
				}
				return err
			}
			hook("renamed")
		}
	}
	id := e.ID
	var dir FileID
	if e.Pin != nil {
		// The directory that was pinned, whatever is at det now: cleanup removes
		// that one, or nothing.
		if !moved {
			switch fi, derr := os.Lstat(det); {
			case errors.Is(derr, fs.ErrNotExist):
				// Neither where it was nor where it would have gone: it was
				// moved away by something else, and nothing here detached it.
				return fmt.Errorf("the folder of board %s is gone: %w", e.ID, errPinMismatch)
			case derr != nil:
				return derr
			case !fi.IsDir() || !e.Pin.matches(det):
				return fmt.Errorf("%q: %w", det, errPinMismatch)
			default:
				dir = e.Pin.Dir
			}
		} else {
			dir = e.Pin.Dir
		}
	} else if moved || slices.Contains(m.Detached, id) {
		fi, derr := os.Lstat(det)
		switch {
		case errors.Is(derr, fs.ErrNotExist):
			if moved {
				return fmt.Errorf("the detached directory %q vanished: %w", det, ErrCorrupt)
			}
		case derr != nil:
			return derr
		case !fi.IsDir():
			return fmt.Errorf("%q: %w", det, errPinMismatch)
		default:
			dir, _ = idOf(fi)
		}
	} else if fi, derr := os.Lstat(det); derr == nil && fi.IsDir() {
		// A previous run renamed it but crashed before recording it.
		dir, _ = idOf(fi)
	}
	if m.LastActive == id {
		m.LastActive = ""
	}
	drop(m, id)
	if dir != (FileID{}) {
		if !slices.Contains(m.Detached, id) {
			m.Detached = append(m.Detached, id)
		}
		if _, known := m.DetachedDirs[id]; !known {
			if m.DetachedDirs == nil {
				m.DetachedDirs = map[string]FileID{}
			}
			m.DetachedDirs[id] = dir
			if m.DetachedFrom == nil {
				m.DetachedFrom = map[string]string{}
			}
			m.DetachedFrom[id] = root
		}
	}
	return nil
}

// ---- helpers ----

func drop(m *manifest, id string) {
	if m.LastActive == id {
		m.LastActive = ""
	}
	for i, e := range m.Boards {
		if e.ID == id {
			m.Retired = appendNew(m.Retired, e.ID)
			m.Retired = appendNew(m.Retired, e.Key)
			m.Boards = slices.Delete(m.Boards, i, i+1)
			return
		}
	}
}

func appendNew(list []string, s string) []string {
	if slices.Contains(list, s) {
		return list
	}
	return append(list, s)
}

func find(m *manifest, id, state string) *entry {
	if id == "" {
		return nil
	}
	for i := range m.Boards {
		if m.Boards[i].ID == id && m.Boards[i].State == state {
			return &m.Boards[i]
		}
	}
	return nil
}

func sorted(m *manifest) []entry {
	out := slices.Clone(m.Boards)
	slices.SortFunc(out, func(a, b entry) int { return a.Seq - b.Seq })
	return out
}

func checkName(m *manifest, self, name string) error {
	key := nameKey(name)
	for _, e := range m.Boards {
		if e.ID != self && e.State != stateRemoving && nameKey(e.Name) == key {
			return fmt.Errorf("%q: %w", name, ErrDuplicate)
		}
	}
	return nil
}

func newID(m *manifest) (string, error) {
	for range 8 {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		id := hex.EncodeToString(b[:])
		if !slices.Contains(m.Retired, id) && !slices.Contains(m.Detached, id) && !slices.ContainsFunc(m.Boards, func(e entry) bool { return e.ID == id }) {
			return id, nil
		}
	}
	return "", errors.New("cannot generate a board ID")
}

func (c *Catalog) board(e entry) Board {
	root := c.rootOf(e.Key)
	st := StatusReady
	if fi, err := os.Lstat(root); err != nil {
		st = StatusMissing
		if !errors.Is(err, fs.ErrNotExist) {
			st = StatusUnsafe
		}
	} else if !fi.IsDir() {
		st = StatusUnsafe
	}
	return Board{ID: e.ID, Name: e.Name, Root: root, Seq: e.Seq, Status: st}
}

// check makes sure the application and profiles directories exist, are private
// to create, and are not symbolic links.
func (c *Catalog) check() error {
	l := c.layout
	if validate(l.Dir) != nil || validate(l.Profiles) != nil || validate(l.Legacy) != nil ||
		(filepath.Dir(l.Legacy) != l.Profiles && !l.outside) || filepath.Dir(l.Profiles) != l.Dir ||
		(filepath.Base(l.Legacy) != legacyKey && !l.outside) {
		return fmt.Errorf("layout %+v: %w", l, ErrInvalid)
	}
	for _, d := range []string{l.Dir, l.Profiles} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("create %q: %w", d, err)
		}
		if err := requireDir(d); err != nil {
			return err
		}
	}
	var err error
	if c.dir, err = os.Lstat(l.Dir); err != nil {
		return err
	}
	if c.profiles, err = os.Lstat(l.Profiles); err != nil {
		return err
	}
	return nil
}

// verify confirms that the application and profiles directories are still the
// ones validated by check, not renamed away or replaced by a link.
func (c *Catalog) verify() error {
	for _, d := range []struct {
		path string
		want os.FileInfo
	}{{c.layout.Dir, c.dir}, {c.layout.Profiles, c.profiles}} {
		if err := requireDir(d.path); err != nil {
			return err
		}
		fi, err := os.Lstat(d.path)
		if err != nil {
			return err
		}
		if !os.SameFile(fi, d.want) {
			return fmt.Errorf("%q was replaced since the catalog was opened: %w", d.path, ErrUnsafe)
		}
	}
	return nil
}

func requireDir(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%q is a symbolic link or not a directory: %w", path, ErrUnsafe)
	}
	return nil
}

func (c *Catalog) flock() (func(), error) {
	path := filepath.Join(c.layout.Dir, catalogLock)
	f, err := openLock(path)
	if err != nil {
		return nil, fmt.Errorf("lock catalog: %w", err)
	}
	if err := retry(func() error { return syscall.Flock(int(f.Fd()), syscall.LOCK_EX) }); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock catalog: %w", err)
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

func openLock(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

// holdReservation locks the file that proves the owner of a reservation lives.
func (c *Catalog) holdReservation(id string) (*os.File, error) {
	f, err := openLock(filepath.Join(c.layout.Dir, ".reserve-"+id+".lock"))
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// ownedBy names the identity of a directory: device and inode, which a rename
// keeps.
func ownedBy(fi os.FileInfo) string {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d:%d\n", uint64(st.Dev), uint64(st.Ino))
}

// recordOwned writes the identity of the directory a reservation made to its
// lock file, and flushes it. Recovery removes a leftover only if it has this
// identity. A failure to record is an error: nothing may be placed unrecorded.
func recordOwned(f *os.File, fi os.FileInfo) error {
	id := ownedBy(fi)
	if id == "" {
		return errors.New("cannot identify directory")
	}
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.WriteAt([]byte(id), 0); err != nil {
		return err
	}
	return f.Sync()
}

// reservationHeld reports whether the owner of the reservation lives, and if
// not, the identity it recorded for the directory it made ("" if none).
func (c *Catalog) reservationHeld(id string) (held bool, owned string, released bool, err error) {
	path := filepath.Join(c.layout.Dir, ".reserve-"+id+".lock")
	if _, serr := os.Lstat(path); errors.Is(serr, fs.ErrNotExist) {
		return false, "", true, nil
	}
	f, err := openLock(path)
	if err != nil {
		return false, "", false, err
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, "", false, nil
	}
	if err != nil {
		return false, "", false, err
	}
	buf := make([]byte, 128)
	n, _ := f.ReadAt(buf, 0)
	return false, string(buf[:n]), false, nil
}

// writeAtomic replaces path with data: a private temporary file in the same
// directory, flushed, then renamed, then the directory flushed. With keep the
// old file stays as .prev, linked before the rename so path always exists.
func writeAtomic(path string, data []byte, keep bool) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if keep && filepath.Base(path) == catalogFile {
		if _, err := os.Lstat(path); err == nil {
			prev := filepath.Join(dir, prevFile)
			os.Remove(prev)
			if err := os.Link(path, prev); err != nil {
				return err
			}
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	syncDir(dir)
	return nil
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
}
