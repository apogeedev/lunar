package profile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
	return removeEntry(parent, filepath.Base(path), nil)
}

// removeDetachedDir deletes the detached directory of board id if it is still
// the one recorded as want. A directory that is gone is done. The profiles
// directory is the one the catalog has verified.
func (c *Catalog) removeDetachedDir(id string, want FileID) error {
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
	name := detachedPrefix + id
	if err := unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		return nil
	}
	if want == (FileID{}) {
		return fmt.Errorf("the identity of detached directory %q was not recorded, so it is kept: %w", name, ErrUnsafe)
	}
	// Nobody may be using what is about to go: a lock on it that is held is
	// kept, and reported.
	held, err := lockDetached(parent, name)
	if err != nil {
		return err
	}
	if held >= 0 {
		defer unix.Close(held)
	}
	return removeEntry(parent, name, &want)
}

// lockDetached takes the profile lock inside the detached directory name of
// parent, without following links, and returns its descriptor, or -1 if there
// is no lock file. A lock held by another process is ErrInUse.
func lockDetached(parent int, name string) (int, error) {
	dir, err := unix.Openat(parent, name, openDir, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return -1, nil
		}
		return -1, &os.PathError{Op: "open", Path: name, Err: err}
	}
	defer unix.Close(dir)
	fd, err := unix.Openat(dir, LockName, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return -1, nil
		}
		return -1, &os.PathError{Op: "open", Path: filepath.Join(name, LockName), Err: err}
	}
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		unix.Close(fd)
		if errors.Is(err, unix.EWOULDBLOCK) {
			return -1, fmt.Errorf("the removed folder %q is in use, so it is kept: %w", name, ErrInUse)
		}
		return -1, &os.PathError{Op: "lock", Path: name, Err: err}
	}
	return fd, nil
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

// removeEntry deletes the directory name of the open directory parent. If want
// is not nil the directory must be that one.
func removeEntry(parent int, name string, want *FileID) error {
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
	if want != nil && *want != (FileID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}) {
		return fmt.Errorf("%q is not the directory that was removed from the catalog: %w", name, ErrUnsafe)
	}
	if err := removeInside(parent, name, &st, uint64(st.Dev)); err != nil {
		return err
	}
	return unlinkDir(parent, name, &st)
}

// removeHook, if set by a test, is called just before a directory is unlinked.
var removeHook func(name string)

// unlinkDir removes the emptied directory name of parent, if it is still the
// one that was emptied (st): one that replaced it is left, and reported.
func unlinkDir(parent int, name string, st *unix.Stat_t) error {
	if removeHook != nil {
		removeHook(name)
	}
	var now unix.Stat_t
	if err := unix.Fstatat(parent, name, &now, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return &os.PathError{Op: "stat", Path: name, Err: err}
	}
	if now.Dev != st.Dev || now.Ino != st.Ino || now.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("%q was replaced while it was removed: %w", name, ErrUnsafe)
	}
	if err := unix.Unlinkat(parent, name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return &os.PathError{Op: "remove", Path: name, Err: err}
	}
	return nil
}

// removeInside deletes what is in the directory name of parent, which was seen
// as st, and not the directory itself.
func removeInside(parent int, name string, st *unix.Stat_t, dev uint64) error {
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
		if err := removeInside(fd, n, &cs, dev); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := unlinkDir(fd, n, &cs); err != nil {
			errs = append(errs, err)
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
