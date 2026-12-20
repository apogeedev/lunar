package relay

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// ErrLocked means another live process holds the relay's lock: a supervisor
// is running, or one is starting or exiting.
var ErrLocked = errors.New("another relay supervisor holds the lock")

// lockFile is a held process lock. The kernel releases it when the process
// ends, however it ends, so a dead supervisor never leaves it held.
type lockFile struct{ f *os.File }

// acquireLock takes the lock at path without waiting, creating the file with
// mode 0600 when absent. It returns ErrLocked when another process holds it.
func acquireLock(path string, uid int) (*lockFile, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, &UnsafeError{Path: path, Reason: "is a symbolic link"}
		}
		return nil, fmt.Errorf("open relay lock: %w", err)
	}
	fi, err := f.Stat()
	if err == nil {
		err = checkOwned(path, fi, uid, 0)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	for {
		err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("lock relay: %w", err)
	}
	return &lockFile{f: f}, nil
}

// record writes the holder's process ID into the lock file, for diagnostics.
func (l *lockFile) record(pid int) error {
	if err := l.f.Truncate(0); err != nil {
		return err
	}
	_, err := l.f.WriteAt([]byte(strconv.Itoa(pid)+"\n"), 0)
	return err
}

// release unlocks and closes.
func (l *lockFile) release() error {
	unix.Flock(int(l.f.Fd()), unix.LOCK_UN)
	return l.f.Close()
}
