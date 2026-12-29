package main

import (
	"bufio"
	"bytes"
	"context"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/fileopen"
	"github.com/apogeedev/lunar/internal/folderpick"
	"github.com/apogeedev/lunar/internal/profile"
	"github.com/apogeedev/lunar/internal/relayassets"
	"github.com/apogeedev/lunar/internal/runtimes"
)

func TestHandlerServesEmbeddedAssets(t *testing.T) {
	handler, _ := testHandler(t)
	for _, tc := range []struct {
		method, path string
		status       int
		contains     string
	}{
		{"GET", "/", http.StatusOK, "<title>Overview · Lunar</title>"},
		{"GET", "/", http.StatusOK, `rel="icon"`},
		{"GET", "/favicon.ico", http.StatusOK, ""},
		{"GET", "/style.css", http.StatusOK, "body"},
		{"GET", "/board.js", http.StatusOK, `from "./adapter.js"`},
		{"GET", "/adapter.js", http.StatusOK, "export async function loadBoard"},
		{"GET", "/api/board", http.StatusOK, `"lanes":[{"slug":"","name":"Unassigned"`},
		{"GET", "/missing", http.StatusNotFound, ""},
		{"POST", "/", http.StatusMethodNotAllowed, ""},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(tc.method, "http://127.0.0.1"+tc.path, nil))
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.contains) {
			t.Errorf("%s %s: status %d, body %q", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

func testHandler(t *testing.T) (http.Handler, *board.Store) {
	t.Helper()
	store, err := board.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	handler, err := newHandler(store, func(context.Context) runtimes.Snapshot {
		return runtimes.Detect(context.Background(), runtimes.Options{Path: t.TempDir()})
	}, newOnboarding(runtimes.Options{Path: t.TempDir()}), runtimes.Options{Path: t.TempDir()}, testRuns(t), folderpick.New(), fileopen.New(), nil, func(string) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return handler, store
}

func TestProjectAPI(t *testing.T) {
	handler, store := testHandler(t)
	do := func(method, path, body string, status int, contains string) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, "http://127.0.0.1:7420"+path, strings.NewReader(body)))
		if rec.Code != status || !strings.Contains(rec.Body.String(), contains) {
			t.Errorf("%s %s %q: status %d, body %q", method, path, body, rec.Code, rec.Body.String())
		}
	}
	do("POST", "/api/projects", `{"name":"  Atlas "}`, http.StatusCreated, `{"name":"Atlas","slug":"atlas"}`)
	do("POST", "/api/projects", `{"name":"Estuary"}`, http.StatusCreated, `"slug":"estuary"`)
	do("POST", "/api/projects", `{"name":"   "}`, http.StatusBadRequest, "invalid")
	do("POST", "/api/projects", `nonsense`, http.StatusBadRequest, "invalid")
	do("POST", "/api/projects", `{"name":"`+strings.Repeat("x", maxRequestBytes)+`"}`, http.StatusBadRequest, "invalid")

	do("POST", "/api/projects", `{"name":"ATLAS"}`, http.StatusConflict, "project_exists")

	// A project with cards can be removed, and returns with them.
	if _, err := store.CreateCard(context.Background(), "atlas", "late", ""); err != nil {
		t.Fatal(err)
	}
	do("DELETE", "/api/projects/atlas", "", http.StatusNoContent, "")
	do("GET", "/api/board", "", http.StatusOK, `"cardCount":0`)
	do("POST", "/api/cards", `{"project":"atlas","prompt":"stale tab"}`, http.StatusNotFound, "project_not_found")
	do("POST", "/api/projects", `{"name":"atlas"}`, http.StatusCreated, `{"name":"Atlas","slug":"atlas"}`)
	do("GET", "/api/board", "", http.StatusOK, `"cardCount":1`)
	do("DELETE", "/api/projects/estuary", "", http.StatusNoContent, "")
	do("DELETE", "/api/projects/estuary", "", http.StatusNotFound, "project_not_found")
}

