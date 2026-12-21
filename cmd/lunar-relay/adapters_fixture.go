//go:build fixture

// The disposable integration build: lunar-relay with a scripted runtime and no
// other, which keeps everything under a private directory in /tmp and refuses to
// run without one. See docs/SSH_RELAY_SUPERVISOR.md, "Fixture build".
package main

import (
	"os"
	"path/filepath"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/relay"
	"github.com/apogeedev/lunar/internal/relayfixture"
)

// testRoot is the directory that holds everything, unless the environment names
// one. SSH passes no environment, so a build can carry it:
// -ldflags "-X main.testRoot=/tmp/<name>".
var testRoot string

const testRootEnv = "LUNAR_RELAY_TEST_ROOT"

// In a pane, this program is the scripted agent.
func init() { relayfixture.RunIfAgent() }

func runtimeAdapters(dir string) map[string]launch.Adapter { return relayfixture.Adapters(dir) }

func places() (home, tmp string, err error) {
	root := os.Getenv(testRootEnv)
	if root == "" {
		root = testRoot
	}
	if err := relayfixture.CheckRoot(root, os.Getuid()); err != nil {
		return "", "", &relay.UnsafeError{Path: "test root " + root, Reason: err.Error()}
	}
	home, tmp = filepath.Join(root, "home"), filepath.Join(root, "tmp")
	for _, dir := range []string{home, tmp} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", "", err
		}
	}
	// The supervisor and the agents it starts inherit these.
	for name, value := range map[string]string{testRootEnv: root, "HOME": home, "TMPDIR": tmp} {
		if err := os.Setenv(name, value); err != nil {
			return "", "", err
		}
	}
	return home, tmp, nil
}
