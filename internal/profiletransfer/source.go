package profiletransfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/apogeedev/lunar/internal/profile"
)

// database is one SQLite file of a data root.
type database struct {
	name     string   // for messages
	rel      []string // path below the root
	required bool
}

var (
	cardsDB   = database{"card store", []string{".bdd", "bdd.sqlite"}, true}
	boardDB   = database{"board", []string{"board", "db.sqlite"}, true}
	runsDB    = database{"run store", []string{"runs", "db.sqlite"}, true}
	desktopDB = database{"desktop state", []string{"desktop", "db.sqlite"}, false}
)

// databases is every file a transfer reads, in the order it is read.
var databases = []database{cardsDB, boardDB, runsDB, desktopDB}

// sideSuffixes name the files that SQLite keeps beside a database. -shm is only
// looked at, for locks: it is rebuilt from the WAL.
var sideSuffixes = []string{"-wal", "-journal"}

// source is a data root that is held for reading.
type source struct {
	root string // symbolic links resolved
	fd   int    // the root directory, which entries are opened below
	// held is the exclusive profile lock, if the root has one.
	held int
}

// openSource resolves root and opens it as a directory. Links in root itself,
// which names it, are followed; none below it ever are.
func openSource(root string) (*source, error) {
	if !filepath.IsAbs(root) || !utf8.ValidString(root) || strings.ContainsAny(root, "?\x00") {
		return nil, fmt.Errorf("source %q must be an absolute path without '?': %w", root, ErrInvalid)
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("source: %w", err)
	}
	fd, err := retryOpen(resolved, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("source %q: %w", root, err)
	}
	return &source{root: resolved, fd: fd, held: -1}, nil
}

func (s *source) close() {
	if s.held >= 0 {
		unix.Flock(s.held, unix.LOCK_UN)
		unix.Close(s.held)
		s.held = -1
	}
	unix.Close(s.fd)
}

func retryOpen(path string, flags int, mode uint32) (int, error) {
	for {
		fd, err := unix.Open(path, flags, mode)
		if !errors.Is(err, syscall.EINTR) {
			return fd, err
		}
	}
}

// openBelow opens the entry rel below the root without following a link at any
// step. A directory step must be a directory; a final one is opened as a plain
// file only. It is a missing entry if any step is missing.
func (s *source) openBelow(rel []string) (*os.File, error) {
	dir := s.fd
	own := false
	closeDir := func() {
		if own {
			unix.Close(dir)
		}
	}
	for i, name := range rel {
		last := i == len(rel)-1
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		if last {
			flags |= unix.O_NONBLOCK // never wait on a named pipe
		} else {
			flags |= unix.O_DIRECTORY
		}
		fd, err := unix.Openat(dir, name, flags, 0)
		if errors.Is(err, syscall.EINTR) {
			fd, err = unix.Openat(dir, name, flags, 0)
		}
		if err != nil {
			closeDir()
			if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.EMLINK) {
				return nil, fmt.Errorf("%q is a link or not a plain entry: %w", filepath.Join(rel[:i+1]...), ErrUnsafePath)
			}
			if errors.Is(err, syscall.ENOENT) {
				return nil, fmt.Errorf("%q: %w", filepath.Join(rel[:i+1]...), fs.ErrNotExist)
			}
			return nil, fmt.Errorf("%q: %w", filepath.Join(rel[:i+1]...), err)
		}
		closeDir()
		dir, own = fd, true
	}
	f := os.NewFile(uintptr(dir), filepath.Join(rel...))
	var st unix.Stat_t
	if err := unix.Fstat(dir, &st); err != nil {
		f.Close()
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		f.Close()
		return nil, fmt.Errorf("%q is not a regular file: %w", filepath.Join(rel...), ErrUnsafePath)
	}
	if st.Nlink != 1 {
		// Another name could lead to a root that this transfer does not hold.
		f.Close()
		return nil, fmt.Errorf("%q has several names: %w", filepath.Join(rel...), ErrUnsafePath)
	}
	return f, nil
}