func TestMoveProjectAPI(t *testing.T) {
	handler, _ := testHandler(t)
	do := func(method, path, body string, status int, contains string) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, "http://127.0.0.1:7420"+path, strings.NewReader(body)))
		if rec.Code != status || !strings.Contains(rec.Body.String(), contains) {
			t.Errorf("%s %s %q: status %d, body %q", method, path, body, rec.Code, rec.Body.String())
		}
	}
	for _, name := range []string{"Atlas", "Borealis", "Cirrus", "Hidden"} {
		do("POST", "/api/projects", `{"name":"`+name+`"}`, http.StatusCreated, "")
	}
	do("DELETE", "/api/projects/hidden", "", http.StatusNoContent, "")
	order := `"slug":"atlas".*"slug":"borealis".*"slug":"cirrus"`
	check := func(pattern string) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1:7420/api/board", nil))
		if !regexp.MustCompile(pattern).MatchString(rec.Body.String()) {
			t.Errorf("board %s does not match %s", rec.Body.String(), pattern)
		}
	}
	check(order)
	do("POST", "/api/projects/cirrus/move", `{"before":"atlas"}`, http.StatusNoContent, "")
	order = `"slug":"cirrus".*"slug":"atlas".*"slug":"borealis"`
	check(order)
	do("POST", "/api/projects/cirrus/move", `{"before":""}`, http.StatusNoContent, "")
	order = `"slug":"atlas".*"slug":"borealis".*"slug":"cirrus"`
	check(order)

	do("POST", "/api/projects/nowhere/move", `{"before":""}`, http.StatusNotFound, "project_not_found")
	do("POST", "/api/projects/atlas/move", `{"before":"nowhere"}`, http.StatusNotFound, "project_not_found")
	do("POST", "/api/projects/hidden/move", `{"before":""}`, http.StatusNotFound, "project_not_found")
	do("POST", "/api/projects/atlas/move", `{"before":"hidden"}`, http.StatusNotFound, "project_not_found")
	do("POST", "/api/projects/atlas/move", `{}`, http.StatusBadRequest, "invalid")
	do("POST", "/api/projects/atlas/move", `{"before":null}`, http.StatusBadRequest, "invalid")
	do("POST", "/api/projects/atlas/move", `nonsense`, http.StatusBadRequest, "invalid")
	check(order)
}

