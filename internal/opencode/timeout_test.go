package opencode

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestInspectDistinguishesTimeoutFromFailure(t *testing.T) {
	old := authListTimeout
	authListTimeout = 500 * time.Millisecond
	defer func() { authListTimeout = old }()
	for _, tc := range []struct {
		script  string
		timeout bool
	}{{"exec sleep 30", true}, {"exit 2", false}} {
		path := filepath.Join(t.TempDir(), "opencode")
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+tc.script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := Inspect(context.Background(), Env{Path: path, Env: []string{"PATH=/bin:/usr/bin"}}, nil)
		if err == nil || errors.Is(err, context.DeadlineExceeded) != tc.timeout {
			t.Errorf("%q: err = %v, want timeout %v", tc.script, err, tc.timeout)
		}
	}
}
