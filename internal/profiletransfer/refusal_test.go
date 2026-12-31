package profiletransfer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/bdd"
	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/profile"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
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
	verify := unchanged(t, source) // directory times included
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
	verify()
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
		// The same column names, without the constraints of the real table.
		{"folders without its keys", "board/db.sqlite", `ALTER TABLE folders RENAME TO old_folders;
			CREATE TABLE folders (id INTEGER, path TEXT);
			INSERT INTO folders SELECT id, path FROM old_folders; DROP TABLE old_folders`},
		{"settings that allow NULL", "board/db.sqlite", `ALTER TABLE settings RENAME TO old_settings;
			CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT);
			INSERT INTO settings SELECT key, value FROM old_settings; DROP TABLE old_settings`},
		{"remote directories without their uniqueness", "board/db.sqlite", `DROP TABLE remote_targets;
			CREATE TABLE remote_targets(id INTEGER PRIMARY KEY AUTOINCREMENT, uid TEXT NOT NULL, machine INTEGER NOT NULL
			REFERENCES remote_machines(id), path TEXT NOT NULL, original TEXT NOT NULL, label TEXT NOT NULL DEFAULT '',
			removed INTEGER NOT NULL DEFAULT 0)`},
		{"events without their key", "runs/db.sqlite", `ALTER TABLE events RENAME TO old_events;
			CREATE TABLE events AS SELECT * FROM old_events; DROP TABLE old_events`},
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
	_, err = db.Exec(`DROP INDEX runs_runtime_summary`)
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

