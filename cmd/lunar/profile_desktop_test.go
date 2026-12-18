//go:build darwin && desktop && !fixture

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDesktopProfileIgnoresArgumentsAndEnvironment(t *testing.T) {
	home := t.TempDir()
	base := filepath.Join(home, "Library", "Application Support")
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	for _, name := range []string{"LUNAR_DATA", "LUNAR_DESKTOP_ROOT", "BDD_WORKSPACE"} {
		t.Setenv(name, t.TempDir())
	}
	args := os.Args
	t.Cleanup(func() { os.Args = args })
	os.Args = []string{"lunar", "-data", t.TempDir()}
	t.Chdir(t.TempDir())
	name, layout, err := desktopProfile()
	if want := filepath.Join(base, name, "profiles", "default"); err != nil || layout.Legacy != want || layout.Dir != filepath.Join(base, name) {
		t.Errorf("layout %+v, %v, want root %q", layout, err, want)
	}
}
