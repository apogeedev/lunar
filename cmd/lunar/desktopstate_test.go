package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/desktopstate"
)

func macApplication(t *testing.T, root string) (*application, string) {
	t.Helper()
	opts := testOptions(t)
	opts.Mac = &macApp{Name: "Lunar Test"}
	app := testApplication(t, root, opts)
	return app, appToken(t, app)
}

func appToken(t *testing.T, app *application) string {
	t.Helper()
	var session struct{ Token string }
	if err := json.Unmarshal(ask(app, "GET", "/api/session", "", "").Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	return session.Token
}

// openState is what the page does first: it returns its number and the records.
func openState(t *testing.T, app *application, token string) (int64, string) {
	t.Helper()
	rec := ask(app, "POST", "/api/desktop/state/open", token, "")
	var out struct {
		Page    int64
		Records json.RawMessage
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); rec.Code != http.StatusOK || err != nil {
		t.Fatalf("open: %d %s", rec.Code, rec.Body)
	}
	return out.Page, string(out.Records)
}

func TestDesktopStateNeedsTheMacAppAndItsSession(t *testing.T) {
	root := t.TempDir()
	browser := testApplication(t, root, testOptions(t))
	if rec := ask(browser, "POST", "/api/desktop/state/open", appToken(t, browser), ""); rec.Code == http.StatusOK {
		t.Errorf("browser: %d %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(filepath.Join(root, "desktop")); browser.State != nil || err == nil {
		t.Error("a browser has desktop state")
	}

	app, _ := macApplication(t, t.TempDir())
	for _, call := range [][2]string{{"POST", "/api/desktop/state/open"}, {"PUT", "/api/desktop/state"},
		{"GET", "/api/desktop/notifications"}, {"PUT", "/api/desktop/notifications"}} {
		if rec := ask(app, call[0], call[1], "wrong", "{}"); rec.Code != http.StatusForbidden {
			t.Errorf("%v without the session: %d", call, rec.Code)
		}
	}
}

func TestDesktopStateSurvivesARestart(t *testing.T) {
	root := t.TempDir()
	app, token := macApplication(t, root)
	page, records := openState(t, app, token)
	if records != "[]" {
		t.Errorf("new records %s", records)
	}
	save := func(seq int, rest string) int {
		return ask(app, "PUT", "/api/desktop/state", token, fmt.Sprintf(`{"page":%d,"seq":%d,%s}`, page, seq, rest)).Code
	}
	// Escaped, it is far over its own size.
	long := strings.Repeat(`\u0001`, desktopstate.MaxText)
	for i, tc := range []struct {
		body string
		want int
	}{
		{`"kind":"card","id":"","value":{"text":"unsent"}`, http.StatusNoContent},
		{`"kind":"card","id":"atlas","value":{"text":"cancelled"}`, http.StatusNoContent},
		{`"kind":"card","id":"atlas","value":null`, http.StatusNoContent},
		{`"kind":"bug-report","id":"","value":{"text":"` + long + `"}`, http.StatusNoContent},
		{`"kind":"bug-report","id":"","value":null`, http.StatusNoContent},
		{`"kind":"bug-report","id":"","value":{"text":"` + long + `a"}`, http.StatusRequestEntityTooLarge},
		{`"kind":"settings","id":"","value":{"text":"x"}`, http.StatusBadRequest},
	} {
		if got := save(i+1, tc.body); got != tc.want {
			t.Errorf("change %d: %d, want %d", i+1, got, tc.want)
		}
	}
	if got := save(1, `"kind":"card","id":"","value":{"text":"late"}`); got != http.StatusConflict {
		t.Errorf("late change: %d", got)
	}
	if rec := ask(app, "PUT", "/api/desktop/notifications", token, `{"input":true}`); rec.Code != http.StatusBadRequest {
		t.Errorf("incomplete preferences: %d", rec.Code)
	}
	if rec := ask(app, "PUT", "/api/desktop/notifications", token, `{"input":true,"finish":false}`); rec.Code != http.StatusNoContent {
		t.Errorf("preferences: %d %s", rec.Code, rec.Body)
	}
	if err := app.Stop(); err != nil {
		t.Fatal(err)
	}
	if left := openFiles(t, root); len(left) > 0 {
		t.Errorf("still open after Stop: %v", left)
	}

	again, token := macApplication(t, root)
	if _, records := openState(t, again, token); records != `[{"kind":"card","id":"","value":{"text":"unsent"}}]` {
		t.Errorf("after a restart: %s", records)
	}
	if rec := ask(again, "GET", "/api/desktop/notifications", token, ""); strings.TrimSpace(rec.Body.String()) != `{"input":true,"finish":false,"permission":"unsupported"}` {
		t.Errorf("preferences after a restart: %s", rec.Body)
	}
}

// A copied board has the same instance ID, under which a browser would mix up
// what it keeps for the two.
func TestDesktopStateIsApartForRootsWithTheSameInstance(t *testing.T) {
	ctx, one, two := context.Background(), t.TempDir(), t.TempDir()
	store, err := board.Open(ctx, one)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(two, os.DirFS(one)); err != nil {
		t.Fatal(err)
	}
	first, firstToken := macApplication(t, one)
	second, secondToken := macApplication(t, two)
	a, err := first.Board.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := second.Board.Settings(ctx); err != nil || a.Instance == "" || a.Instance != b.Instance {
		t.Fatalf("instances %q and %q, %v", a.Instance, b.Instance, err)
	}
	for _, p := range []struct {
		app         *application
		token, text string
	}{{first, firstToken, "one"}, {second, secondToken, "two"}} {
		page, _ := openState(t, p.app, p.token)
		body := fmt.Sprintf(`{"page":%d,"seq":1,"kind":"draft","id":"lunar-1","value":{"text":%q}}`, page, p.text)
		if rec := ask(p.app, "PUT", "/api/desktop/state", p.token, body); rec.Code != http.StatusNoContent {
			t.Fatalf("%s: %d %s", p.text, rec.Code, rec.Body)
		}
	}
	for text, p := range map[string]*application{"one": first, "two": second} {
		if _, records := openState(t, p, appToken(t, p)); records != `[{"kind":"draft","id":"lunar-1","value":{"text":"`+text+`"}}]` {
			t.Errorf("root %s has %s", text, records)
		}
	}
}
