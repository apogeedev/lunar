package relay

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/relay/journal"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
	"golang.org/x/sys/unix"
)

var (
	ErrUninstallBusy   = errors.New("relay has live or unsettled work")
	ErrUninstallFailed = errors.New("relay cleanup is incomplete")
)

// The root lock prevents attach or serve from recreating files while an
// uninstall holds it exclusively. It lives on the directory itself.
func (l Layout) lockRoot(exclusive bool) (*os.File, error) {
	fd, err := unix.Open(l.Root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), l.Root)
	info, err := f.Stat()
	if err == nil {
		err = checkOwned(l.Root, info, l.UID, fs.ModeDir)
	}
	if err == nil && info.Mode().Perm()&0o077 != 0 {
		err = ErrUnsafe
	}
	mode := unix.LOCK_SH
	if exclusive {
		mode = unix.LOCK_EX
	}
	if err == nil {
		err = unix.Flock(fd, mode|unix.LOCK_NB)
	}
	if err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrUninstallBusy
		}
		return nil, err
	}
	return f, nil
}

func (l Layout) removing() string { return l.Dir + ".uninstalling" }

func (l Layout) prepareRoot() error {
	if err := os.MkdirAll(filepath.Dir(l.Root), 0o700); err != nil {
		return err
	}
	return privateDir(l.Root, l.UID)
}

func (l Layout) checkRemoving() error {
	_, err := os.Lstat(l.removing())
	if err == nil {
		return ErrUninstallFailed
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Uninstall stops an idle supervisor over its private socket, independently
// checks the stopped namespace, and deletes only the selected relay's state.
func Uninstall(ctx context.Context, l Layout) error {
	// Refuse links anywhere below the home directory, including .local/state.
	// Canonicalizing the home allows a system-managed link such as /tmp on macOS.
	home := filepath.Dir(filepath.Dir(filepath.Dir(l.Root)))
	homeInfo, err := os.Lstat(home)
	if err != nil {
		return err
	}
	if !homeInfo.IsDir() {
		return ErrUnsafe
	}
	base, err := filepath.EvalSymlinks(home)
	if err != nil {
		return err
	}
	for _, part := range []string{".local", "state", "lunar-relay"} {
		base = filepath.Join(base, part)
		fi, err := os.Lstat(base)
		if errors.Is(err, fs.ErrNotExist) {
			if l.Fallback {
				if _, err := os.Lstat(l.SocketDir); !errors.Is(err, fs.ErrNotExist) {
					return ErrUnsafe
				}
			}
			return nil
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return ErrUnsafe
		}
	}
	guard, err := l.lockRoot(true)
	if err != nil {
		return err
	}
	defer guard.Close()
	root, err := os.OpenRoot(l.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	fi, err := guard.Stat()
	if err != nil {
		return err
	}
	current, err := root.Stat(".")
	if err != nil || !os.SameFile(fi, current) {
		return ErrUnsafe
	}
	active, err := l.inspectTree(root, l.Key, fi)
	if err != nil {
		return err
	}
	tomb := filepath.Base(l.removing())
	removing, err := l.inspectTree(root, tomb, fi)
	if err != nil {
		return err
	}
	if active && removing {
		return ErrUnsafe
	}

	var sockets *os.Root
	if l.Fallback {
		sockets, err = l.fallbackSockets()
		if err != nil {
			return err
		}
		if sockets != nil {
			defer sockets.Close()
		}
	}
	if !active && !removing {
		if sockets != nil {
			return ErrUnsafe
		}
		return nil
	}
	if active {
		if err := l.requireRemovalIdentity(root, l.Key); err != nil {
			return err
		}
		lock, err := uninstalledSupervisor(ctx, l)
		if err != nil {
			return err
		}
		defer lock.release()
		if TmuxLive(l.TmuxSocket) {
			return ErrUninstallBusy
		}
		if err := l.settledOnDisk(ctx); err != nil {
			return err
		}
		// Once renamed, attach and serve refuse to recreate this namespace
		// until cleanup completes. The rename also records that work was checked.
		if err := root.Rename(l.Key, tomb); err != nil {
			return fmt.Errorf("%w: %v", ErrUninstallFailed, err)
		}
	}
	prior := l
	prior.IDFile = filepath.Join(l.removing(), "identity.json")
	if err := prior.requireRemovalIdentity(root, tomb); err != nil {
		return fmt.Errorf("%w: %v", ErrUninstallFailed, err)
	}
	if sockets != nil {
		if TmuxLive(l.TmuxSocket) || TmuxLive(l.Socket) || TmuxLive(l.BoardSocket) || TmuxLive(l.AttachSocket) || TmuxLive(l.AgentSocket) {
			return ErrUninstallFailed
		}
		for _, name := range []string{"relay.sock", "bdd.sock", "tmux.sock", "link.sock", agentSocketName} {
			if err := sockets.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("%w: %v", ErrUninstallFailed, err)
			}
		}
		fi, err := sockets.Stat(".")
		current, currentErr := os.Lstat(l.SocketDir)
		if err != nil || currentErr != nil || !os.SameFile(fi, current) {
			return ErrUninstallFailed
		}
		if err := os.Remove(l.SocketDir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: %v", ErrUninstallFailed, err)
		}
	}
	if err := removeTomb(root, tomb); err != nil {
		return fmt.Errorf("%w: %v", ErrUninstallFailed, err)
	}
	return nil
}

func (l Layout) requireRemovalIdentity(root *os.Root, dir string) error {
	if _, err := root.Lstat(filepath.Join(dir, "identity.json")); err != nil {
		if errors.Is(err, fs.ErrNotExist) && dir != l.Key {
			// An interrupted rmdir can leave an empty tombstone.
			entries, err := fs.ReadDir(root.FS(), dir)
			if err == nil && len(entries) == 0 {
				return nil
			}
		}
		return ErrNamespace
	}
	return l.checkIdentity(false, true)
}

func removeTomb(root *os.Root, tomb string) error {
	fi, err := root.Lstat(tomb)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return ErrUnsafe
	}
	dir, err := root.OpenRoot(tomb)
	if err != nil {
		return err
	}
	defer dir.Close()
	if current, err := dir.Stat("."); err != nil || !os.SameFile(fi, current) {
		return ErrUnsafe
	}
	// Keep operations relative to the opened directory. Resolving a child
	// through the tombstone name each time could follow a substituted link.
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == "identity.json" {
			continue
		}
		if err := dir.RemoveAll(entry.Name()); err != nil {
			return err
		}
	}
	if err := dir.Remove("identity.json"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if current, err := root.Lstat(tomb); err != nil || !os.SameFile(fi, current) {
		return ErrUnsafe
	}
	return root.Remove(tomb)
}

func (l Layout) inspectTree(root *os.Root, name string, parent fs.FileInfo) (bool, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := checkOwned(name, info, l.UID, fs.ModeDir); err != nil {
		return false, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return false, ErrUnsafe
	}
	return true, fs.WalkDir(root.FS(), name, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := entry.Info()
		if err != nil {
			return err
		}
		kind := fi.Mode().Type()
		if kind != 0 && kind != fs.ModeDir && kind != fs.ModeSocket {
			return ErrUnsafe
		}
		if err := checkOwned(path, fi, l.UID, kind); err != nil {
			return err
		}
		if fi.Sys().(*syscall.Stat_t).Dev != parent.Sys().(*syscall.Stat_t).Dev {
			return ErrUnsafe
		}
		return nil
	})
}

