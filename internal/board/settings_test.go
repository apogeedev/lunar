package board

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// snapshot describes every entry under root, contents and times included.
func snapshot(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(&b, "%s %v %d %v", path, info.Mode(), info.Size(), info.ModTime())
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			fmt.Fprintf(&b, " %q", data)
		}
		b.WriteByte('\n')
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestFoldersAndPermissionMode(t *testing.T) {
	ctx := context.Background()
	data := t.TempDir()
	// The temporary directory is itself behind a symlink on macOS.
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "my project ")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, dir)

	s, err := Open(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { s.Close() }()
	got, err := s.Settings(ctx)
	if err != nil || got.PermissionMode != ModeAuto || got.Folders == nil || len(got.Folders) != 0 {
		t.Fatalf("defaults: %+v, %v", got, err)
	}

	folder, err := s.AddFolder(ctx, alias+"/")
	if err != nil || folder.Path != dir || folder.Name != "my project " || !folder.Available {
		t.Fatalf("add through a symlink: %+v, %v", folder, err)
	}
	if again, err := s.AddFolder(ctx, dir); err != nil || again != folder {
		t.Fatalf("add again: %+v, %v", again, err)
	}
	for _, bad := range []string{filepath.Join(base, "absent"), filepath.Join(dir, "file"), "relative", ""} {
		if _, err := s.AddFolder(ctx, bad); !errors.Is(err, ErrFolderUnavailable) {
			t.Errorf("add %q: %v", bad, err)
		}
	}
	if err := s.SetPermissionMode(ctx, "sometimes"); !errors.Is(err, ErrInvalid) {
		t.Errorf("unknown mode: %v", err)
	}

	launch, err := s.PrepareLaunch(ctx, folder.ID)
	if err != nil || launch != (Launch{Dir: dir, PermissionMode: ModeAuto}) {
		t.Fatalf("launch: %+v, %v", launch, err)
	}
	if err := s.SetPermissionMode(ctx, ModeYOLO); err != nil {
		t.Fatal(err)
	}
	if launch.PermissionMode != ModeAuto {
		t.Error("a change reached an earlier launch")
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(ctx, data); err != nil {
		t.Fatal(err)
	}
	got, err = s.Settings(ctx)
	if err != nil || got.PermissionMode != ModeYOLO || len(got.Folders) != 1 || got.Folders[0] != folder {
		t.Fatalf("after reopen: %+v, %v", got, err)
	}

	if err := s.RemoveFolder(ctx, folder.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveFolder(ctx, folder.ID); err != nil {
		t.Fatal("repeated remove:", err)
	}
	if _, err := s.PrepareLaunch(ctx, folder.ID); !errors.Is(err, ErrFolderNotFound) {
		t.Errorf("launch in a removed folder: %v", err)
	}
	if after := snapshot(t, dir); after != before {
		t.Errorf("directory changed:\n%s\nwas:\n%s", after, before)
	}
	// An ID is never reused, so a stale request cannot reach another folder.
	next, err := s.AddFolder(ctx, dir)
	if err != nil || next.ID == folder.ID {
		t.Fatalf("re-add: %+v, %v", next, err)
	}
}

func TestLaunchRevalidatesFolder(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir, elsewhere := filepath.Join(base, "dir"), filepath.Join(base, "elsewhere")
	for _, d := range []string{dir, elsewhere} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	folder, err := s.AddFolder(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	unavailable := func(when string) {
		t.Helper()
		if _, err := s.PrepareLaunch(ctx, folder.ID); !errors.Is(err, ErrFolderUnavailable) {
			t.Errorf("%s: launch gave %v", when, err)
		}
		got, err := s.Settings(ctx)
		if err != nil || got.Folders[0].Available {
			t.Errorf("%s: listed as %+v, %v", when, got.Folders, err)
		}
	}

	// Root ignores permission bits.
	if os.Geteuid() != 0 {
		for _, mode := range []os.FileMode{0, 0o600, 0o300} {
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			unavailable("mode " + mode.String())
			if _, err := s.AddFolder(ctx, dir+"/."); !errors.Is(err, ErrFolderUnavailable) {
				t.Errorf("add with mode %v: %v", mode, err)
			}
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	unavailable("removed")
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Error("a removed directory was recreated")
	}
	if err := os.Symlink(elsewhere, dir); err != nil {
		t.Fatal(err)
	}
	unavailable("replaced by a link")
	// The directory now behind that link is its own registration.
	other, err := s.AddFolder(ctx, elsewhere)
	if err != nil || other.ID == folder.ID || other.Path != elsewhere {
		t.Errorf("add the link target: %+v, %v", other, err)
	}
}

func TestDataFolder(t *testing.T) {
	ctx := context.Background()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, link := filepath.Join(base, "root"), filepath.Join(base, "link")
	if err := errors.Join(os.Mkdir(root, 0o755), os.Symlink(root, link)); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, link)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetPermissionMode(ctx, ModeYOLO); err != nil {
		t.Fatal(err)
	}
	if got, err := s.PrepareLaunch(ctx, DataFolder); err != nil || got != (Launch{Dir: root, PermissionMode: ModeYOLO}) {
		t.Errorf("launch in the data folder: %+v, %v", got, err)
	}
	if _, err := s.PrepareLaunch(ctx, 0); !errors.Is(err, ErrFolderNotFound) {
		t.Errorf("launch without a folder: %v", err)
	}
	if got, err := s.Settings(ctx); err != nil || len(got.Folders) != 0 {
		t.Errorf("settings list %+v, %v", got.Folders, err)
	}
}

func TestSummarizationReadingDamagedChoices(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for value, want := range map[string]Summarization{
		"broken": {"disabled", "disabled", "disabled", ""},
		`{"codex":true,"claude":"claude","opencode":"elsewhere"}`:     {"disabled", "claude", "disabled", ""},
		`{"codex":"opencode","claude":"codex","openCodeModel":"bad"}`: {"disabled", "codex", "disabled", ""},
	} {
		if _, err := store.catalog.Exec(`INSERT OR REPLACE INTO settings(key,value) VALUES('summarization',?)`, value); err != nil {
			t.Fatal(err)
		}
		if got, err := store.Summarization(ctx); err != nil || got != want {
			t.Errorf("%s: %+v, %v", value, got, err)
		}
	}
}
