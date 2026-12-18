package profiletransfer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/apogeedev/bdd"
	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/profile"
)

// refused checks that staging fails with want, leaves no staging beside the
// destination, and does not change the source.
func refused(t *testing.T, source string, want error) {
	t.Helper()
	parent := filepath.Dir(source)
	listing := entries(t, parent)
	verify := unchanged(t, source)
	s, err := StageExternal(t.Context(), source, filepath.Join(parent, "copy"))
	if err == nil {
		s.Discard()
		t.Fatalf("staging succeeded, want %v", want)
	}
	if !errors.Is(err, want) {
		t.Errorf("staging failed with %v, want %v", err, want)
	}
	if s != nil {
		t.Error("a failed staging returned a copy")
	}
	if got := entries(t, parent); !slices.Equal(got, listing) {
		t.Errorf("failure left %q, was %q", got, listing)
	}
	verify()
}

func TestWAL(t *testing.T) {
	source := fixture{desktop: true}.build(t)
	startOther(t, "wal", source)
	if _, err := os.Stat(filepath.Join(source, "board", "db.sqlite-wal")); err != nil {
		t.Fatal("the helper left no WAL:", err)
	}
	verify := unchanged(t, source)
	staged, dest := stage(t, source)
	must(t, staged.Publish())
	verify()
	if got := content(t, filepath.Join(dest, "board", "db.sqlite"))["projects"]; !strings.Contains(strings.Join(got, "\n"), "walled") {
		t.Errorf("a commit that was only in the WAL is lost: %q", got)
	}
	if entries(t, filepath.Join(dest, "board"))[0] != "db.sqlite" || len(entries(t, filepath.Join(dest, "board"))) != 1 {
		t.Errorf("board has %q", entries(t, filepath.Join(dest, "board")))
	}
}

func TestReadOnlySource(t *testing.T) {
	source := fixture{desktop: true}.build(t)
	startOther(t, "wal", source)
	lock(t, source, 0o500, 0o400)
	verify := unchanged(t, source)
	staged, dest := stage(t, source)
	must(t, staged.Publish())
	verify()
	if got := content(t, filepath.Join(dest, "board", "db.sqlite"))["projects"]; !strings.Contains(strings.Join(got, "\n"), "walled") {
		t.Errorf("the WAL of a read-only source was not read: %q", got)
	}
}

// lock sets the modes of every directory and file below root.
func lock(t *testing.T, root string, dir, file os.FileMode) {
	t.Helper()
	var dirs []string
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if d.IsDir() {
			dirs = append(dirs, p)
		} else {
			os.Chmod(p, file)
		}
		return nil
	})
	slices.Reverse(dirs)
	for _, d := range dirs {
		os.Chmod(d, dir)
	}
	if dir == 0o500 {
		t.Cleanup(func() { lock(t, root, 0o700, 0o600) })
	}
}

func TestSourceStaysQuietWithoutLockFile(t *testing.T) {
	source := fixture{}.build(t)
	verify := unchanged(t, source)
	staged, _ := stage(t, source)
	must(t, staged.Publish())
	verify()
	if _, err := os.Lstat(filepath.Join(source, profile.LockName)); err == nil {
		t.Error("a lock file was left in a legacy source")
	}
	must(t, CheckExternal(t.Context(), source))
	verify()
}

func TestExistingDestination(t *testing.T) {
	source := fixture{}.build(t)
	dest := filepath.Join(filepath.Dir(source), "copy")
	must(t, os.Mkdir(dest, 0o700))
	must(t, os.WriteFile(filepath.Join(dest, "mine"), []byte("keep"), 0o600))
	before := treeState(t, dest)
	if _, err := StageExternal(t.Context(), source, dest); !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("existing directory: %v", err)
	}
	// One that appears between staging and publication is not replaced either.
	staged, err := StageExternal(t.Context(), source, filepath.Join(filepath.Dir(source), "later"))
	must(t, err)
	later := filepath.Join(filepath.Dir(source), "later")
	must(t, os.MkdirAll(filepath.Join(later, "x"), 0o700))
	if err := staged.Publish(); !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("Publish over a directory: %v", err)
	}
	if got := entries(t, later); !slices.Equal(got, []string{"x"}) {
		t.Errorf("the existing destination now has %q", got)
	}
	must(t, staged.Discard())
	if got := entries(t, filepath.Dir(source)); !slices.Equal(got, []string{"copy", "later", "source"}) {
		t.Errorf("leftovers: %q", got)
	}
	// A dangling link is a destination too.
	link := filepath.Join(filepath.Dir(source), "link")
	must(t, os.Symlink(filepath.Join(t.TempDir(), "elsewhere"), link))
	if _, err := StageExternal(t.Context(), source, link); !errors.Is(err, ErrDestinationExists) {
		t.Errorf("link: %v", err)
	}
	if got := treeState(t, dest); !slices.Equal(got, before) {
		t.Error("the existing destination changed")
	}
}

