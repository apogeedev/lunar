package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/apogeedev/lunar/internal/remote"
	"golang.org/x/sys/unix"
)

// Bounds of path.complete. Suggestions are for typing, so they stay small and
// a huge directory is read only up to maxScan entries.
const (
	defaultSuggestions = 20
	maxSuggestions     = 50
	maxScan            = 5000
	maxPathBytes       = 4096
)

// Home is the connected user's home directory, which the layout is under.
func (l Layout) Home() string {
	return filepath.Dir(filepath.Dir(filepath.Dir(l.Root)))
}

// resolvePath joins args onto its base without lexical cleaning, so ".." after
// a symlink follows the link as the kernel does. ok is false for input that is
// not a path: another base, a NUL, invalid UTF-8, an absolute Rel or too long.
func resolvePath(home string, a remote.PathArgs) (string, bool) {
	rel := a.Rel
	if len(rel) > maxPathBytes || !utf8.ValidString(rel) || strings.IndexByte(rel, 0) >= 0 || strings.HasPrefix(rel, "/") {
		return "", false
	}
	var base string
	switch a.Base {
	case "/":
		base = "/"
	case "~":
		base = home
	default:
		return "", false
	}
	if rel == "" {
		return base, true
	}
	return strings.TrimSuffix(base, "/") + "/" + rel, true
}

// inspectDir classifies path and returns its canonical form when it is a
// directory the user can enter and list.
func inspectDir(path string) remote.PathInfo {
	// Let the kernel walk the spelling as typed first: a component such as
	// "dir/.." needs search permission on dir even though its canonical form
	// does not mention dir.
	if _, err := os.Stat(path); err != nil {
		return remote.PathInfo{State: classify(err)}
	}
	canon, err := filepath.EvalSymlinks(path)
	if err != nil {
		return remote.PathInfo{State: classify(err)}
	}
	// The wire schema is JSON text: bytes that are not valid UTF-8 would be
	// replaced and could name a different directory. Refuse instead.
	if !utf8.ValidString(canon) {
		return remote.PathInfo{State: remote.PathInvalid}
	}
	fi, err := os.Stat(canon)
	if err != nil {
		return remote.PathInfo{State: classify(err)}
	}
	if !fi.IsDir() {
		return remote.PathInfo{State: remote.PathNotDirectory}
	}
	if unix.Access(canon, unix.R_OK|unix.X_OK) != nil {
		return remote.PathInfo{State: remote.PathInaccessible}
	}
	return remote.PathInfo{State: remote.PathOK, Canonical: canon}
}

func classify(err error) string {
	switch {
	case errors.Is(err, syscall.ENOTDIR):
		return remote.PathNotDirectory
	case errors.Is(err, fs.ErrPermission):
		return remote.PathInaccessible
	case errors.Is(err, fs.ErrNotExist):
		return remote.PathAbsent
	case strings.Contains(err.Error(), "too many links"):
		return remote.PathInvalid
	case errors.Is(err, syscall.ELOOP), errors.Is(err, syscall.ENAMETOOLONG):
		return remote.PathInvalid
	}
	return remote.PathInaccessible
}

func decodePathArgs(call remote.Call) (remote.PathArgs, error) {
	var a remote.PathArgs
	if err := json.Unmarshal(call.Args, &a); err != nil {
		return a, remote.Errorf(remote.CodeInvalidArgs, remote.NotApplied, "path arguments: %v", err)
	}
	return a, nil
}

func (s *Supervisor) pathInspect(call remote.Call) (remote.Reply, error) {
	a, err := decodePathArgs(call)
	if err != nil {
		return remote.Reply{}, err
	}
	info := remote.PathInfo{State: remote.PathInvalid}
	if p, ok := resolvePath(s.opts.Layout.Home(), a); ok {
		info = inspectDir(p)
	}
	return marshalReply(info)
}

func (s *Supervisor) pathComplete(ctx context.Context, call remote.Call) (remote.Reply, error) {
	a, err := decodePathArgs(call)
	if err != nil {
		return remote.Reply{}, err
	}
	out := remote.PathSuggestions{Names: []string{}}
	limit := a.Limit
	if limit <= 0 {
		limit = defaultSuggestions
	}
	limit = min(limit, maxSuggestions)
	parentRel, prefix := "", a.Rel
	if i := strings.LastIndexByte(a.Rel, '/'); i >= 0 {
		parentRel, prefix = a.Rel[:i], a.Rel[i+1:]
	}
	p, ok := resolvePath(s.opts.Layout.Home(), remote.PathArgs{Base: a.Base, Rel: parentRel})
	if !ok || strings.HasPrefix(a.Rel, "/") {
		return marshalReply(out)
	}
	info := inspectDir(p)
	if info.State != remote.PathOK {
		return marshalReply(out)
	}
	f, err := os.Open(info.Canonical)
	if err != nil {
		return marshalReply(out)
	}
	defer f.Close()
	names, _, truncated, err := scanDirs(ctx, f, info.Canonical, prefix)
	if err != nil {
		return remote.Reply{}, err
	}
	out.Truncated = truncated
	sort.Strings(names)
	if len(names) > limit {
		names, out.Truncated = names[:limit], true
	}
	if names != nil {
		out.Names = names
	}
	return marshalReply(out)
}

// isDir reports whether e is a directory, following a symlink to one.
func isDir(e fs.DirEntry, parent string) bool {
	if e.IsDir() {
		return true
	}
	if e.Type()&fs.ModeSymlink == 0 {
		return false
	}
	fi, err := os.Stat(filepath.Join(parent, e.Name()))
	return err == nil && fi.IsDir()
}

func marshalReply(v any) (remote.Reply, error) {
	res, err := json.Marshal(v)
	if err != nil {
		return remote.Reply{}, err
	}
	return remote.Reply{Result: res}, nil
}

// scanDirs reads at most maxScan entries of f and returns the directories
// whose name starts with prefix, with the number of entries it looked at.
func scanDirs(ctx context.Context, f *os.File, dir, prefix string) (names []string, scanned int, truncated bool, err error) {
	showHidden := strings.HasPrefix(prefix, ".")
	for scanned < maxScan {
		if ctx.Err() != nil {
			return nil, scanned, false, remote.Errorf(remote.CodeCancelled, remote.NotApplied, "cancelled")
		}
		ents, rerr := f.ReadDir(min(256, maxScan-scanned))
		for _, e := range ents {
			scanned++
			n := e.Name()
			if !strings.HasPrefix(n, prefix) || !utf8.ValidString(n) || (!showHidden && strings.HasPrefix(n, ".")) {
				continue
			}
			if isDir(e, dir) {
				names = append(names, n)
			}
		}
		if rerr != nil {
			if rerr != io.EOF {
				truncated = true
			}
			return names, scanned, truncated, nil
		}
	}
	// The budget is spent; more entries may remain.
	return names, scanned, true, nil
}