func (l Layout) fallbackSockets() (*os.Root, error) {
	var info fs.FileInfo
	for _, path := range []string{l.SocketBase, l.SocketDir} {
		var err error
		info, err = os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if err := checkOwned(path, info, l.UID, fs.ModeDir); err != nil {
			return nil, err
		}
		if info.Mode().Perm()&0o077 != 0 {
			return nil, ErrUnsafe
		}
	}
	root, err := os.OpenRoot(l.SocketDir)
	if err != nil {
		return nil, err
	}
	if current, err := root.Stat("."); err != nil || !os.SameFile(info, current) {
		root.Close()
		return nil, ErrUnsafe
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err == nil {
		for _, entry := range entries {
			switch entry.Name() {
			case "relay.sock", "bdd.sock", "tmux.sock", "link.sock", agentSocketName:
				var info fs.FileInfo
				info, err = entry.Info()
				if err == nil {
					err = checkOwned(entry.Name(), info, l.UID, fs.ModeSocket)
				}
			default:
				err = ErrUnsafe
			}
			if err != nil {
				break
			}
		}
	}
	if err != nil {
		root.Close()
		return nil, err
	}
	return root, nil
}

func uninstalledSupervisor(ctx context.Context, l Layout) (*lockFile, error) {
	lock, err := acquireLock(l.Lock, l.UID)
	if !errors.Is(err, ErrLocked) {
		return lock, err
	}
	wire, err := dialSupervisor(l.Socket, l.UID)
	if err != nil {
		return nil, ErrUninstallBusy
	}
	conn, err := remote.Dial(ctx, wire, remote.Config{Identity: l.Identity, Software: "lunar-relay uninstall"})
	if err != nil {
		wire.Close()
		return nil, err
	}
	_, err = conn.Call(ctx, remote.Call{Op: remote.OpQuiesceUninstall})
	conn.Close()
	if err != nil {
		return nil, err
	}
	for {
		lock, err = acquireLock(l.Lock, l.UID)
		if !errors.Is(err, ErrLocked) {
			return lock, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func (l Layout) settledOnDisk(ctx context.Context) error {
	if _, err := os.Lstat(recoveryMarker(l)); err == nil {
		j, err := openRecoveryJournal(ctx, l, journal.Options{})
		if err != nil {
			return errors.Join(ErrUninstallBusy, err)
		}
		err = errors.Join(settledJournal(ctx, j), j.Close())
		if err != nil {
			return errors.Join(ErrUninstallBusy, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, err := os.Lstat(filepath.Join(l.Runs, "db.sqlite")); err == nil {
		m, err := runs.Open(ctx, l.Dir, runs.Options{Socket: l.TmuxSocket})
		if err != nil {
			return err
		}
		live, err := m.Live(ctx)
		closeErr := m.Close()
		if err := errors.Join(err, closeErr); err != nil {
			return err
		}
		if len(live) > 0 {
			return ErrUninstallBusy
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, err := os.Lstat(l.Journal); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	j, err := journal.Open(ctx, l.Journal, journal.Options{})
	if err != nil {
		return err
	}
	defer j.Close()
	return settledJournal(ctx, j)
}

func settledJournal(ctx context.Context, j *journal.Journal) error {
	ok, err := j.Settled(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return ErrUninstallBusy
	}
	return nil
}
