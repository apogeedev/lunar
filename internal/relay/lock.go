package relay

import (
	"errors"
	"fmt"
	"os"
	"strconv"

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
	f, err := openPrivateFile(path, os.O_RDWR|os.O_CREATE, uid)
	if err != nil {
		if errors.Is(err, ErrUnsafe) {
			return nil, err
		}
		return nil, fmt.Errorf("open relay lock: %w", err)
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

// inheritLock takes ownership of a descriptor passed by the drained source.
func inheritLock(path string, uid int, f *os.File) (*lockFile, error) {
	unix.CloseOnExec(int(f.Fd()))
	check, err := openPrivateFile(path, os.O_RDWR, uid)
	if err != nil {
		return nil, err
	}
	defer check.Close()
	want, err := check.Stat()
	if err != nil {
		return nil, err
	}
	got, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(want, got) {
		return nil, fmt.Errorf("inherited relay lock is for another namespace")
	}
	// A separately opened descriptor must be excluded, while this open
	// description must already be the holder.
	if err := unix.Flock(int(check.Fd()), unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
		return nil, fmt.Errorf("inherited relay lock was not held")
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, fmt.Errorf("verify inherited relay lock: %w", err)
	}
	return &lockFile{f: f}, nil
}

// release closes this copy. The kernel releases the flock when its last
// descriptor closes, including any copy inherited by a replacement.
func (l *lockFile) release() error {
	return l.f.Close()
}
