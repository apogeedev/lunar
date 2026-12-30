package main

import (
	"context"
	"time"

	"github.com/apogeedev/lunar/internal/onboarding"
	"github.com/apogeedev/lunar/internal/runtimes"
)

// updateRuntime updates exactly the runtime the caller named, then returns the
// re-probed row. OpenCode goes through its managed upgrade flow, which resolves
// the installation channel; the others use the runtime's own update command.
// Whatever happens, the result carries a fresh row so readiness only changes
// after the executable was probed again.
func updateRuntime(ctx context.Context, id string, opts runtimes.Options, flows *onboarding.Controller) (runtimes.UpdateResult, error) {
	opts.ProbeModels = true
	if id != "opencode" {
		return runtimes.Update(ctx, id, opts), nil
	}
	done, ok := runtimes.BeginUpdate(id)
	if !ok {
		return runtimes.UpdateResult{State: runtimes.UpdateBusy, Guidance: "Another update of OpenCode is already running. Wait for it to finish, then choose Check again."}, nil
	}
	defer done()
	started, err := flows.Start(ctx, id, "opencode.upgrade")
	if err != nil {
		return runtimes.UpdateResult{}, err
	}
	st := started.Status
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for !st.Done {
		select {
		case <-ctx.Done():
			_ = flows.Cancel(started.Flow, started.Nonce)
			return runtimes.UpdateResult{}, ctx.Err()
		case <-tick.C:
		}
		if st, err = flows.Status(started.Flow); err != nil {
			return runtimes.UpdateResult{}, err
		}
	}
	opts.Only = []string{id}
	row := runtimes.Detect(ctx, opts).Runtimes[0]
	res := runtimes.UpdateResult{State: runtimes.Updated, Row: row}
	// What the executable says now, not the flow's verdict, tells a missing
	// runtime from one that is still too old. A flow that exited cleanly and
	// then found the CLI below the floor ends as not_ready; any other failure
	// (upgrade_failed, unsupported_install, a timeout) means the upgrade did
	// not complete, so the owning manager's instructions are given instead.
	installed := row.Install.State == runtimes.Installed
	completed := st.Event.Kind == onboarding.EventSuccess ||
		(st.Event.Kind == onboarding.EventFailure && st.Event.Reason == onboarding.ReasonNotReady)
	outdated := row.Version.State == runtimes.VersionOutdated
	switch {
	case !installed:
		res.State = runtimes.UpdateNotInstalled
	case runtimes.OpenCodeLegacy(row.Version.Value) || st.Event.Reason == "major_upgrade_required":
		res.State, res.Guidance = runtimes.UpdateManual, runtimes.OpenCodeMigrationGuidance
	case completed && outdated:
		res.State, res.Guidance = runtimes.UpdateStillOutdated, runtimes.GuidanceFor(id, row.Install.Path, true)
	case st.Event.Kind == onboarding.EventSuccess:
	default:
		res.State = runtimes.UpdateManual
		// An unsupported install never ran a command; anything else did.
		if st.Event.Reason == "unsupported_install" {
			res.Guidance = runtimes.GuidanceFor(id, row.Install.Path, false)
		} else {
			res.Guidance = runtimes.FailedUpgradeGuidance(id, row.Install.Path)
		}
	}
	return res, nil
}
