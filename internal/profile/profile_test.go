package profile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// entries lists the names in dir.
func entries(t *testing.T, dir string) []string {
	t.Helper()
	list, err := os.ReadDir(dir)
	must(t, err)
	var names []string
	for _, e := range list {
		names = append(names, e.Name())
	}
	return names
}

func TestRootIgnoresDirectoryAndEnvironment(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if runtime.GOOS != "darwin" {
		if root, err := Root(Production); !errors.Is(err, ErrUnsupported) || root != "" {
			t.Fatalf("Root = %q, %v", root, err)
		}
		return
	}
	base := filepath.Join(home, "Library", "Application Support")
	if root, err := Root(Production); !errors.Is(err, fs.ErrNotExist) || root != "" {
		t.Fatalf("without Application Support: Root = %q, %v", root, err)
	}
	must(t, os.MkdirAll(base, 0o700))
	t.Setenv("LUNAR_DATA", t.TempDir())
	for range 2 {
		t.Chdir(t.TempDir())
		for v, want := range map[Variant]string{
			Production:  base + "/Lunar/profiles/default",
			Development: base + "/Lunar Dev/profiles/default",
		} {
			if root, err := Root(v); err != nil || root != want {
				t.Errorf("Root(%d) = %q, %v, want %q", v, root, err, want)
			}
		}
	}
	if got := entries(t, base); len(got) != 0 {
		t.Errorf("resolving created %q", got)
	}
	for _, home := range []string{"", "relative"} {
		t.Setenv("HOME", home)
		if root, err := Root(Production); err == nil || root != "" {
			t.Errorf("HOME=%q: Root = %q, %v", home, root, err)
		}
	}
}

func TestRootInRefusesInvalidBase(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	must(t, os.WriteFile(file, nil, 0o600))
	question := filepath.Join(dir, "what?")
	must(t, os.Mkdir(question, 0o700))
	for _, base := range []string{"", "relative", question, dir + "/nul\x00", file, filepath.Join(dir, "missing")} {
		if root, err := RootIn(base, Production); err == nil || root != "" {
			t.Errorf("RootIn(%q) = %q, %v", base, root, err)
		}
	}
	if root, err := RootIn(dir, Variant(7)); !errors.Is(err, ErrInvalid) || root != "" {
		t.Errorf("unknown variant: %q, %v", root, err)
	}
}

func TestDisposableRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	temp := filepath.Join(t.TempDir(), "temp")
	outside := t.TempDir()
	real := filepath.Join(home, "Library", "Application Support", "Lunar", "profiles", "default")
	fixture := filepath.Join(temp, "fixture one")
	for _, dir := range []string{fixture, real} {
		must(t, os.MkdirAll(dir, 0o700))
	}
	t.Setenv("TMPDIR", temp)
	if inside(mustResolve(t, outside), "/tmp") {
		t.Skip("the test's own directories are in /tmp, which is always accepted")
	}

	if root, err := DisposableRoot(fixture + "/"); err != nil || root != fixture {
		t.Errorf("DisposableRoot = %q, %v, want %q", root, err, fixture)
	}
	escape := filepath.Join(temp, "escape")
	must(t, os.Symlink(real, escape))
	for _, dir := range []string{"", "fixture one", temp, outside, real, escape, filepath.Join(temp, "missing")} {
		if root, err := DisposableRoot(dir); err == nil || root != "" {
			t.Errorf("DisposableRoot(%q) = %q, %v", dir, root, err)
		}
	}
	// A temporary directory that holds the real profile does not expose it.
	t.Setenv("TMPDIR", home)
	if root, err := DisposableRoot(real); !errors.Is(err, ErrInvalid) || root != "" {
		t.Errorf("DisposableRoot(%q) = %q, %v", real, root, err)
	}
}

func mustResolve(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	must(t, err)
	return resolved
}
