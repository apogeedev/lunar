package runtimes

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	// UpdateStillOutdated: the update finished but the re-probed executable is
	// still below the supported floor (a different copy on PATH, or a package
	// manager that holds the version back).
	UpdateStillOutdated UpdateState = "outdated"
	// UpdateBusy: another update of the same runtime is already running.
	UpdateBusy UpdateState = "busy"
)

// UpdateResult carries only a whitelisted state, fixed guidance text and the
// re-probed row; the updater's output is never kept.
type UpdateResult struct {
	State    UpdateState `json:"state"`
	Guidance string      `json:"guidance,omitempty"`
	Row      Row         `json:"row"`
}

const updateTimeout = 5 * time.Minute

// Channel names the package manager that owns an installed executable, as far
// as its resolved path shows; "" when it cannot be told.
type Channel string

const (
	ChannelBrew Channel = "brew"
	ChannelNPM  Channel = "npm"
	ChannelPNPM Channel = "pnpm"
	ChannelBun  Channel = "bun"
)

// packages maps a runtime to its package name per channel.
var packages = map[string]map[Channel]string{
	"claude":   {ChannelBrew: "claude-code", ChannelNPM: "@anthropic-ai/claude-code", ChannelPNPM: "@anthropic-ai/claude-code", ChannelBun: "@anthropic-ai/claude-code"},
	"codex":    {ChannelBrew: "codex", ChannelNPM: "@openai/codex", ChannelPNPM: "@openai/codex", ChannelBun: "@openai/codex"},
	"opencode": {ChannelBrew: "homebrew/core/opencode", ChannelNPM: "@opencode/cli", ChannelPNPM: "@opencode/cli", ChannelBun: "@opencode/cli"},
}

// Package is the runtime's package name on a channel, or "".
func Package(id string, ch Channel) string { return packages[id][ch] }

// OpenCodeInstaller is the official OpenCode 2 native installer.
const OpenCodeInstaller = "https://opencode.ai/v2/install"

// OpenCodeNPMAllowScripts permits the postinstall that installs the binary.
const OpenCodeNPMAllowScripts = "--allow-scripts=@opencode/cli"

const OpenCodeMigrationGuidance = "OpenCode 2 replaces OpenCode 1. Run `opencode upgrade --major`, then choose Check again. If your version lacks --major, remove OpenCode 1 using its installer or package manager, then run `curl -fsSL " + OpenCodeInstaller + " | bash`."

func OpenCodeLegacy(version string) bool {
	return strings.HasPrefix(version, "1.")
}

// ProbeOpenCodeVersion checks the exact executable selected for an update.
func ProbeOpenCodeVersion(ctx context.Context, path string, env []string) (VersionState, string) {
	out, err := run(ctx, path, []string{"--version"}, env, defaultTimeout)
	if err != nil {
		return VersionUnknown, ""
	}
	return judge(out, openCodeFloor)
}

// PackageFor identifies the installed formula where OpenCode has two names.
func PackageFor(id string, ch Channel, path string) string {
	if id == "opencode" && ch == ChannelBrew {
		real, err := filepath.EvalSymlinks(path)
		if strings.Contains(filepath.ToSlash(path), "/Cellar/opencode-v2/") || err == nil && strings.Contains(filepath.ToSlash(real), "/Cellar/opencode-v2/") {
			return "anomalyco/tap/opencode-v2"
		}
	}
	return Package(id, ch)
}

// ResolveChannel inspects the executable's real location. It never runs it.
func ResolveChannel(path string) Channel {
	if path == "" {
		return ""
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		real = path
	}
	targets := []string{filepath.ToSlash(path), filepath.ToSlash(real)}
	// Concrete ownership evidence in either location outranks the shared
	// Homebrew prefix, which npm globals can also live under.
	for _, p := range targets {
		switch {
		case strings.Contains(p, "/Cellar/"), strings.Contains(p, "/Caskroom/"):
			return ChannelBrew
		}
	}
	for _, p := range targets {
		switch {
		case strings.Contains(p, "/.bun/"):
			return ChannelBun
		case strings.Contains(p, "/pnpm/"), strings.Contains(p, "/.pnpm"):
			return ChannelPNPM
		case strings.Contains(p, "/node_modules/"), strings.Contains(p, "/.npm"), strings.Contains(p, "/npm/"), strings.Contains(p, "/.nvm/"):
			return ChannelNPM
		}
	}
	for _, p := range targets {
		if strings.Contains(p, "/Homebrew/") || strings.Contains(p, "/homebrew/") || strings.Contains(p, "/linuxbrew/") {
			return ChannelBrew
		}
	}
	return ""
}

