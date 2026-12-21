//go:build !fixture

package main

import (
	"path/filepath"

	"github.com/apogeedev/lunar/internal/claude"
	"github.com/apogeedev/lunar/internal/launch"
)

func init() {
	runtimeFactories["claude"] = func(dir string) launch.Adapter {
		return claude.New(claude.Options{
			Dir: filepath.Join(dir, "claude"),
			// The parent of runs is the relay's stable layout key.
			SessionNamespace: filepath.Base(filepath.Dir(dir)),
		})
	}
}