func TestCardAPI(t *testing.T) {
	handler, store := testHandler(t)
	do := func(method, path, body string, status int) string {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, "http://127.0.0.1:7420"+path, strings.NewReader(body)))
		if rec.Code != status {
			t.Errorf("%s %s: status %d, body %q", method, path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	create := func(project, prompt string, status int) board.Card {
		t.Helper()
		body, err := json.Marshal(map[string]string{"project": project, "prompt": prompt})
		if err != nil {
			t.Fatal(err)
		}
		var card board.Card
		if err := json.Unmarshal([]byte(do("POST", "/api/cards", string(body), status)), &card); err != nil {
			t.Fatal(err)
		}
		return card
	}
	do("POST", "/api/projects", `{"name":"Atlas"}`, http.StatusCreated)

	// Longer than the limit on other requests.
	prompt := "  Plan <the>\tweek\n\n" + strings.Repeat("and more\n", 1000)
	card := create("atlas", prompt, http.StatusCreated)
	if card.Description != prompt || card.Title != board.Title(prompt) || card.Column != board.Draft || card.Project != "atlas" {
		t.Errorf("created %+v", card)
	}
	var detail board.CardDetail
	if err := json.Unmarshal([]byte(do("GET", "/api/cards/"+card.ID, "", http.StatusOK)), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Card != card || detail.ProjectName != "Atlas" || detail.ColumnName != "Draft" {
		t.Errorf("detail %+v", detail)
	}
	loose := create("", "Short", http.StatusCreated)
	if got := do("GET", "/api/cards/"+loose.ID, "", http.StatusOK); !strings.Contains(got, `"title":"Short"`) || !strings.Contains(got, `"projectName":"Unassigned"`) {
		t.Errorf("detail %s", got)
	}

	create("atlas", " \n\t ", http.StatusBadRequest)
	create("missing", "Text", http.StatusNotFound)
	create("atlas", strings.Repeat("x", maxCardBytes), http.StatusBadRequest)
	do("POST", "/api/cards", "nonsense", http.StatusBadRequest)
	do("GET", "/api/cards/lunar-missing", "", http.StatusNotFound)

	// A card of a removed project keeps its details, off the board.
	do("POST", "/api/projects", `{"name":"Secret"}`, http.StatusCreated)
	unseen := create("secret", "Unseen", http.StatusCreated)
	if err := store.RemoveProject(context.Background(), "secret"); err != nil {
		t.Fatal(err)
	}
	if got := do("GET", "/api/cards/"+unseen.ID, "", http.StatusOK); !strings.Contains(got, `"projectName":"Secret"`) {
		t.Errorf("detail %s", got)
	}

	if got := do("GET", "/api/board", "", http.StatusOK); !strings.Contains(got, `"cardCount":2`) {
		t.Errorf("board %s", got)
	}
}

func TestSearchAPI(t *testing.T) {
	handler, store := testHandler(t)
	ctx := context.Background()
	searchable, err := store.CreateCard(ctx, "", "Searchable title", "Description has_attachment:true")
	if err != nil {
		t.Fatal(err)
	}
	archived, err := store.CreateCard(ctx, "", "Archived search hit", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Move(ctx, archived.ID, "", board.Done); err != nil {
		t.Fatal(err)
	}
	if err := store.Archive(ctx, archived.ID); err != nil {
		t.Fatal(err)
	}
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1:7420"+path, nil))
		return rec
	}
	do := func(path string, status int, contains ...string) string {
		t.Helper()
		rec := get(path)
		if rec.Code != status {
			t.Errorf("GET %s: status %d, body %q", path, rec.Code, rec.Body.String())
		}
		for _, want := range contains {
			if !strings.Contains(rec.Body.String(), want) {
				t.Errorf("GET %s: body %q lacks %q", path, rec.Body.String(), want)
			}
		}
		return rec.Body.String()
	}

	if got := strings.TrimSpace(do("/api/cards/search", http.StatusOK)); got != `{"results":[]}` {
		t.Errorf("blank search = %q", got)
	}
	if got := strings.TrimSpace(do("/api/cards/search?q=%20%09", http.StatusOK)); got != `{"results":[]}` {
		t.Errorf("whitespace search = %q", got)
	}

	body := do("/api/cards/search?q="+url.QueryEscape("Searchable title"), http.StatusOK)
	var out struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 1 {
		t.Fatalf("results = %+v", out.Results)
	}
	result := out.Results[0]
	if len(result) != 4 || result["id"] != searchable.ID || result["title"] != "Searchable title" ||
		result["column"] != "draft" || result["archived"] != false {
		t.Errorf("result = %#v", result)
	}
	for _, field := range []string{"description", "notes", "projectName", "count", "hasMore"} {
		if strings.Contains(body, `"`+field+`"`) {
			t.Errorf("result has %q: %s", field, body)
		}
	}

	if got := do("/api/cards/search?q="+url.QueryEscape("has_attachment:true"), http.StatusOK); !strings.Contains(got, `"id":"`+searchable.ID+`"`) {
		t.Errorf("literal punctuation search = %s", got)
	}
	archivedBody := do("/api/cards/search?q="+url.QueryEscape("Archived search hit"), http.StatusOK)
	if !strings.Contains(archivedBody, `"id":"`+archived.ID+`"`) || !strings.Contains(archivedBody, `"column":"done"`) || !strings.Contains(archivedBody, `"archived":true`) {
		t.Errorf("archived search = %s", archivedBody)
	}
	do("/api/cards/search?q="+url.QueryEscape("no such marker"), http.StatusOK, `"results":[]`)
	do("/api/cards/search?q="+url.QueryEscape(searchable.ID), http.StatusOK, `"id":"`+searchable.ID+`"`)
}

func TestArchiveAPI(t *testing.T) {
	handler, store := testHandler(t)
	card, err := store.CreateCard(context.Background(), "", "title", "")
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path string, status int, contains ...string) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, "http://127.0.0.1:7420"+path, nil))
		if rec.Code != status {
			t.Errorf("%s %s: status %d, body %q", method, path, rec.Code, rec.Body.String())
		}
		for _, want := range contains {
			if !strings.Contains(rec.Body.String(), want) {
				t.Errorf("%s %s: body %q lacks %q", method, path, rec.Body.String(), want)
			}
		}
	}
	archive := "/api/cards/" + card.ID + "/archive"
	do("POST", archive, http.StatusConflict, "card_not_done")
	do("POST", "/api/cards/lunar-missing/archive", http.StatusNotFound, "card_not_found")
	if err := store.Move(context.Background(), card.ID, "", board.Done); err != nil {
		t.Fatal(err)
	}
	do("POST", archive, http.StatusNoContent, "")
	do("POST", archive, http.StatusNoContent, "")
	do("GET", "/api/board", http.StatusOK, `"cardCount":0`)
	do("GET", "/api/cards/"+card.ID, http.StatusOK, `"archived":true`, `"title":"title"`, `"column":"done"`, `"columnName":"Done"`, `"notes":[]`)
	do("GET", "/api/cards/lunar-missing", http.StatusNotFound, "card_not_found")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("POST", "http://127.0.0.1:7420/api/cards/"+card.ID+"/move", strings.NewReader(`{"project":"","column":"draft"}`)))
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "card_not_found") {
		t.Errorf("move archived: status %d, body %q", rec.Code, rec.Body.String())
	}
	do("GET", "/api/board", http.StatusOK, `"cardCount":0`)
	unarchive := "/api/cards/" + card.ID + "/unarchive"
	do("POST", unarchive, http.StatusNoContent)
	do("POST", unarchive, http.StatusNoContent)
	do("POST", "/api/cards/lunar-missing/unarchive", http.StatusNotFound, "card_not_found")
	do("GET", "/api/board", http.StatusOK, `"cardCount":1`)
	do("GET", "/api/cards/"+card.ID, http.StatusOK, `"archived":false`, `"column":"done"`)
}

