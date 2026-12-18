package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/desktopstate"
	"github.com/apogeedev/lunar/internal/folderpick"
	"github.com/apogeedev/lunar/internal/profile"
	_ "modernc.org/sqlite"
)

// exportHarness is the importHarness with the export command registered.
type exportHarness struct {
	*importHarness
	ex *exporter
}

func newExportHarness(t *testing.T) *exportHarness {
	t.Helper()
	h := newImportHarness(t)
	ex := newExporter(h.c, h.cat, h.layout, h)
	must(t, h.c.Command("export", ex.command))
	return &exportHarness{h, ex}
}

func (h *exportHarness) sendExport(body string) reply {
	h.t.Helper()
	rec := call(h.c, "POST", "/api/desktop/profiles/commands/export", h.token, body, "X-Lunar-Session", h.session)
	out := reply{Code: rec.Code}
	json.Unmarshal(rec.Body.Bytes(), &out.Body)
	return out
}

func (h *exportHarness) chooseExport(id, parent string, saved bool) reply {
	h.t.Helper()
	h.choosing(parent)
	return h.sendExport(`{"action":"choose","profile":"` + id + `","saved":` + boolText(saved) + `}`)
}

func boolText(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func (h *exportHarness) confirmExport(ready reply, saved bool) reply {
	h.t.Helper()
	return h.sendExport(`{"action":"confirm","selection":"` + ready.str("selection") + `","saved":` + boolText(saved) + `}`)
}

// exportOK exports the board id into parent and returns the answer of confirm.
func (h *exportHarness) exportOK(id, parent string) (reply, reply) {
	h.t.Helper()
	ready := h.chooseExport(id, parent, true)
	if ready.Code != 200 || ready.str("status") != "ready" {
		h.t.Fatalf("choose: %d %v", ready.Code, ready.Body)
	}
	done := h.confirmExport(ready, true)
	if done.Code != 201 {
		h.t.Fatalf("confirm: %d %v", done.Code, done.Body)
	}
	return ready, done
}

func (h *exportHarness) other(name string) profile.Board {
	h.t.Helper()
	b, err := h.c.Add(context.Background(), name)
	must(h.t, err)
	return b
}

// entries lists a folder's direct entries.
func entries(t *testing.T, dir string) []string {
	t.Helper()
	list, err := os.ReadDir(dir)
	must(t, err)
	var out []string
	for _, e := range list {
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}

// files lists every path below root.
func files(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	for p := range tree(t, root) {
		out = append(out, filepath.ToSlash(p))
	}
	sort.Strings(out)
	return out
}

func saveDraft(t *testing.T, h *exportHarness, text string) {
	t.Helper()
	page := call(h.c, "POST", "/api/desktop/state/open", h.token, "", "X-Lunar-Session", h.session)
	var opened struct{ Page int64 }
	if page.Code != 200 || json.Unmarshal(page.Body.Bytes(), &opened) != nil {
		t.Fatalf("open page: %d %s", page.Code, page.Body)
	}
	body, _ := json.Marshal(map[string]any{"kind": "draft", "id": "c1", "value": map[string]string{"text": text}, "page": opened.Page, "seq": 1})
	if rec := call(h.c, "PUT", "/api/desktop/state", h.token, string(body), "X-Lunar-Session", h.session); rec.Code != 204 {
		t.Fatalf("save draft: %d %s", rec.Code, rec.Body)
	}
}

func draftOf(t *testing.T, root string) string {
	t.Helper()
	d, err := desktopstate.Open(t.Context(), root)
	must(t, err)
	defer d.Close()
	_, records, err := d.OpenPage(t.Context())
	must(t, err)
	for _, r := range records {
		if r.Kind == desktopstate.Draft && r.ID == "c1" {
			var v struct{ Text string }
			must(t, json.Unmarshal(r.Value, &v))
			return v.Text
		}
	}
	return ""
}

func TestExportInactiveAndActiveProfileMakeFreshFolders(t *testing.T) {
	h := newExportHarness(t)
	active := h.c.Active()
	b := h.other("Side work")
	// The other board has a card; the shown one has a draft.
	app := openedApp(t, h.c, b.ID)
	_, err := app.Board.CreateProject(t.Context(), "Beta")
	must(t, err)
	_, err = app.Board.CreateCard(t.Context(), "beta", "Side card", "")
	must(t, err)
	saveDraft(t, h, "unsent ✓")
	appBefore := openedApp(t, h.c, active)
	gen := h.c.Profiles().Generation
	parent := t.TempDir()

	ready, done := h.exportOK(b.ID, parent)
	want := filepath.Join(canon(t, parent), "Lunar export - Side work")
	if ready.str("destination") != want || ready.str("parent") != canon(t, parent) || done.str("path") != want {
		t.Errorf("destination %q parent %q path %q, want %q", ready.str("destination"), ready.str("parent"), done.str("path"), want)
	}
	if got := files(t, want); !slices.Equal(got, []string{".", ".bdd", ".bdd/bdd.sqlite", "board", "board/db.sqlite", "desktop", "desktop/db.sqlite", "runs", "runs/db.sqlite"}) {
		t.Errorf("exported folder: %v", got)
	}
	if e := entries(t, parent); !slices.Equal(e, []string{"Lunar export - Side work"}) {
		t.Errorf("parent has %v", e)
	}
	if fi, _ := os.Stat(want); fi.Mode().Perm()&0o077 != 0 {
		t.Errorf("exported folder is %v", fi.Mode())
	}
	// Copy only: nothing is registered, nothing is switched.
	if len(boardNames(h.importHarness)) != 2 || h.c.Active() != active || h.c.Profiles().Generation != gen {
		t.Errorf("boards %v active %q generation %d", boardNames(h.importHarness), h.c.Active(), h.c.Profiles().Generation)
	}

	// The current profile too, with its unsent text, on the same session and the
	// same running application.
	ready, done = h.exportOK(active, parent)
	root := done.str("path")
	if ready.str("destination") != filepath.Join(canon(t, parent), "Lunar export - Default") || draftOf(t, root) != "unsent ✓" {
		t.Errorf("current profile: %v draft %q", ready.Body, draftOf(t, root))
	}
	if st := status(t, h.c, active); st.State != string(stateRunning) || st.Quiesced || !st.Active {
		t.Errorf("current board: %+v", st)
	}
	if openedApp(t, h.c, active) != appBefore {
		t.Error("the board was reopened")
	}
	rec := call(h.c, "GET", "/api/settings", h.token, "", "X-Lunar-Session", h.session)
	if rec.Code != 200 {
		t.Errorf("the page lost its session or binding: %d %s", rec.Code, rec.Body)
	}
	// What was exported can be imported again, drafts included.
	h.importOK("Back", root)
	if len(boardNames(h.importHarness)) != 3 {
		t.Errorf("boards %v", boardNames(h.importHarness))
	}
	// The same folder name is taken now: a suffix is added.
	h.choosing(parent)
	again := h.sendExport(`{"action":"choose","profile":"` + b.ID + `","saved":false}`)
	if again.str("destination") != filepath.Join(canon(t, parent), "Lunar export - Side work 2") {
		t.Errorf("second destination %q", again.str("destination"))
	}
}

func TestExportIsIndependentAndTheCLIServesIt(t *testing.T) {
	h := newExportHarness(t)
	b := h.other("For the CLI")
	app := openedApp(t, h.c, b.ID)
	_, err := app.Board.CreateProject(t.Context(), "Gamma")
	must(t, err)
	_, err = app.Board.CreateCard(t.Context(), "gamma", "Exported card", "details")
	must(t, err)
	parent := t.TempDir()
	_, done := h.exportOK(b.ID, parent)
	root := done.str("path")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out, in := io.Pipe()
	ended := make(chan error, 1)
	go func() {
		err := run(ctx, []string{"-addr", "127.0.0.1:0", "-data", root}, in, io.Discard)
		in.CloseWithError(err)
		ended <- err
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	url, ok := strings.CutPrefix(strings.TrimSpace(line), "Lunar Overview ")
	if !ok || !strings.HasPrefix(url, "http://127.0.0.1:") {
		t.Fatalf("ready line %q", line)
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	res, err := client.Get(url + "api/board")
	must(t, err)
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(body), "Exported card") {
		t.Fatalf("the CLI did not serve the export: %d %s", res.StatusCode, body)
	}
	// An edit in the CLI does not reach the profile, and one in the profile does
	// not reach the folder.
	req, _ := http.NewRequest("POST", url+"api/cards", strings.NewReader(`{"project":"gamma","prompt":"Only in the CLI"}`))
	req.Header.Set("Content-Type", "application/json")
	res, err = client.Do(req)
	must(t, err)
	res.Body.Close()
	if res.StatusCode != 201 {
		t.Fatalf("edit in the CLI: %d", res.StatusCode)
	}
	_, err = app.Board.CreateCard(t.Context(), "gamma", "Only in the profile", "")
	must(t, err)
	cancel()
	if err := <-ended; err != nil {
		t.Fatal(err)
	}
	st, err := board.Open(t.Context(), root)
	must(t, err)
	defer st.Close()
	cards := boardText(t, st)
	if strings.Contains(cards, "Only in the profile") || !strings.Contains(cards, "Exported card") || !strings.Contains(cards, "Only in the CLI") {
		t.Errorf("the folder holds %s", cards)
	}
	if mine := boardText(t, app.Board); strings.Contains(mine, "Only in the CLI") {
		t.Errorf("the CLI's edit reached the profile: %s", mine)
	}
}

// boardText is the board of a store as JSON, for what it holds.
func boardText(t *testing.T, st *board.Store) string {
	t.Helper()
	b, err := st.Read(t.Context())
	must(t, err)
	out, err := json.Marshal(b)
	must(t, err)
	return string(out)
}

func TestExportOfTheCurrentProfileNeedsItsSavedText(t *testing.T) {
	h := newExportHarness(t)
	active := h.c.Active()
	b := h.other("Other")
	parent := t.TempDir()
	// Pending, failed or too large saves: the page says it is not saved.
	got := h.chooseExport(active, parent, false)
	if got.Code != 409 || got.str("error") != "unsaved_changes" || got.Body["retry"] != true {
		t.Errorf("choose unsaved: %d %v", got.Code, got.Body)
	}
	ready := h.chooseExport(active, parent, true)
	if got := h.confirmExport(ready, false); got.Code != 409 || got.str("error") != "unsaved_changes" {
		t.Errorf("confirm unsaved: %d %v", got.Code, got.Body)
	}
	if len(entries(t, parent)) != 0 || status(t, h.c, active).Quiesced {
		t.Errorf("refusal changed things: %v", entries(t, parent))
	}
	// The selection survives a refusal that the person can fix: save, confirm.
	if got := h.confirmExport(ready, true); got.Code != 201 {
		t.Errorf("confirm after saving: %d %v", got.Code, got.Body)
	}
	// Another board has no page open: nothing to flush.
	if got := h.chooseExport(b.ID, parent, false); got.Code != 200 {
		t.Errorf("other profile: %d %v", got.Code, got.Body)
	}
}

func TestExportRapidEditThenExportKeepsTheLastText(t *testing.T) {
	h := newExportHarness(t)
	active := h.c.Active()
	saveDraft(t, h, "first")
	parent := t.TempDir()
	ready := h.chooseExport(active, parent, true)
	// A request of the board still in flight when the export starts is let end:
	// the board is held back only then, and the copy has what it saved.
	lease, err := h.c.Acquire(active)
	must(t, err)
	result := make(chan reply, 1)
	go func() { result <- h.confirmExport(ready, true) }()
	eventually(t, "the export holds the board", func() bool { return status(t, h.c, active).Quiesced })
	select {
	case got := <-result:
		t.Fatalf("the export did not wait for the request: %d %v", got.Code, got.Body)
	case <-time.After(100 * time.Millisecond):
	}
	// Its edit is made as the request ends, and is the last one.
	app := openedApp0(t, h.c, active)
	page, _, err := app.State.OpenPage(t.Context())
	must(t, err)
	must(t, app.State.Save(t.Context(), desktopstate.Change{Record: desktopstate.Record{Kind: desktopstate.Draft, ID: "c1",
		Value: []byte(`{"text":"last"}`)}, Page: page, Seq: 1}))
	lease.Release()
	got := <-result
	if got.Code != 201 {
		t.Fatalf("confirm: %d %v", got.Code, got.Body)
	}
	if draftOf(t, got.str("path")) != "last" {
		t.Errorf("exported draft %q", draftOf(t, got.str("path")))
	}
}

// openedApp0 is openedApp without a lease, for a board that is held.
func openedApp0(t *testing.T, c *coordinator, id string) *application {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.slots[id].svc.app
}

func TestExportRefusesLiveRunsAndSucceedsOnceTheyEnd(t *testing.T) {
	h := newExportHarness(t)
	b := h.other("Busy agents")
	parent := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(b.Root, "runs", "db.sqlite")+"?_pragma=busy_timeout(5000)")
	must(t, err)
	defer db.Close()
	_, err = db.Exec(`INSERT INTO runs(id, card_id, cwd, runtime, model, effort, mode, state, end_reason, disconnected, socket,
		server_pid, server_started, session_id, pane_id, pane_pid, runtime_session, created_at, ended_at)
		VALUES ('live-1', 'c1', '/tmp', 'claude', 'm', 'e', 'auto', 'idle', '', 0, '/tmp/none', 42, 's', '$1', '%1', 43, 'rs', 1000, 0)`)
	must(t, err)
	ready := h.chooseExport(b.ID, parent, false)
	if ready.Code != 200 {
		t.Fatalf("choose: %d %v", ready.Code, ready.Body)
	}
	got := h.confirmExport(ready, false)
	if got.Code != 409 || got.str("error") != "profile_live_runs" || got.Body["retry"] != true {
		t.Fatalf("live run: %d %v", got.Code, got.Body)
	}
	if len(entries(t, parent)) != 0 || status(t, h.c, b.ID).Quiesced {
		t.Errorf("a refusal left %v or held the board", entries(t, parent))
	}
	// The board is used as before.
	lease, err := h.c.Acquire(b.ID)
	must(t, err)
	lease.Release()
	_, err = db.Exec(`UPDATE runs SET state = 'ended', end_reason = 'exited', ended_at = 2000`)
	must(t, err)
	if got := h.confirmExport(ready, false); got.Code != 201 {
		t.Errorf("after the run ended: %d %v", got.Code, got.Body)
	}
}

func TestExportRefusesUnsafeDestinations(t *testing.T) {
	h := newExportHarness(t)
	active := h.c.Active()
	b := h.other("Second")
	active0, _ := h.cat.Active()
	inRoot := filepath.Join(active0.Root, "board")
	alias := filepath.Join(t.TempDir(), "alias")
	must(t, os.Symlink(active0.Root, alias))
	aliasInside := filepath.Join(t.TempDir(), "alias-in")
	must(t, os.Symlink(inRoot, aliasInside))
	file := filepath.Join(t.TempDir(), "file")
	must(t, os.WriteFile(file, nil, 0o600))
	cases := map[string]struct{ path, code string }{
		"profiles folder":   {h.layout.Profiles, "destination_managed"},
		"app folder":        {h.layout.Dir, "destination_managed"},
		"a board's root":    {active0.Root, "destination_managed"},
		"the other board":   {b.Root, "destination_managed"},
		"inside a board":    {inRoot, "destination_managed"},
		"alias of a root":   {alias, "destination_managed"},
		"alias inside root": {aliasInside, "destination_managed"},
		"missing":           {filepath.Join(t.TempDir(), "gone"), "destination_invalid"},
		"a file":            {file, "destination_invalid"},
		"relative":          {"relative/path", "destination_invalid"},
	}
	for name, tc := range cases {
		got := h.chooseExport(active, tc.path, true)
		if got.Code < 400 || got.str("error") != tc.code {
			t.Errorf("%s: %d %v", name, got.Code, got.Body)
		}
	}
	// What is allowed: a folder that merely holds the app's folder.
	if got := h.chooseExport(active, filepath.Dir(h.layout.Dir), true); got.Code != 200 {
		t.Errorf("the folder above the app: %d %v", got.Code, got.Body)
	}
	for _, p := range []string{h.layout.Dir, h.layout.Profiles} {
		for _, e := range entries(t, p) {
			if strings.HasPrefix(e, ".lunar-transfer") || strings.HasPrefix(e, "Lunar export") {
				t.Errorf("%s holds %s", p, e)
			}
		}
	}
	// A cancelled panel is not an error.
	h.answer.Store(answerFunc(func(context.Context) (string, error) { return "", folderpick.ErrCancelled }))
	if got := h.sendExport(`{"action":"choose","profile":"` + active + `","saved":true}`); got.Code != 200 || got.str("status") != "cancelled" {
		t.Errorf("cancelled: %d %v", got.Code, got.Body)
	}
	if got := h.sendExport(`{"action":"choose","profile":"nope","saved":true}`); got.Code != 404 {
		t.Errorf("unknown profile: %d %v", got.Code, got.Body)
	}
	if got := h.sendExport(`{"action":"nonsense"}`); got.Code != 400 {
		t.Errorf("bad action: %d %v", got.Code, got.Body)
	}
}

func TestExportNeverOverwritesOrFollowsLinks(t *testing.T) {
	h := newExportHarness(t)
	b := h.other("Name")
	parent := t.TempDir()
	// The suggested name is taken by a real folder and by a dangling link.
	must(t, os.Mkdir(filepath.Join(parent, "Lunar export - Name"), 0o700))
	must(t, os.WriteFile(filepath.Join(parent, "Lunar export - Name", "keep"), []byte("mine"), 0o600))
	must(t, os.Symlink(filepath.Join(parent, "nowhere"), filepath.Join(parent, "Lunar export - Name 2")))
	ready := h.chooseExport(b.ID, parent, false)
	if ready.str("destination") != filepath.Join(canon(t, parent), "Lunar export - Name 3") {
		t.Fatalf("destination %q", ready.str("destination"))
	}
	// Someone makes that name between the choice and the confirmation.
	must(t, os.Mkdir(ready.str("destination"), 0o700))
	got := h.confirmExport(ready, false)
	if got.Code != 409 || got.str("error") != "destination_exists" {
		t.Errorf("collision: %d %v", got.Code, got.Body)
	}
	if e := entries(t, ready.str("destination")); len(e) != 0 {
		t.Errorf("the existing folder was changed: %v", e)
	}
	if _, err := os.Lstat(filepath.Join(parent, "nowhere")); err == nil {
		t.Error("a link was followed")
	}
	for _, e := range entries(t, parent) {
		if strings.HasPrefix(e, ".") {
			t.Errorf("leftover %s", e)
		}
	}
	// A parent replaced after the choice is not the one that was shown.
	ready = h.chooseExport(b.ID, parent, false)
	moved := parent + "-moved"
	must(t, os.Rename(parent, moved))
	must(t, os.Mkdir(parent, 0o700))
	if got := h.confirmExport(ready, false); got.Code != 409 || got.str("error") != "destination_changed" {
		t.Errorf("replaced parent: %d %v", got.Code, got.Body)
	}
}

func TestSafeExportName(t *testing.T) {
	for in, want := range map[string]string{
		"Lunar export - Work":        "Lunar export - Work",
		"Lunar export - ../../etc":   "Lunar export - .-.-etc",
		"Lunar export - a/b\\c:d":    "Lunar export - a-b-c-d",
		"  .hidden":                  "hidden",
		"":                           "Lunar export",
		"...":                        "Lunar export",
		"Lunar export - \x00nul\n":   "Lunar export - -nul-",
		"Lunar export - Ünïcode ✓":   "Lunar export - Ünïcode -",
		strings.Repeat("x", 500):     strings.Repeat("x", maxBaseName),
		"Lunar export - trailing. .": "Lunar export - trailing",
	} {
		got := safeName(in)
		if got != want {
			t.Errorf("safeName(%q) = %q, want %q", in, got, want)
		}
		if strings.ContainsAny(got, "/\\\x00") || strings.HasPrefix(got, ".") || strings.Contains(got, "..") {
			t.Errorf("safeName(%q) = %q is not safe", in, got)
		}
	}
}

func TestExportHoldsTheBoardBackDuringTheCopyAndLetsItGoAfter(t *testing.T) {
	h := newExportHarness(t)
	active := h.c.Active()
	other := h.other("Unrelated agents")
	parent := t.TempDir()
	var during struct {
		launch, settings, state int
		quiesced                bool
		unrelated               bool
	}
	h.ex.inCopy = func(context.Context) error {
		// A launch, a request and a draft save, all meant for the board that is
		// being copied, wait outside as the board is in maintenance.
		during.launch = call(h.c, "POST", "/api/cards/c1/runs", h.token, `{}`, "X-Lunar-Session", h.session).Code
		during.settings = call(h.c, "GET", "/api/settings", h.token, "", "X-Lunar-Session", h.session).Code
		during.state = call(h.c, "POST", "/api/desktop/state/open", h.token, "", "X-Lunar-Session", h.session).Code
		during.quiesced = status(t, h.c, active).Quiesced
		lease, err := h.c.Acquire(other.ID)
		during.unrelated = err == nil
		if err == nil {
			lease.Release()
		}
		return nil
	}
	h.exportOK(active, parent)
	if during.launch != 503 || during.settings != 503 || during.state != 503 || !during.quiesced || !during.unrelated {
		t.Errorf("during the copy: %+v", during)
	}
	// Afterwards the board answers, and its loops run again.
	rec := call(h.c, "GET", "/api/settings", h.token, "", "X-Lunar-Session", h.session)
	if rec.Code != 200 {
		t.Errorf("after: %d %s", rec.Code, rec.Body)
	}
	app := openedApp(t, h.c, active)
	if app.gate.held {
		t.Error("the loops are still held")
	}
}

func TestExportWaitsForRequestsInFlightAndReportsBusyBoards(t *testing.T) {
	old := exportQuiesce
	exportQuiesce = 150 * time.Millisecond
	defer func() { exportQuiesce = old }()
	h := newExportHarness(t)
	b := h.other("Slow requests")
	parent := t.TempDir()
	lease, err := h.c.Acquire(b.ID)
	must(t, err)
	ready := h.chooseExport(b.ID, parent, false)
	got := h.confirmExport(ready, false)
	if got.Code != 409 || got.str("error") != "profile_busy" || got.Body["retry"] != true {
		t.Fatalf("busy: %d %v", got.Code, got.Body)
	}
	if status(t, h.c, b.ID).Quiesced {
		t.Error("the board stayed held after the refusal")
	}
	if len(entries(t, parent)) != 0 {
		t.Errorf("left %v", entries(t, parent))
	}
	// Maintenance of another kind has the board: the same answer.
	lease.Release()
	m, err := h.c.Quiesce(t.Context(), b.ID)
	must(t, err)
	if got := h.confirmExport(ready, false); got.Code != 409 || got.str("error") != "profile_busy" {
		t.Errorf("in maintenance: %d %v", got.Code, got.Body)
	}
	m.Resume()
	// A repeat of the confirmation, with the selection kept, makes one copy.
	if got := h.confirmExport(ready, false); got.Code != 201 {
		t.Errorf("retry: %d %v", got.Code, got.Body)
	}
	if got := h.confirmExport(ready, false); got.Code != 409 || got.str("error") != "selection_expired" {
		t.Errorf("repeat after success: %d %v", got.Code, got.Body)
	}
	if e := entries(t, parent); len(e) != 1 {
		t.Errorf("parent has %v", e)
	}
}

func TestExportFailureHalfwayLeavesNothingAndTheBoardUsable(t *testing.T) {
	h := newExportHarness(t)
	active := h.c.Active()
	parent := t.TempDir()
	boom := errors.New("the disk went away")
	var fail atomic.Bool
	fail.Store(true)
	h.ex.inCopy = func(context.Context) error {
		if fail.Load() {
			return boom
		}
		return nil
	}
	ready := h.chooseExport(active, parent, true)
	got := h.confirmExport(ready, true)
	if got.Code != 500 || got.str("error") != "export_failed" || got.Body["retry"] != true {
		t.Fatalf("failure: %d %v", got.Code, got.Body)
	}
	if len(entries(t, parent)) != 0 {
		t.Errorf("left behind: %v", entries(t, parent))
	}
	if app := openedApp(t, h.c, active); app.gate.held || status(t, h.c, active).Quiesced {
		t.Error("the board stayed held")
	}
	if rec := call(h.c, "GET", "/api/settings", h.token, "", "X-Lunar-Session", h.session); rec.Code != 200 {
		t.Errorf("board unusable: %d", rec.Code)
	}
	// Retry with the same selection, now that it works.
	fail.Store(false)
	if got := h.confirmExport(ready, true); got.Code != 201 {
		t.Errorf("retry: %d %v", got.Code, got.Body)
	}
	if len(entries(t, parent)) != 1 {
		t.Errorf("parent has %v", entries(t, parent))
	}
}

func TestExportToAFolderThatCannotBeWrittenIsRetryable(t *testing.T) {
	h := newExportHarness(t)
	b := h.other("Perm")
	parent := t.TempDir()
	ready := h.chooseExport(b.ID, parent, false)
	must(t, os.Chmod(parent, 0o500))
	defer os.Chmod(parent, 0o700)
	got := h.confirmExport(ready, false)
	must(t, os.Chmod(parent, 0o700))
	if got.Code != 422 || got.str("error") != "destination_not_writable" || got.Body["retry"] != true {
		t.Fatalf("read-only: %d %v", got.Code, got.Body)
	}
	if len(entries(t, parent)) != 0 || status(t, h.c, b.ID).Quiesced {
		t.Errorf("left %v", entries(t, parent))
	}
	if got := h.confirmExport(ready, false); got.Code != 201 {
		t.Errorf("retry: %d %v", got.Code, got.Body)
	}
}

func TestExportCancelledWhileCopyingStopsAndReleases(t *testing.T) {
	h := newExportHarness(t)
	b := h.other("Cancel me")
	parent := t.TempDir()
	ready := h.chooseExport(b.ID, parent, false)
	ctx, cancel := context.WithCancel(context.Background())
	h.ex.inCopy = func(run context.Context) error {
		cancel()
		<-run.Done()
		return run.Err()
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "http://127.0.0.1/api/desktop/profiles/commands/export",
		strings.NewReader(`{"action":"confirm","selection":"`+ready.str("selection")+`","saved":false}`)).WithContext(ctx)
	req.Header.Set(bindingHeader, h.token)
	req.Header.Set("X-Lunar-Session", h.session)
	h.c.ServeHTTP(rec, req)
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 409 || out["error"] != "cancelled" {
		t.Errorf("cancelled: %d %v", rec.Code, out)
	}
	if len(entries(t, parent)) != 0 || status(t, h.c, b.ID).Quiesced || openedApp(t, h.c, b.ID).gate.held {
		t.Errorf("left %v or held", entries(t, parent))
	}
}

func TestExportWhileOnePanelIsOpenAndSelectionRules(t *testing.T) {
	h := newExportHarness(t)
	active := h.c.Active()
	entered := make(chan struct{})
	h.answer.Store(answerFunc(func(ctx context.Context) (string, error) {
		close(entered)
		<-ctx.Done()
		return "", ctx.Err()
	}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "http://127.0.0.1/api/desktop/profiles/commands/export",
			strings.NewReader(`{"action":"choose","profile":"`+active+`","saved":true}`)).WithContext(ctx)
		req.Header.Set(bindingHeader, h.token)
		req.Header.Set("X-Lunar-Session", h.session)
		h.c.ServeHTTP(rec, req)
	}()
	<-entered
	// While the panel waits the page's board is not held, and a second export is
	// refused rather than queued.
	if rec := call(h.c, "GET", "/api/settings", h.token, "", "X-Lunar-Session", h.session); rec.Code != 200 {
		t.Errorf("board held by the open panel: %d", rec.Code)
	}
	if got := h.sendExport(`{"action":"choose","profile":"` + active + `","saved":true}`); got.Code != 409 || got.str("error") != "export_busy" {
		t.Errorf("second: %d %v", got.Code, got.Body)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the request did not end")
	}

	// A selection is for the page that chose it, once, and expires.
	parent := t.TempDir()
	ready := h.chooseExport(active, parent, true)
	if got := h.sendExport(`{"action":"confirm","selection":"wrong","saved":true}`); got.Code != 409 || got.str("error") != "selection_expired" {
		t.Errorf("wrong token: %d %v", got.Code, got.Body)
	}
	if got := h.sendExport(`{"action":"cancel","selection":"` + ready.str("selection") + `"}`); got.Code != 204 {
		t.Errorf("cancel: %d", got.Code)
	}
	if got := h.confirmExport(ready, true); got.Code != 409 || got.str("error") != "selection_expired" {
		t.Errorf("after cancel: %d %v", got.Code, got.Body)
	}
	ready = h.chooseExport(active, parent, true)
	h.ex.now = func() time.Time { return time.Now().Add(3 * time.Minute) }
	if got := h.confirmExport(ready, true); got.Code != 409 || got.str("error") != "selection_expired" {
		t.Errorf("expired: %d %v", got.Code, got.Body)
	}
	if len(entries(t, parent)) != 0 {
		t.Errorf("left %v", entries(t, parent))
	}
}

func TestExportOfTheShownBoardAfterASwitchIsAStalePage(t *testing.T) {
	h := newExportHarness(t)
	active := h.c.Active()
	b := h.other("Switched to")
	parent := t.TempDir()
	ready := h.chooseExport(active, parent, true)
	_, err := h.c.Activate(b.ID, h.c.Profiles().Generation)
	must(t, err)
	// The old page has no claim any more, and nothing was copied.
	if got := h.confirmExport(ready, true); got.Code != 409 || got.str("error") != "stale_profile" {
		t.Errorf("stale page: %d %v", got.Code, got.Body)
	}
	if len(entries(t, parent)) != 0 {
		t.Errorf("left %v", entries(t, parent))
	}
}

func TestExportKeepsOtherBoardsLoopsRunning(t *testing.T) {
	h := newExportHarness(t)
	other := h.other("Keeps going")
	b := h.other("Exported")
	otherApp := openedApp(t, h.c, other.ID)
	var held atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	stop := make(chan struct{})
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
				if otherApp.gate.held {
					held.Store(true)
				}
			}
		}
	}()
	h.exportOK(b.ID, t.TempDir())
	close(stop)
	wg.Wait()
	if held.Load() {
		t.Error("another board's loops were held")
	}
}

