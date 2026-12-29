package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/apogeedev/lunar/internal/profile"
)

// shownToken is the binding a page served now would get.
func shownToken(t *testing.T, c *coordinator) string {
	t.Helper()
	b, ok := c.Binding()
	if !ok {
		t.Fatal("no board is shown")
	}
	return c.Token(b)
}

// call sends one request as a page with the given binding, if it is not "".
func call(h http.Handler, method, path, token, body string, headers ...string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set(bindingHeader, token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	h.ServeHTTP(rec, req)
	return rec
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var out struct{ Error string }
	json.Unmarshal(rec.Body.Bytes(), &out)
	return out.Error
}

// twoBoards starts real boards Default and Second, which both get card c1.
func twoBoards(t *testing.T) (*coordinator, profile.Board, profile.Board) {
	t.Helper()
	cat, _ := openCatalog(t)
	var c *coordinator
	real := newRealBoards(t)
	c, _ = testCoordinator(t, cat, appFactory(func(b profile.Board) applicationOptions {
		o := real.opts
		o.Mac = &macApp{Name: "test", Profiles: c}
		return o
	}))
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	second, err := c.Add(context.Background(), "Second")
	if err != nil {
		t.Fatal(err)
	}
	first, _ := cat.Get(c.Active())
	return c, first, second
}

func sessionOf(t *testing.T, c *coordinator, token string) string {
	t.Helper()
	rec := call(c, "GET", "/api/session", token, "")
	var out struct{ Token string }
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		t.Fatalf("session: %d %s", rec.Code, rec.Body)
	}
	return out.Token
}

func TestPageGetsABindingAndNothingElseDoes(t *testing.T) {
	c, a, _ := twoBoards(t)
	rec := get(c, "/")
	m := regexp.MustCompile(`<meta name="lunar-binding" content="([^"]+)">`).FindStringSubmatch(rec.Body.String())
	if rec.Code != 200 || m == nil {
		t.Fatalf("index: %d, no binding in %.200s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), a.Root) || strings.Contains(m[1], a.Root) {
		t.Error("the page carries a path")
	}
	if got := get(c, "/style.css").Body.String(); strings.Contains(got, "lunar-binding") {
		t.Error("an asset carries a binding")
	}
	if rec := call(c, "GET", "/api/version", m[1], ""); rec.Code != 200 {
		t.Errorf("the page's own binding: %d %s", rec.Code, rec.Body)
	}
}

func TestMissingOrForgedBindingIsRefusedBeforeAnyHandler(t *testing.T) {
	c, a, _ := twoBoards(t)
	good := shownToken(t, c)
	forged := []string{
		"x", "a.b", good + "0", good[:len(good)-2],
		// Another process's secret signs the same payload.
		func() string { o := &coordinator{}; return o.token(Binding{Board: a.ID, Generation: 2}) }(),
	}
	for _, method := range []string{"GET", "POST", "PUT", "DELETE"} {
		for _, path := range []string{"/api/board", "/api/projects", "/api/projects/x", "/api/cards", "/api/cards/c1/archive", "/api/cards/c1/unarchive", "/api/session", "/api/desktop/state"} {
			if rec := call(c, method, path, "", `{"name":"x"}`); rec.Code != 403 || errorCode(t, rec) != "binding_required" {
				t.Errorf("%s %s without binding: %d %s", method, path, rec.Code, rec.Body)
			}
			for _, f := range forged {
				if rec := call(c, method, path, f, `{"name":"x"}`); rec.Code != 403 || errorCode(t, rec) != "binding_invalid" {
					t.Errorf("%s %s forged %q: %d %s", method, path, f, rec.Code, rec.Body)
				}
			}
		}
	}
	// A write that is not under /api/ is guarded as well.
	if rec := call(c, "POST", "/", "", ""); rec.Code != 403 {
		t.Errorf("POST /: %d", rec.Code)
	}
	// Nothing was created by any of it.
	if rec := call(c, "GET", "/api/board", good, ""); strings.Contains(rec.Body.String(), `"slug":"x"`) {
		t.Error("a refused request changed the board")
	}
}

func TestSwitchRefusesOldPagesEvenWhenTheirBoardIsShownAgain(t *testing.T) {
	c, a, b := twoBoards(t)
	pageA1 := shownToken(t, c)
	if rec := call(c, "POST", "/api/projects", pageA1, `{"name":"Mine"}`); rec.Code != 201 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if _, err := c.Activate(b.ID, 0); err != ErrStaleProfile {
		t.Fatalf("a caller of no generation switched: %v", err)
	}
	b1 := c.Profiles().Generation
	gen, err := c.Activate(b.ID, b1)
	if err != nil || gen != b1+1 {
		t.Fatalf("activate: %d %v", gen, err)
	}
	pageB := shownToken(t, c)
	// Activating what is shown is no change.
	if again, err := c.Activate(b.ID, gen); err != nil || again != gen {
		t.Fatalf("again: %d %v", again, err)
	}
	if _, err := c.Activate(a.ID, gen); err != nil {
		t.Fatal(err)
	}
	pageA2 := shownToken(t, c)
	if pageA1 == pageA2 || pageA1 == pageB {
		t.Fatal("pages of different generations share a binding")
	}
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/board", ""}, {"POST", "/api/projects", `{"name":"Late"}`}, {"PUT", "/api/settings/permission-mode", `{"mode":"yolo"}`},
		{"DELETE", "/api/projects/mine", ""}, {"GET", "/api/session", ""},
	} {
		for name, token := range map[string]string{"A before the switch": pageA1, "B": pageB} {
			if rec := call(c, tc.method, tc.path, token, tc.body); rec.Code != 409 || errorCode(t, rec) != "stale_profile" {
				t.Errorf("%s %s from page of %s: %d %s", tc.method, tc.path, name, rec.Code, rec.Body)
			}
		}
	}
	if rec := call(c, "GET", "/api/board", pageA2, ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "Mine") {
		t.Errorf("the page of the current generation: %d %s", rec.Code, rec.Body)
	}
	if rec := call(c, "GET", "/api/board", pageA2, ""); strings.Contains(rec.Body.String(), "Late") {
		t.Error("a stale write got through")
	}
}

