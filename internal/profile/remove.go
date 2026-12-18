package profile

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Deleting a directory tree works on open directories, never on paths below
// the first: each entry is examined, opened and unlinked relative to the
// directory handle that was verified, with no symbolic link followed, so that
// nothing named in the tree can be swapped for something outside it between
// the check and the change. A tree is not crossed onto another device, where a
// mount could hold what is not the board's.

const openDir = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// removeTree deletes the directory at path, if it exists, and what is in it. A
// symbolic link, or anything but a directory, at path is refused with ErrUnsafe.
// Links and other files inside are unlinked, and their targets left alone. A
// directory the owner made unreadable or read-only is opened up first, so that a
// protected folder inside a board does not keep it on disk.
func removeTree(path string) error {
	parent, err := openDirectory(filepath.Dir(path))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer unix.Close(parent)
	r := &remover{}
	return r.removeEntry(parent, filepath.Base(path), nil, nil)
}

// quarantinePrefix names the private directory a detached folder is moved into
// before anything is deleted from it. The name is made from the board's ID, so
// that a cleanup that is interrupted, or kept, finds it again.
const quarantinePrefix = ".lunar-rm-"

// removeDetachedDir deletes the detached directory of board id if it is still
// the one recorded as want, and nothing else. The directory is first moved, with
// its lock still held and its files in it, into a quarantine that has no other
// name than one made from the ID: from then on nothing can reach it through a
// path, so a Lunar command cannot take it over, and nothing can take its place
// between a check and a change. A directory that is gone is done. The profiles
// directory is the one the catalog has verified. from is where the board's
// directory was before it moved.
func (c *Catalog) removeDetachedDir(id string, want FileID, from string) error {
	parent, err := openDirectory(c.layout.Profiles)
	if err != nil {
		return err
	}
	defer unix.Close(parent)
	var st unix.Stat_t
	if err := unix.Fstat(parent, &st); err != nil {
		return err
	}
	if got, ok := idOf(c.profiles); !ok || got != (FileID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}) {
		return fmt.Errorf("%q was replaced since the catalog was opened: %w", c.layout.Profiles, ErrUnsafe)
	}
	name, qname := detachedPrefix+id, quarantinePrefix+id
	var qfd int
	switch err := unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW); {
	case err == nil:
		if want == (FileID{}) {
			return fmt.Errorf("the identity of detached directory %q was not recorded, so it is kept: %w", name, ErrUnsafe)
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR || (FileID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}) != want {
			return fmt.Errorf("%q is not the directory that was removed from the catalog: %w", name, ErrUnsafe)
		}
		// Nobody may be using what is about to go: a lock on it that is held is
		// kept, and reported.
		held, err := lockDetached(parent, name)
		if err != nil {
			return err
		}
		if held != nil {
			defer unix.Close(held.fd)
		}
		if qfd, err = openQuarantine(parent, qname, true); err != nil {
			return err
		}
		defer unix.Close(qfd)
		if err := renameNoReplace(parent, name, qfd, "d"); err != nil {
			if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) {
				return fmt.Errorf("%q cannot be removed without the chance of another directory taking its place, so it is kept: %w", name, ErrUnsafe)
			}
			return &os.PathError{Op: "rename", Path: name, Err: err}
		}
		// What was moved is checked where it is now, out of reach: another
		// directory that took the place is put back, and kept.
		var now unix.Stat_t
		if err := unix.Fstatat(qfd, "d", &now, unix.AT_SYMLINK_NOFOLLOW); err != nil || now.Mode&unix.S_IFMT != unix.S_IFDIR ||
			(FileID{Dev: uint64(now.Dev), Ino: uint64(now.Ino)}) != want {
			e := fmt.Errorf("%q is not the directory that was removed from the catalog: %w", name, ErrUnsafe)
			if rerr := renameNoReplace(qfd, "d", parent, name); rerr != nil {
				e = errors.Join(e, fmt.Errorf("it could not be put back: %w", rerr))
			}
			return e
		}
		return c.finishQuarantine(parent, qname, qfd, want, from, id, held)
	case errors.Is(err, unix.ENOENT):
		// Either done, or moved into the quarantine by an earlier attempt.
		if qfd, err = openQuarantine(parent, qname, false); err != nil {
			if errors.Is(err, unix.ENOENT) {
				return nil
			}
			return err
		}
		defer unix.Close(qfd)
		if err := unix.Fstatat(qfd, "d", &st, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
			if err := unix.Unlinkat(parent, qname, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
				return fmt.Errorf("%q holds something else, so it is kept: %w", qname, errors.Join(ErrUnsafe, err))
			}
			return nil
		} else if err != nil {
			return &os.PathError{Op: "stat", Path: qname, Err: err}
		}
		if want == (FileID{}) {
			return fmt.Errorf("the identity of detached directory %q was not recorded, so it is kept: %w", name, ErrUnsafe)
		}
		held, err := lockDetached(qfd, "d")
		if err != nil {
			return err
		}
		if held != nil {
			defer unix.Close(held.fd)
		}
		return c.finishQuarantine(parent, qname, qfd, want, from, id, held)
	default:
		return &os.PathError{Op: "stat", Path: name, Err: err}
	}
}