// exists reports whether an entry is there, as a plain file or not. A link
// among the directories is not followed, so it is no entry.
func (s *source) exists(rel ...string) (bool, error) {
	dir := s.fd
	defer func() {
		if dir != s.fd {
			unix.Close(dir)
		}
	}()
	for i, name := range rel {
		var st unix.Stat_t
		err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if i == len(rel)-1 {
			return true, nil
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return false, fmt.Errorf("%q is a link or not a directory: %w", filepath.Join(rel[:i+1]...), ErrUnsafePath)
		}
		fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return false, nil
		}
		if dir != s.fd {
			unix.Close(dir)
		}
		dir = fd
	}
	return false, nil
}

// checkShape verifies what a Lunar data root has, before anything is locked or
// read.
func (s *source) checkShape() (desktop bool, err error) {
	for _, name := range []string{".orcha"} {
		if ok, _ := s.exists(name); ok {
			return false, fmt.Errorf("%q holds an Orcha workspace: %w", s.root, ErrNotLunar)
		}
	}
	have := map[string]bool{}
	for _, db := range databases {
		// Only metadata is read: a managed source's stores are open, and
		// closing a file descriptor of ours would release their locks.
		for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
			rel := withSuffix(db.rel, suffix)
			_, ok, err := s.statBelow(rel)
			if err != nil {
				return false, fmt.Errorf("%s: %w", db.name, err)
			}
			if suffix == "" {
				have[db.name] = ok
			}
		}
	}
	if !have[boardDB.name] && !have[runsDB.name] {
		if have[cardsDB.name] {
			return false, fmt.Errorf("%q holds a bdd workspace and no Lunar board: %w", s.root, ErrNotLunar)
		}
		return false, fmt.Errorf("%q has no Lunar data: %w", s.root, ErrNotLunar)
	}
	for _, db := range databases {
		if db.required && !have[db.name] {
			return false, fmt.Errorf("%s (%s) is missing: %w", db.name, filepath.Join(db.rel...), ErrIncomplete)
		}
	}
	return have[desktopDB.name], nil
}

// lockExternal excludes every Lunar process from a stopped source. A root with
// a profile.lock has it taken exclusively, which the app and every command line
// process refuse. One without it, a folder of an older command line, is only
// checked: creating the lock would change the source, so each lock and file
// lock that a writer holds is looked for instead.
func (s *source) lockExternal() error {
	f, err := s.openBelow([]string{profile.LockName})
	switch {
	case err == nil:
		defer f.Close()
		// A duplicate keeps the lock after f.Close, which the hold below owns.
		fd, derr := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 0)
		if derr != nil {
			return fmt.Errorf("lock source: %w", derr)
		}
		if err := flockNB(fd, unix.LOCK_EX); err != nil {
			unix.Close(fd)
			return busy(s.root, err)
		}
		s.held = fd
	case errors.Is(err, fs.ErrNotExist):
	default:
		return fmt.Errorf("%s: %w", profile.LockName, err)
	}
	return s.probeWriters()
}

// verifyManaged checks that lock is the live, exclusive profile lock of this
// very root: the same file, and held, so that no other Lunar can be using it.
func (s *source) verifyManaged(lock *profile.Lock) error {
	if lock == nil {
		return fmt.Errorf("no profile lock was given: %w", ErrNotLocked)
	}
	dev, ino, exclusive, err := lock.Identity()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotLocked, err)
	}
	if !exclusive {
		return fmt.Errorf("the profile lock given for %q is shared: %w", s.root, ErrNotLocked)
	}
	f, err := s.openBelow([]string{profile.LockName})
	if err != nil {
		return fmt.Errorf("%s: %w: %w", profile.LockName, ErrNotLocked, err)
	}
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	if uint64(st.Dev) != dev || uint64(st.Ino) != ino {
		return fmt.Errorf("the profile lock given is not that of %q: %w", s.root, ErrNotLocked)
	}
	// Another description of the file conflicts with the coordinator's, also in
	// this process, if and only if the coordinator's is held.
	switch err := flockNB(int(f.Fd()), unix.LOCK_SH); {
	case err == nil:
		unix.Flock(int(f.Fd()), unix.LOCK_UN)
		return fmt.Errorf("%q is not held: %w", s.root, ErrNotLocked)
	case errors.Is(err, syscall.EWOULDBLOCK):
		return nil
	default:
		return fmt.Errorf("check the lock of %q: %w", s.root, err)
	}
}