func TestInterruptedCopy(t *testing.T) {
	source := fixture{desktop: true}.build(t)
	for _, at := range []string{"locked", "snapshot card store", "snapshot board", "snapshot run store", "scrubbed", "validated"} {
		t.Run(at, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			testHook = func(step string) {
				if step == at {
					cancel()
				}
			}
			defer func() { testHook = nil }()
			parent := filepath.Dir(source)
			listing := entries(t, parent)
			verify := unchanged(t, source)
			_, err := StageExternal(ctx, source, filepath.Join(parent, "copy"))
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v", err)
			}
			if got := entries(t, parent); !slices.Equal(got, listing) {
				t.Errorf("left %q", got)
			}
			verify()
		})
	}
	t.Run("before", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := StageExternal(ctx, source, filepath.Join(filepath.Dir(source), "copy")); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	})
}

func TestWriterContention(t *testing.T) {
	for _, mode := range []string{"desktop", "cli"} {
		t.Run("lock held by "+mode, func(t *testing.T) {
			source := fixture{}.build(t)
			first := startOther(t, mode, source)
			refused(t, source, ErrInUse)
			if mode == "desktop" {
				if err := CheckExternal(t.Context(), source); !errors.Is(err, ErrInUse) {
					t.Errorf("check: %v", err)
				}
			}
			first.stop()
			_, _ = stage(t, source)
		})
	}
	t.Run("legacy writer without a lock file", func(t *testing.T) {
		source := fixture{}.build(t)
		holder := startOther(t, "reader", source)
		refused(t, source, ErrInUse)
		holder.stop()
		if _, err := os.Lstat(filepath.Join(source, profile.LockName)); err == nil {
			t.Error("a lock file was created")
		}
		stage(t, source)
	})
	t.Run("supervision lock", func(t *testing.T) {
		source := fixture{}.build(t)
		must(t, os.WriteFile(filepath.Join(source, "runs", "lock"), nil, 0o600))
		f, err := os.Open(filepath.Join(source, "runs", "lock"))
		must(t, err)
		defer f.Close()
		must(t, syscall.Flock(int(f.Fd()), syscall.LOCK_EX))
		refused(t, source, ErrInUse)
	})
	t.Run("our own shared holder", func(t *testing.T) {
		source := fixture{}.build(t)
		lock, err := profile.AcquireCLI(source)
		must(t, err)
		defer lock.Close()
		refused(t, source, ErrInUse)
	})
}

func TestCorrupt(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		harm func(path string) error
	}{
		{"cards garbage", ".bdd/bdd.sqlite", func(p string) error { return os.WriteFile(p, []byte("not a database at all"), 0o600) }},
		{"board truncated", "board/db.sqlite", func(p string) error { return os.Truncate(p, 100) }},
		{"board empty", "board/db.sqlite", func(p string) error { return os.Truncate(p, 0) }},
		{"runs damaged pages", "runs/db.sqlite", func(p string) error {
			f, err := os.OpenFile(p, os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = f.WriteAt([]byte(strings.Repeat("\xff", 2048)), 4096)
			return err
		}},
		{"desktop garbage", "desktop/db.sqlite", func(p string) error { return os.WriteFile(p, make([]byte, 5000), 0o600) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := fixture{desktop: true}.build(t)
			must(t, tc.harm(filepath.Join(source, tc.path)))
			s, err := StageExternal(t.Context(), source, filepath.Join(filepath.Dir(source), "copy"))
			if err == nil {
				s.Discard()
				t.Fatal("a corrupt database was copied")
			}
			if !errors.Is(err, ErrCorrupt) && !errors.Is(err, ErrNotLunar) {
				t.Errorf("got %v", err)
			}
			if got := entries(t, filepath.Dir(source)); !slices.Equal(got, []string{"source"}) {
				t.Errorf("left %q", got)
			}
		})
	}
}

