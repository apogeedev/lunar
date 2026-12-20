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

// Prepare creates the directories of l, each private to l.UID, and checks
// those that exist. The parents of Root are created when absent but neither
// checked nor changed, as they are the user's own home layout.
func (l Layout) Prepare() error {
	if err := os.MkdirAll(filepath.Dir(l.Root), 0o700); err != nil {
		return fmt.Errorf("create relay state parent: %w", err)
	}
	dirs := []string{l.Root, l.Dir, l.TmuxDir}
	if l.Fallback {
		dirs = append(dirs, l.SocketBase, l.SocketDir)
	}
	for _, d := range dirs {
		if err := privateDir(d, l.UID); err != nil {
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
	want := identityRecord{Installation: l.Identity.Installation, Machine: l.Identity.Machine, Key: l.Key}
	f, err := os.OpenFile(l.IDFile, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if !record {
			return nil
		}
		return writePrivateFile(l.IDFile, want)
	case err != nil:
		if errors.Is(err, syscall.ELOOP) {
			return &UnsafeError{Path: l.IDFile, Reason: "is a symbolic link"}
		}
		return fmt.Errorf("open relay identity: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("inspect relay identity: %w", err)
	}
	if err := checkOwned(l.IDFile, fi, l.UID, 0); err != nil {
		return err
	}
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
