package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"database/sql"
	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/desktopstate"
	"github.com/apogeedev/lunar/internal/folderpick"
	"github.com/apogeedev/lunar/internal/profile"
	"github.com/apogeedev/lunar/internal/runs"
	_ "modernc.org/sqlite"
)

// importHarness is the app with its import command and a picker that answers
// with whatever the test sets.
type importHarness struct {
	t       *testing.T
	c       *coordinator
	cat     *profile.Catalog
	layout  profile.Layout
	answer  atomic.Value // func(context.Context) (string, error)
	token   string
	session string
}

type answerFunc func(context.Context) (string, error)

func (h *importHarness) Pick(ctx context.Context) (string, error) {
	return h.answer.Load().(answerFunc)(ctx)
}

func (h *importHarness) choosing(path string) {
	h.answer.Store(answerFunc(func(context.Context) (string, error) { return path, nil }))
}

func newImportHarness(t *testing.T) *importHarness {
	t.Helper()
	cat, layout := openCatalog(t)
	h := &importHarness{t: t, cat: cat, layout: layout}
	h.answer.Store(answerFunc(func(context.Context) (string, error) { return "", folderpick.ErrCancelled }))
	real := newRealBoards(t)
	h.c, _ = testCoordinator(t, cat, appFactory(func(b profile.Board) applicationOptions {
		o := real.opts
		o.Mac = &macApp{Name: "test", Profiles: h.c}
		return o
	}))
	if err := h.c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := registerImport(h.c, cat, layout, h); err != nil {
		t.Fatal(err)
	}
	h.refresh()
	return h
}

// refresh takes the binding and session of the board shown now.
func (h *importHarness) refresh() {
	h.token = shownToken(h.t, h.c)
	h.session = sessionOf(h.t, h.c, h.token)
}

type reply struct {
	Code int
	Body map[string]any
}

func (r reply) str(k string) string { s, _ := r.Body[k].(string); return s }

func (h *importHarness) send(body string) reply {
	h.t.Helper()
	rec := call(h.c, "POST", "/api/desktop/profiles/commands/import", h.token, body, "X-Lunar-Session", h.session)
	out := reply{Code: rec.Code}
	json.Unmarshal(rec.Body.Bytes(), &out.Body)
	return out
}

// sourceOpts shapes a source root.
type sourceOpts struct {
	yolo    bool
	desktop bool
	runs    []string // states of extra runs; ended ones are always there
	folder  string   // registered folder, "" for none
}

func makeSource(t *testing.T, o sourceOpts) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "my data ✓")
	ctx := t.Context()
	must(t, os.Mkdir(root, 0o700))
	st, err := board.Open(ctx, root)
	must(t, err)
	_, err = st.CreateProject(ctx, "Alpha")
	must(t, err)
	_, err = st.CreateCard(ctx, "alpha", "Imported card", "details")
	must(t, err)
	if o.yolo {
		must(t, st.SetPermissionMode(ctx, board.ModeYOLO))
	}
	if o.folder != "" {
		_, err = st.AddFolder(ctx, o.folder)
		must(t, err)
	}
	must(t, st.Close())
	m, err := runs.Open(ctx, root, runs.Options{})
	must(t, err)
	must(t, m.Close())
	db, err := sql.Open("sqlite", filepath.Join(root, "runs", "db.sqlite"))
	must(t, err)
	for i, state := range append([]string{"ended"}, o.runs...) {
		_, err := db.Exec(`INSERT INTO runs(id, card_id, cwd, runtime, model, effort, mode, state, end_reason, disconnected, socket,
			server_pid, server_started, session_id, pane_id, pane_pid, runtime_session, created_at, ended_at)
			VALUES (?, 'c1', ?, 'claude', 'm', 'e', 'auto', ?, 'exited', 0, '/tmp/old', 42, 's', '$1', '%1', 43, 'rs', 1000, 2000)`,
			"run-"+string(rune('a'+i)), root, state)
		must(t, err)
	}
	must(t, db.Close())
	if o.desktop {
		d, err := desktopstate.Open(ctx, root)
		must(t, err)
		page, _, err := d.OpenPage(ctx)
		must(t, err)
		must(t, d.Save(ctx, desktopstate.Change{Record: desktopstate.Record{Kind: desktopstate.Draft, ID: "c1",
			Value: []byte(`{"text":"draft ✓"}`)}, Page: page, Seq: 1}))
		must(t, d.Close())
	}
	return root
}

