package profiletransfer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"

	"github.com/apogeedev/lunar/internal/profile"
)

var (
	// ErrInUse is profile.ErrInUse: a Lunar process may still write the source.
	ErrInUse = profile.ErrInUse
	// ErrNotLocked means a managed source is not held exclusively by its caller.
	ErrNotLocked = errors.New("source is not locked by its coordinator")
	// ErrNotLunar is a folder that is not a Lunar data root, such as a bdd
	// workspace or an Orcha one.
	ErrNotLunar = errors.New("not a Lunar data root")
	// ErrIncomplete is a Lunar data root that lacks a required database.
	ErrIncomplete = errors.New("data root is incomplete")
	// ErrCorrupt is a database that SQLite or its schema rejects.
	ErrCorrupt = errors.New("database is corrupt")
	// ErrUnsupported is data of another or newer version of Lunar.
	ErrUnsupported = errors.New("data is from an unsupported version")
	// ErrUnsafePath is a source entry that is a link, or not a plain file or
	// directory, or is shared with another name.
	ErrUnsafePath = errors.New("unsafe path in data root")
	// ErrLiveRuns is a source with a run that has not ended, disconnected and
	// uncertain ones included.
	ErrLiveRuns = errors.New("runs have not ended")
	// ErrOverlap is a destination inside the source, or the source itself.
	ErrOverlap = errors.New("source and destination overlap")
	// ErrDestinationExists is a destination that is already there.
	ErrDestinationExists = errors.New("destination already exists")
	// ErrChanged is a source file that changed while it was read.
	ErrChanged = errors.New("source changed while it was copied")
	// ErrInvalid is an unusable path or argument.
	ErrInvalid = errors.New("invalid input")
	// ErrClosed is a Staged that was already published or discarded.
	ErrClosed = errors.New("transfer is already finished")
)

// Summary says what a staged copy holds.
type Summary struct {
	Cards         int
	Projects      int
	Folders       int
	RemoteTargets int
	Runs          int
	Events        int
	DesktopData   bool // whether the source had desktop state
	// PermissionMode is the global approval mode the copy carries: "auto" or "yolo".
	PermissionMode string
}

// Managed is a source of the running app. The coordinator has stopped every
// writer of Root, closed or idled its stores, and holds Lock, the exclusive
// profile lock of Root, until the staging call returns.
type Managed struct {
	Root string
	Lock *profile.Lock
}

// Staged is a finished copy that is not yet visible at its destination. It is
// safe for concurrent use.
type Staged struct {
	dest     string
	stage    string
	id       fileID
	summary  Summary
	identity string

	mu   sync.Mutex
	done bool
}

// Summary returns what the copy holds.
func (s *Staged) Summary() Summary { return s.summary }

// Identity names the source snapshot this copy was made from and validated
// against. Two copies of an unchanged source have the same identity; any write
// to a database of the source between them, even one that restores the size
// and modification time, gives another.
func (s *Staged) Identity() string { return s.identity }

// Dest is the path Publish makes the copy appear at.
func (s *Staged) Dest() string { return s.dest }

// Publish makes the copy appear at its destination in one atomic step that
// never replaces anything. If it fails, such as with ErrDestinationExists, the
// copy stays staged for another try or for Discard.
func (s *Staged) Publish() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return ErrClosed
	}
	if err := s.owned(); err != nil {
		return err
	}
	if err := checkTree(s.stage); err != nil {
		return err
	}
	if err := syncTree(s.stage); err != nil {
		return err
	}
	if _, err := os.Lstat(s.dest); err == nil {
		return fmt.Errorf("%q: %w", s.dest, ErrDestinationExists)
	}
	if err := RenameNoReplace(s.stage, s.dest); err != nil {
		if errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.ENOTEMPTY) {
			return fmt.Errorf("%q: %w", s.dest, ErrDestinationExists)
		}
		return fmt.Errorf("publish %q: %w", s.dest, err)
	}
	s.done = true
	if parent, err := os.Open(filepath.Dir(s.dest)); err == nil {
		parent.Sync()
		parent.Close()
	}
	return nil
}

// Discard removes the staged copy. It is safe after a failed Publish and does
// nothing after a successful one.
func (s *Staged) Discard() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return nil
	}
	s.done = true
	return removeOwned(s.stage, s.id)
}

// owned checks that the staging directory is still the one this call made.
func (s *Staged) owned() error {
	id, err := identify(s.stage)
	if err != nil || id != s.id {
		return fmt.Errorf("staging directory %q was replaced: %w", s.stage, ErrUnsafePath)
	}
	return nil
}