func TestUnsafePaths(t *testing.T) {
	t.Run("database is a link", func(t *testing.T) {
		source := fixture{}.build(t)
		real := filepath.Join(t.TempDir(), "board.sqlite")
		must(t, os.Rename(filepath.Join(source, "board", "db.sqlite"), real))
		must(t, os.Symlink(real, filepath.Join(source, "board", "db.sqlite")))
		refused(t, source, ErrUnsafePath)
	})
	t.Run("directory is a link", func(t *testing.T) {
		source := fixture{}.build(t)
		real := filepath.Join(t.TempDir(), "runs")
		must(t, os.Rename(filepath.Join(source, "runs"), real))
		must(t, os.Symlink(real, filepath.Join(source, "runs")))
		refused(t, source, ErrUnsafePath)
	})
	t.Run("hard link", func(t *testing.T) {
		source := fixture{}.build(t)
		must(t, os.Link(filepath.Join(source, "runs", "db.sqlite"), filepath.Join(t.TempDir(), "elsewhere")))
		refused(t, source, ErrUnsafePath)
	})
	t.Run("not a file", func(t *testing.T) {
		source := fixture{}.build(t)
		must(t, os.Remove(filepath.Join(source, "runs", "db.sqlite")))
		must(t, syscall.Mkfifo(filepath.Join(source, "runs", "db.sqlite"), 0o600))
		refused(t, source, ErrUnsafePath)
	})
	t.Run("directory in place of a file", func(t *testing.T) {
		source := fixture{}.build(t)
		must(t, os.Remove(filepath.Join(source, "board", "db.sqlite")))
		must(t, os.Mkdir(filepath.Join(source, "board", "db.sqlite"), 0o700))
		refused(t, source, ErrUnsafePath)
	})
	t.Run("WAL is a link", func(t *testing.T) {
		source := fixture{}.build(t)
		must(t, os.Symlink("/etc/hosts", filepath.Join(source, "board", "db.sqlite-wal")))
		refused(t, source, ErrUnsafePath)
	})
	t.Run("destination with a question mark", func(t *testing.T) {
		source := fixture{}.build(t)
		if _, err := StageExternal(t.Context(), source, filepath.Join(filepath.Dir(source), "what?")); !errors.Is(err, ErrInvalid) {
			t.Error(err)
		}
		if _, err := StageExternal(t.Context(), "relative", filepath.Join(filepath.Dir(source), "x")); !errors.Is(err, ErrInvalid) {
			t.Error(err)
		}
		if _, err := StageExternal(t.Context(), source, filepath.Join(filepath.Dir(source), "missing", "x")); err == nil {
			t.Error("a destination without a parent was accepted")
		}
	})
	t.Run("alias of the source root is fine", func(t *testing.T) {
		source := fixture{}.build(t)
		alias := filepath.Join(t.TempDir(), "alias")
		must(t, os.Symlink(source, alias))
		s, err := StageExternal(t.Context(), alias, filepath.Join(filepath.Dir(source), "copy"))
		must(t, err)
		must(t, s.Discard())
	})
}

func TestOverlap(t *testing.T) {
	source := fixture{}.build(t)
	for _, dest := range []string{
		filepath.Join(source, "inside"),
		filepath.Join(source, "board", "inside"),
		source,
	} {
		if _, err := StageExternal(t.Context(), source, dest); !errors.Is(err, ErrOverlap) && !errors.Is(err, ErrDestinationExists) {
			t.Errorf("%s: %v", dest, err)
		}
	}
	alias := filepath.Join(t.TempDir(), "alias")
	must(t, os.Symlink(source, alias))
	if _, err := StageExternal(t.Context(), source, filepath.Join(alias, "inside")); !errors.Is(err, ErrOverlap) {
		t.Errorf("through an alias: %v", err)
	}
	if got := entries(t, source); slices.Contains(got, "inside") {
		t.Error("something was made inside the source")
	}
	if got := entries(t, filepath.Dir(source)); !slices.Equal(got, []string{"source"}) {
		t.Errorf("left %q", got)
	}
}