func canon(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	must(t, err)
	return r
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// tree lists every entry of root with its size and modification time, and the
// bytes of regular files.
func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	must(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		v := fi.Mode().String() + fi.ModTime().String()
		if fi.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			v += string(b)
		}
		out[rel] = v
		return nil
	}))
	return out
}

func sameTree(t *testing.T, before, after map[string]string) {
	t.Helper()
	for k, v := range before {
		if after[k] != v {
			t.Errorf("source entry %q changed", k)
		}
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			t.Errorf("source gained %q", k)
		}
	}
}

func boardNames(h *importHarness) []string {
	var out []string
	for _, p := range h.c.Profiles().Profiles {
		out = append(out, p.Name)
	}
	return out
}

func (h *importHarness) strayDirs() []string {
	var out []string
	entries, _ := os.ReadDir(h.layout.Profiles)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			out = append(out, e.Name())
		}
	}
	return out
}

func (h *importHarness) choose(name, path string) reply {
	h.t.Helper()
	h.choosing(path)
	return h.send(`{"action":"choose","name":"` + name + `"}`)
}

func (h *importHarness) importOK(name, src string) (reply, reply) {
	h.t.Helper()
	ready := h.choose(name, src)
	if ready.Code != 200 || ready.str("status") != "ready" {
		h.t.Fatalf("choose: %d %v", ready.Code, ready.Body)
	}
	done := h.send(`{"action":"confirm","selection":"` + ready.str("selection") + `"}`)
	if done.Code != 201 {
		h.t.Fatalf("confirm: %d %v", done.Code, done.Body)
	}
	return ready, done
}

func TestImportLegacyRootWithYOLOAndDesktopState(t *testing.T) {
	h := newImportHarness(t)
	folder := t.TempDir()
	src := makeSource(t, sourceOpts{yolo: true, desktop: true, folder: folder})
	before := tree(t, src)
	ready, done := h.importOK("Imported", src)

	settings, _ := ready.Body["settings"].(map[string]any)
	if settings["yolo"] != true || settings["permissionMode"] != "yolo" || settings["desktopData"] != true || settings["cards"] != float64(1) || settings["folders"] != float64(1) {
		t.Errorf("preview settings: %v", settings)
	}
	if ready.str("source") != src || ready.str("name") != "Imported" || ready.Body["notes"] == nil {
		t.Errorf("preview: %v", ready.Body)
	}
	if done.str("id") == "" || done.Body["active"] != false || done.Body["available"] != true {
		t.Fatalf("created: %v", done.Body)
	}
	sameTree(t, before, tree(t, src))
	if d := h.strayDirs(); len(d) != 0 {
		t.Errorf("staging left behind: %v", d)
	}
	if h.c.Active() == done.str("id") {
		t.Error("the import selected the board")
	}

	// The board runs, with its own data: show it and read it through the page API.
	if _, err := h.c.Activate(done.str("id"), h.c.Profiles().Generation); err != nil {
		t.Fatal(err)
	}
	h.refresh()
	rec := call(h.c, "GET", "/api/settings", h.token, "", "X-Lunar-Session", h.session)
	var s board.Settings
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &s) != nil || s.PermissionMode != board.ModeYOLO || len(s.Folders) != 1 || s.Folders[0].Path != canon(t, folder) {
		t.Fatalf("imported settings: %d %s", rec.Code, rec.Body)
	}
	// Independent: a change there does not reach the source.
	rec = call(h.c, "PUT", "/api/settings/permission-mode", h.token, `{"mode":"auto"}`, "X-Lunar-Session", h.session)
	if rec.Code != 204 {
		t.Fatalf("change imported board: %d %s", rec.Code, rec.Body)
	}
	sameTree(t, before, tree(t, src))
	for _, p := range h.c.Profiles().Profiles {
		if !p.Available {
			t.Errorf("%s: %s", p.Name, p.Reason)
		}
	}
}