// A board from before remote targets has neither their tables nor an
// installation. Its copy gains both, with folders as they were.
func TestOlderBoardIsAccepted(t *testing.T) {
	source := fixture{}.build(t)
	db, err := rawDB(filepath.Join(source, "board", "db.sqlite"))
	must(t, err)
	_, err = db.Exec(`DROP TABLE remote_targets; DROP TABLE remote_machines; DELETE FROM settings WHERE key = 'installation'`)
	must(t, err)
	must(t, db.Close())
	folders := content(t, filepath.Join(source, "board", "db.sqlite"))["folders"]
	staged, dest := stage(t, source)
	must(t, staged.Publish())
	got := content(t, filepath.Join(dest, "board", "db.sqlite"))
	if !slices.Equal(got["folders"], folders) || len(got["remote_machines"]) != 0 {
		t.Errorf("the copy has folders %q and machines %q", got["folders"], got["remote_machines"])
	}
	store, err := board.Open(t.Context(), dest)
	must(t, err)
	defer store.Close()
	if id, err := store.Installation(t.Context()); err != nil || !strings.HasPrefix(string(id), "i") || len(id) != 33 {
		t.Errorf("installation %q, %v", id, err)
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

// interfere runs fn once, as another process would, when staging reaches step.
func interfere(t *testing.T, step string, fn func()) {
	t.Helper()
	done := false
	testHook = func(name string) {
		if name == step && !done {
			done = true
			fn()
		}
	}
	t.Cleanup(func() { testHook = nil })
}

func TestSourceChangedDuringCopy(t *testing.T) {
	for _, after := range []string{"snapshot card store", "snapshot board", "snapshot run store"} {
		t.Run(after, func(t *testing.T) {
			source := fixture{}.build(t)
			// A legacy folder has no lock to hold, so the writer is not refused.
			interfere(t, after, func() {
				db, err := rawDB(filepath.Join(source, "board", "db.sqlite"))
				must(t, err)
				_, err = db.Exec(`UPDATE settings SET value = 'auto' WHERE key = 'permission_mode'`)
				must(t, err)
				must(t, db.Close())
			})
			rejectedAsChanged(t, source)
		})
	}
	t.Run("a sidecar appears", func(t *testing.T) {
		source := fixture{}.build(t)
		interfere(t, "snapshot card store", func() {
			must(t, os.WriteFile(filepath.Join(source, "runs", "db.sqlite-journal"), nil, 0o600))
		})
		rejectedAsChanged(t, source)
	})
}

// rejectedAsChanged checks that staging fails with ErrChanged, and leaves
// nothing beside the source. The interference is itself a change of the source.
func rejectedAsChanged(t *testing.T, source string) {
	t.Helper()
	parent := filepath.Dir(source)
	listing := entries(t, parent)
	s, err := StageExternal(t.Context(), source, filepath.Join(parent, "copy"))
	if err == nil {
		s.Discard()
		t.Fatal("staging succeeded with a mix of two states of the source")
	}
	if !errors.Is(err, ErrChanged) {
		t.Errorf("staging failed with %v, want %v", err, ErrChanged)
	}
	if got := entries(t, parent); !slices.Equal(got, listing) {
		t.Errorf("failure left %q, was %q", got, listing)
	}
}

func TestManagedLockMustBeThatOfTheRoot(t *testing.T) {
	root := fixture{}.build(t)
	elsewhere := fixture{}.build(t)
	held := startOther(t, "desktop", root)
	_ = held
	mine, err := profile.AcquireDesktop(elsewhere)
	must(t, err)
	defer mine.Close()
	dest := filepath.Join(filepath.Dir(root), "copy")
	// Somebody else holds the root; the lock offered is of another one.
	if _, err := StageManaged(t.Context(), Managed{Root: root, Lock: mine}, dest); !errors.Is(err, ErrNotLocked) {
		t.Errorf("a lock of another root: %v", err)
	}
	// A shared lock of the right root is not exclusive.
	shared := fixture{}.build(t)
	cli, err := profile.AcquireCLI(shared)
	must(t, err)
	defer cli.Close()
	if _, err := StageManaged(t.Context(), Managed{Root: shared, Lock: cli}, dest); !errors.Is(err, ErrNotLocked) {
		t.Errorf("a shared lock: %v", err)
	}
	if got := entries(t, filepath.Dir(root)); !slices.Equal(got, []string{"source"}) {
		t.Errorf("left %q", got)
	}
}

func TestManagedStagingLeavesTheSourceAlone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, root string) func()
	}{
		{"stores closed", func(t *testing.T, root string) func() { return func() {} }},
		{"WAL committed, shared memory gone", func(t *testing.T, root string) func() {
			startOther(t, "wal", root)
			startOther(t, "cardwal", root)
			for _, db := range []string{"board/db.sqlite-shm", ".bdd/bdd.sqlite-shm"} {
				os.Remove(filepath.Join(root, filepath.FromSlash(db)))
			}
			for _, db := range []string{"board/db.sqlite-wal", ".bdd/bdd.sqlite-wal"} {
				if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(db))); err != nil {
					t.Fatal("no WAL to test with:", err)
				}
			}
			return func() {}
		}},
		{"stores idle and open", func(t *testing.T, root string) func() {
			store, err := board.Open(t.Context(), root)
			must(t, err)
			_, err = store.CreateCard(t.Context(), "", "in the WAL", "")
			must(t, err)
			return func() { store.Close() }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := fixture{desktop: true}.build(t)
			closeStores := tc.setup(t, root)
			defer closeStores()
			lock, err := profile.AcquireDesktop(root)
			must(t, err)
			defer lock.Close()
			verify := unchangedButShm(t, root)
			staged, err := StageManaged(t.Context(), Managed{Root: root, Lock: lock}, filepath.Join(filepath.Dir(root), "copy"))
			must(t, err)
			defer staged.Discard()
			verify() // every file, name, byte and time
			if tc.name != "stores closed" {
				dest := staged.Dest()
				must(t, staged.Publish())
				if got := content(t, filepath.Join(dest, "board", "db.sqlite")); tc.name != "stores idle and open" &&
					!strings.Contains(strings.Join(got["projects"], "\n"), "walled") {
					t.Errorf("the committed WAL did not reach the copy: %q", got["projects"])
				}
			}
		})
	}
}

