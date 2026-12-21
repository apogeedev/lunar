//go:build !fixture

package main

import (
	"os"

	"github.com/apogeedev/lunar/internal/launch"
)

// runtimeAdapters are the runtimes this relay can run: none yet, so it neither
// serves nor announces launches.
func runtimeAdapters(string) map[string]launch.Adapter { return nil }

// places gives the home and temporary directories that hold the relay's state
// and sockets.
func places() (home, tmp string, err error) {
	home, err = os.UserHomeDir()
	return home, tmpDir, err
}
