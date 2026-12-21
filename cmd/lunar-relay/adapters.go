//go:build !fixture

package main

import (
	"os"
	"path/filepath"

	"github.com/apogeedev/lunar/internal/codex"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/opencode"
)

// runtimeFactories is populated by the production providers. The relay uses
// the resulting adapters for both launch and readiness.
var runtimeFactories = map[string]func(string) launch.Adapter{
	"codex": func(dir string) launch.Adapter {
		return codex.New(codex.Options{Dir: filepath.Join(dir, "codex"), Relay: true})
	},
	"opencode": func(dir string) launch.Adapter {
		return opencode.NewAdapter(filepath.Join(dir, "opencode"))
	},
}

// dir is the run store of this profile's relay on the remote machine.
func runtimeAdapters(dir string) map[string]launch.Adapter {
	adapters := make(map[string]launch.Adapter, len(runtimeFactories))
	for id, newAdapter := range runtimeFactories {
		adapters[id] = newAdapter(dir)
	}
	return adapters
}

// places gives the home and temporary directories that hold the relay's state
// and sockets.
func places() (home, tmp string, err error) {
	home, err = os.UserHomeDir()
	return home, tmpDir, err
}
