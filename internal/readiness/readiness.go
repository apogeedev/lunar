// Package readiness finds out what a relay's machine has for running agents:
// the tools that every run needs, and the runtimes with their version, sign-in
// and models. It asks the CLIs themselves, in the environment of an agent's
// pane, and reports in the types of package remote. No shell startup file is
// read, no model is asked anything, and no output of a CLI is passed on but the
// few fields named there.
package readiness

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/apogeedev/lunar/internal/codexrpc"
	"github.com/apogeedev/lunar/internal/opencode"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runtimes"
)

const (
	// probeTimeout bounds each question to a CLI, and serverTimeout one that
	// needs the CLI's server. A check asks at most two in a row, of one runtime.
	probeTimeout  = 10 * time.Second
	serverTimeout = 30 * time.Second
)

// Bounds of what is reported. Fit keeps the whole within a frame.
const (
	maxModels    = 200
	maxProviders = 50
	maxEfforts   = 12
	maxText      = 128
	maxPath      = 4096
)

// Options say how to look.
type Options struct {
	// Env is the environment of an agent's pane. Its PATH is the search path.
	Env []string
	// Served reports whether the relay can run agents of a runtime.
	Served func(runtime string) bool
	// Only restricts the check to these runtimes. Empty means all.
	Only []string
	// EnvUnknown says that Env is not known to be that of a pane, though its PATH
	// is. The runtimes are then unknown too, and not asked.
	EnvUnknown bool

	// timeout and slow replace the timeouts in tests.
	timeout, slow time.Duration
}

// Check looks at everything at once. Whatever fails or hangs, the others are
// reported as they are.
func Check(ctx context.Context, opts Options) remote.Readiness {
	if opts.timeout <= 0 {
		opts.timeout = probeTimeout
	}
	if opts.slow <= 0 {
		opts.slow = serverTimeout
	}
	base := runtimes.Options{Path: value(opts.Env, "PATH"), Env: opts.Env, Timeout: opts.timeout}
	if base.Env == nil {
		base.Env = []string{}
	}
	if base.Path == "" {
		base.Path = "/nonexistent" // not this process's own
	}
	specs := slices.DeleteFunc(runtimes.Registry(), func(s runtimes.Spec) bool {
		return len(opts.Only) > 0 && !slices.Contains(opts.Only, s.ID)
	})
	out := remote.Readiness{Tools: make([]remote.ToolStatus, 2), Runtimes: make([]remote.RuntimeStatus, len(specs))}
	var wg sync.WaitGroup
	wg.Go(func() {
		out.Tools[0] = tool("tmux", runtimes.DetectTmux(ctx, base), remote.StateOutdated)
		out.Tools[0].Floor = runtimes.TmuxFloor
	})
	wg.Go(func() {
		out.Tools[1] = tool("ps", runtimes.DetectPS(ctx, base), remote.StateUnsupported)
	})
	for i, spec := range specs {
		if opts.EnvUnknown {
			out.Runtimes[i] = remote.RuntimeStatus{ID: spec.ID, Name: spec.Name, Floor: spec.Floor,
				State: remote.StateUnknown, Reason: remote.ReasonEnvironment, Served: opts.Served != nil && opts.Served(spec.ID),
				Auth: remote.RuntimeAuth{State: remote.AuthUnknown}, Models: remote.RuntimeModels{State: remote.ModelsNotChecked}}
			continue
		}
		wg.Go(func() { out.Runtimes[i] = check(ctx, spec.ID, base, opts) })
	}
	wg.Wait()
	return out
}

// value is the last assignment of name, which is the one that counts.
func value(env []string, name string) string {
	for _, v := range slices.Backward(env) {
		if v, ok := strings.CutPrefix(v, name+"="); ok {
			return v
		}
	}
	return ""
}

func tool(id string, t runtimes.Tool, tooOld remote.ReadyState) remote.ToolStatus {
	st := remote.ToolStatus{ID: id, Path: clipPath(t.Path), Version: t.Version}
	switch {
	case t.State == runtimes.VersionUnavailable:
		st.State = remote.StateMissing
	case t.State == runtimes.VersionOutdated:
		st.State = tooOld
		if tooOld == remote.StateUnsupported {
			st.Reason = remote.ReasonFeature
		}
	case t.TimedOut:
		st.State, st.Reason = remote.StateTimeout, remote.ReasonVersion
	case t.State == runtimes.VersionSupported:
		st.State = remote.StateReady
	default:
		st.State, st.Reason = remote.StateUnknown, remote.ReasonVersion
	}
	return st
}

func check(ctx context.Context, id string, base runtimes.Options, opts Options) remote.RuntimeStatus {
	base.Only = []string{id}
	base.ProbeModels = true
	// OpenCode's own list does not tell its free access from an account.
	base.SkipAuth = id == "opencode"
	row := runtimes.Detect(ctx, base).Runtimes[0]
	st := remote.RuntimeStatus{ID: row.ID, Name: row.Name, Path: clipPath(row.Install.Path), Version: clip(row.Version.Value),
		Floor: row.Version.Floor, Served: opts.Served != nil && opts.Served(id),
		Auth:   remote.RuntimeAuth{State: string(row.Auth.State), Method: row.Auth.Method, ExpiresAt: clip(row.Auth.ExpiresAt)},
		Models: remote.RuntimeModels{State: remote.ModelsNotChecked}}

	supported := row.Version.State == runtimes.VersionSupported
	switch {
	case id == "claude" && row.Models.State != runtimes.ModelsNotProbed:
		st.Models.State = remote.ModelsReady
		if row.Models.State != runtimes.ModelsReady {
			st.Models.State = failed(row.Models.TimedOut)
		}
		for _, m := range row.Models.Items {
			add(&st.Models, remote.RuntimeModel{ID: m.Value, Name: m.DisplayName, Resolved: m.ResolvedModel, Efforts: m.SupportedEffortLevels})
		}
	case id == "codex" && supported && row.Auth.State == runtimes.AuthSignedIn:
		codexModels(ctx, row.Install.Path, base, opts, &st.Models)
	case id == "opencode" && supported:
		inspectOpenCode(ctx, row.Install.Path, base, opts, &st)
	}
	sum(&st, row, base.Path)
	return st
}