// GuidanceFor is the fixed instruction for updating a runtime by hand, naming
// the owning package manager when the installation reveals it.
func GuidanceFor(id string, path string, stillOutdated bool) string {
	name := runtimeName(id)
	lead := name + " could not update itself."
	if selfUpdaterSkipped(ResolveChannel(path)) {
		lead = name + " is managed by a package manager, so Lunar did not run its updater."
	}
	if stillOutdated {
		lead = name + " was updated but is still below the supported version."
	}
	return guidance(id, path, lead, stillOutdated)
}

// FailedUpgradeGuidance is the instruction after an upgrade command that was
// run and did not complete, so it never claims the updater was skipped.
func FailedUpgradeGuidance(id string, path string) string {
	return guidance(id, path, runtimeName(id)+"’s upgrade ran but did not complete.", false)
}

func runtimeName(id string) string {
	for _, sp := range Registry() {
		if sp.ID == id {
			return sp.Name
		}
	}
	return id
}

func guidance(id string, path string, lead string, stillOutdated bool) string {
	ch := ResolveChannel(path)
	pkg := PackageFor(id, ch, path)
	npm, pnpm, bun := "npm install -g ", "pnpm add -g ", "bun add -g "
	if id == "opencode" {
		npm += OpenCodeNPMAllowScripts + " "
		pnpm += "--allow-build=@opencode/cli "
		bun += "--trust "
	}
	switch ch {
	case ChannelBrew:
		return lead + " It was installed with Homebrew: run `brew upgrade " + pkg + "`, then choose Check again."
	case ChannelNPM:
		return lead + " It was installed with npm: run `" + npm + pkg + "@latest`, then choose Check again."
	case ChannelPNPM:
		return lead + " It was installed with pnpm: run `" + pnpm + pkg + "@latest`, then choose Check again."
	case ChannelBun:
		return lead + " It was installed with Bun: run `" + bun + pkg + "@latest`, then choose Check again."
	}
	if id == "opencode" {
		return lead + " If you used the OpenCode installer, run `curl -fsSL " + OpenCodeInstaller + " | bash`, then choose Check again."
	}
	if stillOutdated {
		return lead + " Another copy earlier on your PATH may be the one in use. Update the installation that `" + id + "` resolves to, then choose Check again."
	}
	return lead + " Update it with the tool you used to install it, then choose Check again."
}

// selfUpdaterSkipped reports whether the channel is one the runtimes' own
// updaters do not own: Homebrew formulas and casks, pnpm and Bun globals.
// npm and native installs are the ones `<runtime> update` handles itself.
func selfUpdaterSkipped(ch Channel) bool {
	return ch == ChannelBrew || ch == ChannelPNPM || ch == ChannelBun
}

// Same-runtime updates never overlap, whichever tab asked.
var (
	updatingMu sync.Mutex
	updating   = map[string]bool{}
)

// BeginUpdate claims the runtime's update slot; it reports false when another
// update of that runtime is running. Call the returned function when done.
func BeginUpdate(id string) (func(), bool) {
	updatingMu.Lock()
	defer updatingMu.Unlock()
	if updating[id] {
		return nil, false
	}
	updating[id] = true
	return func() {
		updatingMu.Lock()
		delete(updating, id)
		updatingMu.Unlock()
	}, true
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
	done, ok := BeginUpdate(id)
	if !ok {
		return UpdateResult{State: UpdateBusy, Guidance: "Another update of " + spec.Name + " is already running. Wait for it to finish, then choose Check again."}
	}
	defer done()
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
	// A package manager owns these installations; the runtime's own updater
	// would fight it or fail half way, so the user gets the manager's command.
	if selfUpdaterSkipped(ResolveChannel(path)) {
		return UpdateResult{State: UpdateManual, Guidance: GuidanceFor(id, path, false), Row: probe()}
	}
	_, err = run(ctx, path, spec.UpdateArgs, childEnv(opts), timeout)
	res := UpdateResult{State: Updated, Row: probe()}
	switch {
	case err != nil:
		res.State, res.Guidance = UpdateManual, GuidanceFor(id, path, false)
	case res.Row.Version.State == VersionOutdated:
		res.State, res.Guidance = UpdateStillOutdated, GuidanceFor(id, path, true)
	}
	return res
}