func TestImportWithoutDesktopStateGetsDefaultsAndKeepsMissingFolders(t *testing.T) {
	h := newImportHarness(t)
	gone := filepath.Join(t.TempDir(), "gone")
	must(t, os.Mkdir(gone, 0o700))
	src := makeSource(t, sourceOpts{folder: gone})
	must(t, os.Remove(gone))
	ready, done := h.importOK("Plain", src)
	if s, _ := ready.Body["settings"].(map[string]any); s["desktopData"] != false || s["yolo"] != false || s["folders"] != float64(1) {
		t.Errorf("settings: %v", s)
	}
	if done.Body["available"] != true {
		t.Errorf("board did not start: %v", done.Body)
	}
}

func TestImportRefusals(t *testing.T) {
	h := newImportHarness(t)
	active, _ := h.cat.Active()
	profileDirs := entries(t, h.layout.Profiles)
	repo := t.TempDir()
	must(t, os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main"), 0o600))
	bddOnly := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(bddOnly, ".bdd"), 0o700))
	must(t, os.WriteFile(filepath.Join(bddOnly, ".bdd", "bdd.sqlite"), []byte("SQLite format 3\x00"), 0o600))
	corrupt := makeSource(t, sourceOpts{})
	must(t, os.WriteFile(filepath.Join(corrupt, "board", "db.sqlite"), []byte("not a database at all, really not"), 0o600))
	corruptRuns := makeSource(t, sourceOpts{})
	must(t, os.WriteFile(filepath.Join(corruptRuns, "runs", "db.sqlite"), []byte("damaged SQLite fixture"), 0o600))
	linked := makeSource(t, sourceOpts{})
	external := makeSource(t, sourceOpts{})
	externalBefore := tree(t, external)
	must(t, os.Remove(filepath.Join(linked, "runs", "db.sqlite")))
	must(t, os.Symlink(filepath.Join(external, "runs", "db.sqlite"), filepath.Join(linked, "runs", "db.sqlite")))
	live := makeSource(t, sourceOpts{runs: []string{"running"}})
	busyCLI := makeSource(t, sourceOpts{})
	lock, err := profile.AcquireCLI(busyCLI)
	must(t, err)
	defer lock.Close()
	link := filepath.Join(t.TempDir(), "link")
	good := makeSource(t, sourceOpts{})
	must(t, os.Symlink(good, link))

	for _, tc := range []struct {
		name, path, code string
		status           int
	}{
		{"repo", repo, "source_not_lunar", 422},
		{"bdd", bddOnly, "", 422},
		{"corrupt", corrupt, "source_damaged", 422},
		{"corrupt runs", corruptRuns, "source_damaged", 422},
		{"linked database", linked, "source_unsafe", 422},
		{"live", live, "source_live_runs", 409},
		{"cli", busyCLI, "source_in_use", 409},
		{"managed", active.Root, "source_managed", 422},
		{"profiles", h.layout.Profiles, "source_managed", 422},
		{"parent", filepath.Dir(h.layout.Dir), "source_managed", 422},
		{"inside", filepath.Join(active.Root, "board"), "source_managed", 422},
		{"missing", filepath.Join(t.TempDir(), "nope"), "source_missing", 422},
	} {
		before := map[string]string{}
		if tc.path != "" && !strings.Contains(tc.path, "nope") && tc.name != "parent" {
			before = tree(t, tc.path)
		}
		got := h.choose("Refused "+tc.name, tc.path)
		if got.Code != tc.status || (tc.code != "" && got.str("error") != tc.code) || got.str("message") == "" || got.Body["selection"] != nil {
			t.Errorf("%s: %d %v", tc.name, got.Code, got.Body)
		}
		if len(before) > 0 {
			sameTree(t, before, tree(t, tc.path))
		}
	}
	sameTree(t, externalBefore, tree(t, external))
	if names := boardNames(h); len(names) != 1 || h.c.Active() != active.ID {
		t.Errorf("boards after refusals: %v", names)
	}
	if after := entries(t, h.layout.Profiles); !slices.Equal(profileDirs, after) {
		t.Errorf("profile folders changed: %v → %v", profileDirs, after)
	}
	// A link to a source resolves to it and works.
	if got := h.choose("Through a link", link); got.Code != 200 || got.str("status") != "ready" {
		t.Errorf("link: %d %v", got.Code, got.Body)
	}
}

