package summaries

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/apogeedev/lunar/internal/runtimes"
)

func TestOpenCodeUnavailable(t *testing.T) {
	for _, version := range []string{"missing", "2.5.0", "2.5.1"} {
		t.Run(version, func(t *testing.T) {
			dir := t.TempDir()
			c := OpenCode{Model: "stub/org/chat", Runtimes: runtimes.Options{Path: dir, Env: []string{"HOME=" + dir}}}
			if version != "missing" {
				script := `#!/bin/sh
if [ "$1" = --version ]; then echo "opencode v` + version + `"; exit 0; fi
touch "$HOME/started"
exit 1
`
				if err := os.WriteFile(filepath.Join(dir, "opencode"), []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if version == "2.5.1" {
				c.Model = "missing-provider"
			}
			if _, err := c.Select(t.Context()); !errors.Is(err, ErrUnavailable) {
				t.Errorf("select: %v", err)
			}
			if _, err := c.Title(t.Context(), "private"); !errors.Is(err, ErrUnavailable) {
				t.Errorf("title: %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, "started")); !os.IsNotExist(err) {
				t.Error("started server")
			}
		})
	}
}
