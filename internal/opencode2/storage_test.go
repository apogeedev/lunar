package opencode2

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apogeedev/lunar/internal/runs"
)

func TestFinalReadRetryAndCancellation(t *testing.T) {
	a, run := fakeRun(t, http.NotFoundHandler())
	a.Path = filepath.Join(t.TempDir(), "missing-opencode")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	run.State = runs.Ended

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for range storageTries + 1 {
		seen, err := a.Observe(cancelled, run, "", "")
		if !errors.Is(err, context.Canceled) || len(seen.Records) != 0 {
			t.Fatalf("cancelled read: %+v, %v", seen, err)
		}
	}
	for range storageTries - 1 {
		seen, err := a.Observe(t.Context(), run, "", "")
		if err == nil || len(seen.Records) != 0 {
			t.Fatalf("retry: %+v, %v", seen, err)
		}
	}
	seen, err := a.Observe(t.Context(), run, "", "")
	if err != nil || len(seen.Records) != 1 || seen.Records[0].Kind != "notice" ||
		!strings.Contains(string(seen.Records[0].Payload), "Lunar could not read the end of this session from OpenCode") {
		t.Fatalf("exhausted retries: %+v, %v", seen, err)
	}
}
