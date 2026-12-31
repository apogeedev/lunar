package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSettingsAPI(t *testing.T) {
	handler, _ := testHandler(t)
	do := func(method, path, body string, status int, contains string) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(method, "http://127.0.0.1:7420"+path, strings.NewReader(body)))
		if rec.Code != status || !strings.Contains(rec.Body.String(), contains) {
			t.Errorf("%s %s %q: status %d, body %q", method, path, body, rec.Code, rec.Body.String())
		}
	}
	bin := t.TempDir()
	chooser := func(script string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, "osascript"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	dir := filepath.Join(t.TempDir(), "my repo")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	do("GET", "/api/settings", "", http.StatusOK, `"permissionMode":"auto","folders":[]`)
	chooser("printf '%s/\\n' '" + dir + "'")
	do("POST", "/api/folders/pick", "", http.StatusOK, `"name":"my repo"`)
	chooser("echo 'User canceled. (-128)' >&2; exit 1")
	do("POST", "/api/folders/pick", "", http.StatusNoContent, "")
	chooser("echo '/nonexistent/lunar/'")
	do("POST", "/api/folders/pick", "", http.StatusUnprocessableEntity, "folder_unavailable")
	do("GET", "/api/settings", "", http.StatusOK, `"id":1,"name":"my repo"`)

	do("PUT", "/api/settings/permission-mode", `{"mode":"yolo"}`, http.StatusNoContent, "")
	do("PUT", "/api/settings/permission-mode", `{"mode":"ask"}`, http.StatusBadRequest, "invalid")
	do("PUT", "/api/settings/permission-mode", `nonsense`, http.StatusBadRequest, "invalid")
	do("DELETE", "/api/folders/x", "", http.StatusBadRequest, "invalid")
	do("DELETE", "/api/folders/1", "", http.StatusNoContent, "")
	do("GET", "/api/settings", "", http.StatusOK, `"permissionMode":"yolo","folders":[]`)

	// Another site cannot open the chooser or change the mode.
	for _, req := range []*http.Request{
		httptest.NewRequest("POST", "http://127.0.0.1:7420/api/folders/pick", nil),
		httptest.NewRequest("PUT", "http://127.0.0.1:7420/api/settings/permission-mode", strings.NewReader(`{"mode":"auto"}`)),
	} {
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("cross-site %s %s: %d", req.Method, req.URL.Path, rec.Code)
		}
	}
}

func TestSSHAliasesAPI(t *testing.T) {
	handler, _ := testHandler(t)
	if rec := call(handler, "GET", "/api/ssh/aliases", "", ""); rec.Code != http.StatusForbidden || errorCode(t, rec) != "no_session" {
		t.Errorf("without a session: %d", rec.Code)
	}
	var session struct{ Token string }
	json.Unmarshal(call(handler, "GET", "/api/session", "", "").Body.Bytes(), &session)
	get := func() (int, string) {
		rec := call(handler, "GET", "/api/ssh/aliases", "", "", sessionHeader, session.Token)
		return rec.Code, rec.Body.String()
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	if code, body := get(); code != http.StatusOK || strings.TrimSpace(body) != `{"aliases":[]}` {
		t.Errorf("no config: %d %s", code, body)
	}
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := "Host lab *.lan\n  HostName 192.0.2.10\n  IdentityFile ~/.ssh/lab_key\nHost build\n"
	if err := os.WriteFile(filepath.Join(home, ".ssh", "config"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	code, body := get()
	if code != http.StatusOK || strings.TrimSpace(body) != `{"aliases":["lab","build"]}` {
		t.Errorf("config: %d %s", code, body)
	}
}

func TestSummarizationAPI(t *testing.T) {
	handler, _ := testHandler(t)
	const path = "/api/settings/summarization"
	const defaults = `"summarization":{"codex":"codex","claude":"claude","opencode":"disabled","openCodeModel":""}`
	const valid = `"summarization":{"codex":"disabled","claude":"opencode","opencode":"codex","openCodeModel":"provider/org/model"}`
	check := func(want string) {
		t.Helper()
		rec := call(handler, "GET", "/api/settings", "", "")
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("settings: %s", rec.Body)
		}
	}
	check(defaults)
	if rec := call(handler, "PUT", path, "", "{"+valid+"}"); rec.Code != 204 {
		t.Fatalf("PUT: %d %s", rec.Code, rec.Body)
	}
	for _, bad := range []string{
		strings.Replace(valid, "disabled", "other", 1),
		strings.Replace(valid, "provider/org/model", "", 1),
		strings.Replace(valid, "provider/org/model", "/model", 1),
		strings.Replace(valid, "provider/org/model", "provider/", 1),
		strings.Replace(valid, "provider/org/model", "provider/bad key", 1),
		strings.Replace(defaults, `"codex":"codex"`, `"codex":"opencode"`, 1),
		strings.Replace(defaults, "disabled", "opencode", 1),
	} {
		if rec := call(handler, "PUT", path, "", "{"+bad+"}"); rec.Code != 400 {
			t.Errorf("PUT %s: %d %s", bad, rec.Code, rec.Body)
		}
		check(valid)
	}
}
