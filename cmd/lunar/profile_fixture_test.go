//go:build darwin && desktop && fixture

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFixtureProfileFailsClosed(t *testing.T) {
	t.Setenv("CFFIXED_USER_HOME", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("LUNAR_DATA", t.TempDir())
	real := filepath.Join(home, "Library", "Application Support", "Lunar", "profiles", "default")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"", "relative", real, "/usr", filepath.Join(home, "missing")} {
		t.Setenv(desktopRootEnv, dir)
		if _, root, err := desktopProfile(); err == nil || root != "" {
			t.Errorf("%s=%q: root %q, %v", desktopRootEnv, dir, root, err)
		}
	}
	dir := t.TempDir()
	t.Setenv(desktopRootEnv, dir)
	if _, root, err := desktopProfile(); err != nil || root != dir {
		t.Errorf("root %q, %v, want %q", root, err, dir)
	}
}
