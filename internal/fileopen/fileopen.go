// Package fileopen opens local files that agents link to with macOS `open`.
// Agents choose the targets, so opening outside the caller's allowed folders
// requires an explicit override. Files are always shown without running them.
package fileopen

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

var (
	ErrInvalid     = errors.New("not a file path, or a relative one with no folder to start from")
	ErrNotAllowed  = errors.New("file is outside the allowed folders")
	ErrNotFound    = errors.New("file does not exist")
	ErrUnsupported = errors.New("opening files is not supported on this system")
)

const (
	timeout   = 10 * time.Second
	sniffSize = 8 << 10
)

// documents are the types whose default app only displays or edits them.
var documents = map[string]bool{
	".md": true, ".markdown": true, ".txt": true, ".csv": true, ".pdf": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
}

// lineSuffix is the place in a file that a link may end in.
var lineSuffix = regexp.MustCompile(`(?::\d+(?::\d+)?|#L\d+(?:C\d+)?)$`)

// Opener opens files on one kind of system.
type Opener struct {
	OS  string                                          // as in runtime.GOOS
	Run func(ctx context.Context, args ...string) error // runs `open` with args
}

// New returns an Opener for this system that runs the `open` found on PATH.
func New() *Opener { return &Opener{OS: runtime.GOOS, Run: runner("open")} }

// systemOpen is the `open` of macOS, which only the system can replace.
const systemOpen = "/usr/bin/open"

// NewSystem is New with the `open` of macOS itself, whatever PATH holds.
func NewSystem() *Opener { return &Opener{OS: runtime.GOOS, Run: runner(systemOpen)} }

func runner(program string) func(ctx context.Context, args ...string) error {
	return func(ctx context.Context, args ...string) error { return run(ctx, program, args...) }
}

func run(ctx context.Context, program string, args ...string) error {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if errors.Is(err, exec.ErrNotFound) {
		return ErrUnsupported
	}
	if err != nil {
		return fmt.Errorf("open: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// Open opens the file named by target within one of roots unless allowOutside
// is true for this request. A relative target requires an absolute base. A line
// number in target is ignored.
func (o *Opener) Open(ctx context.Context, target, base string, roots []string, allowOutside bool) error {
	return o.open(ctx, target, base, roots, allowOutside, false)
}

// OpenSaved opens a regular file at its literal absolute path.
func (o *Opener) OpenSaved(ctx context.Context, path string) error {
	return o.open(ctx, path, "", nil, true, true)
}

func (o *Opener) open(ctx context.Context, target, base string, roots []string, allowOutside, saved bool) error {
	// Elsewhere `open` can be another program.
	if o.OS != "darwin" {
		return ErrUnsupported
	}
	path := target
	stat := os.Stat
	if saved {
		if !filepath.IsAbs(path) || !valid(path) {
			return ErrInvalid
		}
		stat = os.Lstat
	} else {
		var err error
		path, err = resolve(target, base)
		if err != nil {
			return err
		}
		if !allowOutside && !within(path, roots) {
			return ErrNotAllowed
		}
	}
	info, err := stat(path)
	if saved && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("check linked file: %w", err)
	}
	if saved && !info.Mode().IsRegular() {
		return ErrNotFound
	}
	how, err := flags(path, info)
	if saved && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return o.Run(ctx, append(how, path)...)
}

// resolve returns the path, free of symlinks, of the first reading of target
// that exists. A relative target never starts from the process's own directory.
func resolve(target, base string) (string, error) {
	relative := !strings.HasPrefix(target, "/")
	if relative && !filepath.IsAbs(base) {
		return "", ErrInvalid
	}
	paths, err := LinkPaths(target)
	if err != nil {
		return "", err
	}
	for _, candidate := range paths {
		if relative {
			// Not filepath.Join, which drops "x/.." even where x is a symlink.
			candidate = base + "/" + candidate
		}
		path, err := filepath.EvalSymlinks(candidate)
		if err == nil {
			return path, nil
		}
		// A file taken for a directory is ENOTDIR.
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return "", fmt.Errorf("resolve linked file: %w", err)
		}
	}
	return "", ErrNotFound
}

func valid(path string) bool { return utf8.ValidString(path) && !strings.ContainsRune(path, 0) }

// LinkPaths lists the paths target may mean, in the order to try them: as
// written, without its line, and then each of these percent-decoded.
func LinkPaths(target string) ([]string, error) {
	if target == "" || strings.HasPrefix(target, "//") || !valid(target) {
		return nil, ErrInvalid
	}
	out := []string{target}
	if bare := lineSuffix.ReplaceAllString(target, ""); bare != target {
		out = append(out, bare)
	}
	for _, written := range out {
		if decoded, err := url.PathUnescape(written); err == nil && decoded != written && valid(decoded) {
			out = append(out, decoded)
		}
	}
	return out, nil
}

// within reports whether path, free of symlinks, is in one of roots. A root that
// cannot be resolved holds nothing.
func within(path string, roots []string) bool {
	for _, root := range roots {
		if !filepath.IsAbs(root) {
			continue
		}
		resolved, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		if rel, err := filepath.Rel(resolved, path); err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
}

// flags returns the options with which `open` shows path without running it:
// none for the default app, -t for the text editor, -R to select it in Finder.
func flags(path string, info fs.FileInfo) ([]string, error) {
	// Checked before reading, which would block on a named pipe.
	if !info.Mode().IsRegular() {
		return []string{"-R"}, nil
	}
	if documents[strings.ToLower(filepath.Ext(path))] {
		return nil, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read linked file: %w", err)
	}
	defer file.Close()
	head, err := io.ReadAll(io.LimitReader(file, sniffSize))
	if err != nil {
		return nil, fmt.Errorf("read linked file: %w", err)
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return []string{"-R"}, nil
	}
	return []string{"-t"}, nil
}
