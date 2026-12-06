package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"lunar/internal/board"
	"lunar/internal/runtimes"
)

// onboardingHandler serves a fake codex that prints a URL and sleeps.
func onboardingHandler(t *testing.T) http.Handler {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\ncase \"$1\" in --version) echo 'codex 0.200.0';; login) case \"$2\" in status) echo 'Not logged in';exit 1;; *) echo https://example.test/x; sleep 30;; esac;; esac\n"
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
	h, err := newHandler(store, func(ctx context.Context) runtimes.Snapshot { return runtimes.Detect(ctx, opts) }, flows)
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
