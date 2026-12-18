package profile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
)

// LockName is the file in a data root that its users lock. It stays when they
// are gone: were it deleted, two processes could hold locks on different files.
// It is unrelated to runs/lock and runs/summaries.lock.
const LockName = "profile.lock"

// ErrInUse means that another process has the data root in a way that excludes
// the caller.
var ErrInUse = errors.New("data root is in use")

// Lock is the right to use a data root. The system releases it when the process
// ends, however it ends, and child processes do not inherit it. A Lock that is
// dropped without Close stays held until then.
type Lock struct {
	// Not an os.File, which the garbage collector would close.
	fd        int
	exclusive bool
	dir       FileID // the directory the lock file was found in when it was taken; zero if unknown
	closed    atomic.Bool
	close     func() error
}

// Identity reports which file the lock is on, and whether it is held
// exclusively. It fails once the lock is closed, so that a caller can tell a
// lock that is held from one that is not.
func (l *Lock) Identity() (dev, ino uint64, exclusive bool, err error) {
	if l == nil || l.closed.Load() {
		return 0, 0, false, errors.New("the profile lock is closed")
	}
	var st syscall.Stat_t
	if err := retry(func() error { return syscall.Fstat(l.fd, &st) }); err != nil {
		return 0, 0, false, err
	}
	if l.closed.Load() { // closed meanwhile: the descriptor may be another file's
		return 0, 0, false, errors.New("the profile lock is closed")
	}
	return uint64(st.Dev), uint64(st.Ino), l.exclusive, nil
}

// FileID names a file or directory by its device and inode.
type FileID struct {
	Dev uint64 `json:"dev"`
	Ino uint64 `json:"ino"`
}

func idOf(fi os.FileInfo) (FileID, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return FileID{}, false
	}
	return FileID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}, true
}

// Pin is the identity of a data root that is held: its directory, and the lock
// file in it that the holder has open.
type Pin struct {
	Dir  FileID `json:"dir"`
	Lock FileID `json:"lock"`
}

// Pin identifies the directory at root as the one this lock is on. It fails,
// with ErrUnsafe, if root is a link or not a directory, or if the lock file in
// it is not the file the lock is held on, as when the directory was replaced
// or moved after the lock was taken. The lock must be held exclusively.
func (l *Lock) Pin(root string) (Pin, error) {
	dev, ino, excl, err := l.Identity()
	if err != nil || !excl {
		return Pin{}, fmt.Errorf("the data root is not exclusively held: %w", ErrUnsafe)
	}
	held := FileID{Dev: dev, Ino: ino}
	if err := l.checkDir(root); err != nil {
		return Pin{}, err
	}
	var p Pin
	for range 2 {
		fi, err := os.Lstat(root)
		if err != nil {
			return Pin{}, err
		}
		dir, ok := idOf(fi)
		if !ok || !fi.IsDir() {
			return Pin{}, fmt.Errorf("%q is not a directory: %w", root, ErrUnsafe)
		}
		lock, err := os.Lstat(filepath.Join(root, LockName))
		if err != nil {
			return Pin{}, err
		}
		lid, ok := idOf(lock)
		if !ok || !lock.Mode().IsRegular() || lid != held {
			return Pin{}, fmt.Errorf("%q is not the directory this lock is on: %w", root, ErrUnsafe)
		}
		if p.Dir != (FileID{}) && p.Dir != dir {
			return Pin{}, fmt.Errorf("%q changed while it was identified: %w", root, ErrUnsafe)
		}
		p = Pin{Dir: dir, Lock: lid}
	}
	return p, nil
}

func (l *Lock) checkDir(root string) error {
	if l.dir == (FileID{}) {
		return nil
	}
	fi, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if id, ok := idOf(fi); !ok || !fi.IsDir() || id != l.dir {
		// Another directory, even one holding a link to the lock file.
		return fmt.Errorf("%q is not the directory the lock was taken in: %w", root, ErrUnsafe)
	}
	return nil
}