// openQuarantine opens the quarantine directory qname of parent, creating it if
// create is set.
func openQuarantine(parent int, qname string, create bool) (int, error) {
	if create {
		if err := unix.Mkdirat(parent, qname, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
			return -1, &os.PathError{Op: "mkdir", Path: qname, Err: err}
		}
	}
	fd, err := unix.Openat(parent, qname, openDir, 0)
	if err != nil {
		return -1, &os.PathError{Op: "open", Path: qname, Err: err}
	}
	return fd, nil
}

// finishQuarantine deletes the directory "d" of the quarantine qfd, which must
// be want, and then the quarantine.
func (c *Catalog) finishQuarantine(parent int, qname string, qfd int, want FileID, from, id string, held *heldLock) error {
	// The registered folders are read now that the directory is out of reach:
	// one registered until this moment, under its old path or its detached one,
	// is found in it by where it was.
	protect, err := c.protected(from, id, qname)
	if err != nil {
		return err
	}
	r := &remover{protect: protect}
	if err := r.removeEntry(qfd, "d", &want, held); err != nil {
		return err
	}
	if err := unix.Unlinkat(parent, qname, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return &os.PathError{Op: "remove", Path: qname, Err: err}
	}
	return nil
}

// FindNestedRoot returns the first directory below root that holds a profile
// lock, which makes it a data root of its own, with an owner of its own: one the
// removal of root must not take along. Links are not followed.
func FindNestedRoot(root string) (string, error) {
	var found string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.IsDir() || path == root {
			return nil
		}
		if _, err := os.Lstat(filepath.Join(path, LockName)); err == nil {
			found = path
			return fs.SkipAll
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
	return found, err
}

// protected is the identity of every working folder that a board has registered
// and that still exists: cleanup never enters one, whoever's folder it is, so
// that an independent workspace that ended up in a removed tree survives it.
func (c *Catalog) protected(from, id, qname string) (map[FileID]bool, error) {
	if c.guard == nil {
		return nil, nil
	}
	paths, err := c.guard()
	if err != nil {
		return nil, fmt.Errorf("the registered working folders are not known, so the removed folder is kept: %w", errors.Join(ErrUnsafe, err))
	}
	// Where the removed directory was, by every spelling it may be registered
	// under, and where its contents are now.
	var olds []string
	for _, r := range []string{from, filepath.Join(c.layout.Profiles, detachedPrefix+id)} {
		if r == "" {
			continue
		}
		olds = append(olds, filepath.Clean(r))
		if real, err := filepath.EvalSymlinks(filepath.Dir(r)); err == nil {
			olds = append(olds, filepath.Join(real, filepath.Base(r)))
		}
	}
	now := filepath.Join(c.layout.Profiles, qname, "d")
	nowReal, _ := filepath.EvalSymlinks(now)
	out := map[FileID]bool{}
	for _, p := range paths {
		look := p
		for _, o := range olds {
			if rel, err := filepath.Rel(o, p); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				look = filepath.Join(now, rel)
				break
			}
		}
		if look != p {
			// Only what is still inside the removed directory, not through a link.
			if real, err := filepath.EvalSymlinks(look); err != nil || nowReal == "" ||
				(real != nowReal && !strings.HasPrefix(real, nowReal+string(filepath.Separator))) {
				if err == nil || !errors.Is(err, fs.ErrNotExist) {
					if err == nil {
						continue
					}
					return nil, fmt.Errorf("the working folder %q cannot be checked, so the removed folder is kept: %w", p, errors.Join(ErrUnsafe, err))
				}
				continue
			}
		}
		fi, err := os.Stat(look)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("the working folder %q cannot be checked, so the removed folder is kept: %w", p, errors.Join(ErrUnsafe, err))
		}
		if fid, ok := idOf(fi); ok {
			out[fid] = true
		}
	}
	return out, nil
}

