package profile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func fixture(t *testing.T) Layout {
	t.Helper()
	l, err := LayoutIn(t.TempDir(), Production)
	must(t, err)
	return l
}

func open(t *testing.T, l Layout) *Catalog {
	t.Helper()
	c, err := Open(l)
	must(t, err)
	return c
}

func names(t *testing.T, c *Catalog) []string {
	t.Helper()
	list, err := c.List()
	must(t, err)
	var out []string
	for _, b := range list {
		out = append(out, b.Name)
	}
	return out
}

func write(t *testing.T, path, data string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0o700))
	must(t, os.WriteFile(path, []byte(data), 0o600))
}

func TestEmptyInstallCreatesDefaultOnce(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	list, err := c.List()
	must(t, err)
	if len(list) != 1 || list[0].Name != "Default" || list[0].Root != l.Legacy || list[0].Status != StatusReady {
		t.Fatalf("list = %+v", list)
	}
	if !idPattern.MatchString(list[0].ID) {
		t.Fatalf("id %q", list[0].ID)
	}
	fi, err := os.Stat(l.Legacy)
	must(t, err)
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("mode %v", fi.Mode())
	}
	id := list[0].ID
	again := open(t, l)
	if list, _ := again.List(); len(list) != 1 || list[0].ID != id {
		t.Fatalf("after reopen = %+v", list)
	}
	info, err := os.Stat(filepath.Join(l.Dir, catalogFile))
	must(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("catalog mode %v", info.Mode())
	}
}

func TestExistingDefaultIsAdoptedUntouched(t *testing.T) {
	l := fixture(t)
	write(t, filepath.Join(l.Legacy, "board.db"), "database")
	write(t, filepath.Join(l.Legacy, "runs", "marker"), "marker")
	must(t, os.Chmod(l.Legacy, 0o755))
	before, err := os.Stat(l.Legacy)
	must(t, err)
	c := open(t, l)
	list, _ := c.List()
	if len(list) != 1 || list[0].Name != "Default" || list[0].Root != l.Legacy {
		t.Fatalf("list = %+v", list)
	}
	after, err := os.Stat(l.Legacy)
	must(t, err)
	if !os.SameFile(before, after) || after.Mode() != before.Mode() {
		t.Fatal("root changed")
	}
	for p, want := range map[string]string{"board.db": "database", "runs/marker": "marker"} {
		got, err := os.ReadFile(filepath.Join(l.Legacy, p))
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v", p, got, err)
		}
	}
	if got := entries(t, l.Legacy); len(got) != 2 {
		t.Fatalf("root entries %v", got)
	}
}

func TestUnknownDirectoriesAreNeverAdopted(t *testing.T) {
	l := fixture(t)
	must(t, os.MkdirAll(filepath.Join(l.Profiles, strings.Repeat("a", 32)), 0o700))
	must(t, os.MkdirAll(filepath.Join(l.Profiles, "other"), 0o700))
	c := open(t, l)
	if got := names(t, c); len(got) != 1 {
		t.Fatalf("names %v", got)
	}
}

func TestLegacySymlinkIsRefused(t *testing.T) {
	l := fixture(t)
	outside := t.TempDir()
	must(t, os.MkdirAll(l.Profiles, 0o700))
	must(t, os.Symlink(outside, l.Legacy))
	if _, err := Open(l); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(l.Dir, catalogFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("catalog written: %v", err)
	}
}

func TestProfilesSymlinkIsRefused(t *testing.T) {
	l := fixture(t)
	must(t, os.MkdirAll(l.Dir, 0o700))
	must(t, os.Symlink(t.TempDir(), l.Profiles))
	if _, err := Open(l); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("err = %v", err)
	}
}

func TestInvalidLayoutIsRefused(t *testing.T) {
	l := fixture(t)
	l.Legacy = filepath.Join(l.Profiles, "main")
	if _, err := Open(l); !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v", err)
	}
	if _, err := Open(Layout{}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v", err)
	}
}

func TestDevAndFixtureStorageAreIndependent(t *testing.T) {
	base := t.TempDir()
	pl, err := LayoutIn(base, Production)
	must(t, err)
	dl, err := LayoutIn(base, Development)
	must(t, err)
	other := fixture(t)
	if pl.Dir == dl.Dir || filepath.Base(dl.Dir) != "Lunar Dev" || filepath.Base(pl.Dir) != "Lunar" {
		t.Fatalf("%+v %+v", pl, dl)
	}
	p, d, o := open(t, pl), open(t, dl), open(t, other)
	_, err = p.Create("Work", nil)
	must(t, err)
	if len(names(t, p)) != 2 || len(names(t, d)) != 1 || len(names(t, o)) != 1 {
		t.Fatal("catalogs are shared")
	}
	pb, _ := p.Active()
	db, _ := d.Active()
	if pb.ID == db.ID {
		t.Fatal("same ID in two catalogs")
	}
}

