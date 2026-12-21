//go:build !fixture

package main

import (
	"os"
	"path/filepath"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/opencode"
)

// runtimeAdapters supplies the relay's launch adapters and readiness capabilities.
// dir is the run store of this profile's relay on the remote machine.
func runtimeAdapters(dir string) map[string]launch.Adapter {
	return map[string]launch.Adapter{
		"opencode": opencode.NewAdapter(filepath.Join(dir, "opencode")),
	}
}

// places gives the home and temporary directories that hold the relay's state
// and sockets.
func places() (home, tmp string, err error) {
	home, err = os.UserHomeDir()
	return home, tmpDir, err
}