func TestImportNamesAndCancellation(t *testing.T) {
	h := newImportHarness(t)
	src := makeSource(t, sourceOpts{})
	active := h.c.Active()
	profileDirs := entries(t, h.layout.Profiles)
	var picks atomic.Int32
	h.answer.Store(answerFunc(func(context.Context) (string, error) { picks.Add(1); return src, nil }))
	existing := h.c.Profiles().Profiles[0].Name
	for _, name := range []string{existing, strings.ToUpper(existing), "  " + existing + " "} {
		if got := h.send(`{"action":"choose","name":"` + name + `"}`); got.Code != 409 || got.str("error") != "name_exists" {
			t.Errorf("name %q: %d %v", name, got.Code, got.Body)
		}
	}
	if got := h.send(`{"action":"choose","name":"   "}`); got.Code != 400 || got.str("error") != "invalid_name" {
		t.Errorf("blank: %d %v", got.Code, got.Body)
	}
	if picks.Load() != 0 {
		t.Error("the panel opened for a bad name")
	}
	// Cancelling the panel is not an error and holds nothing.
	h.answer.Store(answerFunc(func(context.Context) (string, error) { return "", folderpick.ErrCancelled }))
	if got := h.send(`{"action":"choose","name":"X"}`); got.Code != 200 || got.str("status") != "cancelled" {
		t.Errorf("cancel: %d %v", got.Code, got.Body)
	}
	// A busy panel is 409 picker_busy, as for Add folder.
	h.answer.Store(answerFunc(func(context.Context) (string, error) { return "", folderpick.ErrBusy }))
	if got := h.send(`{"action":"choose","name":"X"}`); got.Code != 409 || got.str("error") != "picker_busy" {
		t.Errorf("busy: %d %v", got.Code, got.Body)
	}
	for _, body := range []string{`{}`, `{"action":"nope"}`, `not json`} {
		if got := h.send(body); got.Code != 400 {
			t.Errorf("%s: %d", body, got.Code)
		}
	}
	if got := h.send(`{"action":"cancel","selection":"whatever"}`); got.Code != 204 {
		t.Errorf("cancel unknown: %d", got.Code)
	}
	before := tree(t, src)
	ready := h.choose("Cancelled review", src)
	if ready.Code != 200 || ready.str("selection") == "" {
		t.Fatalf("preview: %d %v", ready.Code, ready.Body)
	}
	if got := h.send(`{"action":"cancel","selection":"` + ready.str("selection") + `"}`); got.Code != 204 {
		t.Errorf("cancel preview: %d", got.Code)
	}
	if got := h.send(`{"action":"confirm","selection":"` + ready.str("selection") + `"}`); got.Code != 409 || got.str("error") != "selection_expired" {
		t.Errorf("confirm after cancel: %d %v", got.Code, got.Body)
	}
	sameTree(t, before, tree(t, src))
	if names := boardNames(h); len(names) != 1 || h.c.Active() != active {
		t.Errorf("refusals or cancellation changed the catalog: %v", names)
	}
	if after := entries(t, h.layout.Profiles); !slices.Equal(profileDirs, after) {
		t.Errorf("profile folders changed: %v → %v", profileDirs, after)
	}
}

func TestImportSelectionIsBoundAndSingleUse(t *testing.T) {
	h := newImportHarness(t)
	src := makeSource(t, sourceOpts{})
	ready := h.choose("Once", src)
	sel := ready.str("selection")
	confirm := `{"action":"confirm","selection":"` + sel + `"}`
	// A guess, or a path in place of the token, holds nothing.
	for _, bad := range []string{"", "x", src} {
		if got := h.send(`{"action":"confirm","selection":"` + bad + `"}`); got.Code != 409 || got.str("error") != "selection_expired" {
			t.Errorf("selection %q: %d %v", bad, got.Code, got.Body)
		}
	}
	// Another page, of another board, cannot use it.
	second, err := h.c.Add(context.Background(), "Second")
	must(t, err)
	if _, err := h.c.Activate(second.ID, h.c.Profiles().Generation); err != nil {
		t.Fatal(err)
	}
	other := *h
	other.refresh()
	if got := other.send(confirm); got.Code != 409 || got.str("error") != "selection_expired" {
		t.Errorf("other board: %d %v", got.Code, got.Body)
	}
	// That refused try did not spend it.
	h.refresh()
	h.token, h.session = other.token, other.session
	if got := h.send(confirm); got.Code != 409 {
		t.Errorf("a stale page confirmed: %d %v", got.Code, got.Body)
	}
}

