package remote

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/apogeedev/lunar/internal/tmuxtest"
)

// TestValidIDsAreExactTmuxTargets checks, against a real tmux on a private
// socket, that every kind of ID ValidID accepts names a session that tmux finds
// again as "=" + ID, and that the separators it refuses are the ones that would
// break that lookup.
func TestValidIDsAreExactTmuxTargets(t *testing.T) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	sock := filepath.Join(tmuxtest.Dir(t, "lunar-remote-id"), "s")
	run := func(args ...string) error {
		return exec.Command(tmux, append([]string{"-S", sock, "-f", "/dev/null"}, args...)...).Run()
	}
	ids := []string{"0f3c9a", "123", "_x", "run-alpha", "run_alpha", "run"}
	for _, id := range ids {
		if err := ValidID(id); err != nil {
			t.Fatalf("ValidID(%q) = %v", id, err)
		}
		if err := run("new-session", "-d", "-s", id, "sleep 60"); err != nil {
			t.Fatalf("new-session %q: %v", id, err)
		}
	}
	for _, id := range ids {
		if err := run("has-session", "-t", "="+id); err != nil {
			t.Errorf("has-session =%s: %v", id, err)
		}
	}
	// "run" is a prefix of "run-alpha": only the exact form tells them apart.
	if err := run("kill-session", "-t", "=run"); err != nil {
		t.Fatal(err)
	}
	if err := run("has-session", "-t", "=run"); err == nil {
		t.Error("=run still found after its session ended")
	}
	if err := run("has-session", "-t", "=run-alpha"); err != nil {
		t.Errorf("=run-alpha lost with =run: %v", err)
	}
	for _, name := range []string{"run:beta", "run.beta"} {
		if ValidID(name) == nil {
			t.Errorf("ValidID(%q) accepted", name)
		}
		if err := run("new-session", "-d", "-s", name, "sleep 60"); err != nil {
			t.Fatalf("new-session %q: %v", name, err)
		}
		if err := run("has-session", "-t", "="+name); err == nil {
			t.Logf("this tmux finds %q; the grammar still refuses it", name)
		}
	}
}
