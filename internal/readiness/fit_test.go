package readiness

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
)

// largest is an answer with every bound reached by text that JSON escapes.
func largest() remote.Readiness {
	wide := func(prefix string, n int) string { return prefix + strings.Repeat("<", n-len(prefix)) }
	r := remote.Readiness{}
	for _, id := range []string{"tmux", "ps"} {
		r.Tools = append(r.Tools, remote.ToolStatus{ID: id, State: remote.StateReady, Path: wide("/", maxPath), Version: wide("", maxText)})
	}
	for _, id := range []string{"claude", "codex", "opencode"} {
		s := remote.RuntimeStatus{ID: id, State: remote.StateReady, Path: wide("/", maxPath), Version: wide("", maxText),
			Auth:   remote.RuntimeAuth{State: remote.AuthSignedIn, ExpiresAt: wide("", maxText)},
			Models: remote.RuntimeModels{State: remote.ModelsReady}}
		n := maxModels
		if id == "codex" {
			n = 1
		}
		for i := range n {
			m := remote.RuntimeModel{ID: wide(fmt.Sprint(i), maxText), Name: wide("", maxText)}
			for e := range maxEfforts {
				m.Efforts = append(m.Efforts, wide(fmt.Sprintf("%02d", e), maxText))
			}
			add(&s.Models, m)
		}
		for i := range maxProviders {
			s.Auth.Providers = append(s.Auth.Providers, remote.RuntimeProvider{ID: wide(fmt.Sprint(i), maxText), Name: wide("", maxText)})
		}
		r.Runtimes = append(r.Runtimes, s)
	}
	return r
}

// TestFitOverTheWire sends the largest answer over connections of several limits.
func TestFitOverTheWire(t *testing.T) {
	for _, limit := range []int{remote.MinFrameLimit, 256 << 10, remote.DefaultMaxFrame, remote.MaxFrameLimit} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			id := remote.Identity{Installation: "inst", Machine: "mach"}
			sent := largest()
			Fit(&sent, limit)
			a, b := net.Pipe()
			go remote.Accept(ctx, b, remote.Config{Identity: id, Instance: "x", Limits: remote.Limits{MaxFrame: remote.MaxFrameLimit},
				Handler: remote.HandlerFunc(func(context.Context, remote.Call) (remote.Reply, error) {
					raw, err := json.Marshal(sent)
					return remote.Reply{Result: raw}, err
				})})
			c, err := remote.Dial(ctx, a, remote.Config{Identity: id, Limits: remote.Limits{MaxFrame: limit}})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			got, err := remote.CheckReadiness(ctx, c)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Tools) != 2 || len(got.Runtimes) != 3 {
				t.Fatalf("%d tools, %d runtimes", len(got.Tools), len(got.Runtimes))
			}
			full := largest()
			for i, s := range got.Runtimes {
				was := full.Runtimes[i]
				if s.ID != was.ID || s.State != was.State || s.Auth.State != was.Auth.State || s.Models.State != was.Models.State || s.Version != was.Version {
					t.Errorf("%s changed: %s, auth %s, models %s", s.ID, s.State, s.Auth.State, s.Models.State)
				}
				if s.Models.Truncated != (len(s.Models.Items) < len(was.Models.Items)) ||
					s.Auth.ProvidersTruncated != (len(s.Auth.Providers) < len(was.Auth.Providers)) {
					t.Errorf("%s: %d models, truncated %v; %d providers, truncated %v", s.ID,
						len(s.Models.Items), s.Models.Truncated, len(s.Auth.Providers), s.Auth.ProvidersTruncated)
				}
			}
			claude, codex := got.Runtimes[0], got.Runtimes[1]
			switch limit {
			case remote.DefaultMaxFrame:
				// The short list is not cut for the long ones, and the room is used.
				if codex.Models.Truncated || claude.Path == "" || len(claude.Auth.Providers) != maxProviders {
					t.Errorf("cut too much")
				}
				if n := size(sent); n < limit*9/10 {
					t.Errorf("only %d bytes used", n)
				}
			case remote.MaxFrameLimit:
				if len(claude.Models.Items) != maxModels {
					t.Errorf("cut %d models without need", maxModels-len(claude.Models.Items))
				}
			}
		})
	}
}