func flockNB(fd, how int) error {
	for {
		err := unix.Flock(fd, how|unix.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

func busy(root string, err error) error {
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return fmt.Errorf("a Lunar app or command is using %q; stop it first: %w", root, ErrInUse)
	}
	return fmt.Errorf("lock source %q: %w", root, err)
}

// supervision files that a writer holds a flock on.
var supervision = [][]string{{"runs", "lock"}, {"runs", "summaries.lock"}, {"runs", "notes.lock"}}

// probeWriters looks for a live Lunar process without taking or changing
// anything: a held supervision lock, or a file lock on a database or its
// shared-memory file, which an open SQLite connection keeps.
func (s *source) probeWriters() error {
	for _, rel := range supervision {
		f, err := s.openBelow(rel)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("%s: %w", filepath.Join(rel...), err)
		}
		err = flockNB(int(f.Fd()), unix.LOCK_EX)
		if err == nil {
			unix.Flock(int(f.Fd()), unix.LOCK_UN)
		}
		f.Close()
		if err != nil {
			return busy(s.root, err)
		}
	}
	for _, db := range databases {
		for _, suffix := range []string{"", "-shm", "-wal"} {
			rel := append([]string(nil), db.rel...)
			rel[len(rel)-1] += suffix
			f, err := s.openBelow(rel)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return fmt.Errorf("%s: %w", filepath.Join(rel...), err)
			}
			lock := unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart}
			err = unix.FcntlFlock(f.Fd(), unix.F_GETLK, &lock)
			f.Close()
			if err != nil {
				return fmt.Errorf("check %s: %w", filepath.Join(rel...), err)
			}
			if lock.Type != unix.F_UNLCK {
				return fmt.Errorf("process %d has %q open: %w", lock.Pid, filepath.Join(rel...), ErrInUse)
			}
		}
	}
	return nil
}

// fingerprint is what must be the same before and after a file is read.
type fingerprint struct {
	size  int64
	mtime int64
	ino   uint64
}

func fingerprintOf(f *os.File) (fingerprint, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return fingerprint{}, err
	}
	sec, nsec := st.Mtim.Unix()
	return fingerprint{st.Size, sec*1e9 + nsec, uint64(st.Ino)}, nil
}