// matches says whether dir is the directory of the pin: not a link, and holding
// the lock file of the pin.
func (p Pin) matches(dir string) bool {
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() {
		return false
	}
	if id, ok := idOf(fi); !ok || id != p.Dir {
		return false
	}
	lock, err := os.Lstat(filepath.Join(dir, LockName))
	if err != nil || !lock.Mode().IsRegular() {
		return false
	}
	id, ok := idOf(lock)
	return ok && id == p.Lock
}

// AcquireDesktop takes root for the app alone, or fails at once with ErrInUse
// if any other Lunar has it. It creates root if needed, for this user only, and
// refuses an existing one that others can access.
func AcquireDesktop(root string) (*Lock, error) {
	lock, err := acquire(root, syscall.LOCK_EX, private)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, fmt.Errorf("another Lunar app or command is using %q; quit it and try again: %w", root, ErrInUse)
	}
	return lock, err
}

// AcquireCLI takes root together with any other command line processes, or fails
// at once with ErrInUse if the app has it. It creates root if needed, and
// accepts an existing one with any permissions.
func AcquireCLI(root string) (*Lock, error) {
	lock, err := acquire(root, syscall.LOCK_SH, directory)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, fmt.Errorf("the Lunar app is using %q; quit it, or choose another data root: %w", root, ErrInUse)
	}
	return lock, err
}

// Close releases the data root. Call it after closing every store under it.
// Further calls do nothing.
func (l *Lock) Close() error { return l.close() }

func acquire(root string, how int, check func(string) error) (*Lock, error) {
	// A removed board's folder, and the quarantine it is deleted from, stay
	// owned by the cleanup until they are gone: they are never a data root.
	for _, part := range strings.Split(filepath.Clean(root), string(filepath.Separator)) {
		if strings.HasPrefix(part, detachedPrefix) || strings.HasPrefix(part, quarantinePrefix) {
			return nil, fmt.Errorf("%q is a removed folder that is being deleted: %w", root, ErrInUse)
		}
	}
	if err := validate(root); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("create data root: %w", err)
	}
	if err := check(root); err != nil {
		return nil, err
	}
	path := filepath.Join(root, LockName)
	// The lock is on the file itself, so every alias of root leads to the same
	// one. The file must not be a link, which could lead out of root.
	var fd int
	before, _ := os.Stat(root)
	err := retry(func() (err error) {
		fd, err = syscall.Open(path, syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0o600)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("lock data root: %w", &os.PathError{Op: "open", Path: path, Err: err})
	}
	var st syscall.Stat_t
	err = syscall.Fstat(fd, &st)
	if err == nil && st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		err = errors.New("not a regular file")
	}
	if err == nil {
		err = retry(func() error { return syscall.Flock(fd, how|syscall.LOCK_NB) })
	}
	if err != nil {
		syscall.Close(fd)
		return nil, fmt.Errorf("lock data root: %w", &os.PathError{Op: "lock", Path: path, Err: err})
	}
	l := &Lock{fd: fd, exclusive: how == syscall.LOCK_EX}
	// The directory the lock file is in, found while the lock is held: the lock
	// is on this file, and it was reached through root before and after.
	if after, err := os.Stat(root); err == nil && before != nil {
		bid, ok1 := idOf(before)
		aid, ok2 := idOf(after)
		lf, lerr := os.Lstat(path)
		var held FileID
		ok3 := lerr == nil && lf.Mode().IsRegular()
		if ok3 {
			held, ok3 = idOf(lf)
		}
		if ok1 && ok2 && ok3 && bid == aid && held == (FileID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}) {
			l.dir = aid
		}
	}
	l.close = sync.OnceValue(func() error {
		l.closed.Store(true)
		// Unlocked explicitly, as closing would leave the lock to any copy of
		// the descriptor, such as one in a child that has yet to exec.
		return errors.Join(retry(func() error { return syscall.Flock(fd, syscall.LOCK_UN) }), syscall.Close(fd))
	})
	return l, nil
}

func retry(fn func() error) error {
	for {
		if err := fn(); !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// private checks that path is a directory only this user can access.
func private(path string) error {
	if err := directory(path); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("data root: %w", err)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("data root %q belongs to another user: %w", path, os.ErrPermission)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("data root %q is open to other users (mode %04o, want 0700): %w", path, perm, os.ErrPermission)
	}
	return nil
}