func TestFoldersOfTheSourceAreNotLaunchedFromTheCopy(t *testing.T) {
	ctx := t.Context()
	source := fixture{}.build(t)
	sub := filepath.Join(source, "worktree")
	must(t, os.Mkdir(sub, 0o700))
	store, err := board.Open(ctx, source)
	must(t, err)
	atRoot, err := store.AddFolder(ctx, source)
	must(t, err)
	atSub, err := store.AddFolder(ctx, sub)
	must(t, err)
	before, err := store.PrepareLaunch(ctx, atRoot.ID)
	must(t, err)
	must(t, store.Close())

	staged, dest := stage(t, source)
	must(t, staged.Publish())
	copied, err := board.Open(ctx, dest)
	must(t, err)
	defer copied.Close()
	got, err := copied.Settings(ctx)
	must(t, err)
	ids := map[int64]bool{}
	for _, f := range got.Folders {
		ids[f.ID] = true
	}
	if !ids[atRoot.ID] || !ids[atSub.ID] {
		t.Errorf("folder IDs were not kept: %+v", got.Folders)
	}
	canonicalDest, err := filepath.EvalSymlinks(dest)
	must(t, err)
	launch, err := copied.PrepareLaunch(ctx, atRoot.ID)
	must(t, err)
	if launch.Dir == before.Dir || strings.HasPrefix(launch.Dir, before.Dir+string(filepath.Separator)) || launch.Dir != canonicalDest {
		t.Errorf("a saved choice launches in %q, want the copy %q, not %q", launch.Dir, canonicalDest, before.Dir)
	}
	// What the copy does not hold is unavailable, not the source's directory.
	if l, err := copied.PrepareLaunch(ctx, atSub.ID); !errors.Is(err, board.ErrFolderUnavailable) {
		t.Errorf("a folder inside the source launches in %q (%v)", l.Dir, err)
	}
	// The history still says where runs were.
	runs := content(t, filepath.Join(dest, "runs", "db.sqlite"))["runs"]
	if !strings.Contains(strings.Join(runs, "\n"), "cwd="+source) {
		t.Errorf("the working directories of runs were rewritten: %q", runs)
	}
}

// unchangedButShm is unchanged, except that the bytes of a shared-memory file
// may differ: it is the index that every reader of an open WAL database shares
// and marks as it reads, the coordinator's own connections included.
func unchangedButShm(t *testing.T, root string) func() {
	t.Helper()
	strip := func(lines []string) []string {
		out := make([]string, len(lines))
		for i, l := range lines {
			if f := strings.Fields(l); strings.HasSuffix(f[0], "-shm") {
				l = strings.Join(f[:3], " ")
			}
			out[i] = l
		}
		return out
	}
	before := strip(treeState(t, root))
	return func() {
		t.Helper()
		if after := strip(treeState(t, root)); !slices.Equal(before, after) {
			t.Errorf("the source changed:\nbefore %q\nafter  %q", before, after)
		}
	}
}

// A run store from before remote runs has no remote_runs table; its copy gains
// one, with every run in it local.
func TestRunStoreWithoutRemoteRunsIsAccepted(t *testing.T) {
	source := fixture{}.build(t)
	db, err := rawDB(filepath.Join(source, "runs", "db.sqlite"))
	must(t, err)
	_, err = db.Exec(`DROP TABLE remote_runs`)
	must(t, err)
	must(t, db.Close())
	staged, dest := stage(t, source)
	must(t, staged.Publish())
	got := content(t, filepath.Join(dest, "runs", "db.sqlite"))
	if len(got["runs"]) != 2 || len(got["remote_runs"]) != 0 {
		t.Errorf("copy holds %d runs, %d remote", len(got["runs"]), len(got["remote_runs"]))
	}
	if _, ok := got["remote_runs"]; !ok {
		t.Error("the copy was not brought up to date")
	}
}