// SetCleanupGuard sets the function that lists the working folders registered
// anywhere, which cleanup never enters. If it fails, cleanup is kept pending.
func (c *Catalog) SetCleanupGuard(guard func() ([]string, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.guard = guard
}

// heldLock is the profile lock file of a detached directory, held by cleanup.
type heldLock struct {
	fd int
	id FileID
}

// lockDetached takes the profile lock inside the detached directory name of
// parent, without following links, or returns nil if there is no lock file. A
// lock held by another process is ErrInUse.
func lockDetached(parent int, name string) (*heldLock, error) {
	dir, err := unix.Openat(parent, name, openDir, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, nil
		}
		return nil, &os.PathError{Op: "open", Path: name, Err: err}
	}
	defer unix.Close(dir)
	fd, err := unix.Openat(dir, LockName, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, nil
		}
		return nil, &os.PathError{Op: "open", Path: filepath.Join(name, LockName), Err: err}
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		unix.Close(fd)
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("the removed folder %q is in use, so it is kept: %w", name, ErrInUse)
		}
		return nil, &os.PathError{Op: "lock", Path: name, Err: err}
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, &os.PathError{Op: "stat", Path: name, Err: err}
	}
	return &heldLock{fd: fd, id: FileID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}}, nil
}

func openDirectory(path string) (int, error) {
	for {
		fd, err := unix.Open(path, openDir, 0)
		if !errors.Is(err, unix.EINTR) {
			if err != nil {
				return -1, &os.PathError{Op: "open", Path: path, Err: err}
			}
			return fd, nil
		}
	}
}

// remover deletes a tree. protect holds the folders that are never entered.
type remover struct {
	protect map[FileID]bool
}

// removeEntry deletes the directory name of the open directory parent. If want
// is not nil the directory must be that one. If held is not nil it is the lock
// of the directory, and its file is the last thing deleted in it, so that the
// directory is never without the lock that was taken on it while it is only
// partly cleaned.
func (r *remover) removeEntry(parent int, name string, want *FileID, held *heldLock) error {
	var st unix.Stat_t
	if err := unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return &os.PathError{Op: "stat", Path: name, Err: err}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("%q is not a directory: %w", name, ErrUnsafe)
	}
	id := FileID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}
	if want != nil && *want != id {
		return fmt.Errorf("%q is not the directory that was removed from the catalog: %w", name, ErrUnsafe)
	}
	if r.protect[id] {
		return fmt.Errorf("%q is a working folder that is registered: %w", name, ErrUnsafe)
	}
	if err := r.removeInside(parent, name, &st, uint64(st.Dev), held); err != nil {
		return err
	}
	return unlinkDir(parent, name, &st)
}

// removeHook, if set by a test, is called just before a directory is unlinked.
var removeHook func(name string)

// unlinkDir removes the emptied directory name of parent, if it is still the
// one that was emptied (st). The entry is first renamed, without replacing
// anything, into a directory made for the purpose and held open, so that what
// is removed is exactly what is checked there: one that replaced it is put back
// where it was, and reported.
func unlinkDir(parent int, name string, st *unix.Stat_t) error {
	if removeHook != nil {
		removeHook(name)
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	q := ".lunar-rm-" + hex.EncodeToString(rnd[:])
	if err := unix.Mkdirat(parent, q, 0o700); err != nil {
		return &os.PathError{Op: "mkdir", Path: q, Err: err}
	}
	qfd, err := unix.Openat(parent, q, openDir, 0)
	if err != nil {
		unix.Unlinkat(parent, q, unix.AT_REMOVEDIR)
		return &os.PathError{Op: "open", Path: q, Err: err}
	}
	defer func() {
		unix.Close(qfd)
		unix.Unlinkat(parent, q, unix.AT_REMOVEDIR) // not while a stranger is in it
	}()
	if err := renameNoReplace(parent, name, qfd, "d"); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) {
			return fmt.Errorf("%q cannot be removed without the chance of another directory taking its place, so it is kept: %w", name, ErrUnsafe)
		}
		return &os.PathError{Op: "rename", Path: name, Err: err}
	}
	var now unix.Stat_t
	if err := unix.Fstatat(qfd, "d", &now, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return &os.PathError{Op: "stat", Path: name, Err: err}
	}
	if now.Dev != st.Dev || now.Ino != st.Ino || now.Mode&unix.S_IFMT != unix.S_IFDIR {
		err := fmt.Errorf("%q was replaced while it was removed: %w", name, ErrUnsafe)
		if rerr := renameNoReplace(qfd, "d", parent, name); rerr != nil {
			err = errors.Join(err, fmt.Errorf("it could not be put back: %w", rerr))
		}
		return err
	}
	if err := unix.Unlinkat(qfd, "d", unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		err = &os.PathError{Op: "remove", Path: name, Err: err}
		if rerr := renameNoReplace(qfd, "d", parent, name); rerr != nil {
			err = errors.Join(err, fmt.Errorf("it could not be put back: %w", rerr))
		}
		return err
	}
	return nil
}