func TestLiveRuns(t *testing.T) {
	for _, tc := range []struct {
		state        string
		disconnected bool
	}{
		{"ready", false}, {"starting", false}, {"reserved", false}, {"ready", true}, {"ended", true}, {"unknown-state", false},
	} {
		t.Run(tc.state, func(t *testing.T) {
			source := fixture{state: tc.state, disconnected: tc.disconnected}.build(t)
			refused(t, source, ErrLiveRuns)
		})
	}
}

func TestNotALunarRoot(t *testing.T) {
	t.Run("bdd workspace only", func(t *testing.T) {
		source := fixture{}.build(t)
		must(t, os.RemoveAll(filepath.Join(source, "board")))
		must(t, os.RemoveAll(filepath.Join(source, "runs")))
		refused(t, source, ErrNotLunar)
	})
	t.Run("empty", func(t *testing.T) {
		source := newRoot(t)
		must(t, os.Mkdir(source, 0o700))
		refused(t, source, ErrNotLunar)
	})
	t.Run("orcha workspace", func(t *testing.T) {
		source := fixture{}.build(t)
		must(t, os.Mkdir(filepath.Join(source, ".orcha"), 0o700))
		refused(t, source, ErrNotLunar)
	})
	t.Run("another workspace's cards", func(t *testing.T) {
		source := fixture{}.build(t)
		db, err := rawDB(filepath.Join(source, ".bdd", "bdd.sqlite"))
		must(t, err)
		_, err = db.Exec(`UPDATE workspace SET prefix = 'orcha'`)
		must(t, err)
		must(t, db.Close())
		refused(t, source, ErrNotLunar)
	})
	t.Run("project runes", func(t *testing.T) {
		source := fixture{}.build(t)
		db, err := bdd.Open(t.Context(), bdd.OpenOptions{Path: filepath.Join(source, ".bdd", "bdd.sqlite")})
		must(t, err)
		title, body := "Role", "Instructions"
		_, err = db.PutRune(t.Context(), bdd.PutRune{Key: "role/x", Kind: "role", Actor: "test",
			Mutation: bdd.RuneMutation{Title: &title, Body: &body}})
		must(t, err)
		must(t, db.Close())
		refused(t, source, ErrNotLunar)
	})
	t.Run("incomplete", func(t *testing.T) {
		source := fixture{}.build(t)
		must(t, os.Remove(filepath.Join(source, "runs", "db.sqlite")))
		refused(t, source, ErrIncomplete)
	})
	t.Run("missing board", func(t *testing.T) {
		source := fixture{}.build(t)
		must(t, os.Remove(filepath.Join(source, "board", "db.sqlite")))
		refused(t, source, ErrIncomplete)
	})
}