func TestMoveAPI(t *testing.T) {
	h, store := testHandler(t)
	ctx := t.Context()
	var slugs []string
	for _, name := range []string{"One", "Two"} {
		p, err := store.CreateProject(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		slugs = append(slugs, p.Slug)
	}
	card, err := store.CreateCard(ctx, slugs[0], "title", "prompt")
	if err != nil {
		t.Fatal(err)
	}
	move := func(id, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/cards/"+id+"/move", strings.NewReader(body))
		req.Host = "127.0.0.1"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	// saved checks that the card is on the board once, at the given place.
	saved := func(project string, column board.Column) {
		t.Helper()
		b, err := store.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var found []string
		for _, lane := range b.Lanes {
			for _, cell := range lane.Cells {
				for range cell.Cards {
					found = append(found, lane.Slug+"/"+string(cell.Column))
				}
			}
		}
		if want := project + "/" + string(column); len(found) != 1 || found[0] != want || b.CardCount != 1 {
			t.Fatalf("card at %v (count %d), want %s", found, b.CardCount, want)
		}
	}

	for _, to := range []struct {
		project string
		column  board.Column
	}{
		{slugs[0], board.InProgress},
		{slugs[0], board.InReview},
		{slugs[0], board.Done},
		{slugs[0], board.InReview},
		{slugs[0], board.InProgress},
		{slugs[0], board.Draft},
		{slugs[1], board.Done},
		{slugs[0], board.Done},
		{slugs[1], board.Draft},
		{"", board.InReview},
		{slugs[0], board.InReview},
	} {
		body := `{"project":"` + to.project + `","column":"` + string(to.column) + `"}`
		if rec := move(card.ID, body); rec.Code != http.StatusNoContent {
			t.Fatalf("move %s: %d %s", body, rec.Code, rec.Body)
		}
		saved(to.project, to.column)
	}

	for _, tc := range []struct {
		id, body string
		status   int
	}{
		{card.ID, `{"column":"done"}`, http.StatusBadRequest},
		{card.ID, `{"project":"` + slugs[1] + `"}`, http.StatusBadRequest},
		{card.ID, `{"project":"` + slugs[1] + `","column":"nope"}`, http.StatusBadRequest},
		{card.ID, `not json`, http.StatusBadRequest},
		{card.ID, `{"project":"missing","column":"done"}`, http.StatusNotFound},
		{"lunar-missing", `{"project":"","column":"done"}`, http.StatusNotFound},
	} {
		if rec := move(tc.id, tc.body); rec.Code != tc.status {
			t.Errorf("move %s %s: %d, want %d", tc.id, tc.body, rec.Code, tc.status)
		}
		saved(slugs[0], board.InReview)
	}
}

func TestHandlerRefusesForeignRequests(t *testing.T) {
	handler, _ := testHandler(t)
	for _, tc := range []struct {
		method, host, origin string
		status               int
	}{
		{"GET", "127.0.0.1:7420", "", http.StatusOK},
		{"GET", "localhost:7420", "", http.StatusOK},
		{"GET", "[::1]:7420", "", http.StatusOK},
		{"GET", "[::1]", "", http.StatusOK},
		{"GET", "rebound.example:7420", "", http.StatusForbidden},
		{"POST", "127.0.0.1:7420", "http://127.0.0.1:7420", http.StatusCreated},
		{"POST", "127.0.0.1:7420", "http://other.example", http.StatusForbidden},
	} {
		path := "/api/board"
		if tc.method == "POST" {
			path = "/api/projects"
		}
		req := httptest.NewRequest(tc.method, path, strings.NewReader(`{"name":"a"}`))
		req.Host = tc.host
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Errorf("%+v: status %d", tc, rec.Code)
		}
	}
}

func TestRunServesStopsAndRestarts(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	addr := "127.0.0.1:0"
	for range 2 {
		ctx, cancel := context.WithCancel(context.Background())
		out, in := io.Pipe()
		done := make(chan error, 1)
		go func() {
			err := run(ctx, []string{"-addr", addr, "-data", root}, in, io.Discard)
			in.CloseWithError(err)
			done <- err
		}()

		line, err := bufio.NewReader(out).ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		url, ok := strings.CutPrefix(strings.TrimSpace(line), "Lunar Overview ")
		if !ok {
			t.Fatalf("ready line %q", line)
		}
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		res, err := client.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("status %d", res.StatusCode)
		}

		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		// The second pass reuses the port the first one released.
		addr = strings.TrimSuffix(strings.TrimPrefix(url, "http://"), "/")
	}
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		t.Fatalf("data root not created: %v", err)
	}
}