// sum settles the state of st from its parts.
func sum(st *remote.RuntimeStatus, row runtimes.Row, path string) {
	switch {
	case row.Install.State != runtimes.Installed:
		st.State = remote.StateMissing
	case row.Version.State == runtimes.VersionOutdated:
		st.State = remote.StateOutdated
	case row.Version.TimedOut:
		st.State, st.Reason = remote.StateTimeout, remote.ReasonVersion
	case row.Version.State != runtimes.VersionSupported:
		st.State, st.Reason = remote.StateUnknown, remote.ReasonVersion
		if name := runtimes.MissingInterpreter(row.Install.Path, path); name != "" {
			st.Reason, st.Interpreter = remote.ReasonInterpreter, name
		}
	case st.Auth.State == remote.AuthTimeout:
		st.State, st.Reason = remote.StateTimeout, remote.ReasonAuth
	case st.Auth.State == remote.AuthSignedOut:
		st.State = remote.StateSignedOut
	case st.Auth.State != remote.AuthSignedIn:
		st.State, st.Reason = remote.StateUnknown, remote.ReasonAuth
	case !st.Served:
		st.State, st.Reason = remote.StateUnsupported, remote.ReasonNotServed
	default:
		st.State = remote.StateReady
	}
}

func failed(timedOut bool) string {
	if timedOut {
		return remote.ModelsTimeout
	}
	return remote.ModelsFailed
}

func childEnv(base runtimes.Options) []string {
	return append(slices.Clone(base.Env), "PATH="+base.Path)
}

// codexModels lists the account's models, which no request to a model is needed
// for.
func codexModels(ctx context.Context, path string, base runtimes.Options, opts Options, out *remote.RuntimeModels) {
	ctx, cancel := context.WithTimeout(ctx, opts.slow)
	defer cancel()
	models, err := func() ([]codexrpc.Model, error) {
		c, err := codexrpc.Start(path, childEnv(base))
		if err != nil {
			return nil, err
		}
		defer c.Close()
		if err := c.Initialize(ctx); err != nil {
			return nil, err
		}
		return c.Models(ctx)
	}()
	if err != nil {
		out.State = failed(errors.Is(err, context.DeadlineExceeded))
		return
	}
	out.State = remote.ModelsReady
	for _, m := range models {
		add(out, remote.RuntimeModel{ID: m.ID, Name: m.Name, Efforts: m.Efforts, DefaultEffort: m.DefaultEffort})
	}
}

// inspectOpenCode reads OpenCode's accounts and models together, from its server.
// Free models are listed as well, and are no account.
func inspectOpenCode(ctx context.Context, path string, base runtimes.Options, opts Options, st *remote.RuntimeStatus) {
	ctx, cancel := context.WithTimeout(ctx, opts.slow)
	defer cancel()
	found, err := opencode.Inspect(ctx, opencode.Env{Path: path, Env: childEnv(base)}, nil)
	if err != nil {
		st.Auth.State = remote.AuthFailed
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			st.Auth.State = remote.AuthTimeout
		}
		return
	}
	st.Auth.State = remote.AuthSignedOut
	if found.SignedIn {
		st.Auth.State = remote.AuthSignedIn
	}
	for _, p := range found.Providers {
		if len(st.Auth.Providers) >= maxProviders || !plain(p.ID) {
			st.Auth.ProvidersTruncated = true
			continue
		}
		st.Auth.Providers = append(st.Auth.Providers, remote.RuntimeProvider{ID: p.ID, Name: clip(p.Name)})
	}
	st.Models.State = remote.ModelsReady
	for _, g := range slices.Concat(found.Models.Groups, found.Models.More) {
		for _, m := range g.Models {
			add(&st.Models, remote.RuntimeModel{ID: m.Key, Name: m.Name, Provider: g.Provider, Efforts: m.Efforts})
		}
	}
	for _, m := range found.Models.Free {
		add(&st.Models, remote.RuntimeModel{ID: m.Key, Name: m.Name, Provider: opencode.FreeProvider, Free: true, Efforts: m.Efforts})
	}
}

// add appends a model within the bounds. An ID is never shortened, as it would
// name another model.
func add(out *remote.RuntimeModels, m remote.RuntimeModel) {
	if len(out.Items) >= maxModels || !plain(m.ID) || m.Provider != "" && !plain(m.Provider) {
		out.Truncated = true
		return
	}
	m.Name, m.Resolved = clip(m.Name), clip(m.Resolved)
	efforts := slices.DeleteFunc(slices.Clone(m.Efforts), func(e string) bool { return !plain(e) })
	efforts = efforts[:min(len(efforts), maxEfforts)]
	m.EffortsTruncated = len(efforts) < len(m.Efforts)
	m.Efforts = efforts
	if !slices.Contains(m.Efforts, m.DefaultEffort) {
		m.DefaultEffort = ""
	}
	out.Items = append(out.Items, m)
}

// plain reports whether s can be passed on whole.
func plain(s string) bool {
	return s != "" && len(s) <= maxText && utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

func clip(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	if len(s) > maxText {
		s = strings.ToValidUTF8(s[:maxText-len("…")], "") + "…"
	}
	return s
}

func clipPath(s string) string {
	if len(s) > maxPath || !utf8.ValidString(s) {
		return ""
	}
	return s
}
