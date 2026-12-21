package relay

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/apogeedev/lunar/internal/readiness"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/runtimes"
)

// maxChecks bounds the readiness checks at work. Each starts several processes.
const maxChecks = 4

// readiness serves remote.OpReadiness. When the controller cancels, the programs
// it started are killed.
func (c *session) readiness(ctx context.Context, call remote.Call) (remote.Reply, error) {
	s := c.s
	var args remote.ReadinessArgs
	if len(call.Args) > 0 {
		if err := json.Unmarshal(call.Args, &args); err != nil {
			return remote.Reply{}, failure(remote.CodeInvalidArgs, remote.NotApplied, err)
		}
	}
	for _, id := range args.Only {
		if !slices.ContainsFunc(runtimes.Registry(), func(sp runtimes.Spec) bool { return sp.ID == id }) {
			return remote.Reply{}, failure(remote.CodeUnsupportedRuntime, remote.NotApplied, errors.New("no such runtime"))
		}
	}
	select {
	case <-c.ready:
	case <-ctx.Done():
		return remote.Reply{}, ctx.Err()
	}
	select {
	case s.checks <- struct{}{}:
		defer func() { <-s.checks }()
	case <-ctx.Done():
		return remote.Reply{}, ctx.Err()
	}
	s.opts.Environment()
	unknown := false
	env, err := runs.PaneEnv(ctx, s.opts.Layout.TmuxSocket)
	if err != nil {
		if ctx.Err() != nil {
			return remote.Reply{}, ctx.Err()
		}
		// The tools need no more than the PATH, which panes have from here.
		env = runs.OwnEnv()
		// Nothing can be launched without tmux, which its own entry says. With it,
		// what the runtimes say here need not hold in a pane.
		if !errors.Is(err, runs.ErrNoTmux) {
			s.opts.Logf("readiness: %v", err)
			unknown = true
		}
	}
	found := readiness.Check(ctx, readiness.Options{Env: s.agentEnv(env), EnvUnknown: unknown, Only: args.Only,
		Served: func(id string) bool { return s.opts.Adapters[id] != nil }})
	readiness.Fit(&found, c.conn.Limits().MaxFrame)
	return marshalReply(found)
}
