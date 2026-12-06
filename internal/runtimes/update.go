package runtimes

import (
	"context"
	"os"
	"time"
)

// UpdateState is the outcome of a user-requested runtime update.
type UpdateState string

const (
	// Updated: the CLI's own updater exited successfully and the row was
	// probed again.
	Updated UpdateState = "updated"
	// UpdateManual: the updater could not run or failed (an elevated or
	// unsupported installation, for example); Guidance says what to do.
	UpdateManual UpdateState = "manual"
	// UpdateUnsupported: Lunar has no updater for this runtime.
	UpdateUnsupported UpdateState = "unsupported"
	// UpdateNotInstalled: there is nothing to update.
	UpdateNotInstalled UpdateState = "not_installed"
)

// UpdateResult carries only a whitelisted state, fixed guidance text and the
// re-probed row; the updater's output is never kept.
type UpdateResult struct {
	State    UpdateState `json:"state"`
	Guidance string      `json:"guidance,omitempty"`
	Row      Row         `json:"row"`
}

const updateTimeout = 5 * time.Minute

var updateGuidance = map[string]string{
	"claude": "Claude Code could not update itself. Update it with the package manager that installed it, " +
		"for example `npm install -g @anthropic-ai/claude-code@latest` or `brew upgrade claude-code`, then choose Check again.",
	"codex": "Codex could not update itself. Update it with the package manager that installed it, " +
		"for example `npm install -g @openai/codex@latest` or `brew upgrade codex`, then choose Check again.",
}

// Update runs the runtime's own update command, which selects its installation
// channel, then probes the runtime again. It starts only the registry's
// allowlisted arguments and only for the runtime the caller named. A failed
// update changes nothing about credentials and reports fixed guidance.
func Update(ctx context.Context, id string, opts Options) UpdateResult {
	if opts.Path == "" {
		opts.Path = os.Getenv("PATH")
	}
	var spec Spec
	for _, sp := range Registry() {
		if sp.ID == id {
			spec = sp
		}
	}
	if spec.ID == "" || len(spec.UpdateArgs) == 0 {
		return UpdateResult{State: UpdateUnsupported}
	}
	opts.Only = []string{id}
	probe := func() Row { return Detect(ctx, opts).Runtimes[0] }
	path, err := resolve(spec.Executable, opts.Path)
	if err != nil {
		return UpdateResult{State: UpdateNotInstalled, Row: probe()}
	}
	timeout := updateTimeout
	if opts.Timeout > 0 {
		timeout = opts.Timeout
	}
	_, err = run(ctx, path, spec.UpdateArgs, childEnv(opts), timeout)
	res := UpdateResult{State: Updated, Row: probe()}
	if err != nil {
		res.State, res.Guidance = UpdateManual, updateGuidance[id]
	}
	return res
}
