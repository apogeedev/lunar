package main

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"lunar/internal/board"
)

func TestHandlerServesEmbeddedAssets(t *testing.T) {
	handler, _ := testHandler(t)
	for _, tc := range []struct {
		method, path string
		status       int
		contains     string
	}{
		{"GET", "/", http.StatusOK, "<title>Overview · Lunar</title>"},
		{"GET", "/style.css", http.StatusOK, "body"},
		{"GET", "/board.js", http.StatusOK, `from "./adapter.js"`},
		{"GET", "/adapter.js", http.StatusOK, "export async function loadBoard"},
		{"GET", "/api/board", http.StatusOK, `"lanes":[]`},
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
	handler, err := newHandler(store)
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

	// A card added after the page was loaded still blocks removal.
	if _, err := store.CreateCard(context.Background(), "atlas", "late", ""); err != nil {
		t.Fatal(err)
	}
	do("DELETE", "/api/projects/atlas", "", http.StatusConflict, "project_occupied")
	do("DELETE", "/api/projects/estuary", "", http.StatusNoContent, "")
	do("DELETE", "/api/projects/estuary", "", http.StatusNotFound, "project_not_found")
	// A confirmation opened before the removal cannot delete a replacement.
	do("POST", "/api/projects", `{"name":"Estuary"}`, http.StatusCreated, `"slug":"estuary-2"`)
	do("DELETE", "/api/projects/estuary", "", http.StatusNotFound, "project_not_found")
	do("GET", "/api/board", "", http.StatusOK, `"slug":"estuary-2"`)
	do("GET", "/api/board", "", http.StatusOK, `"name":"Atlas"`)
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

func TestDataRoot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got, err := dataRoot(""); err != nil || got != filepath.Join(home, ".lunar") {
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
