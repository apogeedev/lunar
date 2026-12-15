package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

// A write refused for a changed screen matches both errors; the caller needs to
// hear that what it saw is stale.
func TestRefusedWriteCodes(t *testing.T) {
	for code, err := range map[string]error{
		"stale":        errors.Join(launch.ErrStale, runs.ErrNotSent),
		"not_sent":     runs.ErrNotSent,
		"mode_changed": launch.ErrModeChanged,
	} {
		w := httptest.NewRecorder()
		writeError(w, err)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"`+code+`"`) {
			t.Errorf("%v: %d %s", err, w.Code, w.Body)
		}
	}
}
