package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// tools/relay.sh itself, with settings of "go env -w" in a file of the test's.
func TestScriptWithPersistedSettings(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles the relays")
	}
	for _, name := range []string{"go", "bash"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skip(name + " is not on PATH")
		}
	}
	// This user's own places for modules and caches, which may be persisted too.
	var places strings.Builder
	for _, name := range kept {
		value, err := exec.Command("go", "env", name).Output()
		if err != nil {
			t.Fatal(err)
		}
		if v := strings.TrimSpace(string(value)); v != "" {
			fmt.Fprintf(&places, "%s=%s\n", name, v)
		}
		t.Setenv(name, "") // so that the file counts
	}
	for _, name := range []string{"GOFLAGS", "GOEXPERIMENT", "GOAMD64", "GOARM64"} {
		t.Setenv(name, "")
	}
	dir := t.TempDir()
	run := func(settings string) (lines []string, stderr string, err error) {
		t.Helper()
		file := filepath.Join(t.TempDir(), "env")
		if err := os.WriteFile(file, []byte(settings), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "../relay.sh", "--dir", dir, "--overlay", "--tags", "relayassets")
		cmd.Env = append(os.Environ(), "GOENV="+file)
		var errs bytes.Buffer
		cmd.Stderr = &errs
		out, err := cmd.Output()
		return strings.Split(strings.TrimSpace(string(out)), "\n"), errs.String(), err
	}

	plain, stderr, err := run(places.String())
	if err != nil || len(plain) != 2 || plain[0] != "relayassets" || !strings.Contains(stderr, "Building the Linux relays") {
		t.Fatalf("%q, %v\n%s", plain, err, stderr)
	}
	for _, tc := range []struct{ settings, tags string }{
		// It needs cgo, which the tool is built without.
		{"GOFLAGS=-ldflags=-linkmode=external -tags=fixture\n", "relayassets,fixture"},
		{"GOFLAGS=-trimpath\n", "relayassets"},
		{"GOAMD64=v3\nGOARM64=v8.1\nGOFLAGS=-gcflags=-N\n", "relayassets"},
	} {
		got, stderr, err := run(places.String() + tc.settings)
		if err != nil || len(got) != 2 || got[0] != tc.tags || got[1] != plain[1] {
			t.Errorf("%q: %q, want the overlay %s, %v\n%s", tc.settings, got, plain[1], err, stderr)
		}
		if strings.Contains(stderr, "Building the Linux relays") {
			t.Errorf("%q: built the relays again", tc.settings)
		}
	}

	// Where modules come from and are kept still counts.
	var other strings.Builder
	for line := range strings.Lines(places.String()) {
		if !strings.HasPrefix(line, "GOPROXY=") && !strings.HasPrefix(line, "GOMODCACHE=") {
			other.WriteString(line)
		}
	}
	fmt.Fprintf(&other, "GOPROXY=off\nGOMODCACHE=%s\n", t.TempDir())
	if _, stderr, err := run(other.String()); err == nil || !strings.Contains(stderr, "GOPROXY=off") {
		t.Errorf("without modules: %v\n%s", err, stderr)
	}
}
