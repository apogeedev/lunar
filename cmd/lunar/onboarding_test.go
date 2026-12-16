package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/fileopen"
	"github.com/apogeedev/lunar/internal/folderpick"
	"github.com/apogeedev/lunar/internal/runtimes"
)

// fakeCodex is a stand-in codex executable: it reports a supported version and
// a signed-out profile, and its app-server answers initialize and
// account/login/start (browser) over stdio, then idles like a pending login.
// setup runs before the server loop starts.
func fakeCodex(setup string) string {
	return `#!/bin/sh
case "$1" in
--version) echo 'codex 0.200.0';;
login) echo 'Not logged in'; exit 1;;
app-server)
` + setup + `
while IFS= read -r l; do
  id=$(printf %s "$l" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$l" in
  *'"initialize"'*) echo "{\"id\":$id,\"result\":{}}";;
  *'"account/login/start"'*) echo "{\"id\":$id,\"result\":{\"type\":\"chatgpt\",\"loginId\":\"L\",\"authUrl\":\"https://auth.openai.com/oauth/authorize?x=1\"}}";;
  esac
done;;
esac
`
}

// onboardingHandler serves a fake codex that prints a URL and sleeps.
func onboardingHandler(t *testing.T) http.Handler {
	t.Helper()
	bin := t.TempDir()
	script := fakeCodex("")
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := board.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	opts := runtimes.Options{Path: bin, Env: []string{}, Timeout: 3 * time.Second}
	flows := newOnboarding(opts)
	t.Cleanup(flows.Close)
	h, err := newHandler(store, func(ctx context.Context) runtimes.Snapshot { return runtimes.Detect(ctx, opts) }, flows, opts, testRuns(t), folderpick.New(), fileopen.New(), nil, func(string) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestOnboardingAPI(t *testing.T) {
	h := onboardingHandler(t)
	do := func(method, path, token, body string, hdr ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:7420"+path, strings.NewReader(body))
		if token != "" {
			req.Header.Set(sessionHeader, token)
		}
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := do("POST", "/api/onboarding/codex/start", "", `{"action":"codex.browser"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("no session: %d", rec.Code)
	}
	var sess struct{ Token string }
	json.Unmarshal(do("GET", "/api/session", "", "").Body.Bytes(), &sess)
	if rec := do("POST", "/api/onboarding/codex/start", sess.Token, `{"action":"codex.browser"}`, "Origin", "https://evil.test", "Sec-Fetch-Site", "cross-site"); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin: %d", rec.Code)
	}
	if rec := do("POST", "/api/onboarding/codex/start", sess.Token, `{"action":"rm -rf"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown action: %d", rec.Code)
	}

	rec := do("POST", "/api/onboarding/codex/start", sess.Token, `{"action":"codex.browser"}`)
	var st struct {
		Flow, Nonce string
	}
	json.Unmarshal(rec.Body.Bytes(), &st)
	if rec.Code != http.StatusCreated || st.Nonce == "" {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	// A second tab cannot start or cancel this attempt.
	if rec := do("POST", "/api/onboarding/codex/start", sess.Token, `{"action":"codex.device"}`); rec.Code != http.StatusConflict {
		t.Fatalf("second start: %d", rec.Code)
	}
	if rec := do("POST", "/api/onboarding/flows/"+st.Flow+"/cancel", sess.Token, `{"nonce":"other"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("wrong nonce: %d", rec.Code)
	}
	if rec := do("POST", "/api/onboarding/flows/"+st.Flow+"/cancel", sess.Token, `{"nonce":"`+st.Nonce+`"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel: %d", rec.Code)
	}
	if rec := do("GET", "/api/onboarding/flows/"+st.Flow, sess.Token, ""); !strings.Contains(rec.Body.String(), `"reason":"cancelled"`) || strings.Contains(rec.Body.String(), st.Nonce) {
		t.Fatalf("status: %s", rec.Body)
	}
}

// TestOnboardingModelsRequiresSession checks the models route is guarded and
// refuses a signed-out runtime.
func TestOnboardingModelsRequiresSession(t *testing.T) {
	h := onboardingHandler(t)
	get := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "http://127.0.0.1:7420/api/onboarding/runtimes/codex/models", nil)
		if token != "" {
			req.Header.Set(sessionHeader, token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := get(""); rec.Code != http.StatusForbidden {
		t.Fatalf("no session: %d", rec.Code)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1:7420/api/session", nil))
	var sess struct{ Token string }
	json.Unmarshal(rec.Body.Bytes(), &sess)
	if rec := get(sess.Token); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "models_unavailable") {
		t.Fatalf("signed out: %d %s", rec.Code, rec.Body)
	}
}

// TestSIGTERMReleasesOnboardingChildren runs the real binary, starts a sign-in
// whose CLI leaves a grandchild, and checks nothing survives the shutdown.
func TestSIGTERMReleasesOnboardingChildren(t *testing.T) {
	work := t.TempDir()
	bin := filepath.Join(work, "lunar")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	cli := filepath.Join(work, "cli")
	os.Mkdir(cli, 0o755)
	pidFile := filepath.Join(work, "pid")
	script := fakeCodex("sleep 60 &\necho $! > " + pidFile + "\n")
	if err := os.WriteFile(filepath.Join(cli, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-addr", "127.0.0.1:0", "-data", filepath.Join(work, "data"))
	cmd.Env = []string{"PATH=" + cli + ":/usr/bin:/bin", "HOME=" + work}
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { cmd.Process.Kill() })

	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(line), "Lunar Overview "), "/")
	var sess struct{ Token string }
	res, err := http.Get(base + "/api/session")
	if err != nil {
		t.Fatal(err)
	}
	json.NewDecoder(res.Body).Decode(&sess)
	res.Body.Close()
	req, _ := http.NewRequest("POST", base+"/api/onboarding/codex/start", strings.NewReader(`{"action":"codex.browser"}`))
	req.Header.Set(sessionHeader, sess.Token)
	if res, err = http.DefaultClient.Do(req); err != nil || res.StatusCode != http.StatusCreated {
		t.Fatalf("start: %v %v", res, err)
	}
	res.Body.Close()

	var pid int
	for end := time.Now().Add(10 * time.Second); pid == 0 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		b, _ := os.ReadFile(pidFile)
		fmt.Sscan(string(b), &pid)
	}
	if pid == 0 {
		t.Fatal("fixture child never started")
	}
	cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("lunar did not exit on SIGTERM")
	}
	// The grandchild must be gone by the time Lunar has exited.
	if syscall.Kill(pid, 0) == nil {
		t.Fatalf("fixture child %d survived shutdown", pid)
	}
}

// failingWriter simulates a connection that breaks while the response is
// delivered (failFlush: the body is buffered, the flush fails).
type failingWriter struct {
	http.ResponseWriter
	failFlush bool
}

func (w failingWriter) Write(b []byte) (int, error) {
	if w.failFlush {
		return len(b), nil
	}
	return 0, io.ErrClosedPipe
}

func (w failingWriter) FlushError() error {
	if w.failFlush {
		return io.ErrClosedPipe
	}
	return nil
}

func TestOnboardingStartDeliveryFailureReleasesFlow(t *testing.T) {
	for _, failFlush := range []bool{false, true} {
		h := onboardingHandler(t)
		send := func(w http.ResponseWriter, path, body string) {
			req := httptest.NewRequest("POST", "http://127.0.0.1:7420"+path, strings.NewReader(body))
			req.Header.Set(sessionHeader, sessionToken(t, h))
			h.ServeHTTP(w, req)
		}
		send(failingWriter{httptest.NewRecorder(), failFlush}, "/api/onboarding/codex/start", `{"action":"codex.browser"}`)
		// The abandoned flow is cancelled, so a retry can proceed once reaped.
		var code int
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			rec := httptest.NewRecorder()
			send(rec, "/api/onboarding/codex/start", `{"action":"codex.browser"}`)
			if code = rec.Code; code == http.StatusCreated {
				break
			}
		}
		if code != http.StatusCreated {
			t.Fatalf("failFlush=%v: retry after failed delivery got %d", failFlush, code)
		}
	}
}

func sessionToken(t *testing.T, h http.Handler) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1:7420/api/session", nil))
	var s struct{ Token string }
	if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	return s.Token
}

func TestSignInStatusNeedsSessionAndInstalledRuntime(t *testing.T) {
	h := onboardingHandler(t)
	get := func(path, token string) int {
		req := httptest.NewRequest("GET", "http://127.0.0.1:7420"+path, nil)
		if token != "" {
			req.Header.Set(sessionHeader, token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := get("/api/runtimes/opencode/signin", ""); code != http.StatusForbidden {
		t.Fatalf("no session: %d", code)
	}
	tok := sessionToken(t, h)
	if code := get("/api/runtimes/opencode/signin", tok); code != http.StatusConflict { // not installed here
		t.Fatalf("missing runtime: %d", code)
	}
	if code := get("/api/runtimes/codex/signin", tok); code != http.StatusNotFound { // no inspector
		t.Fatalf("no inspector: %d", code)
	}
}

func TestRuntimesRowPublishesClaudeModels(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\ncase \"$1\" in --version) echo 2.1.337;; auth) echo '{\"loggedIn\": true}';; -p) read line; echo '{\"type\":\"control_response\",\"response\":{\"subtype\":\"success\",\"request_id\":\"models\",\"response\":{\"models\":[{\"value\":\"opus\",\"displayName\":\"Opus\"}]}}}';; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := board.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	opts := runtimes.Options{Path: bin, Env: []string{}, Timeout: 3 * time.Second}
	flows := newOnboarding(opts)
	t.Cleanup(flows.Close)
	h, err := newHandler(store, appDetect(opts), flows, opts, testRuns(t), folderpick.New(), fileopen.New(), nil, func(string) {}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1:7420/api/runtimes", nil))
	var snap runtimes.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, r := range snap.Runtimes {
		if r.ID == "claude" {
			found = true
			if r.Models.State != runtimes.ModelsReady || len(r.Models.Items) != 1 || r.Models.Items[0].Value != "opus" {
				t.Fatalf("models %+v", r.Models)
			}
		}
	}
	if !found {
		t.Fatal("no claude row")
	}
}

// The fixture codex signs in once the returned function stands in for the
// provider's callback.
func macSignIn(t *testing.T, mac *macApp) (app *application, callback func()) {
	t.Helper()
	dir := t.TempDir()
	signed, returned := filepath.Join(dir, "signed"), filepath.Join(dir, "returned")
	script := strings.Replace(fakeCodex(`(while [ ! -e '`+returned+`' ]; do sleep 0.05; done; : > '`+signed+`'
echo '{"method":"account/login/completed","params":{"loginId":"L","success":true}}') &`),
		"login) echo", "login) [ -e '"+signed+"' ] && echo 'Logged in using ChatGPT' && exit 0; echo", 1)
	opts := testOptions(t)
	opts.Mac = mac
	opts.Runtimes = runtimes.Options{Path: dir, Env: []string{"PATH=/usr/bin:/bin"}, Timeout: 3 * time.Second}
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return testApplication(t, t.TempDir(), opts), func() {
		if err := os.WriteFile(returned, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMacAppOpensTheSignInPage(t *testing.T) {
	const page = "https://auth.openai.com/oauth/authorize?x=1"
	var opened []string
	var denied error
	app, callback := macSignIn(t, &macApp{Name: "Lunar", OpenURL: func(_ context.Context, address string) error {
		opened = append(opened, address)
		return denied
	}})
	token := sessionToken(t, app.Handler)
	type flow struct {
		Flow, Nonce string
		Done        bool
		Event       struct{ Kind, URL, Reason string }
	}
	status := func(id string) (f flow) {
		json.Unmarshal(ask(app, "GET", "/api/onboarding/flows/"+id, token, "").Body.Bytes(), &f)
		return f
	}
	wait := func(id string, what string, ok func(flow) bool) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); !ok(status(id)); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("no %s: %+v", what, status(id))
			}
		}
	}
	start := func() flow {
		t.Helper()
		var f flow
		rec := ask(app, "POST", "/api/onboarding/codex/start", token, `{"action":"codex.browser"}`)
		if err := json.Unmarshal(rec.Body.Bytes(), &f); err != nil || rec.Code != http.StatusCreated {
			t.Fatalf("start: %d %s", rec.Code, rec.Body)
		}
		wait(f.Flow, "link", func(f flow) bool { return f.Event.URL == page })
		return f
	}
	open := func(f flow, token, body string, want, opens int) {
		t.Helper()
		before := len(opened)
		rec := ask(app, "POST", "/api/onboarding/flows/"+f.Flow+"/open", token, body)
		if rec.Code != want || len(opened)-before != opens || strings.Contains(rec.Body.String(), "openai") {
			t.Errorf("open: status %d, want %d; opened %q; body %s", rec.Code, want, opened[before:], rec.Body)
		}
	}
	nonce := func(f flow) string { return `{"nonce":"` + f.Nonce + `","url":"https://evil.test/"}` }

	first := start()
	open(first, "", nonce(first), http.StatusForbidden, 0)
	open(first, "wrong", nonce(first), http.StatusForbidden, 0)
	open(first, token, `{"nonce":"other"}`, http.StatusForbidden, 0)
	open(flow{Flow: "none"}, token, nonce(first), http.StatusNotFound, 0)
	open(first, token, nonce(first), http.StatusNoContent, 1)
	if rec := ask(app, "POST", "/api/onboarding/flows/"+first.Flow+"/cancel", token, nonce(first)); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel: %d", rec.Code)
	}
	open(first, token, nonce(first), http.StatusConflict, 0)

	// A page that did not open leaves the sign-in, with its link, as it was.
	var second flow
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		// The runtime is free once the cancelled process has gone.
		if rec := ask(app, "POST", "/api/onboarding/codex/start", token, `{"action":"codex.browser"}`); rec.Code == http.StatusCreated {
			json.Unmarshal(rec.Body.Bytes(), &second)
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("retry: %d %s", rec.Code, rec.Body)
		}
	}
	wait(second.Flow, "second link", func(f flow) bool { return f.Event.URL == page })
	denied = errors.New("denied")
	open(second, token, nonce(second), http.StatusBadGateway, 1)
	if f := status(second.Flow); f.Done || f.Event.URL != page {
		t.Errorf("after a denied open: %+v", f)
	}
	denied = nil
	open(second, token, nonce(second), http.StatusNoContent, 1)
	callback()
	wait(second.Flow, "success", func(f flow) bool { return f.Done && f.Event.Kind == "success" })
	open(second, token, nonce(second), http.StatusConflict, 0)
	for _, address := range opened {
		if address != page {
			t.Errorf("opened %q", address)
		}
	}
}

func TestBrowserCannotAskTheHostToOpenPages(t *testing.T) {
	app, _ := macSignIn(t, nil)
	if rec := ask(app, "POST", "/api/onboarding/flows/x/open", sessionToken(t, app.Handler), `{}`); rec.Code != http.StatusMethodNotAllowed && rec.Code != http.StatusNotFound {
		t.Errorf("status %d", rec.Code)
	}
}
