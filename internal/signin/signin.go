// Package signin configures sign-ins (package onboarding) to the installed agent
// CLIs, for the computer that Lunar runs on and for a relay's machine.
package signin

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/apogeedev/lunar/internal/onboarding"
	"github.com/apogeedev/lunar/internal/opencode"
	"github.com/apogeedev/lunar/internal/runtimes"
)

const (
	// probeTimeout is what a relay gives each question to a CLI.
	probeTimeout = 10 * time.Second
	// promptWait is how long a CLI may take to print its sign-in page.
	promptWait = 45 * time.Second
)

// Options are for the runtimes that opts finds.
func Options(opts runtimes.Options) onboarding.Options {
	rejections := &opencode.Rejections{}
	return onboarding.Options{
		Drivers: map[string]onboarding.Driver{
			"opencode.login":   opencode.Login(opts.Env, rejections),
			"opencode.upgrade": opencode.Upgrade(opts.Env),
		},
		Inspectors: map[string]func(context.Context, string) (any, error){
			"opencode": func(ctx context.Context, path string) (any, error) {
				return opencode.Inspect(ctx, opencode.Env{Path: path, Env: opts.Env}, rejections)
			},
		},
		Ready: func(ctx context.Context, id string) onboarding.Readiness {
			opts := opts
			opts.Only = []string{id}
			for _, row := range runtimes.Detect(ctx, opts).Runtimes {
				if row.ID == id {
					r := onboarding.Readiness{
						Path:      row.Install.Path,
						Supported: row.Version.State == runtimes.VersionSupported,
						SignedIn:  row.Auth.State == runtimes.AuthSignedIn,
					}
					if id == "opencode" {
						// The aggregate credential list cannot tell which provider
						// is signed in or that the free fallback is not a login:
						// readiness comes from a fresh provider-aware check, and a
						// failed check never counts as signed in.
						r.SignedIn = false
						if r.Path != "" && r.Supported {
							st, err := opencode.Inspect(ctx, opencode.Env{Path: r.Path, Env: opts.Env}, rejections)
							r.SignedIn = err == nil && st.SignedIn
						}
					}
					return r
				}
			}
			return onboarding.Readiness{}
		},
	}
}

// Headless are the options on a machine that the user is not at, for CLIs that
// get env, which is that of an agent's pane.
func Headless(env []string) onboarding.Options {
	env = quiet(env)
	path := "/nonexistent" // not this process's own
	for _, v := range env {
		if v, ok := strings.CutPrefix(v, "PATH="); ok && v != "" {
			path = v
		}
	}
	out := Options(runtimes.Options{Path: path, Env: env, Timeout: probeTimeout})
	out.Env = env
	out.Headless = true
	out.PromptWait = promptWait
	return out
}

// quiet keeps a CLI from opening the page in a browser on its own machine, on
// whose screen there may be someone else.
func quiet(env []string) []string {
	env = slices.DeleteFunc(slices.Clone(env), func(v string) bool {
		name, _, _ := strings.Cut(v, "=")
		return name == "DISPLAY" || name == "WAYLAND_DISPLAY" || name == "BROWSER"
	})
	return append(env, "BROWSER=true")
}
