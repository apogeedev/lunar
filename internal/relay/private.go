package relay

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

var (
	// ErrUnsafe means a relay directory, file or socket is not the user's
	// alone: it belongs to another user, others may open it, or it is a
	// symbolic link or another kind of file. The relay never changes such a
	// path; the user removes or fixes it.
	ErrUnsafe = errors.New("relay path is not private to this user")
	// ErrNamespace means a relay's state directory records another identity
	// than the one asked for.
	ErrNamespace = errors.New("relay state belongs to another profile or machine")
)

// UnsafeError says which path is not private, and why.
type UnsafeError struct {
	Path   string
	Reason string
}

func (e *UnsafeError) Error() string { return fmt.Sprintf("%s: %s", e.Path, e.Reason) }
func (e *UnsafeError) Unwrap() error { return ErrUnsafe }

// privateDir makes sure path is a directory of the user uid that nobody else
// may open, creating it with mode 0700 when absent. It never follows a
// symbolic link at path, and never loosens or takes over an existing one: a
// directory with other owners or open modes is refused.
func privateDir(path string, uid int) error {
	created := false
	if err := os.Mkdir(path, 0o700); err == nil {
		created = true
	} else if !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("create relay directory: %w", err)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect relay directory: %w", err)
	}
	if err := checkOwned(path, fi, uid, fs.ModeDir); err != nil {
		return err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if !created {
			return &UnsafeError{Path: path, Reason: fmt.Sprintf("mode %04o lets other users in; expected 0700", fi.Mode().Perm())}
		}
		// A umask cannot add bits, but be exact about what was created.
		if err := os.Chmod(path, 0o700); err != nil {
			return fmt.Errorf("restrict relay directory: %w", err)
		}
	}
	return nil
}

// checkOwned checks that fi, the Lstat of path, has the file type typ and the
// owner uid.
func checkOwned(path string, fi fs.FileInfo, uid int, typ fs.FileMode) error {
	if got := fi.Mode().Type(); got != typ {
		return &UnsafeError{Path: path, Reason: fmt.Sprintf("is a %s, expected a %s", typeName(got), typeName(typ))}
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return &UnsafeError{Path: path, Reason: "owner cannot be read"}
	}
	if int(st.Uid) != uid {
		return &UnsafeError{Path: path, Reason: fmt.Sprintf("belongs to uid %d, not %d", st.Uid, uid)}
	}
	return nil
}

func typeName(m fs.FileMode) string {
	switch m {
	case 0:
		return "regular file"
	case fs.ModeDir:
		return "directory"
	case fs.ModeSymlink:
		return "symbolic link"
	case fs.ModeSocket:
		return "socket"
	case fs.ModeNamedPipe:
		return "named pipe"
	}
	return "special file"
}

