package main

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/codexrpc"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/onboarding"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/connmgr"
	"github.com/apogeedev/lunar/internal/runtimes"
)

// validateTarget checks a handoff's model and effort against the destination
// runtime's own catalog, so a source's model name never reaches a target. An
// empty model means the runtime's default. When a catalog cannot be read
// (not signed in, not probed) the choice cannot be verified, so only a model
// or effort the catalog positively lacks is refused. OpenCode has no server-side
// catalog (its providers are read by the browser flow), so only the runtime
// is checked there.
func validateTarget(detect func(context.Context) runtimes.Snapshot, flows *onboarding.Controller) func(context.Context, string, string, string) error {
	return func(ctx context.Context, runtime, model, effort string) error {
		var known []efforts
		switch runtime {
		case "claude":
			for _, row := range detect(ctx).Runtimes {
				if row.ID != runtime {
					continue
				}
				if row.Models.State != runtimes.ModelsReady {
					return nil // catalog cannot be read here: only known-bad choices are refused
				}
				for _, m := range row.Models.Items {
					known = append(known, efforts{ids: []string{m.Value, m.ResolvedModel}, levels: m.SupportedEffortLevels})
				}
			}
		case "codex":
			models, err := flows.Models(ctx, runtime)
			if err != nil {
				return nil // no signed-in catalog to check against; the browser validated
			}
			known = fromCodex(models)
		default:
			return nil
		}
		if model == "" {
			if effort != "" {
				return errors.New("effort needs a model")
			}
			return nil
		}
		for _, k := range known {
			if !slices.Contains(k.ids, model) {
				continue
			}
			if effort != "" && !slices.Contains(k.levels, effort) {
				return fmt.Errorf("effort %q is not offered for %s", effort, model)
			}
			return nil
		}
		return fmt.Errorf("model %q is not offered by %s", model, runtime)
	}
}

type efforts struct {
	ids    []string
	levels []string
}

func fromCodex(models []codexrpc.Model) []efforts {
	out := make([]efforts, 0, len(models))
	for _, m := range models {
		out = append(out, efforts{ids: []string{m.ID}, levels: m.Efforts})
	}
	return out
}

// validateRemoteRuntime checks the remote catalog and classifies failures for
// the supervisor, which retries transport failures before dispatching a launch.
func validateRemoteRuntime(ssh *sshAccess, fixture, requireCatalog bool) func(context.Context, board.MachineID, *connmgr.Lease, string, string, string) error {
	return func(ctx context.Context, machine board.MachineID, lease *connmgr.Lease, runtime, model, effort string) error {
		if fixture && runtime == "fixture" {
			return nil
		}
		err := ssh.checkRuntime(ctx, machine, lease, runtime, model, effort, requireCatalog)
		if err == nil {
			return nil
		}
		if _, code := runtimeErrorCode(err); code != "" {
			return err
		}
		var refusal *remote.Error
		if errors.As(err, &refusal) && (refusal.Code == remote.CodeUnsupportedOp || refusal.Code == remote.CodeUnsupportedRuntime) {
			return &sshNotReady{ErrRuntimeNotReady, runtime, remote.StateUnsupported, remote.ReasonNotServed}
		}
		return fmt.Errorf("%w: %w", launch.ErrRemoteUnavailable, err)
	}
}
