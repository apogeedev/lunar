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
	res := runtimes.UpdateResult{State: runtimes.Updated, Row: runtimes.Detect(ctx, opts).Runtimes[0]}
	switch {
	case st.Event.Kind == onboarding.EventSuccess:
	case st.Event.Reason == onboarding.ReasonNotReady:
		res.State = runtimes.UpdateNotInstalled
	default:
		res.State = runtimes.UpdateManual
		res.Guidance = st.Event.Detail
		if res.Guidance == "" {
			res.Guidance = "OpenCode could not update itself. Update it with the tool you used to install it, then choose Check again."
		}
	}
	return res, nil
}
