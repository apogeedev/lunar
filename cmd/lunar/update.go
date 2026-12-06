package main

import (
	"context"
	"time"

	"lunar/internal/onboarding"
	"lunar/internal/runtimes"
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
	// runtime from one that is still too old.
	installed := row.Install.State == runtimes.Installed
	switch {
	case st.Event.Kind == onboarding.EventSuccess && row.Version.State != runtimes.VersionOutdated:
	case !installed:
		res.State = runtimes.UpdateNotInstalled
	case row.Version.State == runtimes.VersionOutdated:
		res.State, res.Guidance = runtimes.UpdateStillOutdated, runtimes.GuidanceFor(id, row.Install.Path, true)
	default:
		res.State = runtimes.UpdateManual
		res.Guidance = st.Event.Detail
		if res.Guidance == "" {
			res.Guidance = runtimes.GuidanceFor(id, row.Install.Path, false)
		}
	}
	return res, nil
}
