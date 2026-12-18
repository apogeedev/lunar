package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/apogeedev/lunar/internal/profile"
)

// A working folder that lives inside the board's folder, registered by that
// board or another, and however it is spelled, would move with the board: the
// deletion is refused and nothing changes.
func TestDeleteRefusesABoardWithAWorkspaceInside(t *testing.T) {
	for name, register := range map[string]func(t *testing.T, x *deleteFixture) (owner string, path string){
		"its own, below the root": func(t *testing.T, x *deleteFixture) (string, string) {
			return x.a.ID, filepath.Join(x.a.Root, "work", "project")
		},
		"its own, the root itself": func(t *testing.T, x *deleteFixture) (string, string) {
			return x.a.ID, x.a.Root
		},
		"another board's": func(t *testing.T, x *deleteFixture) (string, string) {
			return x.b.ID, filepath.Join(x.a.Root, "work", "project")
		},
		"through a link": func(t *testing.T, x *deleteFixture) (string, string) {
			link := filepath.Join(t.TempDir(), "alias")
			if err := os.Symlink(filepath.Join(x.a.Root, "work"), link); err != nil {
				t.Fatal(err)
			}
			return x.b.ID, filepath.Join(link, "project")
		},
	} {
		t.Run(name, func(t *testing.T) {
			x := threeBoards(t)
			work := filepath.Join(x.a.Root, "work", "project")
			if err := os.MkdirAll(work, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(work, "code"), []byte("mine"), 0o600); err != nil {
				t.Fatal(err)
			}
			owner, path := register(t, x)
			x.f.mu.Lock()
			x.f.folders[owner] = []string{path}
			x.f.mu.Unlock()
			_, err := x.remove(t, x.a)
			if !errors.Is(err, ErrNestedWorkspace) {
				t.Fatalf("got %v", err)
			}
			x.stays(t, x.a)
			if data, err := os.ReadFile(filepath.Join(work, "code")); err != nil || string(data) != "mine" {
				t.Errorf("the workspace was touched: %q %v", data, err)
			}
			if left, _ := x.cat.Detached(); len(left) != 0 {
				t.Errorf("detached %v", left)
			}
			if len(x.gone) != 0 {
				t.Errorf("host told %v", x.gone)
			}
			// Unregistered, the board goes.
			x.f.mu.Lock()
			x.f.folders[owner] = nil
			x.f.mu.Unlock()
			if res, err := x.remove(t, x.a); err != nil || !res.Deleted {
				t.Fatalf("after unregistering: %+v %v", res, err)
			}
		})
	}
}

// A folder elsewhere, or one that is gone, does not stand in the way; one that
// cannot be listed does.
func TestDeleteWithWorkspacesOutsideOrUnknown(t *testing.T) {
	x := threeBoards(t)
	elsewhere := t.TempDir()
	x.f.mu.Lock()
	x.f.folders[x.a.ID] = []string{elsewhere, filepath.Join(x.a.Root, "gone")}
	x.f.folders[x.b.ID] = []string{elsewhere}
	x.f.foldersErr[x.b.ID] = errors.New("store unavailable")
	x.f.mu.Unlock()
	if _, err := x.remove(t, x.a); !errors.Is(err, ErrBoardBusy) {
		t.Fatalf("unknown folders of a sibling: %v", err)
	}
	x.stays(t, x.a)
	x.f.mu.Lock()
	x.f.foldersErr[x.b.ID] = nil
	x.f.mu.Unlock()
	if res, err := x.remove(t, x.a); err != nil || !res.Deleted {
		t.Fatalf("got %+v %v", res, err)
	}
	if _, err := os.Stat(elsewhere); err != nil {
		t.Error("an external folder was touched:", err)
	}
}

// Cleanup is told about every working folder of the boards that run, and does
// not guess when one cannot say.
func TestRegisteredFoldersOfTheRunningBoards(t *testing.T) {
	x := threeBoards(t)
	x.f.mu.Lock()
	x.f.folders[x.def.ID] = []string{"/one"}
	x.f.folders[x.b.ID] = []string{"/two", "/three"}
	x.f.mu.Unlock()
	got, err := x.c.registeredFolders()
	if err != nil || len(got) != 3 {
		t.Fatalf("got %v, %v", got, err)
	}
	x.f.mu.Lock()
	x.f.foldersErr[x.a.ID] = errors.New("no")
	x.f.mu.Unlock()
	if _, err := x.c.registeredFolders(); err == nil {
		t.Error("a board that cannot say was skipped")
	}
}

// A data root of its own inside the board, held by a command line process
// throughout, is refused and keeps its files.
func TestDeleteRefusesABoardHoldingANestedDataRoot(t *testing.T) {
	x := threeBoards(t)
	nested := filepath.Join(x.a.Root, "nested-cli")
	held, err := profile.AcquireCLI(nested)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := os.WriteFile(filepath.Join(nested, "marker"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := x.remove(t, x.a); !errors.Is(err, ErrNestedWorkspace) {
		t.Fatalf("got %v", err)
	}
	x.stays(t, x.a)
	if _, err := os.Stat(filepath.Join(nested, "marker")); err != nil {
		t.Error("the nested root was touched:", err)
	}
}

// A working folder registered on a sibling after the checks, while the board
// stops, and so inside what moves, survives the cleanup.
func TestDeleteKeepsAFolderRegisteredWhileTheBoardStops(t *testing.T) {
	x := threeBoards(t)
	work := filepath.Join(x.a.Root, "workspace")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "marker"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	x.f.onStop[x.a.ID] = func() {
		x.f.mu.Lock()
		x.f.folders[x.b.ID] = []string{work}
		x.f.mu.Unlock()
	}
	res, err := x.remove(t, x.a)
	if err != nil {
		t.Fatalf("got %+v %v", res, err)
	}
	if res.Cleanup == "complete" {
		t.Errorf("the cleanup went through: %+v", res)
	}
	left, _ := x.cat.Detached()
	if len(left) != 1 {
		t.Fatalf("detached %v", left)
	}
	found := false
	filepath.WalkDir(filepath.Dir(x.a.Root), func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Name() == "marker" {
			found = true
		}
		return nil
	})
	if !found {
		t.Error("the registered folder's file was erased")
	}
}