// openPrivateFile opens the regular file path of the user uid with flag,
// creating it with mode 0600 when flag has os.O_CREATE. It never follows a
// symbolic link at path and never waits on a named pipe or device there: the
// open does not block, and whatever was opened is checked to be a regular file
// of uid before it is used. Anything else is an UnsafeError naming path.
func openPrivateFile(path string, flag int, uid int) (*os.File, error) {
	if fi, err := os.Lstat(path); err == nil {
		if err := checkOwned(path, fi, uid, 0); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("inspect %s: %w", path, err)
	}
	// Between the Lstat and the open the path may change: O_NOFOLLOW refuses a
	// link, O_NONBLOCK keeps a named pipe from blocking, and the Fstat below
	// refuses what is not a regular file.
	var fd int
	var err error
	for {
		fd, err = unix.Open(path, flag|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0o600)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	switch {
	case errors.Is(err, unix.ELOOP):
		return nil, &UnsafeError{Path: path, Reason: "is a symbolic link"}
	case errors.Is(err, unix.EISDIR):
		return nil, &UnsafeError{Path: path, Reason: "is a directory, expected a regular file"}
	case errors.Is(err, unix.ENXIO), errors.Is(err, unix.ENODEV), errors.Is(err, unix.EOPNOTSUPP):
		return nil, &UnsafeError{Path: path, Reason: "is a special file, expected a regular file"}
	case err != nil:
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, &fs.PathError{Op: "stat", Path: path, Err: err}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		unix.Close(fd)
		return nil, &UnsafeError{Path: path, Reason: "is not a regular file"}
	}
	if int(st.Uid) != uid {
		unix.Close(fd)
		return nil, &UnsafeError{Path: path, Reason: fmt.Sprintf("belongs to uid %d, not %d", st.Uid, uid)}
	}
	// A regular file never blocks; make it an ordinary blocking file again.
	if err := unix.SetNonblock(fd, false); err != nil {
		unix.Close(fd)
		return nil, &fs.PathError{Op: "fcntl", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

// checkFile checks that path, if present, is a regular file of uid, without
// opening it.
func checkFile(path string, uid int) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect %s: %w", path, err)
	}
	return checkOwned(path, fi, uid, 0)
}

// Prepare creates the directories of l, each private to l.UID, and checks
// those that exist, and that the lock, identity, log and journal files, where
// present, are regular files of l.UID. The parents of Root are created when
// absent but neither checked nor changed, as they are the user's own home layout.
func (l Layout) Prepare() error {
	if err := l.prepareRoot(); err != nil {
		return err
	}
	dirs := []string{l.Dir, l.TmuxDir}
	if l.Fallback {
		dirs = append(dirs, l.SocketBase, l.SocketDir)
	}
	for _, d := range dirs {
		if err := privateDir(d, l.UID); err != nil {
			return err
		}
	}
	// SQLite keeps its rollback journal beside the database.
	for _, f := range []string{l.Lock, l.IDFile, l.Log, l.Journal, l.Journal + "-journal"} {
		if err := checkFile(f, l.UID); err != nil {
			return err
		}
	}
	return nil
}

// identityRecord is the content of a relay's identity file.
type identityRecord struct {
	Installation string `json:"installation"`
	Machine      string `json:"machine"`
	Key          string `json:"key"`
}

const maxIdentityFile = 4096

// CheckIdentity compares the identity recorded in l's state directory with
// l.Identity, and records it when absent and record is set. A different one,
// whether a key collision or a directory copied from elsewhere, is
// ErrNamespace.
func (l Layout) CheckIdentity(record bool) error {
	return l.checkIdentity(record, false)
}

func (l Layout) checkIdentity(record, required bool) error {
	want := identityRecord{Installation: l.Identity.Installation, Machine: l.Identity.Machine, Key: l.Key}
	f, err := openPrivateFile(l.IDFile, os.O_RDONLY, l.UID)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if required {
			return ErrNamespace
		}
		if !record {
			return nil
		}
		return writePrivateFile(l.IDFile, want)
	case errors.Is(err, ErrUnsafe):
		return err
	case err != nil:
		return fmt.Errorf("open relay identity: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxIdentityFile+1))
	if err != nil {
		return fmt.Errorf("read relay identity: %w", err)
	}
	var got identityRecord
	if len(data) > maxIdentityFile || json.Unmarshal(data, &got) != nil {
		return fmt.Errorf("%w: %s is not a relay identity", ErrNamespace, l.IDFile)
	}
	if got != want {
		return fmt.Errorf("%w: %s records installation %q and machine %q", ErrNamespace, l.IDFile, got.Installation, got.Machine)
	}
	return nil
}

// writePrivateFile writes v as JSON to path, mode 0600, by renaming a
// temporary file into place, so a reader sees all of it or none.
func writePrivateFile(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".identity-*")
	if err != nil {
		return fmt.Errorf("record relay identity: %w", err)
	}
	tmp := f.Name()
	_, err = f.Write(append(data, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("record relay identity: %w", err)
	}
	return nil
}
