// Package profile locates the data root of the macOS app and says which
// processes may use a data root at the same time.
//
// The app always uses one root, whatever its current directory, arguments or
// LUNAR_DATA:
//
//	~/Library/Application Support/Lunar/profiles/default      Production
//	~/Library/Application Support/Lunar Dev/profiles/default  Development
//
// A host resolves the root, acquires it before opening any store, and releases
// it after closing them all:
//
//	root, err := profile.Root(profile.Production)
//	if err != nil {
//		return err // never continue with another root
//	}
//	lock, err := profile.AcquireDesktop(root)
//	if err != nil {
//		return err // errors.Is(err, profile.ErrInUse): another Lunar has it
//	}
//	defer lock.Close() // deferred first, so it runs last
//	store, err := board.Open(ctx, root)
//
// The command line keeps choosing its own root and calls AcquireCLI on it, at
// the same point. Any number of command line processes share a root, and the app
// shares it with none. A fixture build passes a temporary directory through
// DisposableRoot in place of Root.
//
// Resolving a root writes nothing. Roots are returned with symbolic links left
// in place, because the tmux socket of a root is named after its path.
package profile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

var (
	ErrInvalid     = errors.New("invalid data root")
	ErrUnsupported = errors.New("the Lunar app profile is only supported on macOS")
)

// Variant is a build of the app that has data of its own.
type Variant int

const (
	Production Variant = iota
	Development
)

// Root returns the data root of the app for the current user. It fails with
// ErrUnsupported on systems other than macOS.
func Root(v Variant) (string, error) {
	if runtime.GOOS != "darwin" {
		return "", ErrUnsupported
	}
	base, err := applicationSupport()
	if err != nil {
		return "", fmt.Errorf("locate the Lunar profile: %w", err)
	}
	return RootIn(base, v)
}

func applicationSupport() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "Application Support"), nil
}

// RootIn is Root with base in place of the user's Application Support
// directory, on any system. base must be an absolute path to a directory.
func RootIn(base string, v Variant) (string, error) {
	var app string
	switch v {
	case Production:
		app = "Lunar"
	case Development:
		app = "Lunar Dev"
	default:
		return "", fmt.Errorf("profile variant %d: %w", v, ErrInvalid)
	}
	if err := validate(base); err != nil {
		return "", err
	}
	if err := directory(base); err != nil {
		return "", err
	}
	return filepath.Join(base, app, "profiles", "default"), nil
}

// DisposableRoot returns dir, cleaned, as the data root of a fixture. dir must
// be an existing directory inside the system's temporary directory or /tmp, and
// outside the user's Application Support directory, both after following
// symbolic links. There is no default: an empty dir is refused.
func DisposableRoot(dir string) (string, error) {
	if err := validate(dir); err != nil {
		return "", err
	}
	if err := directory(dir); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("data root: %w", err)
	}
	if !inside(resolved, os.TempDir()) && !inside(resolved, "/tmp") {
		return "", fmt.Errorf("disposable data root %q is not inside a temporary directory: %w", dir, ErrInvalid)
	}
	if base, err := applicationSupport(); err == nil && inside(resolved, base) {
		return "", fmt.Errorf("disposable data root %q is inside %q: %w", dir, base, ErrInvalid)
	}
	return filepath.Clean(dir), nil
}

// validate refuses what board.Open would, before anything is written.
func validate(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("data root %q must be an absolute path: %w", path, ErrInvalid)
	}
	if strings.ContainsAny(path, "?\x00") {
		return fmt.Errorf("data root %q must not contain '?' or a null byte: %w", path, ErrInvalid)
	}
	return nil
}

func directory(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("data root: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("data root: %q is not a directory: %w", path, ErrInvalid)
	}
	return nil
}

// inside reports whether a parent of path, which has no symbolic links, is the
// directory dir. It compares files, as names can differ in case only.
func inside(path, dir string) bool {
	want, err := os.Stat(dir)
	if err != nil {
		return false
	}
	for parent := filepath.Dir(path); ; parent = filepath.Dir(parent) {
		if info, err := os.Stat(parent); err == nil && os.SameFile(info, want) {
			return true
		}
		if parent == filepath.Dir(parent) {
			return false
		}
	}
}