func TestImportSelectionExpiresAndSourceIsRevalidated(t *testing.T) {
	h := newImportHarness(t)
	// Expiry: the importer's clock moves past the time to live.
	src := makeSource(t, sourceOpts{})
	imp := h.importerOf()
	ready := h.choose("Late", src)
	imp.now = func() time.Time { return time.Now().Add(selectionTTL + time.Second) }
	if got := h.send(`{"action":"confirm","selection":"` + ready.str("selection") + `"}`); got.Code != 409 || got.str("error") != "selection_expired" {
		t.Errorf("expired: %d %v", got.Code, got.Body)
	}
	imp.now = time.Now

	// Replaced: another Lunar folder takes the place of the chosen one.
	ready = h.choose("Swapped", src)
	moved := src + ".moved"
	must(t, os.Rename(src, moved))
	replacement := makeSource(t, sourceOpts{yolo: true})
	must(t, os.Rename(replacement, src))
	if got := h.send(`{"action":"confirm","selection":"` + ready.str("selection") + `"}`); got.Code != 409 || got.str("error") != "source_changed" {
		t.Errorf("replaced: %d %v", got.Code, got.Body)
	}

	// Written to since it was inspected.
	src2 := makeSource(t, sourceOpts{})
	ready = h.choose("Written", src2)
	st, err := board.Open(t.Context(), src2)
	must(t, err)
	_, err = st.CreateCard(t.Context(), "alpha", "late card", "")
	must(t, err)
	must(t, st.Close())
	if got := h.send(`{"action":"confirm","selection":"` + ready.str("selection") + `"}`); got.Code != 409 || got.str("error") != "source_changed" {
		t.Errorf("written: %d %v", got.Code, got.Body)
	}

	// Corrupted after the choice.
	src3 := makeSource(t, sourceOpts{})
	ready = h.choose("Corrupted", src3)
	must(t, os.WriteFile(filepath.Join(src3, "runs", "db.sqlite"), []byte("garbage garbage garbage garbage"), 0o600))
	if got := h.send(`{"action":"confirm","selection":"` + ready.str("selection") + `"}`); got.Code < 400 {
		t.Errorf("corrupted: %d %v", got.Code, got.Body)
	}
	if names := boardNames(h); len(names) != 1 {
		t.Errorf("a failed import left boards: %v", names)
	}
	if d := h.strayDirs(); len(d) != 0 {
		t.Errorf("staging left behind: %v", d)
	}
}

func (h *importHarness) importerOf() *importer {
	h.t.Helper()
	// The harness registered the command; reach its importer through a fresh one
	// that shares the clock the test moves.
	imp := &importer{cat: h.cat, layout: h.layout, boards: h.c, picker: h, now: time.Now}
	must(h.t, h.c.Command("import", imp.command))
	return imp
}

func TestImportRepeatNeverMakesASecondCopy(t *testing.T) {
	h := newImportHarness(t)
	src := makeSource(t, sourceOpts{})
	ready, _ := h.importOK("Only once", src)
	if got := h.send(`{"action":"confirm","selection":"` + ready.str("selection") + `"}`); got.Code != 409 {
		t.Errorf("repeat: %d %v", got.Code, got.Body)
	}
	// The same source under the same name is a duplicate; under another name it
	// is a new independent board.
	if got := h.choose("Only once", src); got.Code != 409 || got.str("error") != "name_exists" {
		t.Errorf("duplicate name: %d %v", got.Code, got.Body)
	}
	_, second := h.importOK("Twice", src)
	if second.str("id") == "" || len(boardNames(h)) != 3 {
		t.Errorf("boards: %v", boardNames(h))
	}
}