// removeInside deletes what is in the directory name of parent, which was seen
// as st, and not the directory itself. If held is not nil its file is deleted
// last, and only if all else went.
func (r *remover) removeInside(parent int, name string, st *unix.Stat_t, dev uint64, held *heldLock) error {
	if uint64(st.Dev) != dev {
		return fmt.Errorf("%q is on another device: %w", name, ErrUnsafe)
	}
	fd, err := openChild(parent, name, st)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var open unix.Stat_t
	if err := unix.Fstat(fd, &open); err != nil {
		return err
	}
	if open.Dev != st.Dev || open.Ino != st.Ino {
		return fmt.Errorf("%q changed while it was removed: %w", name, ErrUnsafe)
	}
	if open.Mode&0o700 != 0o700 {
		if err := unix.Fchmod(fd, uint32(open.Mode&0o7777)|0o700); err != nil {
			return &os.PathError{Op: "chmod", Path: name, Err: err}
		}
	}
	dup, err := unix.Dup(fd)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(dup), name)
	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		return err
	}
	var errs []error
	for _, n := range names {
		if held != nil && n == LockName {
			continue
		}
		var cs unix.Stat_t
		if err := unix.Fstatat(fd, n, &cs, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if !errors.Is(err, unix.ENOENT) {
				errs = append(errs, &os.PathError{Op: "stat", Path: n, Err: err})
			}
			continue
		}
		if cs.Mode&unix.S_IFMT != unix.S_IFDIR {
			// A link is unlinked, not followed.
			if err := unix.Unlinkat(fd, n, 0); err != nil && !errors.Is(err, unix.ENOENT) {
				errs = append(errs, &os.PathError{Op: "remove", Path: n, Err: err})
			}
			continue
		}
		if r.protect[FileID{Dev: uint64(cs.Dev), Ino: uint64(cs.Ino)}] {
			errs = append(errs, fmt.Errorf("%q is a working folder that is registered, so it is kept: %w", n, ErrUnsafe))
			continue
		}
		if owned, err := ownsRoot(fd, n, &cs); err != nil {
			errs = append(errs, err)
			continue
		} else if owned {
			errs = append(errs, fmt.Errorf("%q is a data root of its own, so it is kept: %w", n, ErrUnsafe))
			continue
		}
		if err := r.removeInside(fd, n, &cs, dev, nil); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := unlinkDir(fd, n, &cs); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) == 0 && held != nil {
		// Last, and only as the file that was locked: until then the directory
		// kept the lock that was taken on it.
		var ls unix.Stat_t
		switch err := unix.Fstatat(fd, LockName, &ls, unix.AT_SYMLINK_NOFOLLOW); {
		case errors.Is(err, unix.ENOENT):
		case err != nil:
			errs = append(errs, &os.PathError{Op: "stat", Path: LockName, Err: err})
		case ls.Mode&unix.S_IFMT != unix.S_IFREG || (FileID{Dev: uint64(ls.Dev), Ino: uint64(ls.Ino)}) != held.id:
			errs = append(errs, fmt.Errorf("%q is not the lock that was taken, so it is kept: %w", LockName, ErrUnsafe))
		default:
			if err := unix.Unlinkat(fd, LockName, 0); err != nil && !errors.Is(err, unix.ENOENT) {
				errs = append(errs, &os.PathError{Op: "remove", Path: LockName, Err: err})
			}
		}
	}
	return errors.Join(errs...)
}

// openChild opens the directory name of parent, which was seen as st, without
// following a link. One the owner made unreadable is opened up first.
func openChild(parent int, name string, st *unix.Stat_t) (int, error) {
	for range 2 {
		fd, err := unix.Openat(parent, name, openDir, 0)
		if err == nil {
			return fd, nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if !errors.Is(err, unix.EACCES) || int(st.Uid) != os.Getuid() {
			return -1, &os.PathError{Op: "open", Path: name, Err: err}
		}
		if err := unix.Fchmodat(parent, name, uint32(st.Mode&0o7777)|0o700, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return -1, &os.PathError{Op: "chmod", Path: name, Err: err}
		}
	}
	return -1, &os.PathError{Op: "open", Path: name, Err: syscall.EACCES}
}

// ownsRoot says whether the directory name of parent, seen as st, holds a
// profile lock, which makes it a data root with an owner of its own.
func ownsRoot(parent int, name string, st *unix.Stat_t) (bool, error) {
	fd, err := openChild(parent, name, st)
	if err != nil {
		return false, err
	}
	defer unix.Close(fd)
	var ls unix.Stat_t
	switch err := unix.Fstatat(fd, LockName, &ls, unix.AT_SYMLINK_NOFOLLOW); {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.ENOENT):
		return false, nil
	default:
		return false, &os.PathError{Op: "stat", Path: filepath.Join(name, LockName), Err: err}
	}
}