func TestUnsupportedData(t *testing.T) {
	for _, tc := range []struct {
		name, db, sql string
	}{
		{"newer card schema", ".bdd/bdd.sqlite", `PRAGMA user_version = 9999`},
		{"board of another version", "board/db.sqlite", `PRAGMA user_version = 3`},
		{"unknown board table", "board/db.sqlite", `CREATE TABLE from_the_future(a)`},
		{"unknown run column", "runs/db.sqlite", `ALTER TABLE runs ADD COLUMN from_the_future TEXT`},
		{"trigger", "runs/db.sqlite", `CREATE TRIGGER t AFTER UPDATE ON runs BEGIN DELETE FROM events; END`},
		{"unknown desktop table", "desktop/db.sqlite", `CREATE TABLE from_the_future(a)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := fixture{desktop: true}.build(t)
			db, err := rawDB(filepath.Join(source, filepath.FromSlash(tc.db)))
			must(t, err)
			_, err = db.Exec(tc.sql)
			must(t, err)
			must(t, db.Close())
			refused(t, source, ErrUnsupported)
		})
	}
}

func TestOlderRunStoreIsAccepted(t *testing.T) {
	source := fixture{}.build(t)
	db, err := rawDB(filepath.Join(source, "runs", "db.sqlite"))
	must(t, err)
	for _, c := range []string{"summary_retry_at", "summary_tries", "summary_status", "summary_stage", "summary_seq", "summary_model", "summary_text"} {
		_, err = db.Exec(`ALTER TABLE runs DROP COLUMN ` + c)
		must(t, err)
	}
	must(t, db.Close())
	staged, dest := stage(t, source)
	must(t, staged.Publish())
	got := content(t, filepath.Join(dest, "runs", "db.sqlite"))["runs"]
	if len(got) != 2 || !strings.Contains(got[0], "summary_text=") {
		t.Errorf("the copy was not brought up to date: %q", got)
	}
}

func TestManagedSource(t *testing.T) {
	ctx := t.Context()
	root := fixture{desktop: true}.build(t)
	lock, err := profile.AcquireDesktop(root)
	must(t, err)
	defer lock.Close()
	// The coordinator's own stores are open, with the work of the moment in
	// their WAL.
	store, err := board.Open(ctx, root)
	must(t, err)
	defer store.Close()
	_, err = store.CreateCard(ctx, "", "written just before", "")
	must(t, err)
	dest := filepath.Join(filepath.Dir(root), "copy")

	if _, err := StageManaged(ctx, Managed{Root: root}, dest); !errors.Is(err, ErrNotLocked) {
		t.Errorf("without a lock: %v", err)
	}
	released := fixture{}.build(t)
	other, err := profile.AcquireDesktop(released)
	must(t, err)
	must(t, other.Close())
	if _, err := StageManaged(ctx, Managed{Root: released, Lock: other}, dest); !errors.Is(err, ErrNotLocked) {
		t.Errorf("with a released lock: %v", err)
	}

	staged, err := StageManaged(ctx, Managed{Root: root, Lock: lock}, dest)
	must(t, err)
	must(t, staged.Publish())
	if staged.Summary().Cards != 4 {
		t.Errorf("summary %+v", staged.Summary())
	}
	copied, err := board.Open(ctx, dest)
	must(t, err)
	b, err := copied.Read(ctx)
	must(t, err)
	must(t, copied.Close())
	if b.CardCount != 3 { // the hidden project's card is not on the board
		t.Errorf("the copy has %d cards on its board", b.CardCount)
	}
	// The source goes on working, and is not tied to the copy.
	_, err = store.CreateCard(ctx, "", "after the copy", "")
	must(t, err)
	if got := content(t, filepath.Join(dest, ".bdd", "bdd.sqlite"))["cards"]; len(got) != 4 {
		t.Errorf("copy has %d cards", len(got))
	}
}

func TestManagedLiveRun(t *testing.T) {
	root := fixture{state: "ready"}.build(t)
	lock, err := profile.AcquireDesktop(root)
	must(t, err)
	defer lock.Close()
	dest := filepath.Join(filepath.Dir(root), "copy")
	if _, err := StageManaged(t.Context(), Managed{Root: root, Lock: lock}, dest); !errors.Is(err, ErrLiveRuns) {
		t.Fatal(err)
	}
	if got := entries(t, filepath.Dir(root)); !slices.Equal(got, []string{"source"}) {
		t.Errorf("left %q", got)
	}
	db, err := rawDB(filepath.Join(root, "runs", "db.sqlite"))
	must(t, err)
	defer db.Close()
	var state string
	must(t, db.QueryRow(`SELECT state FROM runs WHERE id = 'run-live'`).Scan(&state))
	if state != "ready" {
		t.Errorf("the run is now %q", state)
	}
}

func TestPublishAndDiscard(t *testing.T) {
	source := fixture{}.build(t)
	parent := filepath.Dir(source)
	s, err := StageExternal(t.Context(), source, filepath.Join(parent, "copy"))
	must(t, err)
	must(t, s.Discard())
	must(t, s.Discard())
	if err := s.Publish(); !errors.Is(err, ErrClosed) {
		t.Errorf("Publish after Discard: %v", err)
	}
	if got := entries(t, parent); !slices.Equal(got, []string{"source"}) {
		t.Errorf("left %q", got)
	}
	// A staging that was swapped is not trusted, nor removed.
	s, err = StageExternal(t.Context(), source, filepath.Join(parent, "copy"))
	must(t, err)
	victim := t.TempDir()
	must(t, os.WriteFile(filepath.Join(victim, "precious"), nil, 0o600))
	must(t, os.RemoveAll(s.stage))
	must(t, os.Symlink(victim, s.stage))
	if err := s.Publish(); err == nil {
		t.Error("published a swapped staging directory")
	}
	if err := s.Discard(); err == nil {
		t.Error("removed a staging directory that is not the one made")
	}
	if _, err := os.Stat(filepath.Join(victim, "precious")); err != nil {
		t.Error("the swapped target was touched")
	}
	os.Remove(s.stage)
}
