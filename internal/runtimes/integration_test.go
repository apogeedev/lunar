//go:build integration

package runtimes

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestIntegrationRealPATH runs Lunar's discovery against the real PATH. It
// fails, naming the executable, if any supported CLI is missing, unreadable
// or below its floor. Probes use an empty temporary HOME so no developer
// credentials, browser consent, model requests or paid quota are involved.
func TestIntegrationRealPATH(t *testing.T) {
	home := t.TempDir()
	env := []string{
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + home + "/.config",
		"XDG_DATA_HOME=" + home + "/.local/share",
		"XDG_CACHE_HOME=" + home + "/.cache",
		"TMPDIR=" + os.TempDir(),
		"CI=1",
		"NO_COLOR=1",
	}
	snap := Detect(context.Background(), Options{Env: env, Timeout: 20 * time.Second})
	if len(snap.Runtimes) != 3 {
		t.Fatalf("rows = %d, want 3", len(snap.Runtimes))
	}
	for _, r := range snap.Runtimes {
		if r.Install.State != Installed {
			t.Errorf("preflight: executable %q not found on PATH", r.Executable)
			continue
		}
		if r.Version.State != VersionSupported {
			t.Errorf("%s (%s): version %s %q, want supported (floor %s)", r.Executable, r.Install.Path, r.Version.State, r.Version.Value, r.Version.Floor)
			continue
		}
		t.Logf("%s %s at %s", r.Executable, r.Version.Value, r.Install.Path)
	}
}