func TestCreateMakesPrivateOpaqueSibling(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	var staged string
	b, err := c.Create("../../etc/passwd", func(dir string) error {
		staged = dir
		write(t, filepath.Join(dir, "board.db"), "x")
		return nil
	})
	must(t, err)
	if b.Root != filepath.Join(l.Profiles, b.ID) || !idPattern.MatchString(b.ID) {
		t.Fatalf("board %+v", b)
	}
	if filepath.Dir(staged) != l.Profiles || staged == b.Root {
		t.Fatalf("staged in %q", staged)
	}
	fi, err := os.Stat(b.Root)
	must(t, err)
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatal("staging directory remains")
	}
	if _, err := os.Stat(filepath.Join(b.Root, "board.db")); err != nil {
		t.Fatal(err)
	}
	got, err := c.Get(b.ID)
	must(t, err)
	if got != b {
		t.Fatalf("%+v != %+v", got, b)
	}
	if _, err := c.Get("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestNameValidation(t *testing.T) {
	nfd := "Cafe\u0301"
	good := map[string]string{
		"  Work  ":              "Work",
		"My  Board":             "My  Board",
		nfd:                     "Caf\u00e9",
		"日本語ボード":                "日本語ボード",
		"a":                     "a",
		strings.Repeat("é", 64): strings.Repeat("é", 64),
		"\u00a0x\u3000":         "x",
	}
	for in, want := range good {
		got, err := NormalizeName(in)
		if err != nil || got != want {
			t.Errorf("NormalizeName(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{"", "   ", strings.Repeat("a", 65), "a\x00b", "a\nb", "a\tb", "a\u2028b", "a\x7fb", "\xff", "a\u0085b"}
	for _, in := range bad {
		if _, err := NormalizeName(in); !errors.Is(err, ErrInvalidName) {
			t.Errorf("NormalizeName(%q) err = %v", in, err)
		}
	}
	// 64 code points of combining form still count as code points after NFC.
	if _, err := NormalizeName(strings.Repeat("e\u0301", 64)); err != nil {
		t.Errorf("64 NFC code points: %v", err)
	}
}

func TestDuplicateNames(t *testing.T) {
	c := open(t, fixture(t))
	for _, n := range []string{"default", " DEFAULT ", "Café"} {
		if n == "Café" {
			_, err := c.Create(n, nil)
			must(t, err)
			n = "Cafe\u0301"
		}
		if _, err := c.Create(n, nil); !errors.Is(err, ErrDuplicate) {
			t.Errorf("Create(%q) = %v", n, err)
		}
	}
	if _, err := c.Create("Straße", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Create("STRASSE", nil); !errors.Is(err, ErrDuplicate) {
		t.Errorf("full case folding: %v", err)
	}
	b, err := c.Create("Dotted  name", nil)
	must(t, err)
	if b.Name != "Dotted  name" {
		t.Fatal(b.Name)
	}
	if _, err := c.Create("dotted name", nil); err != nil {
		t.Fatalf("internal spaces are significant: %v", err)
	}
}

func TestCreationOrderAndSelectorPersist(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	var ids []string
	for _, n := range []string{"Zed", "Alpha", "Mid"} {
		b, err := c.Create(n, nil)
		must(t, err)
		ids = append(ids, b.ID)
	}
	if got := fmt.Sprint(names(t, c)); got != "[Default Zed Alpha Mid]" {
		t.Fatal(got)
	}
	if a, _ := c.Active(); a.Name != "Default" {
		t.Fatalf("fallback active %v", a)
	}
	must(t, c.SetActive(ids[1]))
	if err := c.SetActive("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	re := open(t, l)
	if a, _ := re.Active(); a.ID != ids[1] {
		t.Fatalf("active %v", a)
	}
	if got := fmt.Sprint(names(t, re)); got != "[Default Zed Alpha Mid]" {
		t.Fatal(got)
	}
	// Removing the selected board falls back to the oldest.
	must(t, re.Remove(ids[1]))
	if a, _ := re.Active(); a.Name != "Default" {
		t.Fatalf("active after removal %v", a)
	}
}

func TestConcurrentCreates(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	other := open(t, l) // a second handle, as a second process would have
	var wg sync.WaitGroup
	var mu sync.Mutex
	dups, ok := 0, 0
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h := c
			if i%2 == 1 {
				h = other
			}
			_, err := h.Create(fmt.Sprintf("Board %d", i%12), func(dir string) error {
				return os.WriteFile(filepath.Join(dir, "f"), nil, 0o600)
			})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrDuplicate):
				dups++
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if ok != 12 || dups != 12 {
		t.Fatalf("ok %d dups %d", ok, dups)
	}
	list, _ := c.List()
	seen := map[int]bool{}
	for _, b := range list {
		if seen[b.Seq] || b.Status != StatusReady {
			t.Fatalf("bad %+v", b)
		}
		seen[b.Seq] = true
	}
	if len(list) != 13 {
		t.Fatalf("%d boards", len(list))
	}
	if got := entries(t, l.Profiles); len(got) != 13 {
		t.Fatalf("profiles %v", got)
	}
}

func TestFailedInitializationLeavesNothing(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	boom := errors.New("boom")
	var dir string
	_, err := c.Create("Broken", func(d string) error {
		dir = d
		write(t, filepath.Join(d, "partial"), "x")
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("staging remains")
	}
	if got := entries(t, l.Profiles); len(got) != 1 {
		t.Fatalf("profiles %v", got)
	}
	if got := entries(t, l.Dir); strings.Contains(strings.Join(got, " "), ".reserve") {
		t.Fatalf("reservation lock remains %v", got)
	}
	// The name is free again.
	if _, err := c.Create("Broken", nil); err != nil {
		t.Fatal(err)
	}
}

func TestPanickingInitializationIsAborted(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	func() {
		defer func() { recover() }()
		c.Create("Panic", func(string) error { panic("x") })
	}()
	if got := names(t, c); len(got) != 1 {
		t.Fatalf("names %v", got)
	}
	if got := entries(t, l.Profiles); len(got) != 1 {
		t.Fatalf("profiles %v", got)
	}
}

func TestStagedImportPublishAndAbort(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	r, err := c.Reserve("Imported")
	must(t, err)
	if _, err := c.Reserve("imported"); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("name not reserved: %v", err)
	}
	if got := names(t, c); len(got) != 1 {
		t.Fatalf("unpublished board listed: %v", got)
	}
	write(t, filepath.Join(r.Dir(), "board.db"), "imported")
	b, err := r.Publish()
	must(t, err)
	if b.ID != r.ID() {
		t.Fatal("ID changed")
	}
	if _, err := r.Publish(); !errors.Is(err, ErrNotReserved) {
		t.Fatal(err)
	}
	must(t, r.Abort()) // no effect after publish
	if _, err := os.Stat(filepath.Join(b.Root, "board.db")); err != nil {
		t.Fatal(err)
	}
	r2, err := c.Reserve("Gone")
	must(t, err)
	must(t, r2.Abort())
	must(t, r2.Abort())
	if _, err := os.Stat(r2.Dir()); !os.IsNotExist(err) {
		t.Fatal("staging remains")
	}
	if _, err := c.Create("Gone", nil); err != nil {
		t.Fatal(err)
	}
}

// crash simulates a process that died holding a reservation: the files stay,
// the lock goes.
func crash(r *Reservation) { r.lock.Close() }

func TestInterruptedImportIsDiscardedOnRecovery(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	r, err := c.Reserve("Half")
	must(t, err)
	write(t, filepath.Join(r.Dir(), "partial"), "x")
	// While the owner lives, other operations leave it alone.
	if got := names(t, open(t, l)); len(got) != 1 {
		t.Fatal(got)
	}
	if _, err := os.Stat(r.Dir()); err != nil {
		t.Fatalf("live reservation discarded: %v", err)
	}
	crash(r)
	re := open(t, l)
	if got := names(t, re); len(got) != 1 {
		t.Fatalf("names %v", got)
	}
	if _, err := os.Stat(r.Dir()); !os.IsNotExist(err) {
		t.Fatal("staging remains")
	}
	if _, err := re.Create("Half", nil); err != nil {
		t.Fatalf("name not freed: %v", err)
	}
	if err := r.Abort(); err == nil {
		// Abort after a crash and recovery must not touch the new board.
		if got := names(t, re); len(got) != 2 {
			t.Fatalf("names %v", got)
		}
	}
}

func TestPublishRenamedButNotRecordedIsDiscarded(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	r, err := c.Reserve("Moved")
	must(t, err)
	write(t, filepath.Join(r.Dir(), "board.db"), "x")
	must(t, os.Rename(r.Dir(), filepath.Join(l.Profiles, r.ID())))
	crash(r)
	// Its owner never got a success, so a crash must not make it a board.
	list, err := open(t, l).List()
	must(t, err)
	if len(list) != 1 {
		t.Fatalf("list %+v", list)
	}
	if _, err := os.Lstat(filepath.Join(l.Profiles, r.ID())); !os.IsNotExist(err) {
		t.Fatalf("the moved copy remains: %v", err)
	}
}

func TestForeignDirectoryAtTheRootSurvivesRecovery(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	r, err := c.Reserve("Both")
	must(t, err)
	must(t, os.Mkdir(filepath.Join(l.Profiles, r.ID()), 0o700))
	write(t, filepath.Join(l.Profiles, r.ID(), "sentinel"), "mine")
	crash(r)
	if got := names(t, open(t, l)); len(got) != 1 {
		t.Fatal(got)
	}
	if _, err := os.Stat(filepath.Join(l.Profiles, r.ID(), "sentinel")); err != nil {
		t.Fatal("a directory the reservation never made was removed")
	}
	if _, err := os.Stat(r.Dir()); !os.IsNotExist(err) {
		t.Fatal("the staging directory remains")
	}
}

func TestPublishOntoExistingRootFails(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	r, err := c.Reserve("Clash")
	must(t, err)
	must(t, os.Mkdir(filepath.Join(l.Profiles, r.ID()), 0o700))
	if _, err := r.Publish(); !errors.Is(err, ErrCorrupt) {
		t.Fatal(err)
	}
}

func TestRemoveNeverRecreatesDefaultAndRetiresIDs(t *testing.T) {
	l := fixture(t)
	write(t, filepath.Join(l.Legacy, "board.db"), "precious")
	c := open(t, l)
	def, _ := c.Active()
	other, err := c.Create("Other", nil)
	must(t, err)
	must(t, c.SetActive(def.ID))
	must(t, c.Remove(def.ID))
	if _, err := c.Get(def.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := os.Lstat(l.Legacy); !os.IsNotExist(err) {
		t.Fatal("root still in place")
	}
	det, err := c.Detached()
	must(t, err)
	if len(det) != 1 || det[0] != def.ID {
		t.Fatalf("detached %v", det)
	}
	data, err := os.ReadFile(filepath.Join(l.Profiles, detachedPrefix+def.ID, "board.db"))
	if err != nil || string(data) != "precious" {
		t.Fatalf("data not preserved: %v", err)
	}
	if a, _ := c.Active(); a.ID != other.ID {
		t.Fatalf("active %v", a)
	}
	// Restart.
	re := open(t, l)
	if got := names(t, re); fmt.Sprint(got) != "[Other]" {
		t.Fatalf("names after restart %v", got)
	}
	if _, err := os.Lstat(l.Legacy); !os.IsNotExist(err) {
		t.Fatal("Default recreated")
	}
	// An identical name gets a new ID and a new root.
	again, err := re.Create("Default", nil)
	must(t, err)
	if again.ID == def.ID || again.Root == l.Legacy {
		t.Fatalf("reused %+v", again)
	}
	must(t, re.CleanupDetached(def.ID))
	if _, err := os.Lstat(filepath.Join(l.Profiles, detachedPrefix+def.ID)); !os.IsNotExist(err) {
		t.Fatal("not cleaned")
	}
	if det, _ := re.Detached(); len(det) != 0 {
		t.Fatal(det)
	}
	if err := re.CleanupDetached(def.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestRemoveKeepsLastBoard(t *testing.T) {
	c := open(t, fixture(t))
	def, _ := c.Active()
	if err := c.Remove(def.ID); !errors.Is(err, ErrLastBoard) {
		t.Fatal(err)
	}
	r, err := c.Reserve("Staged")
	must(t, err)
	defer r.Abort()
	if err := c.Remove(def.ID); !errors.Is(err, ErrLastBoard) {
		t.Fatalf("a staged board counted: %v", err)
	}
	if err := c.Remove(r.ID()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("staged board removed: %v", err)
	}
}

func TestInterruptedRemovalCompletes(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, err := c.Create("Doomed", nil)
	must(t, err)
	// Crash after the first save: marked removing, root still in place.
	err = c.tx(true, func(m *manifest) error {
		find(m, b.ID, stateReady).State = stateRemoving
		return nil
	})
	must(t, err)
	re := open(t, l)
	if got := names(t, re); fmt.Sprint(got) != "[Default]" {
		t.Fatal(got)
	}
	if det, _ := re.Detached(); len(det) != 1 {
		t.Fatalf("detached %v", det)
	}
	if _, err := os.Stat(filepath.Join(l.Profiles, detachedPrefix+b.ID)); err != nil {
		t.Fatal(err)
	}
	// Crash after the rename, before it was recorded.
	b2, err := re.Create("Doomed2", nil)
	must(t, err)
	must(t, re.tx(true, func(m *manifest) error {
		find(m, b2.ID, stateReady).State = stateRemoving
		return os.Rename(b2.Root, filepath.Join(l.Profiles, detachedPrefix+b2.ID))
	}))
	if det, _ := open(t, l).Detached(); len(det) != 2 {
		t.Fatalf("detached %v", det)
	}
}

func TestRemoveRefusesSymlinkRoot(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, err := c.Create("Linked", nil)
	must(t, err)
	target := t.TempDir()
	write(t, filepath.Join(target, "keep"), "x")
	must(t, os.RemoveAll(b.Root))
	must(t, os.Symlink(target, b.Root))
	if got, _ := c.Get(b.ID); got.Status != StatusUnsafe {
		t.Fatalf("status %v", got.Status)
	}
	if err := c.Remove(b.ID); !errors.Is(err, ErrUnsafe) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(target, "keep")); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Get(b.ID); err != nil || got.Name != "Linked" {
		t.Fatalf("board lost: %v", err)
	}
}

func TestMissingRootIsReportedNotRecreated(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, err := c.Create("Lost", nil)
	must(t, err)
	must(t, os.RemoveAll(b.Root))
	must(t, os.RemoveAll(l.Legacy))
	re := open(t, l)
	list, _ := re.List()
	if len(list) != 2 || list[0].Status != StatusMissing || list[1].Status != StatusMissing {
		t.Fatalf("list %+v", list)
	}
	for _, p := range []string{b.Root, l.Legacy} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("%s recreated", p)
		}
	}
	// A missing board can be forgotten.
	must(t, re.Remove(b.ID))
	if det, _ := re.Detached(); len(det) != 0 {
		t.Fatalf("detached %v", det)
	}
}

func TestCorruptCatalogFailsSafely(t *testing.T) {
	cases := map[string]string{
		"garbage":             "not json",
		"empty":               "",
		"version":             `{"version":2,"next_seq":1,"boards":[]}`,
		"unknown field":       `{"version":1,"next_seq":1,"boards":[],"x":1}`,
		"trailing":            `{"version":1,"next_seq":1,"boards":[]} {}`,
		"bad key":             `{"version":1,"next_seq":2,"boards":[{"id":"` + strings.Repeat("a", 32) + `","key":"../x","name":"A","seq":1,"state":"ready"}]}`,
		"foreign key":         `{"version":1,"next_seq":2,"boards":[{"id":"` + strings.Repeat("a", 32) + `","key":"` + strings.Repeat("b", 32) + `","name":"A","seq":1,"state":"ready"}]}`,
		"no board left":       `{"version":1,"next_seq":2,"boards":[]}`,
		"staging last active": `{"version":1,"next_seq":3,"last_active":"` + strings.Repeat("c", 32) + `","boards":[{"id":"` + strings.Repeat("a", 32) + `","key":"default","name":"Default","seq":1,"state":"ready"},{"id":"` + strings.Repeat("c", 32) + `","key":"` + strings.Repeat("c", 32) + `","name":"X","seq":2,"state":"staging"}]}`,
		"staging legacy key":  `{"version":1,"next_seq":3,"boards":[{"id":"` + strings.Repeat("a", 32) + `","key":"` + strings.Repeat("a", 32) + `","name":"Kept","seq":1,"state":"ready"},{"id":"` + strings.Repeat("c", 32) + `","key":"default","name":"Sneak","seq":2,"state":"staging"}]}`,
		"renamed legacy":      `{"version":1,"next_seq":2,"boards":[{"id":"` + strings.Repeat("a", 32) + `","key":"default","name":"Evil","seq":1,"state":"ready"}]}`,
		"bad name":            `{"version":1,"next_seq":2,"boards":[{"id":"` + strings.Repeat("a", 32) + `","key":"default","name":" A","seq":1,"state":"ready"}]}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			l := fixture(t)
			write(t, filepath.Join(l.Legacy, "board.db"), "data")
			write(t, filepath.Join(l.Dir, catalogFile), content)
			if _, err := Open(l); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("err = %v", err)
			}
			got, _ := os.ReadFile(filepath.Join(l.Dir, catalogFile))
			if string(got) != content {
				t.Fatal("damaged catalog overwritten")
			}
			if _, err := os.Stat(filepath.Join(l.Legacy, "board.db")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMissingCatalogAfterBootstrapDoesNotRecreateDefault(t *testing.T) {
	l := fixture(t)
	open(t, l)
	must(t, os.Remove(filepath.Join(l.Dir, catalogFile)))
	os.Remove(filepath.Join(l.Dir, prevFile))
	if _, err := Open(l); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(l.Dir, catalogFile)); !os.IsNotExist(err) {
		t.Fatal("catalog recreated")
	}
	if err := Recover(l); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("recover without backup: %v", err)
	}
}

func TestRecoverRestoresPreviousCatalog(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	_, err := c.Create("Kept", nil)
	must(t, err)
	_, err = c.Create("Later", nil)
	must(t, err)
	path := filepath.Join(l.Dir, catalogFile)
	write(t, path, "{broken")
	if _, err := Open(l); !errors.Is(err, ErrCorrupt) {
		t.Fatal(err)
	}
	must(t, Recover(l))
	if got, err := os.ReadFile(filepath.Join(l.Dir, corruptFile)); err != nil || string(got) != "{broken" {
		t.Fatalf("damaged file not kept: %q %v", got, err)
	}
	// The previous copy still had "Later" staged, with its directory renamed
	// to the final place, so recovery completes its publish.
	re := open(t, l)
	if got := fmt.Sprint(names(t, re)); got != "[Default Kept Later]" {
		t.Fatal(got)
	}
	must(t, Recover(l)) // a healthy catalog is left alone
	if got := fmt.Sprint(names(t, open(t, l))); got != "[Default Kept Later]" {
		t.Fatal(got)
	}
}

func TestManifestLeavesNoTemporaryFiles(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	for i := 0; i < 3; i++ {
		_, err := c.Create(fmt.Sprint("B", i), nil)
		must(t, err)
	}
	for _, n := range entries(t, l.Dir) {
		if strings.HasPrefix(n, ".tmp-") || (strings.HasPrefix(n, ".reserve-") && !strings.HasSuffix(n, ".done")) {
			t.Fatalf("leftover %s", n)
		}
	}
}

func TestReadOnlyOperationsDoNotRewrite(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	path := filepath.Join(l.Dir, catalogFile)
	before, _ := os.Stat(path)
	c.List()
	c.Active()
	after, _ := os.Stat(path)
	if !os.SameFile(before, after) {
		t.Fatal("catalog rewritten by a read")
	}
}

func TestFailedWriteKeepsTheOriginalManifest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, catalogFile)
	orig := []byte(strings.Repeat("o", 100))
	must(t, os.WriteFile(path, orig, 0o600))
	signal.Ignore(syscall.SIGXFSZ)
	defer signal.Reset(syscall.SIGXFSZ)
	var old syscall.Rlimit
	must(t, syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old))
	lim := old
	lim.Cur = 1024
	must(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &lim))
	err := writeAtomic(path, []byte(strings.Repeat("n", 8192)), true)
	must(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old))
	if err == nil {
		t.Fatal("short write reported as success")
	}
	if got, _ := os.ReadFile(path); string(got) != string(orig) {
		t.Fatalf("manifest replaced by %d bytes", len(got))
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".tmp-*")); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

// blockPrev makes the next manifest replacement fail after any rename done
// before it, and returns the function that lifts the block.
func blockPrev(t *testing.T, l Layout) func() {
	t.Helper()
	prev := filepath.Join(l.Dir, prevFile)
	os.Remove(prev)
	write(t, filepath.Join(prev, "x"), "x")
	return func() { must(t, os.RemoveAll(prev)) }
}

func TestPublishCanBeRetriedAfterRecordingFails(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	r, err := c.Reserve("Imported")
	must(t, err)
	write(t, filepath.Join(r.Dir(), "board.db"), "imported")
	unblock := blockPrev(t, l)
	if _, err := r.Publish(); err == nil {
		t.Fatal("publish succeeded")
	}
	// The bytes are accounted for in the final root, which is not listed.
	final := filepath.Join(l.Profiles, r.ID())
	if _, err := os.Stat(filepath.Join(final, "board.db")); err != nil {
		t.Fatal(err)
	}
	if got := names(t, c); len(got) != 1 {
		t.Fatalf("unpublished board listed: %v", got)
	}
	unblock()
	b, err := r.Publish()
	must(t, err)
	if b.Root != final || b.Status != StatusReady {
		t.Fatalf("%+v", b)
	}
	if got, _ := os.ReadFile(filepath.Join(b.Root, "board.db")); string(got) != "imported" {
		t.Fatal("imported data lost")
	}
}

func TestAbortAfterFailedPublishLeavesNothingUntracked(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	r, err := c.Reserve("Imported")
	must(t, err)
	write(t, filepath.Join(r.Dir(), "board.db"), "imported")
	unblock := blockPrev(t, l)
	if _, err := r.Publish(); err == nil {
		t.Fatal("publish succeeded")
	}
	unblock()
	must(t, r.Abort())
	for _, p := range []string{r.Dir(), filepath.Join(l.Profiles, r.ID())} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("%s remains: %v", p, err)
		}
	}
	if got := names(t, c); len(got) != 1 {
		t.Fatal(got)
	}
	// A crash instead of an Abort discards the unrecorded board.
	r2, err := c.Reserve("Crashed")
	must(t, err)
	unblock = blockPrev(t, l)
	if _, err := r2.Publish(); err == nil {
		t.Fatal("publish succeeded")
	}
	unblock()
	crash(r2)
	if got := fmt.Sprint(names(t, open(t, l))); got != "[Default]" {
		t.Fatal(got)
	}
}

func TestReplacedDirectoriesAreRefusedAfterOpen(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	other := t.TempDir()
	must(t, os.Rename(l.Profiles, l.Profiles+".moved"))
	must(t, os.Symlink(other, l.Profiles))
	if _, err := c.Create("Escaped", nil); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("err = %v", err)
	}
	if _, err := c.List(); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("list err = %v", err)
	}
	if entries, _ := os.ReadDir(other); len(entries) != 0 {
		t.Fatalf("wrote into the replacement: %v", entries)
	}
	// A real directory that is not the validated one is refused too.
	must(t, os.Remove(l.Profiles))
	must(t, os.Mkdir(l.Profiles, 0o700))
	if _, err := c.Create("Swapped", nil); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("err = %v", err)
	}
	if err := Recover(l); err != nil && !errors.Is(err, ErrCorrupt) {
		t.Fatal(err)
	}
}

func TestSurvivingPreviousCatalogBlocksBootstrap(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	_, err := c.Create("Kept", nil)
	must(t, err)
	list, _ := c.List()
	must(t, c.Remove(list[0].ID))
	must(t, c.CleanupDetached(list[0].ID))
	must(t, os.Remove(filepath.Join(l.Dir, catalogFile)))
	must(t, os.Remove(filepath.Join(l.Dir, markerFile)))
	if _, err := Open(l); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(l.Dir, catalogFile)); !os.IsNotExist(err) {
		t.Fatal("catalog recreated")
	}
	if _, err := os.Stat(l.Legacy); !os.IsNotExist(err) {
		t.Fatal("Default recreated")
	}
	must(t, Recover(l))
	if got := fmt.Sprint(names(t, open(t, l))); got != "[Kept]" {
		t.Fatal(got)
	}
}

func TestSwappedFinalRootIsNeitherPublishedNorDeleted(t *testing.T) {
	for _, abort := range []bool{false, true} {
		l := fixture(t)
		c := open(t, l)
		r, err := c.Reserve("Imported")
		must(t, err)
		write(t, filepath.Join(r.Dir(), "board.db"), "imported")
		unblock := blockPrev(t, l)
		if _, err := r.Publish(); err == nil {
			t.Fatal("publish succeeded")
		}
		unblock()
		final := filepath.Join(l.Profiles, r.ID())
		moved := final + ".aside"
		must(t, os.Rename(final, moved))
		write(t, filepath.Join(final, "sentinel"), "other")
		if abort {
			err = r.Abort()
		} else {
			_, err = r.Publish()
		}
		if !errors.Is(err, ErrUnsafe) {
			t.Fatalf("abort=%v err = %v", abort, err)
		}
		for _, p := range []string{filepath.Join(final, "sentinel"), filepath.Join(moved, "board.db")} {
			if _, err := os.Stat(p); err != nil {
				t.Fatalf("abort=%v: %v", abort, err)
			}
		}
		if got := names(t, c); len(got) != 1 {
			t.Fatalf("replacement was listed: %v", got)
		}
	}
}

func TestOpenCatalogNeverBootstrapsAgain(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	kept, err := c.Create("Kept", nil)
	must(t, err)
	def, err := c.List()
	must(t, err)
	must(t, c.Remove(def[0].ID))
	must(t, c.CleanupDetached(def[0].ID))
	for _, f := range []string{catalogFile, prevFile, markerFile} {
		os.Remove(filepath.Join(l.Dir, f))
	}
	if err := c.SetActive(kept.ID); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Lstat(l.Legacy); !os.IsNotExist(err) {
		t.Fatalf("Default was recreated: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(l.Dir, catalogFile)); !os.IsNotExist(err) {
		t.Fatalf("manifest was written: %v", err)
	}
}

func TestFailedReserveLeavesNothingBehind(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	unblock := blockPrev(t, l)
	if r, err := c.Reserve("Nope"); err == nil || r != nil {
		t.Fatalf("reserve = %v, %v", r, err)
	}
	unblock()
	for _, glob := range []string{filepath.Join(l.Profiles, ".staging-*"), filepath.Join(l.Dir, ".reserve-*")} {
		if m, _ := filepath.Glob(glob); len(m) != 0 {
			t.Fatalf("left behind: %v", m)
		}
	}
	must(t, open(t, l).SetActive(mustList(t, c)[0].ID))
}

func mustList(t *testing.T, c *Catalog) []Board {
	t.Helper()
	b, err := c.List()
	must(t, err)
	return b
}

func TestConcurrentTerminalCallsOnOneReservation(t *testing.T) {
	c := open(t, fixture(t))
	r, err := c.Reserve("Once")
	must(t, err)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				r.Abort()
			} else {
				r.Publish()
			}
		}(i)
	}
	wg.Wait()
	if n := len(mustList(t, c)); n != 1 && n != 2 {
		t.Fatalf("boards = %d", n)
	}
}

func TestRecoveryDiscardsDeadReservationWithoutTouchingLiveOne(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	r1, err := c.Reserve("Dead")
	must(t, err)
	r2, err := c.Reserve("Live")
	must(t, err)
	write(t, filepath.Join(r2.Dir(), "live.db"), "x")
	crash(r1)
	open(t, l) // runs recovery
	if _, err := os.Stat(filepath.Join(r2.Dir(), "live.db")); err != nil {
		t.Fatalf("live staging damaged: %v", err)
	}
	if _, err := os.Stat(r1.Dir()); !os.IsNotExist(err) {
		t.Fatal("dead staging remains")
	}
	locks, _ := filepath.Glob(filepath.Join(l.Dir, ".reserve-*.lock"))
	if len(locks) != 1 || !strings.HasSuffix(locks[0], r2.ID()+".lock") {
		t.Fatalf("locks = %v", locks)
	}
	must(t, r2.Abort())
}

func TestDropClearsLastActive(t *testing.T) {
	id := strings.Repeat("c", 32)
	m := &manifest{LastActive: id, Boards: []entry{{ID: id, Key: id, Name: "X", Seq: 1, State: stateStaging}}}
	drop(m, id)
	if m.LastActive != "" {
		t.Fatalf("last active = %q", m.LastActive)
	}
}

func TestInterruptedRemovalOfActiveBoardRecovers(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	def, _ := c.Active()
	if _, err := c.Create("Other", nil); err != nil {
		t.Fatal(err)
	}
	must(t, c.SetActive(def.ID))
	must(t, c.tx(true, func(m *manifest) error {
		find(m, def.ID, stateReady).State = stateRemoving
		return nil
	}))
	for i := 0; i < 2; i++ {
		re, err := Open(l)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		bs, err := re.List()
		must(t, err)
		if len(bs) != 1 || bs[0].Name != "Other" {
			t.Fatalf("open %d: boards = %+v", i, bs)
		}
	}
}

func TestFixtureLayoutKeepsTheBoardAtItsRootAndTheCatalogBeside(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	must(t, os.Mkdir(root, 0o700))
	write(t, filepath.Join(root, "runs", "marker"), "kept")
	l, err := FixtureLayout(root)
	must(t, err)
	if l.Legacy != root || l.Dir != root+".catalog" || strings.HasPrefix(l.Dir, root+string(filepath.Separator)) {
		t.Fatalf("layout %+v", l)
	}
	c := open(t, l)
	def, err := c.Active()
	must(t, err)
	if def.Root != root || def.Name != "Default" {
		t.Fatalf("default %+v", def)
	}
	other, err := c.Create("Other", nil)
	must(t, err)
	if filepath.Dir(other.Root) != l.Profiles {
		t.Fatalf("other %+v", other)
	}
	if _, err := os.Stat(filepath.Join(root, "catalog.json")); err == nil {
		t.Fatal("the catalog is inside the board")
	}
	// Deleting the board takes its root away and nothing else.
	must(t, c.Remove(def.ID))
	if _, err := os.Stat(root); err == nil {
		t.Fatal("the removed board is still at its root")
	}
	if _, err := os.Stat(filepath.Join(l.Profiles, detachedPrefix+def.ID, "runs", "marker")); err != nil {
		t.Fatal(err)
	}
	c2 := open(t, l)
	if got := names(t, c2); len(got) != 1 || got[0] != "Other" {
		t.Fatalf("after restart %v", got)
	}
	if _, err := os.Stat(root); err == nil {
		t.Fatal("Default was recreated")
	}
	if _, err := FixtureLayout("/usr"); err == nil {
		t.Fatal("a root outside the temporary directory was accepted")
	}
}

func TestPlaceBuildsABoardAtItsFinalRoot(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	must(t, c.CheckName("Placed"))
	if err := c.CheckName(" "); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("blank name: %v", err)
	}
	r, err := c.Reserve("Placed")
	must(t, err)
	if err := c.CheckName("PLACED"); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("reserved name: %v", err)
	}
	// A placement that fails leaves the reservation as it was, to try again.
	boom := errors.New("disk full")
	if _, err := r.Place(func(string) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("failing place: %v", err)
	}
	if _, err := os.Stat(r.Dir()); err != nil {
		t.Fatalf("reservation directory lost: %v", err)
	}
	var seen string
	b, err := r.Place(func(root string) error {
		seen = root
		write(t, filepath.Join(root, "data"), "x")
		return nil
	})
	must(t, err)
	if seen != r.Root() || b.Root != r.Root() || b.ID != r.ID() {
		t.Fatalf("root %q, board %+v", seen, b)
	}
	if _, err := os.Stat(r.Dir()); !os.IsNotExist(err) {
		t.Fatal("the reservation directory remains")
	}
	if got := names(t, c); len(got) != 2 {
		t.Fatalf("boards: %v", got)
	}
	if _, err := r.Place(func(string) error { return nil }); !errors.Is(err, ErrNotReserved) {
		t.Fatalf("second place: %v", err)
	}
}

func TestPlacedButUnrecordedBoardIsNeitherPromotedNorRemoved(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	r, err := c.Reserve("Crashy")
	must(t, err)
	// The process dies after the board was placed and before it was recorded.
	must(t, os.Remove(r.Dir()))
	write(t, filepath.Join(r.Root(), "data"), "x")
	crash(r)
	// Its identity was never recorded, so it is not proven ours: not listed,
	// and not deleted either.
	got := names(t, open(t, l))
	if len(got) != 1 {
		t.Fatalf("boards after recovery: %v", got)
	}
	if _, err := os.Stat(filepath.Join(r.Root(), "data")); err != nil {
		t.Fatal("unproven directory removed")
	}
	_, err = open(t, l).Reserve("Crashy")
	must(t, err)
}

func TestPlacedRecordFailureRejectsAndRestartKeepsItOut(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	r, err := c.Reserve("Rejected")
	must(t, err)
	// The lock file cannot be written: the placed copy has no durable identity.
	ro, err := os.Open(r.lock.Name())
	must(t, err)
	held := r.lock
	r.lock = ro
	if _, err := r.Place(func(root string) error {
		write(t, filepath.Join(root, "data"), "x")
		return nil
	}); err == nil {
		t.Fatal("place succeeded without a durable record")
	}
	r.lock = held
	must(t, os.Chmod(l.Dir, 0o500))
	_ = r.Abort() // cannot save the catalog; may also fail to remove the root
	must(t, os.Chmod(l.Dir, 0o700))
	crash(r)
	ro.Close()
	if got := names(t, open(t, l)); len(got) != 1 {
		t.Fatalf("rejected board listed: %v", got)
	}
	_, err = open(t, l).Reserve("Rejected")
	must(t, err)
}

func TestRestartRemovesOnlyWhatTheReservationMade(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	r, err := c.Reserve("Owned")
	must(t, err)
	// The final root was created by someone else after the reservation.
	write(t, filepath.Join(r.Root(), "sentinel"), "x")
	if _, err := r.Place(func(string) error { return nil }); err == nil {
		t.Fatal("place over an existing root")
	}
	must(t, os.Chmod(l.Dir, 0o500))
	_ = r.Abort()
	must(t, os.Chmod(l.Dir, 0o700))
	crash(r)
	if got := names(t, open(t, l)); len(got) != 1 {
		t.Fatal(got)
	}
	if _, err := os.Stat(filepath.Join(r.Root(), "sentinel")); err != nil {
		t.Fatal("a directory the reservation never made was removed")
	}
}

func TestFailedAbortCanBeRetriedAndNeverPublishes(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	r, err := c.Reserve("Rejected")
	must(t, err)
	// The copy is placed, then the catalog cannot record anything.
	must(t, os.Chmod(l.Dir, 0o500))
	defer os.Chmod(l.Dir, 0o700)
	if _, err := r.Place(func(root string) error {
		write(t, filepath.Join(root, "data"), "x")
		return nil
	}); err == nil {
		t.Skip("catalog directory is writable here")
	}
	if err := r.Abort(); err == nil {
		t.Fatal("abort succeeded without write access")
	}
	// While writes fail, the name stays taken, but the rejected copy can never
	// be published.
	must(t, os.Chmod(l.Dir, 0o700))
	if _, err := r.Publish(); !errors.Is(err, ErrNotReserved) {
		t.Fatalf("publish after a failed abort: %v", err)
	}
	if _, err := r.Place(func(string) error { return nil }); !errors.Is(err, ErrNotReserved) {
		t.Fatalf("place after a failed abort: %v", err)
	}
	// Once writes work, trying again frees the name and removes the copy.
	must(t, r.Abort())
	must(t, c.CheckName("Rejected"))
	if _, err := os.Stat(r.Root()); !os.IsNotExist(err) {
		t.Fatalf("rejected copy remains: %v", err)
	}
	if got := names(t, c); len(got) != 1 {
		t.Fatalf("boards: %v", got)
	}
	again, err := c.Reserve("Rejected")
	must(t, err)
	must(t, again.Abort())
}

func TestRejectedImportIsNotPromotedAfterRestart(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	r, err := c.Reserve("Rejected")
	must(t, err)
	root := r.Root()
	restore := func() {
		os.Chmod(l.Dir, 0o700)
		os.Chmod(l.Profiles, 0o700)
	}
	defer restore()
	// The copy is placed, then neither the record nor the cleanup can be written.
	if _, err := r.Place(func(p string) error {
		must(t, os.Mkdir(p, 0o700))
		write(t, filepath.Join(p, "data"), "x")
		must(t, os.Chmod(l.Dir, 0o500))
		must(t, os.Chmod(l.Profiles, 0o500))
		return nil
	}); err == nil {
		t.Skip("directories are writable here")
	}
	if err := r.Abort(); err == nil {
		t.Skip("cleanup succeeded without write access")
	}
	// The process ends, and writes work again.
	crash(r)
	restore()
	c2 := open(t, l)
	if got := names(t, c2); len(got) != 1 {
		t.Fatalf("rejected board listed: %v", got)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("rejected copy remains: %v", err)
	}
	if _, err := c2.Create("Rejected", nil); err != nil {
		t.Fatalf("name not reusable: %v", err)
	}
}

func TestRecoveryWriteFailureDoesNotPromoteRejectedCollision(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	r, err := c.Reserve("Rejected")
	must(t, err)
	write(t, filepath.Join(r.Root(), "sentinel"), "x")
	if _, err := r.Place(func(string) error { return nil }); err == nil {
		t.Fatal("place over an existing root")
	}
	// Catalog writes are blocked, so Abort fails; then the process ends.
	block := filepath.Join(l.Dir, prevFile)
	os.Remove(block)
	write(t, filepath.Join(block, "x"), "x")
	if err := r.Abort(); err == nil {
		t.Fatal("abort succeeded with catalog writes blocked")
	}
	crash(r)
	// The first open cannot save its recovery; the second runs after the fault.
	_, _ = Open(l)
	must(t, os.RemoveAll(block))
	c2 := open(t, l)
	if got := names(t, c2); len(got) != 1 {
		t.Fatalf("rejected board listed: %v", got)
	}
	if _, err := os.Stat(filepath.Join(r.Root(), "sentinel")); err != nil {
		t.Fatal("foreign directory removed")
	}
	_, err = c2.Create("Rejected", nil)
	must(t, err)
}

func TestRestoredPreviousCatalogDoesNotPromoteRejectedPlacement(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	r, err := c.Reserve("Rejected")
	must(t, err)
	write(t, filepath.Join(r.Root(), "sentinel"), "x")
	if _, err := r.Place(func(string) error { return nil }); err == nil {
		t.Fatal("place over an existing root")
	}
	must(t, r.Abort())
	// The newest manifest is damaged and the previous one still has the entry.
	write(t, filepath.Join(l.Dir, catalogFile), "{broken")
	prev := filepath.Join(l.Dir, prevFile)
	if _, err := os.Stat(prev); err != nil {
		t.Skip("no previous manifest")
	}
	must(t, Recover(l))
	c2 := open(t, l)
	if got := names(t, c2); len(got) != 1 {
		t.Fatalf("rejected board listed: %v", got)
	}
	if _, err := os.Stat(filepath.Join(r.Root(), "sentinel")); err != nil {
		t.Fatal("foreign directory removed")
	}
}

func TestFailedRemovalLeavesTheBoardListedAndUntouched(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	l := fixture(t)
	c := open(t, l)
	def, _ := c.Active()
	other, err := c.Create("Other", nil)
	must(t, err)
	must(t, c.SetActive(other.ID))
	write(t, filepath.Join(other.Root, "keep"), "data")

	must(t, os.Chmod(l.Profiles, 0o500))
	err = c.Remove(other.ID)
	must(t, os.Chmod(l.Profiles, 0o700))
	if err == nil {
		t.Fatal("removal under a read-only directory")
	}
	// Not "removing": the next operation must not finish what the caller was
	// told did not happen.
	got, err := c.Get(other.ID)
	if err != nil || got.Status != StatusReady {
		t.Fatalf("after the failure: %+v %v", got, err)
	}
	if a, _ := c.Active(); a.ID != other.ID {
		t.Fatalf("the selection was lost: %v", a)
	}
	if data, err := os.ReadFile(filepath.Join(other.Root, "keep")); err != nil || string(data) != "data" {
		t.Fatalf("files: %q %v", data, err)
	}
	if det, _ := c.Detached(); len(det) != 0 {
		t.Fatalf("detached %v", det)
	}
	must(t, c.SetActive(def.ID))
	must(t, c.Remove(other.ID))
}

func TestRemovalCrossesNeitherLinksNorProtectedFolders(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tree")
	outside := t.TempDir()
	write(t, filepath.Join(outside, "dir", "keep"), "outside")
	must(t, os.MkdirAll(filepath.Join(root, "a", "b"), 0o755))
	write(t, filepath.Join(root, "a", "b", "f"), "x")
	must(t, os.Symlink(outside, filepath.Join(root, "a", "link")))
	must(t, os.Symlink(filepath.Join(outside, "dir", "keep"), filepath.Join(root, "filelink")))
	must(t, os.Chmod(filepath.Join(root, "a", "b"), 0o500))
	must(t, os.Chmod(filepath.Join(root, "a"), 0o000))
	if err := removeTree(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("tree remains: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(outside, "dir", "keep")); err != nil || string(data) != "outside" {
		t.Fatalf("the target of a link was touched: %q %v", data, err)
	}
	// A link in place of the tree is not followed.
	link := filepath.Join(t.TempDir(), "link")
	must(t, os.Symlink(outside, link))
	if err := removeTree(link); !errors.Is(err, ErrUnsafe) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "dir", "keep")); err != nil {
		t.Fatal(err)
	}
	if err := removeTree(filepath.Join(t.TempDir(), "absent")); err != nil {
		t.Fatal(err)
	}
}

// ---- pinned removal ----

// pinned creates a board, holds its lock and pins it, as the coordinator does.
func pinned(t *testing.T, c *Catalog, name string) (Board, *Lock, Pin) {
	t.Helper()
	b, err := c.Create(name, nil)
	must(t, err)
	l, err := AcquireDesktop(b.Root)
	must(t, err)
	t.Cleanup(func() { l.Close() })
	p, err := l.Pin(b.Root)
	must(t, err)
	return b, l, p
}

func TestRemovePinnedRefusesADirectoryThatReplacedTheBoards(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, _, pin := pinned(t, c, "Alpha")
	must(t, os.Rename(b.Root, b.Root+".aside"))
	must(t, os.Mkdir(b.Root, 0o700))
	write(t, filepath.Join(b.Root, "stranger"), "x")
	l2, err := AcquireDesktop(b.Root)
	must(t, err)
	defer l2.Close()
	if err := c.RemovePinned(b.ID, pin, nil); !errors.Is(err, ErrUnsafe) || errors.Is(err, ErrRemoving) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(filepath.Join(b.Root, "stranger")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(b.Root+".aside", LockName)); err != nil {
		t.Error(err)
	}
	if got, err := c.Get(b.ID); err != nil || got.Name != "Alpha" {
		t.Errorf("the board is not as it was: %+v %v", got, err)
	}
	if left, _ := c.Detached(); len(left) != 0 {
		t.Errorf("detached %v", left)
	}
}

func TestRemovePinnedAsksForASurvivorBeforeAnythingChanges(t *testing.T) {
	c := open(t, fixture(t))
	b, _, pin := pinned(t, c, "Alpha")
	boom := errors.New("none usable")
	var seen []Board
	err := c.RemovePinned(b.ID, pin, func(others []Board) error { seen = others; return boom })
	if !errors.Is(err, boom) || len(seen) != 1 || seen[0].Name != "Default" {
		t.Fatalf("got %v, %+v", err, seen)
	}
	if _, err := os.Stat(b.Root); err != nil {
		t.Error(err)
	}
}

func TestCleanupKeepsADirectoryThatIsNotTheDetachedOne(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, lk, pin := pinned(t, c, "Alpha")
	write(t, filepath.Join(b.Root, "mine"), "x")
	must(t, c.RemovePinned(b.ID, pin, nil))
	lk.Close()
	det := filepath.Join(l.Profiles, ".detached-"+b.ID)
	must(t, os.Rename(det, det+".aside"))
	must(t, os.Mkdir(det, 0o700))
	write(t, filepath.Join(det, "stranger"), "x")

	c2 := open(t, l) // a later start
	left, err := c2.Detached()
	must(t, err)
	if len(left) != 1 {
		t.Fatalf("detached %v", left)
	}
	if err := c2.CleanupDetached(b.ID); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(filepath.Join(det, "stranger")); err != nil {
		t.Error("the replacement was removed:", err)
	}
	if _, err := os.Stat(filepath.Join(det+".aside", "mine")); err != nil {
		t.Error("the original was removed:", err)
	}
	if left, _ := c2.Detached(); len(left) != 1 {
		t.Errorf("no longer pending: %v", left)
	}
	// Put back, it is removed.
	must(t, os.Rename(det, det+".stranger"))
	must(t, os.Rename(det+".aside", det))
	must(t, c2.CleanupDetached(b.ID))
	if _, err := os.Stat(det); !errors.Is(err, os.ErrNotExist) {
		t.Error(err)
	}
}

// A crash after the removal was recorded, with another directory then at the
// board's place, moves nothing and deletes nothing.
func TestRecoveryOfAPinnedRemovalLeavesAStrangerAlone(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, lk, pin := pinned(t, c, "Alpha")
	// The crash: the manifest says removing, nothing was moved.
	testHook = func(stage string) {
		if stage == "saved" {
			panic("crash")
		}
	}
	func() {
		defer func() { recover(); testHook = nil }()
		c.RemovePinned(b.ID, pin, nil)
	}()
	lk.Close()
	must(t, os.Rename(b.Root, b.Root+".aside"))
	must(t, os.Mkdir(b.Root, 0o700))
	write(t, filepath.Join(b.Root, "stranger"), "x")

	c2 := open(t, l)
	if _, err := c2.Get(b.ID); err != nil {
		t.Errorf("the board: %v", err)
	}
	if _, err := os.Stat(filepath.Join(b.Root, "stranger")); err != nil {
		t.Error("the stranger was moved or removed:", err)
	}
	if _, err := os.Stat(filepath.Join(b.Root+".aside", LockName)); err != nil {
		t.Error("the original was touched:", err)
	}
	if left, _ := c2.Detached(); len(left) != 0 {
		t.Errorf("detached %v", left)
	}
}

func TestRemoveFailuresAfterTheRenameAreUncertain(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	for name, tc := range map[string]struct {
		stage string
		fail  func(l Layout) func()
		kept  bool // the removal was backed out: the board is still there
	}{
		"final save fails after the rename": {"detached", func(l Layout) func() {
			os.Chmod(l.Dir, 0o500)
			return func() { os.Chmod(l.Dir, 0o700) }
		}, false},
		"rename and rollback fail": {"saved", func(l Layout) func() {
			os.Chmod(l.Dir, 0o500)
			os.Chmod(l.Profiles, 0o500)
			return func() { os.Chmod(l.Dir, 0o700); os.Chmod(l.Profiles, 0o700) }
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			l := fixture(t)
			c := open(t, l)
			b, lk, pin := pinned(t, c, "Alpha")
			var restore func()
			testHook = func(stage string) {
				if stage == tc.stage {
					restore = tc.fail(l)
				}
			}
			defer func() { testHook = nil }()
			err := c.RemovePinned(b.ID, pin, nil)
			testHook = nil
			if restore != nil {
				defer restore()
			}
			if !errors.Is(err, ErrRemoving) {
				t.Fatalf("got %v", err)
			}
			restore()
			restore = nil
			lk.Close()
			if tc.kept {
				// Nothing had moved: the removal is backed out, not completed.
				if got, err := c.Get(b.ID); err != nil || got.Status != StatusReady {
					t.Fatalf("after recovery: %v %v", got, err)
				}
				if _, err := os.Stat(b.Root); err != nil {
					t.Errorf("root: %v", err)
				}
				return
			}
			// The next operation finishes what was begun: one answer, whichever it was.
			if _, err := c.Get(b.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("after recovery: %v", err)
			}
			if _, err := os.Stat(b.Root); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("root: %v", err)
			}
			if left, _ := c.Detached(); len(left) != 1 {
				t.Errorf("detached %v", left)
			}
		})
	}
}

func TestRemoveTreeNeverLeavesTheTree(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	must(t, os.Mkdir(outside, 0o700))
	write(t, filepath.Join(outside, "keep"), "x")
	tree := filepath.Join(root, "tree")
	must(t, os.MkdirAll(filepath.Join(tree, "a", "b"), 0o700))
	must(t, os.Symlink(outside, filepath.Join(tree, "a", "link")))
	must(t, os.Symlink(outside, filepath.Join(tree, "a", "b", "link2")))
	write(t, filepath.Join(tree, "a", "b", "f"), "x")
	must(t, os.Chmod(filepath.Join(tree, "a", "b"), 0))
	must(t, os.Chmod(filepath.Join(tree, "a"), 0o500))
	must(t, removeTree(tree))
	if _, err := os.Lstat(tree); !errors.Is(err, os.ErrNotExist) {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Error("something outside was removed:", err)
	}
}

// The detached entry changing right after the rename is checked never lets
// cleanup delete what took its place.
func TestCleanupKeepsAReplacementOfTheDirectoryMovedJustNow(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, lk, pin := pinned(t, c, "Alpha")
	write(t, filepath.Join(b.Root, "mine"), "x")
	det := filepath.Join(l.Profiles, ".detached-"+b.ID)
	testHook = func(stage string) {
		if stage == "renamed" {
			must(t, os.Rename(det, det+".aside"))
			must(t, os.Mkdir(det, 0o700))
			write(t, filepath.Join(det, "stranger"), "x")
		}
	}
	defer func() { testHook = nil }()
	must(t, c.RemovePinned(b.ID, pin, nil))
	testHook = nil
	lk.Close()
	if err := c.CleanupDetached(b.ID); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(filepath.Join(det, "stranger")); err != nil {
		t.Error("the replacement was removed:", err)
	}
	if _, err := os.Stat(filepath.Join(det+".aside", "mine")); err != nil {
		t.Error("the original was removed:", err)
	}
}

// A directory that is gone right after it was moved leaves the removal
// recorded and the board not reopened, and recovery completes it.
func TestRemovalWhoseDetachedDirectoryVanishedStaysRecoverable(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, lk, pin := pinned(t, c, "Alpha")
	det := filepath.Join(l.Profiles, ".detached-"+b.ID)
	testHook = func(stage string) {
		if stage == "moved" {
			must(t, os.Rename(det, det+".away"))
		}
	}
	defer func() { testHook = nil }()
	err := c.RemovePinned(b.ID, pin, nil)
	testHook = nil
	if !errors.Is(err, ErrRemoving) {
		t.Fatalf("got %v", err)
	}
	lk.Close()
	check := func(c *Catalog, when string) {
		t.Helper()
		if _, err := c.Get(b.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: %v", when, err)
		}
		if _, err := os.Stat(filepath.Join(det+".away", LockName)); err != nil {
			t.Error(when, "the directory was touched:", err)
		}
		if left, _ := c.Detached(); len(left) != 0 {
			t.Errorf("%s: detached %v", when, left)
		}
		// Not forgotten: on record, with what was pinned, and not as detached.
		u, err := c.Unresolved()
		if err != nil || len(u) != 1 || u[0].ID != b.ID || u[0].Name != "Alpha" || u[0].Pin != pin {
			t.Errorf("%s: unresolved %+v, %v", when, u, err)
		}
	}
	check(c, "after recovery")
	check(open(t, l), "after a restart")
	must(t, c.ResolveRemoval(b.ID))
	if u, _ := c.Unresolved(); len(u) != 0 {
		t.Errorf("resolved, still %v", u)
	}
	if err := c.ResolveRemoval(b.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("twice: %v", err)
	}
}

// A mismatch found by recovery of a pinned removal is on record too.
func TestRecoveryOfAMismatchedRemovalIsRecorded(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, lk, pin := pinned(t, c, "Alpha")
	testHook = func(stage string) {
		if stage == "moved" {
			panic("crash")
		}
	}
	func() {
		defer func() { recover(); testHook = nil }()
		c.RemovePinned(b.ID, pin, nil)
	}()
	lk.Close()
	// While the app was gone, the moved folder was replaced.
	det := filepath.Join(l.Profiles, ".detached-"+b.ID)
	must(t, os.Rename(det, det+".away"))
	must(t, os.Mkdir(det, 0o700))
	write(t, filepath.Join(det, "stranger"), "x")
	c2 := open(t, l)
	u, err := c2.Unresolved()
	if err != nil || len(u) != 1 || u[0].ID != b.ID {
		t.Fatalf("unresolved %+v, %v", u, err)
	}
	if _, err := os.Stat(filepath.Join(det, "stranger")); err != nil {
		t.Error("the stranger was touched:", err)
	}
}

// What cleanup is not to enter stays, with the lock file of the directory and
// whatever is above it, and the rest goes.
func TestCleanupKeepsARegisteredFolderAndTheLockUntilTheEnd(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, lk, pin := pinned(t, c, "Alpha")
	write(t, filepath.Join(b.Root, "runs", "a"), "x")
	write(t, filepath.Join(b.Root, "work", "project", "keep"), "x")
	det := filepath.Join(l.Profiles, ".detached-"+b.ID)
	must(t, c.RemovePinned(b.ID, pin, nil))
	lk.Close()
	q := filepath.Join(l.Profiles, quarantinePrefix+b.ID, "d")
	registered := filepath.Join(det, "work", "project")
	c.SetCleanupGuard(func() ([]string, error) { return []string{registered}, nil })
	if err := c.CleanupDetached(b.ID); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(filepath.Join(q, "work", "project", "keep")); err != nil {
		t.Error("the registered folder was entered:", err)
	}
	if _, err := os.Stat(filepath.Join(q, "runs")); err == nil {
		t.Error("what was not protected stayed")
	}
	fi, err := os.Lstat(filepath.Join(q, LockName))
	if err != nil {
		t.Fatal("the lock file went before the rest:", err)
	}
	if id, _ := idOf(fi); id != pin.Lock {
		t.Error("the lock file is not the one that was taken")
	}
	if left, _ := c.Detached(); len(left) != 1 {
		t.Errorf("detached %v", left)
	}
	// A guard that cannot say keeps everything as it is.
	c.SetCleanupGuard(func() ([]string, error) { return nil, errors.New("no") })
	if err := c.CleanupDetached(b.ID); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("unknown guard: %v", err)
	}
	// Once nothing is registered there, it completes.
	c.SetCleanupGuard(nil)
	must(t, c.CleanupDetached(b.ID))
	for _, p := range []string{det, filepath.Dir(q)} {
		if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("left: %v", err)
		}
	}
}

// A different file under the name of the lock is not the lock that was taken.
func TestCleanupKeepsALockFileThatWasReplaced(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, lk, pin := pinned(t, c, "Alpha")
	det := filepath.Join(l.Profiles, ".detached-"+b.ID)
	q := filepath.Join(l.Profiles, quarantinePrefix+b.ID, "d")
	must(t, c.RemovePinned(b.ID, pin, nil))
	lk.Close()
	removeHook = func(name string) {
		if name == "d" {
			t.Error("the directory went before its lock was checked")
		}
	}
	defer func() { removeHook = nil }()
	write(t, filepath.Join(det, "x"), "x")

	// Swapped while cleanup runs: right after the first removal.
	n := 0
	removeHook = func(name string) {
		if name == "d1" && n == 0 {
			n++
			must(t, os.Remove(filepath.Join(q, LockName)))
			write(t, filepath.Join(q, LockName), "other")
		}
	}
	must(t, os.Mkdir(filepath.Join(det, "d1"), 0o700))
	if err := c.CleanupDetached(b.ID); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("got %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(q, LockName)); err != nil || string(got) != "other" {
		t.Errorf("the replacement lock file was removed: %q %v", got, err)
	}
}

// The final removal moves the directory out of its place, so that what is
// checked is what is deleted, and leaves no trace of how.
func TestCleanupLeavesNothingBehindFromItsMethod(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, lk, pin := pinned(t, c, "Alpha")
	write(t, filepath.Join(b.Root, "a", "b", "c"), "x")
	must(t, c.RemovePinned(b.ID, pin, nil))
	lk.Close()
	must(t, c.CleanupDetached(b.ID))
	ents, err := os.ReadDir(l.Profiles)
	must(t, err)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".lunar-rm-") || strings.HasPrefix(e.Name(), ".detached-") {
			t.Errorf("left %s", e.Name())
		}
	}
}

// A directory holding a hard link to the lock file is not the one the lock was
// taken in.
func TestPinRefusesADirectoryHoldingALinkToTheLock(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, err := c.Create("Alpha", nil)
	must(t, err)
	lk, err := AcquireDesktop(b.Root)
	must(t, err)
	defer lk.Close()
	must(t, os.Rename(b.Root, b.Root+".aside"))
	must(t, os.Mkdir(b.Root, 0o700))
	must(t, os.Link(filepath.Join(b.Root+".aside", LockName), filepath.Join(b.Root, LockName)))
	if _, err := lk.Pin(b.Root); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("got %v", err)
	}
}

// A removal interrupted before anything moved is backed out when the app next
// starts: whoever owns the folder now, and whatever they wrote since, stays.
func TestRecoveryOfAnInterruptedRemovalKeepsABoardAnotherProcessOwns(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, lk, pin := pinned(t, c, "Alpha")
	must(t, c.SetActive(b.ID))
	testHook = func(stage string) {
		if stage == "saved" {
			panic("crash")
		}
	}
	func() {
		defer func() { recover(); testHook = nil }()
		c.RemovePinned(b.ID, pin, nil)
	}()
	lk.Close()
	cli, err := AcquireCLI(b.Root)
	must(t, err)
	defer cli.Close()
	write(t, filepath.Join(b.Root, "written-after"), "x")

	c2 := open(t, l)
	got, err := c2.Get(b.ID)
	if err != nil || got.Status != StatusReady {
		t.Fatalf("the board: %v %v", got, err)
	}
	if a, err := c2.Active(); err != nil || a.ID != b.ID {
		t.Errorf("active: %v %v", a, err)
	}
	if _, err := os.Stat(filepath.Join(b.Root, "written-after")); err != nil {
		t.Error("the board was moved or removed:", err)
	}
	if left, _ := c2.Detached(); len(left) != 0 {
		t.Errorf("detached %v", left)
	}
}

// A root that is gone before the rename is not a removal that happened.
func TestRemovePinnedWhoseRootVanishedBeforeTheRenameIsRefused(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, lk, pin := pinned(t, c, "Alpha")
	write(t, filepath.Join(b.Root, "marker"), "x")
	testHook = func(stage string) {
		if stage == "saved" {
			must(t, os.Rename(b.Root, b.Root+".away"))
		}
	}
	defer func() { testHook = nil }()
	err := c.RemovePinned(b.ID, pin, nil)
	testHook = nil
	if !errors.Is(err, ErrUnsafe) || errors.Is(err, ErrRemoving) {
		t.Fatalf("got %v", err)
	}
	lk.Close()
	if left, _ := c.Detached(); len(left) != 0 {
		t.Errorf("detached %v", left)
	}
	if _, err := os.Stat(filepath.Join(b.Root+".away", "marker")); err != nil {
		t.Error("the directory was touched:", err)
	}
	if got, err := c.Get(b.ID); errors.Is(err, ErrNotFound) {
		t.Errorf("the board was retired: %v %v", got, err)
	}
}

// A directory put at the detached name just before it is unlinked is not
// removed, at the root or below it.
func TestCleanupKeepsAReplacementAtTheFinalUnlink(t *testing.T) {
	for _, nested := range []bool{false, true} {
		l := fixture(t)
		c := open(t, l)
		b, lk, pin := pinned(t, c, "Alpha")
		write(t, filepath.Join(b.Root, "sub", "mine"), "x")
		must(t, c.RemovePinned(b.ID, pin, nil))
		lk.Close()
		q := filepath.Join(l.Profiles, quarantinePrefix+b.ID, "d")
		target := "d"
		if nested {
			target = "sub"
		}
		done := false
		removeHook = func(name string) {
			if name != target || done {
				return
			}
			done = true
			dir := q
			if nested {
				dir = filepath.Join(q, "sub")
			}
			must(t, os.Rename(dir, dir+".aside"))
			must(t, os.Mkdir(dir, 0o700))
		}
		err := c.CleanupDetached(b.ID)
		removeHook = nil
		if !errors.Is(err, ErrUnsafe) {
			t.Fatalf("nested=%v: got %v", nested, err)
		}
		var dir string
		if nested {
			dir = filepath.Join(q, "sub")
		} else {
			dir = q
		}
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			t.Errorf("nested=%v: the replacement was removed: %v", nested, err)
		}
		if left, _ := c.Detached(); len(left) != 1 {
			t.Errorf("nested=%v: detached %v", nested, left)
		}
	}
}

// A removed folder that is in use is kept and reported.
func TestCleanupKeepsADetachedDirectoryThatIsInUse(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, lk, pin := pinned(t, c, "Alpha")
	write(t, filepath.Join(b.Root, "mine"), "x")
	must(t, c.RemovePinned(b.ID, pin, nil))
	// The desktop lock is still held: its folder is in use.
	if err := c.CleanupDetached(b.ID); !errors.Is(err, ErrInUse) {
		t.Fatalf("got %v", err)
	}
	lk.Close()
	must(t, c.CleanupDetached(b.ID))
}

// A removal that would move a data root with an owner of its own is refused,
// whether or not that owner holds it.
func TestRemovePinnedRefusesANestedDataRoot(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, lk, pin := pinned(t, c, "Alpha")
	defer lk.Close()
	nested := filepath.Join(b.Root, "nested-cli")
	other, err := AcquireCLI(nested)
	must(t, err)
	defer other.Close()
	write(t, filepath.Join(nested, "marker"), "x")
	if err := c.RemovePinned(b.ID, pin, nil); !errors.Is(err, ErrUnsafe) || errors.Is(err, ErrRemoving) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(filepath.Join(nested, "marker")); err != nil {
		t.Error(err)
	}
	if got, err := c.Get(b.ID); err != nil || got.Status != StatusReady {
		t.Errorf("the board changed: %+v %v", got, err)
	}
}

// A data root that appears inside a removed folder after it moved is kept by
// cleanup, with what is above it.
func TestCleanupKeepsANestedDataRoot(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, lk, pin := pinned(t, c, "Alpha")
	write(t, filepath.Join(b.Root, "runs", "a"), "x")
	must(t, c.RemovePinned(b.ID, pin, nil))
	lk.Close()
	det := filepath.Join(l.Profiles, ".detached-"+b.ID)
	write(t, filepath.Join(det, "nested", LockName), "")
	write(t, filepath.Join(det, "nested", "marker"), "x")
	if err := c.CleanupDetached(b.ID); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("got %v", err)
	}
	q := filepath.Join(l.Profiles, quarantinePrefix+b.ID, "d")
	if _, err := os.Stat(filepath.Join(q, "nested", "marker")); err != nil {
		t.Error("the nested root was removed:", err)
	}
	if left, _ := c.Detached(); len(left) != 1 {
		t.Errorf("detached %v", left)
	}
}

// Nothing can take a removed folder over while it is cleaned up, at any
// boundary, or between attempts.
func TestRemovedFolderCannotBeAcquired(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, lk, pin := pinned(t, c, "Alpha")
	write(t, filepath.Join(b.Root, "mine"), "x")
	must(t, c.RemovePinned(b.ID, pin, nil))
	lk.Close()
	det := filepath.Join(l.Profiles, ".detached-"+b.ID)
	q := filepath.Join(l.Profiles, quarantinePrefix+b.ID)
	removeHook = func(name string) {
		for _, p := range []string{det, q, filepath.Join(q, "d")} {
			if k, err := AcquireCLI(p); !errors.Is(err, ErrInUse) {
				if err == nil {
					k.Close()
				}
				t.Errorf("%s: got %v", p, err)
			}
		}
	}
	defer func() { removeHook = nil }()
	must(t, c.CleanupDetached(b.ID))
}

// A crash just after the directory moved into the quarantine leaves the
// removal pending, and a restart finishes it.
func TestCleanupResumesFromTheQuarantine(t *testing.T) {
	for _, swapped := range []bool{false, true} {
		l := fixture(t)
		c := open(t, l)
		b, lk, pin := pinned(t, c, "Alpha")
		write(t, filepath.Join(b.Root, "mine"), "x")
		must(t, c.RemovePinned(b.ID, pin, nil))
		lk.Close()
		det := filepath.Join(l.Profiles, ".detached-"+b.ID)
		q := filepath.Join(l.Profiles, quarantinePrefix+b.ID)
		must(t, os.Mkdir(q, 0o700))
		if swapped {
			must(t, os.Rename(det, det+".aside"))
			must(t, os.Mkdir(filepath.Join(q, "d"), 0o700))
			write(t, filepath.Join(q, "d", "stranger"), "x")
		} else {
			must(t, os.Rename(det, filepath.Join(q, "d")))
		}
		c2 := open(t, l)
		err := c2.CleanupDetached(b.ID)
		if swapped {
			if !errors.Is(err, ErrUnsafe) {
				t.Fatalf("got %v", err)
			}
			if _, err := os.Stat(filepath.Join(q, "d", "stranger")); err != nil {
				t.Error("the stranger was removed:", err)
			}
			if left, _ := c2.Detached(); len(left) != 1 {
				t.Errorf("no longer pending: %v", left)
			}
			continue
		}
		must(t, err)
		if _, err := os.Lstat(q); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("left: %v", err)
		}
		if left, _ := c2.Detached(); len(left) != 0 {
			t.Errorf("detached %v", left)
		}
	}
}

// A folder registered under the old path of a removed board is found in it
// after the move, and kept.
func TestCleanupKeepsAFolderRegisteredUnderTheOldPath(t *testing.T) {
	l := fixture(t)
	c := open(t, l)
	b, lk, pin := pinned(t, c, "Alpha")
	write(t, filepath.Join(b.Root, "work", "keep"), "x")
	write(t, filepath.Join(b.Root, "runs", "a"), "x")
	registered := filepath.Join(b.Root, "work")
	must(t, c.RemovePinned(b.ID, pin, nil))
	lk.Close()
	c.SetCleanupGuard(func() ([]string, error) { return []string{registered}, nil })
	if err := c.CleanupDetached(b.ID); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("got %v", err)
	}
	q := filepath.Join(l.Profiles, quarantinePrefix+b.ID, "d")
	if _, err := os.Stat(filepath.Join(q, "work", "keep")); err != nil {
		t.Error("the registered folder was removed:", err)
	}
}