func TestImportFailureCleansUpAndKeepsTheCurrentBoard(t *testing.T) {
	h := newImportHarness(t)
	before0 := h.c.Active()
	src := makeSource(t, sourceOpts{})
	srcTree := tree(t, src)
	ready := h.choose("Full disk", src)
	// The place for new boards stops accepting them, as a full disk does.
	must(t, os.Chmod(h.layout.Profiles, 0o500))
	defer os.Chmod(h.layout.Profiles, 0o700)
	got := h.send(`{"action":"confirm","selection":"` + ready.str("selection") + `"}`)
	must(t, os.Chmod(h.layout.Profiles, 0o700))
	if got.Code != 500 || got.str("error") != "import_failed" {
		t.Errorf("failure: %d %v", got.Code, got.Body)
	}
	if h.c.Active() != before0 || len(boardNames(h)) != 1 {
		t.Errorf("current board changed: %v", boardNames(h))
	}
	if d := h.strayDirs(); len(d) != 0 {
		t.Errorf("staging left behind: %v", d)
	}
	list, err := h.cat.List()
	must(t, err)
	if len(list) != 1 {
		t.Errorf("catalog: %v", list)
	}
	sameTree(t, srcTree, tree(t, src))
	// And the same folder can be imported afterwards: nothing was spent.
	h.importOK("Full disk", src)
}

func TestImportCancelledWhilePanelIsOpen(t *testing.T) {
	h := newImportHarness(t)
	entered := make(chan struct{})
	h.answer.Store(answerFunc(func(ctx context.Context) (string, error) {
		close(entered)
		<-ctx.Done()
		return "", ctx.Err()
	}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "http://127.0.0.1/api/desktop/profiles/commands/import", strings.NewReader(`{"action":"choose","name":"Gone"}`)).WithContext(ctx)
		req.Header.Set(bindingHeader, h.token)
		req.Header.Set("X-Lunar-Session", h.session)
		h.c.ServeHTTP(rec, req)
		done <- rec
	}()
	<-entered
	// A second import meanwhile is refused, not queued.
	if got := h.send(`{"action":"choose","name":"Other"}`); got.Code != 409 || got.str("error") != "import_busy" {
		t.Errorf("second import: %d %v", got.Code, got.Body)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the request did not end when cancelled")
	}
	if len(boardNames(h)) != 1 {
		t.Error("a board appeared")
	}
	// Free again afterwards.
	if got := h.send(`{"action":"cancel","selection":"x"}`); got.Code != 204 {
		t.Errorf("after cancel: %d", got.Code)
	}
}

func TestImportLeavesAnUnrelatedBoardRunning(t *testing.T) {
	h := newImportHarness(t)
	other, err := h.c.Add(context.Background(), "Unrelated")
	must(t, err)
	src := makeSource(t, sourceOpts{})
	_, done := h.importOK("Newcomer", src)
	for _, id := range []string{other.ID, done.str("id")} {
		if st := status(t, h.c, id); st.State != string(stateRunning) {
			t.Errorf("%s: %s %v", st.Name, st.State, st.Err)
		}
	}
	lease, err := h.c.Acquire(other.ID)
	if err != nil {
		t.Fatal(err)
	}
	lease.Release()
}

func TestImportRefusesAWriteThatRestoresSizeAndTime(t *testing.T) {
	h := newImportHarness(t)
	src := makeSource(t, sourceOpts{})
	ready := h.choose("Sneaky", src)
	if ready.Body["settings"].(map[string]any)["yolo"] != false {
		t.Fatalf("preview: %v", ready.Body)
	}
	db := filepath.Join(src, "board", "db.sqlite")
	fi, err := os.Stat(db)
	must(t, err)
	st, err := board.Open(t.Context(), src)
	must(t, err)
	must(t, st.SetPermissionMode(t.Context(), board.ModeYOLO))
	must(t, st.Close())
	must(t, os.Chtimes(db, fi.ModTime(), fi.ModTime()))
	got := h.send(`{"action":"confirm","selection":"` + ready.str("selection") + `"}`)
	if got.Code != 409 || got.str("error") != "source_changed" {
		t.Errorf("YOLO written after the choice: %d %v", got.Code, got.Body)
	}
	if len(boardNames(h)) != 1 || len(h.strayDirs()) != 0 {
		t.Errorf("boards %v, stray %v", boardNames(h), h.strayDirs())
	}
}