// Without tmux or any agent CLI the board still works.
func TestRunServesBoardWithoutTools(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out, in := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := run(ctx, []string{"-addr", "127.0.0.1:0", "-data", filepath.Join(t.TempDir(), "data")}, in, io.Discard)
		in.CloseWithError(err)
		done <- err
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	url := strings.TrimSpace(strings.TrimPrefix(line, "Lunar Overview "))
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	do := func(method, path, body string, status int, contains string) {
		t.Helper()
		req, err := http.NewRequest(method, url+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		got, _ := io.ReadAll(res.Body)
		if res.StatusCode != status || !strings.Contains(string(got), contains) {
			t.Errorf("%s %s: status %d, body %s", method, path, res.StatusCode, got)
		}
	}
	do("POST", "api/cards", `{"prompt":"No tools yet"}`, http.StatusCreated, "")
	do("GET", "api/board", "", http.StatusOK, "No tools yet")
	do("GET", "api/runtimes", "", http.StatusOK, `"state":"missing"`)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The Mac app has its root alone, while commands share theirs.
func TestRunAndTheAppExcludeEachOther(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	args := []string{"-addr", "127.0.0.1:0", "-data", root}
	lock, err := profile.AcquireDesktop(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), args, io.Discard, io.Discard); !errors.Is(err, profile.ErrInUse) {
		t.Errorf("with the app running: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "board")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused command opened the stores: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out, in := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := run(ctx, args, in, io.Discard)
		in.CloseWithError(err)
		done <- err
	}()
	if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	if _, err := profile.AcquireDesktop(root); !errors.Is(err, profile.ErrInUse) {
		t.Errorf("the app with a command running: %v", err)
	}
	shared, err := profile.AcquireCLI(root)
	if err != nil {
		t.Fatalf("a second command: %v", err)
	}
	if err := shared.Close(); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if lock, err = profile.AcquireDesktop(root); err != nil {
		t.Fatalf("after the command ended: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestDataRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got, err := dataRoot(""); err != nil || got != filepath.Join(home, defaultData) {
		t.Errorf("default = %q, %v", got, err)
	}
	if got, err := dataRoot(home + "/x/"); err != nil || got != filepath.Join(home, "x") {
		t.Errorf("explicit = %q, %v", got, err)
	}
	if _, err := dataRoot("relative"); err == nil {
		t.Error("relative path accepted")
	}
}

func TestListenLoopbackRejectsOtherHosts(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:0", ":0", "192.0.2.1:0", "example.com:80", "nonsense"} {
		if l, err := listenLoopback(addr); err == nil {
			l.Close()
			t.Errorf("%q accepted", addr)
		}
	}
}

func TestRuntimesAPIReturnsAllRows(t *testing.T) {
	handler, _ := testHandler(t)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1/api/runtimes", nil))
	var snap runtimes.Snapshot
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &snap) != nil || len(snap.Runtimes) != 3 {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
	if r := snap.Runtimes[0]; r.ID != "claude" || r.Install.State != runtimes.NotInstalled || r.Version.Floor != "2.1.337" {
		t.Errorf("first row: %+v", r)
	}
}

// Neither outcome opens a board: the data root stays absent.
func TestCheckRelay(t *testing.T) {
	root := filepath.Join(t.TempDir(), "data")
	args := []string{"-check-relay", "-data", root}
	t.Setenv(relayassets.EnvDir, t.TempDir()) // empty
	if err := run(context.Background(), args, io.Discard, io.Discard); !errors.Is(err, relayassets.ErrMissing) {
		t.Errorf("no relays: %v", err)
	}

	dir := t.TempDir()
	t.Setenv(relayassets.EnvDir, dir)
	binaries := map[string][]byte{}
	for arch, machine := range map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64} {
		h := elf.Header64{Type: uint16(elf.ET_EXEC), Machine: uint16(machine), Version: 1, Entry: 0x400000 + 64 + 56,
			Phoff: 64, Ehsize: 64, Phentsize: 56, Phnum: 1, Shentsize: 64}
		copy(h.Ident[:], []byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), 1})
		const size = 64 + 56 + 4 // the headers and some code
		p := elf.Prog64{Type: uint32(elf.PT_LOAD), Flags: uint32(elf.PF_R | elf.PF_X), Vaddr: 0x400000, Paddr: 0x400000,
			Filesz: size, Memsz: size, Align: 0x1000}
		var buf bytes.Buffer
		binary.Write(&buf, binary.LittleEndian, h)
		binary.Write(&buf, binary.LittleEndian, p)
		buf.WriteString("code")
		binaries[arch] = buf.Bytes()
	}
	if err := relayassets.Pack(dir, Version, binaries, []byte("licenses")); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run(context.Background(), args, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Linux relays " + Version, dir, "linux/amd64", "linux/arm64"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("%q lacks %q", out.String(), want)
		}
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the data root: %v", err)
	}
}