func TestGateHoldsTicksAndWaitsForRunningOnes(t *testing.T) {
	var g gate
	var runs atomic.Int32
	enter := make(chan struct{})
	leave := make(chan struct{})
	tick := g.hold(func(context.Context) error {
		runs.Add(1)
		enter <- struct{}{}
		<-leave
		return nil
	})
	go tick(context.Background())
	<-enter
	if !g.pause() || g.pause() {
		t.Fatal("pause must succeed once")
	}
	waited := make(chan struct{})
	go func() { g.running.Wait(); close(waited) }()
	select {
	case <-waited:
		t.Fatal("pause did not wait for the running tick")
	case <-time.After(50 * time.Millisecond):
	}
	leave <- struct{}{}
	<-waited
	tick(context.Background())
	if runs.Load() != 1 {
		t.Errorf("a held gate ran a tick: %d", runs.Load())
	}
	g.resume()
	go func() { <-enter; leave <- struct{}{} }()
	tick(context.Background())
	if runs.Load() != 2 {
		t.Errorf("a released gate did not run: %d", runs.Load())
	}
}

func TestPauseTimesOutAndStillResumes(t *testing.T) {
	h := newExportHarness(t)
	app := openedApp(t, h.c, h.c.Active())
	block := make(chan struct{})
	entered := make(chan struct{}, 1)
	slow := app.gate.hold(func(context.Context) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-block
		return nil
	})
	go slow(context.Background())
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := app.Pause(ctx); !errors.Is(err, ErrNotIdle) {
		t.Fatalf("pause: %v", err)
	}
	if _, err := app.Pause(context.Background()); !errors.Is(err, ErrNotIdle) {
		t.Errorf("second pause while the first drains: %v", err)
	}
	close(block)
	eventually(t, "the loops go on by themselves", func() bool {
		app.gate.mu.Lock()
		defer app.gate.mu.Unlock()
		return !app.gate.held
	})
}
