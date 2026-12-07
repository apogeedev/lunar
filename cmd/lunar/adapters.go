//go:build !fixture

package main

import (
	"path/filepath"

	"lunar/internal/launch"
	"lunar/internal/opencode"
)

// runtimeAdapters are the runtimes that can be launched. A runtime without an
// adapter answers runtime_unsupported.
func runtimeAdapters(root string) map[string]launch.Adapter {
	return map[string]launch.Adapter{"opencode": opencode.NewAdapter(filepath.Join(root, "runs", "opencode"))}
}