// A remote run that holds its card, connected or not, stops an export as a
// local one does; once it has ended, orphaned included, its history goes along.
func TestRemoteRuns(t *testing.T) {
	where := runs.RemoteTarget{Installation: "i-original", Machine: "m1", Target: "t1", Label: "lab", Cwd: "/srv/work", Identity: "original-identity", Trust: "original-trust"}
	reserve := func(t *testing.T) (string, *runs.Manager, runs.Run) {
		source := fixture{}.build(t)
		m, err := runs.Open(t.Context(), source, runs.Options{})
		must(t, err)
		t.Cleanup(func() { m.Close() })
		run, err := m.ReserveRemote(t.Context(), runs.Spec{CardID: "remote-card", Runtime: "claude"}, where, "", nil)
		must(t, err)
		return source, m, run
	}
	t.Run("reserved", func(t *testing.T) {
		source, m, _ := reserve(t)
		must(t, m.Close())
		refused(t, source, ErrLiveRuns)
	})
	t.Run("disconnected", func(t *testing.T) {
		source, m, run := reserve(t)
		_, err := m.RemoteDisconnected(t.Context(), run.ID)
		must(t, err)
		must(t, m.Close())
		refused(t, source, ErrLiveRuns)
	})
	t.Run("unconfirmed stop", func(t *testing.T) {
		source, m, run := reserve(t)
		ctx := t.Context()
		_, err := m.ObserveRemote(ctx, run.ID, "original-relay", remote.RunStatus{
			Run: run.Remote.Ref(run.ID), Operation: run.Remote.Operation, State: remote.RunReady,
		})
		must(t, err)
		_, _, err = m.RequestRemoteStop(ctx, run.ID, time.Now(), 0)
		must(t, err)
		_, err = m.RecordRemoteStop(ctx, run.ID, false, true, time.Time{})
		must(t, err)
		_, err = m.RemoteDisconnected(ctx, run.ID)
		must(t, err)
		must(t, m.Close())
		refused(t, source, ErrLiveRuns)

		// A non-orphan end with an unsettled stop is also an unsafe snapshot.
		db, err := rawDB(filepath.Join(source, "runs", "db.sqlite"))
		must(t, err)
		_, err = db.Exec(`UPDATE runs SET state = 'ended', disconnected = 0 WHERE id = ?`, run.ID)
		must(t, err)
		must(t, db.Close())
		refused(t, source, ErrLiveRuns)
	})
	t.Run("orphaned", func(t *testing.T) {
		source, m, run := reserve(t)
		ctx := t.Context()
		_, err := m.ObserveRemote(ctx, run.ID, "original-relay", remote.RunStatus{
			Run: run.Remote.Ref(run.ID), Operation: run.Remote.Operation, State: remote.RunReady, RuntimeSession: "original-session",
		})
		must(t, err)
		from := runs.Source{Relay: remote.Identity{Installation: where.Installation, Machine: where.Machine}, Identity: where.Identity}
		batch := remote.Batch{Run: run.Remote.Ref(run.ID), Cursor: "original-cursor", Events: []remote.Event{
			{Seq: 1, SourceKey: "original-event-key", Kind: "message", Payload: json.RawMessage(`{"role":"assistant","text":"offline transcript"}`)},
		}}
		_, err = m.IngestRemote(ctx, from, batch)
		must(t, err)
		_, _, err = m.RequestRemoteStop(ctx, run.ID, time.Now(), 0)
		must(t, err)
		_, err = m.RecordRemoteStop(ctx, run.ID, false, true, time.Time{})
		must(t, err)
		orphan, err := m.ResolveRemoteStop(ctx, run.ID, true, time.Now())
		must(t, err)
		must(t, m.Close())
		db, err := rawDB(filepath.Join(source, "runs", "db.sqlite"))
		must(t, err)
		_, err = db.Exec(`UPDATE runs SET disconnected = 1 WHERE id = ?1;
			INSERT INTO remote_inputs (operation, run_id, input_id) VALUES ('original-input-op', ?1, 'queued');
			INSERT INTO remote_notes (run_id, operation, digest, state) VALUES (?1, 'original-note-op', 'digest', 'begun')`, run.ID)
		must(t, err)
		must(t, db.Close())
		st, err := board.Open(ctx, source)
		must(t, err)
		target, err := st.AddRemoteTarget(ctx, "stale-lab-alias", where.Cwd)
		must(t, err)
		must(t, st.Close())
		must(t, os.WriteFile(filepath.Join(source, "private-ssh-state"), []byte("original-credential"), 0o600))
		verify := unchanged(t, source)
		parent := filepath.Dir(source)
		listing := entries(t, parent)
		failedCtx, cancel := context.WithCancel(ctx)
		testHook = func(step string) {
			if step == "scrubbed" {
				cancel()
			}
		}
		defer func() { testHook = nil }()
		_, err = StageExternal(failedCtx, source, filepath.Join(parent, "cancelled-copy"))
		cancel()
		testHook = nil
		if !errors.Is(err, context.Canceled) || !slices.Equal(entries(t, parent), listing) {
			t.Fatalf("cancelled staging left a copy or did not cancel: %v", err)
		}
		verify()

		staged, dest := stage(t, source)
		if sum := staged.Summary(); sum.Runs != 3 || sum.RemoteTargets != 2 {
			t.Errorf("summary is %+v", sum)
		}
		must(t, staged.Publish())
		verify()

		st, err = board.Open(ctx, dest)
		must(t, err)
		gotTarget, machine, err := st.RemoteTarget(ctx, target.ID)
		must(t, err)
		if gotTarget != target || machine.Destination != "stale-lab-alias" {
			t.Errorf("saved SSH metadata: %+v %+v", gotTarget, machine)
		}
		must(t, st.Close())
		if _, err := os.Stat(filepath.Join(dest, "private-ssh-state")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("staged private SSH state: %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(dest, "runs", "db.sqlite"))
		must(t, err)
		for _, secret := range []string{run.Remote.Operation, where.Installation, where.Identity, where.Trust,
			"original-relay", "original-session", "original-cursor", "original-event-key", "original-input-op", "original-note-op"} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Errorf("staged database retains %q", secret)
			}
		}
		copied, err := runs.Open(ctx, dest, runs.Options{})
		must(t, err)
		defer copied.Close()
		got, err := copied.Run(ctx, run.ID)
		must(t, err)
		display := runs.RemoteTarget{Machine: where.Machine, Target: where.Target, Label: where.Label, Cwd: where.Cwd}
		if got.Remote == nil || got.Remote.RemoteTarget != display || got.EndReason != runs.Orphaned || got.Disconnected ||
			got.Remote.Stop != nil || got.Remote.SyncedSeq != 0 || got.Remote.Generation != 0 {
			t.Fatalf("copied run: %+v remote: %+v", got, got.Remote)
		}
		work, err := copied.RemoteWork(ctx)
		must(t, err)
		if len(work) != 0 {
			t.Errorf("copy owns remote work: %+v", work)
		}
		_, err = copied.IngestRemote(ctx, from, batch)
		if !errors.Is(err, remote.ErrWrongProfile) {
			t.Errorf("copy accepted events from the original relay: %v", err)
		}

		m, err = runs.Open(ctx, source, runs.Options{})
		must(t, err)
		defer m.Close()
		work, err = m.RemoteWork(ctx)
		must(t, err)
		if len(work) != 1 || work[0].Remote.Stop == nil || work[0].Remote.Operation != run.Remote.Operation || *work[0].Remote.Stop != *orphan.Remote.Stop {
			t.Fatalf("source lost retry state: %+v", work)
		}
		if _, ok, err := m.ScheduleRemoteStop(ctx, run.ID, time.UnixMilli(orphan.Remote.Stop.NextAt), time.Time{}); err != nil || !ok {
			t.Errorf("source retry did not schedule: %t %v", ok, err)
		}
	})
}
