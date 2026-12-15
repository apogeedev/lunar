//go:build !fixture

package main

import (
	"context"
	"path/filepath"

	"github.com/apogeedev/lunar/internal/claude"
	"github.com/apogeedev/lunar/internal/codex"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/opencode"
	"github.com/apogeedev/lunar/internal/summaries"
)

// runtimeAdapters are the runtimes that can be launched. A runtime without an
// adapter answers runtime_unsupported.
func runtimeAdapters(root string) map[string]launch.Adapter {
	return map[string]launch.Adapter{
		"claude":   claude.New(claude.Options{Dir: filepath.Join(root, "runs", "claude")}),
		"codex":    codex.New(codex.Options{Dir: filepath.Join(root, "runs", "codex")}),
		"opencode": opencode.NewAdapter(filepath.Join(root, "runs", "opencode")),
	}
}

// titleMaker makes a card title from a bug report.
func titleMaker(string) func(context.Context, string) (string, error) {
	return summaries.Codex{}.Title
}