func TestImportSelectionDoesNotSurviveActivationChanges(t *testing.T) {
	h := newImportHarness(t)
	first := h.c.Active()
	src := makeSource(t, sourceOpts{})
	ready := h.choose("Round trip", src)
	confirm := `{"action":"confirm","selection":"` + ready.str("selection") + `"}`
	second, err := h.c.Add(context.Background(), "Second")
	must(t, err)
	_, err = h.c.Activate(second.ID, h.c.Profiles().Generation)
	must(t, err)
	_, err = h.c.Activate(first, h.c.Profiles().Generation)
	must(t, err)
	// A fresh page of the first board again: same board, newer generation.
	h.refresh()
	if got := h.send(confirm); got.Code != 409 || got.str("error") != "selection_expired" {
		t.Errorf("A→B→A confirm: %d %v", got.Code, got.Body)
	}
	if len(boardNames(h)) != 2 {
		t.Errorf("boards: %v", boardNames(h))
	}
}

func TestImportEmptyCancelKeepsTheSelectionAndOthersCannotCancelIt(t *testing.T) {
	h := newImportHarness(t)
	src := makeSource(t, sourceOpts{})
	ready := h.choose("Kept", src)
	if got := h.send(`{"action":"cancel","selection":""}`); got.Code != 204 {
		t.Fatalf("empty cancel: %d", got.Code)
	}
	if got := h.send(`{"action":"cancel"}`); got.Code != 204 {
		t.Fatalf("missing cancel: %d", got.Code)
	}
	if got := h.send(`{"action":"confirm","selection":"` + ready.str("selection") + `"}`); got.Code != 201 {
		t.Errorf("confirm after empty cancels: %d %v", got.Code, got.Body)
	}
}

func TestImportStuckRollbackIsRetriedBeforeTheNextStep(t *testing.T) {
	h := newImportHarness(t)
	imp := h.importerOf()
	res, err := h.cat.Reserve("Abandoned")
	must(t, err)
	must(t, os.Chmod(h.layout.Dir, 0o500))
	imp.rollback(res)
	must(t, os.Chmod(h.layout.Dir, 0o700))
	if err := h.cat.CheckName("Abandoned"); !errors.Is(err, profile.ErrDuplicate) {
		t.Fatalf("name freed while writes failed: %v", err)
	}
	// The next choose settles it first.
	h.choosing("")
	h.send(`{"action":"choose","name":"Next"}`)
	if err := h.cat.CheckName("Abandoned"); err != nil {
		t.Errorf("name still taken after writes resumed: %v", err)
	}
}

// A quit that comes between publication and registration must leave the catalog
// and the coordinator agreeing, and the person with the board's identity.
func TestImportQuitAfterPublicationStillRegistersTheBoard(t *testing.T) {
	h := newImportHarness(t)
	src := makeSource(t, sourceOpts{})
	ready := h.choose("Late", src)
	if ready.Code != 200 {
		t.Fatalf("choose: %d %v", ready.Code, ready.Body)
	}
	h.c.opMu.Lock()
	held := true
	defer func() {
		if held {
			h.c.opMu.Unlock()
		}
	}()
	done := make(chan reply, 1)
	go func() { done <- h.send(`{"action":"confirm","selection":"` + ready.str("selection") + `"}`) }()
	var id string
	waitFor(t, func() bool {
		boards, _ := h.cat.List()
		for _, b := range boards {
			if b.Name == "Late" {
				id = b.ID
			}
		}
		return id != ""
	})
	go h.c.Stop()
	waitFor(t, h.c.isClosing)
	h.c.opMu.Unlock()
	held = false
	got := <-done
	if got.Code != 201 || got.str("id") != id || got.str("name") != "Late" || got.str("reason") != "quitting" {
		t.Fatalf("confirm: %d %v", got.Code, got.Body)
	}
	found := false
	for _, p := range h.c.Profiles().Profiles {
		found = found || p.ID == id
	}
	if !found {
		t.Error("published board missing from the profile list")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatal("condition not reached")
}