// staging is a private area next to the destination, on its file system.
type staging struct {
	dir     string // the tree to publish
	scratch string // working files that are never published
	id      fileID
	scratID fileID
}

// newStaging makes the staging and scratch directories beside dest, which must
// not exist and whose parent must be an existing directory.
func newStaging(dest string) (*staging, string, error) {
	dest, err := resolveDest(dest)
	if err != nil {
		return nil, "", err
	}
	parent := filepath.Dir(dest)
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return nil, "", err
	}
	tag := ".lunar-transfer-" + hex.EncodeToString(raw)
	st := &staging{dir: filepath.Join(parent, tag), scratch: filepath.Join(parent, tag+".scratch")}
	for _, p := range []*string{&st.dir, &st.scratch} {
		if err := os.Mkdir(*p, 0o700); err != nil {
			st.remove()
			return nil, "", fmt.Errorf("create staging: %w", err)
		}
		id, err := identify(*p)
		if err != nil {
			st.remove()
			return nil, "", err
		}
		if p == &st.dir {
			st.id = id
		} else {
			st.scratID = id
		}
	}
	return st, dest, nil
}

// resolveDest validates dest and returns its canonical form, without creating
// anything.
func resolveDest(dest string) (string, error) {
	if !filepath.IsAbs(dest) || !utf8.ValidString(dest) || strings.ContainsAny(dest, "?\x00") {
		return "", fmt.Errorf("destination %q must be an absolute path without '?': %w", dest, ErrInvalid)
	}
	dest = filepath.Clean(dest)
	base := filepath.Base(dest)
	if base == "." || base == ".." || base == string(filepath.Separator) {
		return "", fmt.Errorf("destination %q: %w", dest, ErrInvalid)
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dest))
	if err != nil {
		return "", fmt.Errorf("destination parent: %w", err)
	}
	if info, err := os.Stat(parent); err != nil || !info.IsDir() {
		return "", fmt.Errorf("destination parent %q is not a directory: %w", parent, ErrInvalid)
	}
	dest = filepath.Join(parent, base)
	if _, err := os.Lstat(dest); err == nil {
		return "", fmt.Errorf("%q: %w", dest, ErrDestinationExists)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("destination: %w", err)
	}
	return dest, nil
}

// remove deletes the working files that this staging made.
func (st *staging) remove() error {
	return errors.Join(removeOwned(st.scratch, st.scratID), removeOwned(st.dir, st.id))
}

type fileID struct{ dev, ino uint64 }

func identify(path string) (fileID, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return fileID{}, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() {
		return fileID{}, fmt.Errorf("%q is not a directory: %w", path, ErrUnsafePath)
	}
	return fileID{uint64(st.Dev), uint64(st.Ino)}, nil
}

// removeOwned deletes dir if it is still the directory that was made. Nothing
// is followed: RemoveAll unlinks a link rather than entering it.
func removeOwned(dir string, id fileID) error {
	if dir == "" || id == (fileID{}) {
		return nil
	}
	got, err := identify(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || got != id {
		return fmt.Errorf("not removing %q: it is not the staging directory that was made", dir)
	}
	// Directories made read-only by a failed step would block their removal.
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// expected lists what a staged tree holds, relative to its root.
func expected(desktop bool) []string {
	out := []string{".bdd", ".bdd/bdd.sqlite", "board", "board/db.sqlite", "runs", "runs/db.sqlite"}
	if desktop {
		out = append(out, "desktop", "desktop/db.sqlite")
	}
	return out
}

// checkTree verifies that a staged tree holds exactly the allowed files, as
// private plain files and directories: no side files, links or leftovers.
func checkTree(root string) error {
	var got []string
	desktop := false
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case info.Mode().IsDir() && info.Mode().Perm()&0o077 == 0:
		case info.Mode().IsRegular() && info.Mode().Perm()&0o077 == 0:
		default:
			return fmt.Errorf("%q in the copy is not a private plain file or directory: %w", rel, ErrUnsafePath)
		}
		desktop = desktop || rel == "desktop"
		got = append(got, rel)
		return nil
	})
	if err != nil {
		return err
	}
	want := expected(desktop)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		return fmt.Errorf("the copy holds %q, want %q: %w", got, want, ErrUnsafePath)
	}
	return nil
}

// syncTree flushes every file and directory of the tree to disk.
func syncTree(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		if err := f.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) {
			return err
		}
		return nil
	})
}

// check reports a cancelled context.
func check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("transfer cancelled: %w", err)
	}
	return nil
}