// copyStable copies a source file to dst, which must not exist, and fails with
// ErrChanged if the file was written meanwhile.
func copyStable(ctx context.Context, f *os.File, dst string) error {
	before, err := fingerprintOf(f)
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	buf := make([]byte, 1<<20)
	var n int64
	for {
		if err := check(ctx); err != nil {
			return err
		}
		read, rerr := f.Read(buf)
		if read > 0 {
			if _, err := out.Write(buf[:read]); err != nil {
				return err
			}
			n += int64(read)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	after, err := fingerprintOf(f)
	if err != nil {
		return err
	}
	if after != before || n != before.size {
		return fmt.Errorf("%q: %w", f.Name(), ErrChanged)
	}
	return out.Close()
}

// copyScratch copies a database of a stopped source, with the WAL or journal
// that belong to it, into dir. Nothing is created beside the source: SQLite
// then recovers the copy, not the original.
func (s *source) copyScratch(ctx context.Context, db database, dir string) (string, error) {
	name := db.rel[len(db.rel)-1]
	dst := filepath.Join(dir, name)
	for _, suffix := range append([]string{""}, sideSuffixes...) {
		rel := append([]string(nil), db.rel...)
		rel[len(rel)-1] += suffix
		f, err := s.openBelow(rel)
		if errors.Is(err, fs.ErrNotExist) && suffix != "" {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("%s: %w", db.name, err)
		}
		err = copyStable(ctx, f, dst+suffix)
		f.Close()
		if err != nil {
			return "", fmt.Errorf("copy %s: %w", db.name, err)
		}
	}
	return dst, nil
}

func withSuffix(rel []string, suffix string) []string {
	out := append([]string(nil), rel...)
	out[len(out)-1] += suffix
	return out
}

// entryState is what a look at a file's metadata shows.
type entryState struct {
	exists              bool
	dev, ino            uint64
	size                int64
	mtimeSec, mtimeNsec int64
	ctimeSec, ctimeNsec int64
	mode                uint32
}

func stateOf(st *unix.Stat_t) entryState {
	return entryState{true, uint64(st.Dev), uint64(st.Ino), st.Size,
		int64(st.Mtim.Sec), int64(st.Mtim.Nsec), int64(st.Ctim.Sec), int64(st.Ctim.Nsec), uint32(st.Mode)}
}

// statBelow looks at the entry rel below the root, from metadata only and
// without opening or following anything but directories. A final entry must be
// a plain file with one name; a missing one is not an error.
func (s *source) statBelow(rel []string) (entryState, bool, error) {
	dir := s.fd
	defer func() {
		if dir != s.fd {
			unix.Close(dir)
		}
	}()
	for i, name := range rel {
		var st unix.Stat_t
		err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(err, syscall.ENOENT) {
			return entryState{}, false, nil
		}
		if err != nil {
			return entryState{}, false, fmt.Errorf("%q: %w", filepath.Join(rel[:i+1]...), err)
		}
		if i == len(rel)-1 {
			if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
				return entryState{}, false, fmt.Errorf("%q is a link or not a plain file: %w", filepath.Join(rel...), ErrUnsafePath)
			}
			return stateOf(&st), true, nil
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return entryState{}, false, fmt.Errorf("%q is a link or not a directory: %w", filepath.Join(rel[:i+1]...), ErrUnsafePath)
		}
		fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return entryState{}, false, fmt.Errorf("%q: %w: %w", filepath.Join(rel[:i+1]...), ErrUnsafePath, err)
		}
		if dir != s.fd {
			unix.Close(dir)
		}
		dir = fd
	}
	return entryState{}, false, nil
}

// statDir looks at a directory of the root, without following a link.
func (s *source) statDir(name string) (entryState, error) {
	var st unix.Stat_t
	err := unix.Fstatat(s.fd, name, &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, syscall.ENOENT) {
		return entryState{}, nil
	}
	if err != nil {
		return entryState{}, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return entryState{}, fmt.Errorf("%q is not a directory: %w", name, ErrUnsafePath)
	}
	s2 := stateOf(&st)
	s2.size = 0
	return s2, nil
}

// capture records the identity and times of every database, every file SQLite
// keeps beside one, and the directories that hold them. Two captures that are
// equal show that nothing was written, created or removed between them. The
// shared-memory file is only looked at for a source that is not managed: a
// running app's readers update it as they read.
func (s *source) capture(managed bool) (map[string]entryState, error) {
	out := map[string]entryState{}
	suffixes := []string{"", "-wal", "-shm", "-journal"}
	for _, db := range databases {
		for _, suffix := range suffixes {
			if managed && suffix == "-shm" {
				continue
			}
			rel := withSuffix(db.rel, suffix)
			st, _, err := s.statBelow(rel)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", db.name, err)
			}
			out[filepath.Join(rel...)] = st
		}
		dir, err := s.statDir(db.rel[0])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", db.name, err)
		}
		out[db.rel[0]+"/"] = dir
	}
	return out, nil
}

// sameCapture fails with ErrChanged if two captures differ.
func sameCapture(before, after map[string]entryState) error {
	for name, b := range before {
		if after[name] != b {
			return fmt.Errorf("%q changed while the copy was made: %w", name, ErrChanged)
		}
	}
	return nil
}

// hasShm reports whether SQLite keeps a shared-memory file for db, which it
// does exactly while a connection is open on a WAL database.
func (s *source) hasShm(db database) (bool, error) {
	_, ok, err := s.statBelow(withSuffix(db.rel, "-shm"))
	return ok, err
}
