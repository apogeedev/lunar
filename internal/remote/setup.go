package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

const (
	// CapabilitySetup is advertised by a relay that serves OpSetupPlan and
	// OpSetupApply.
	CapabilitySetup = "setup.v1"
	// OpSetupPlan finds out how one tool can be installed or updated on the
	// relay's machine. It changes nothing. Args: SetupPlanArgs. Result: SetupPlan.
	OpSetupPlan = "setup.plan"
	// OpSetupApply does what a plan says. Call.Operation is required. The relay
	// plans again and refuses with CodePlanChanged if the result is not the plan
	// that the user has seen. Nothing but the relay's own fixed methods is ever
	// run. Args: SetupApplyArgs. Result: SetupResult, or a Pending reply while it
	// is at work, which goes on without the connection.
	OpSetupApply = "setup.apply"
)

// Codes of a refused OpSetupApply, each with NotApplied. CodeBusy means that the
// tool is being changed already.
const (
	CodePlanChanged = "plan_changed"
	// CodeManual means that the plan is one for the user to carry out.
	CodeManual = "manual_only"
)

// SetupPlanArgs name a tool: "tmux" or the ID of a runtime.
type SetupPlanArgs struct {
	Tool string `json:"tool"`
}

// SetupApplyArgs name the plan that the user agreed to.
type SetupApplyArgs struct {
	Tool   string `json:"tool"`
	Digest string `json:"digest"`
}

// What a plan does.
const (
	SetupInstall = "install"
	SetupUpdate  = "update"
	// SetupNone: there is nothing to do.
	SetupNone = "none"
)

// Methods of a plan: what owns the tool, or will.
const (
	MethodInstaller = "installer" // the vendor's own, for one user
	MethodNPM       = "npm"
	MethodPNPM      = "pnpm"
	MethodBun       = "bun"
	MethodBrew      = "brew"
	MethodAPT       = "apt"
	MethodSnap      = "snap"
	MethodManager   = "version_manager" // Volta, mise or asdf
	MethodUnknown   = "unknown"
)

// Scopes of a plan.
const (
	ScopeUser   = "user"
	ScopeSystem = "system"
)

// Reasons why the relay leaves a plan to the user.
const (
	// SetupUnsupportedSystem: not a supported Ubuntu or Debian.
	SetupUnsupportedSystem = "unsupported_system"
	// SetupNeedsRoot: it needs privileges that the relay does not have. It never
	// asks for them.
	SetupNeedsRoot = "needs_root"
	// SetupNoPermission: the account cannot write where the tool is or would be.
	SetupNoPermission = "no_permission"
	// SetupMissingProgram: the method needs SetupPlan.Missing first.
	SetupMissingProgram = "missing_program"
	// SetupOtherOwner: something that the relay does not operate installed it.
	SetupOtherOwner = "other_owner"
	// SetupOpenCodeMajor requires the operator to replace OpenCode 1.
	SetupOpenCodeMajor = "opencode_major_upgrade"
	// SetupPathTaken: a file that no installer made is in the way.
	SetupPathTaken = "path_taken"
	// SetupReleaseTooOld: the system's packages have only a version below Floor.
	SetupReleaseTooOld = "release_too_old"
	// SetupInUse: conversations are running in it.
	SetupInUse = "in_use"
	// SetupPackagesUnknown: the system's package manager does not say what it would
	// install, as before its lists were ever fetched.
	SetupPackagesUnknown = "packages_unknown"
	// SetupOtherPackages: packages that are installed already would change too.
	// SetupPlan.Packages has them.
	SetupOtherPackages = "other_packages"
)

// SetupSystem is the machine as it describes itself.
type SetupSystem struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Host string `json:"host"`
	User string `json:"user"`
	// Supported says whether it is an Ubuntu or Debian that the relay changes.
	Supported bool `json:"supported"`
}