func TestPendingRequestsStayOnTheirBoardAcrossASwitch(t *testing.T) {
	cat, _ := openCatalog(t)
	f := newFake()
	f.enter = make(chan string, 4)
	f.hold = make(chan struct{})
	c, _ := testCoordinator(t, cat, f.factory(t))
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, err := c.Add(context.Background(), "Other")
	if err != nil {
		t.Fatal(err)
	}
	a, _ := cat.Get(c.Active())
	token := shownToken(t, c)
	var wg sync.WaitGroup
	got := map[string]*httptest.ResponseRecorder{}
	var mu sync.Mutex
	for _, m := range []string{"POST", "PUT", "DELETE"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := call(c, m, "/api/cards/c1", token, "")
			mu.Lock()
			got[m] = rec
			mu.Unlock()
		}()
	}
	for range 3 {
		<-f.enter
	}
	// All three are inside A. Switch to B, and a new page's request goes to B.
	if _, err := c.Activate(b.ID, c.Profiles().Generation); err != nil {
		t.Fatal(err)
	}
	if st := status(t, c, a.ID); st.Leases != 3 {
		t.Fatalf("pinned leases: %+v", st)
	}
	close(f.hold)
	wg.Wait()
	for m, rec := range got {
		if rec.Body.String() != a.Name {
			t.Errorf("%s was answered by %q, not by its board %q", m, rec.Body, a.Name)
		}
	}
	if rec := call(c, "GET", "/api/x", shownToken(t, c), ""); rec.Body.String() != b.Name {
		t.Errorf("the new page's request went to %q", rec.Body)
	}
	if rec := call(c, "POST", "/api/cards/c1", token, ""); rec.Code != 409 {
		t.Errorf("late repeat from the old page: %d", rec.Code)
	}
}

func TestSessionRenewalAcrossASwitchIsNotReplayed(t *testing.T) {
	c, _, b := twoBoards(t)
	token := shownToken(t, c)
	// The page's token of the session is from before a restart: no_session.
	if rec := call(c, "POST", "/api/projects", token, `{"name":"Once"}`); rec.Code != 201 {
		t.Fatal(rec.Body)
	}
	if rec := call(c, "PUT", "/api/desktop/state", token, `{}`, "X-Lunar-Session", "old"); rec.Code != 403 || errorCode(t, rec) != "no_session" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	// The switch comes between the refusal and the renewal.
	if _, err := c.Activate(b.ID, c.Profiles().Generation); err != nil {
		t.Fatal(err)
	}
	if rec := call(c, "GET", "/api/session", token, ""); rec.Code != 409 || errorCode(t, rec) != "stale_profile" {
		t.Errorf("renewal: %d %s", rec.Code, rec.Body)
	}
	if rec := call(c, "POST", "/api/projects", token, `{"name":"Replayed"}`); rec.Code != 409 {
		t.Errorf("replay: %d", rec.Code)
	}
	if rec := call(c, "GET", "/api/board", shownToken(t, c), ""); strings.Contains(rec.Body.String(), "Replayed") || strings.Contains(rec.Body.String(), "Once") {
		t.Errorf("board B changed: %s", rec.Body)
	}
}

