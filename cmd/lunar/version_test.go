package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"testing"
)

func TestVersionAPI(t *testing.T) {
	handler, _ := testHandler(t)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1/api/version", nil))
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %q, error %v", rec.Code, rec.Body.String(), err)
	}
	if len(got) != 2 || got["version"] != Version || got["commit"] != buildCommit() {
		t.Errorf("got %v, want version %q and commit %q", got, Version, buildCommit())
	}
}

func TestCommitOf(t *testing.T) {
	revision := func(value string) *debug.BuildInfo {
		return &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs", Value: "git"}, {Key: "vcs.revision", Value: value}}}
	}
	for _, tc := range []struct {
		name string
		info *debug.BuildInfo
		want string
	}{
		{"stamped", revision("6126afa0123456789abcdef0123456789abcdef0"), "6126afa"},
		{"empty revision", revision(""), "unknown"},
		{"no VCS information", &debug.BuildInfo{}, "unknown"},
		{"no build information", nil, "unknown"},
	} {
		if got := commitOf(tc.info); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