// SetupPackage is a package of the system that a plan installs or changes.
type SetupPackage struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	// Arch is the package's own architecture, as "arm64" or "all".
	Arch string `json:"arch,omitempty"`
	// Before is the version there now, if any.
	Before string `json:"before,omitempty"`
}

// SetupPlan is one change to one tool.
type SetupPlan struct {
	Tool   string      `json:"tool"`
	Name   string      `json:"name"`
	System SetupSystem `json:"system"`
	Action string      `json:"action"`
	// Automatic says whether the relay can do it. If not, Reason says why, and
	// Commands, if any, are for the user's terminal.
	Automatic bool   `json:"automatic"`
	Reason    string `json:"reason,omitempty"`
	Missing   string `json:"missing,omitempty"`
	Method    string `json:"method,omitempty"`
	Package   string `json:"package,omitempty"`
	Scope     string `json:"scope,omitempty"`
	// Prefix is the directory of npm that the copy is in, to which the change is
	// held. Another prefix in npm's settings does not count.
	Prefix string `json:"prefix,omitempty"`
	// Source is the address of the installer.
	Source string `json:"source,omitempty"`
	// Commands do in a terminal what the relay does itself.
	Commands []string `json:"commands,omitempty"`
	// Path and Version are of the copy there now.
	Path    string `json:"path,omitempty"`
	Version string `json:"version,omitempty"`
	Floor   string `json:"floor"`
	// Target is the version that it will have, if that is known.
	Target string `json:"target,omitempty"`
	// Packages are all that apt would install or change, the tool's own included,
	// if the relay found that out. It makes the change only if they are still these.
	Packages []SetupPackage `json:"packages,omitempty"`
	// Digest identifies all of the above.
	Digest string `json:"digest"`
}

// Outcomes of OpSetupApply.
const (
	SetupChanged = "changed"
	// SetupCurrent: it had the newest version that the method gives.
	SetupCurrent = "current"
	// SetupStillOutdated: it ran, and what agents would get is below Floor.
	SetupStillOutdated = "outdated"
	// SetupNotFound: it ran, and agents would still not find the tool.
	SetupNotFound = "not_found"
	SetupFailed   = "failed"
	SetupTimeout  = "timeout"
	// SetupUnverified: it ran to its end without an error, and what agents would get
	// could not be found out: their environment could not be read, or the tool did
	// not tell its version.
	SetupUnverified = "unverified"
	// SetupPlanChanged: the package lists were refreshed as planned, and then the
	// change would have been another one. No package was changed.
	SetupPlanChanged = "plan_changed"
	// SetupInterrupted: the relay ended meanwhile. The tool may be in any state.
	SetupInterrupted = "interrupted"
)

// SetupResult is what became of a plan. The program's output is not in it.
type SetupResult struct {
	Outcome string `json:"outcome"`
	Before  string `json:"before,omitempty"`
	After   string `json:"after,omitempty"`
	Path    string `json:"path,omitempty"`
}

// SetupPlanTimeout is enough for a relay to answer OpSetupPlan.
const SetupPlanTimeout = time.Minute

// PlanSetup asks a relay for OpSetupPlan.
func PlanSetup(ctx context.Context, c Caller, tool string) (SetupPlan, error) {
	args, err := json.Marshal(SetupPlanArgs{Tool: tool})
	if err != nil {
		return SetupPlan{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, SetupPlanTimeout)
	defer cancel()
	r, err := c.Call(ctx, Call{Op: OpSetupPlan, Args: args})
	if err != nil {
		return SetupPlan{}, err
	}
	var p SetupPlan
	if err := json.Unmarshal(r.Result, &p); err != nil {
		return SetupPlan{}, fmt.Errorf("%s result: %w", OpSetupPlan, err)
	}
	if p.Tool != tool || p.Digest == "" {
		return SetupPlan{}, fmt.Errorf("%s result: not a plan for %s", OpSetupPlan, tool)
	}
	return p, nil
}