func TestProfilesListAndCreate(t *testing.T) {
	c, a, _ := twoBoards(t)
	token := shownToken(t, c)
	list := func() ProfileList {
		rec := call(c, "GET", "/api/desktop/profiles", token, "", "X-Lunar-Session", sessionOf(t, c, token))
		var out ProfileList
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("list: %d %s", rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), a.Root) || strings.Contains(rec.Body.String(), `"/`) {
			t.Errorf("list names a path: %s", rec.Body)
		}
		return out
	}
	out := list()
	if out.Active != a.ID || len(out.Profiles) != 2 || !out.Profiles[0].Active || !out.Profiles[0].Available || out.Profiles[1].Name != "Second" {
		t.Fatalf("%+v", out)
	}
	sess := func(body string) *httptest.ResponseRecorder {
		return call(c, "POST", "/api/desktop/profiles", token, body, "X-Lunar-Session", sessionOf(t, c, token))
	}
	if rec := call(c, "GET", "/api/desktop/profiles", token, ""); rec.Code != 403 || errorCode(t, rec) != "no_session" {
		t.Errorf("without a session: %d %s", rec.Code, rec.Body)
	}
	if rec := call(c, "POST", "/api/desktop/profiles", token, `{"name":"Nope"}`); rec.Code != 403 {
		t.Errorf("create without a session: %d", rec.Code)
	}
	for body, want := range map[string]string{
		`{`: "invalid", `{}`: "invalid", `{"name":""}`: "invalid_name", `{"name":"  "}`: "invalid_name",
		`{"name":"second"}`: "name_exists", `{"name":"` + strings.Repeat("x", 65) + `"}`: "invalid_name",
	} {
		if rec := sess(body); rec.Code < 400 || errorCode(t, rec) != want {
			t.Errorf("%s: %d %s, want %s", body, rec.Code, rec.Body, want)
		}
	}
	if n := len(list().Profiles); n != 2 {
		t.Fatalf("refused requests left %d boards", n)
	}
	rec := sess(`{"name":"Third"}`)
	var made ProfileInfo
	if rec.Code != 201 || json.Unmarshal(rec.Body.Bytes(), &made) != nil || made.ID == "" || !made.Available || made.Active {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	if rec := sess(`{"name":"Third"}`); rec.Code != 409 {
		t.Errorf("repeat: %d %s", rec.Code, rec.Body)
	}
	out = list()
	if len(out.Profiles) != 3 || out.Profiles[2].ID != made.ID || out.Active != a.ID {
		t.Fatalf("%+v", out)
	}
	if st := status(t, c, made.ID); st.State != "running" {
		t.Errorf("the new board did not start: %+v", st)
	}
}

func TestProfileCommandsHaveAnExtensionPoint(t *testing.T) {
	c, _, b := twoBoards(t)
	token := shownToken(t, c)
	session := sessionOf(t, c, token)
	send := func(name string) *httptest.ResponseRecorder {
		return call(c, "POST", "/api/desktop/profiles/commands/"+name, token, `{"id":"`+b.ID+`"}`, "X-Lunar-Session", session)
	}
	for _, name := range []string{"delete", "import", "export", "other"} {
		if rec := send(name); rec.Code != 404 {
			t.Errorf("%s before registration: %d", name, rec.Code)
		}
	}
	if err := c.Command("other", nil); err == nil {
		t.Error("an unknown command was registered")
	}
	var seen ProfileCall
	if err := c.Command("switch", func(ctx context.Context, call ProfileCall) (int, any, error) {
		seen = call
		if _, err := c.Activate(b.ID, call.Binding.Generation); err != nil {
			return 0, nil, err
		}
		return 200, map[string]string{"id": b.ID}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if rec := call(c, "POST", "/api/desktop/profiles/commands/switch", token, `{}`); rec.Code != 403 {
		t.Errorf("without a session: %d", rec.Code)
	}
	if rec := send("switch"); rec.Code != 200 || seen.Lease == nil || !strings.Contains(string(seen.Body), b.ID) {
		t.Fatalf("switch: %d %s %+v", rec.Code, rec.Body, seen)
	}
	// The same page, now behind: the command is refused before it changes anything.
	if rec := send("switch"); rec.Code != 409 || errorCode(t, rec) != "stale_profile" {
		t.Errorf("a second switch from the old page: %d %s", rec.Code, rec.Body)
	}
}

func TestNoProfilesEndpointsInTheCommandLine(t *testing.T) {
	app := testApplication(t, t.TempDir(), testOptions(t))
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/desktop/profiles"}, {"POST", "/api/desktop/profiles"}, {"POST", "/api/desktop/profiles/commands/switch"},
	} {
		rec := httptest.NewRecorder()
		app.Handler.ServeHTTP(rec, httptest.NewRequest(tc.method, "http://127.0.0.1"+tc.path, strings.NewReader(`{"name":"x"}`)))
		if rec.Code != 404 && rec.Code != 405 {
			t.Errorf("%s %s in the command line: %d", tc.method, tc.path, rec.Code)
		}
	}
	// And the page there has no binding, which the browser does not send.
	rec := httptest.NewRecorder()
	app.Handler.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1/", nil))
	if strings.Contains(rec.Body.String(), "lunar-binding") {
		t.Error("the browser's page has a binding")
	}
	rec = httptest.NewRecorder()
	app.Handler.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1/api/board", nil))
	if rec.Code != 200 {
		t.Errorf("browser API: %d", rec.Code)
	}
}
