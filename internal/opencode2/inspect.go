package opencode2

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"
)

// Status is the provider-aware sign-in result.
type Status struct {
	SignedIn  bool          `json:"signedIn"`
	Providers []ProviderRef `json:"providers"`
	Rejected  []Rejection   `json:"rejected"`
	Free      bool          `json:"free"`
	Models    Models        `json:"models"`
}

// ProviderRef names an available provider. Source is "stored", "environment",
// or "config", according to the provider's integration connections.
type ProviderRef struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Source string `json:"source"`
}

// Rejection is a known failure for one provider; Reason is a stable code.
type Rejection struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

const (
	ReasonRejected     = "rejected"
	ReasonNotConnected = "not_connected"
)

// Rejections remembers provider IDs and stable failure codes in memory.
type Rejections struct {
	mu sync.Mutex
	m  map[string]string
}

// Set records a rejection. It is safe on a nil receiver.
func (r *Rejections) Set(provider, reason string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m == nil {
		r.m = map[string]string{}
	}
	r.m[provider] = reason
}

// Clear removes a rejection. It is safe on a nil receiver.
func (r *Rejections) Clear(provider string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.m, provider)
}

func (r *Rejections) snapshot() map[string]string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]string, len(r.m))
	for id, reason := range r.m {
		out[id] = reason
	}
	return out
}

// Inspect reads the catalogs from a fresh private child and reaps it before
// returning. A failed check returns an error instead of a sign-in result.
func Inspect(ctx context.Context, env Env, rejections *Rejections) (Status, error) {
	s, err := StartServer(ctx, env)
	if err != nil {
		return Status{}, err
	}
	defer s.Close()
	if err := s.waitForPlugins(ctx); err != nil {
		return Status{}, err
	}
	providers, err := list[provider](ctx, s, "/provider")
	if err != nil {
		return Status{}, err
	}
	models, err := list[model](ctx, s, "/model")
	if err != nil {
		return Status{}, err
	}
	integrations, err := list[integration](ctx, s, "/integration")
	if err != nil {
		return Status{}, err
	}
	return classify(providers, models, integrations, rejections.snapshot()), nil
}

func list[T any](ctx context.Context, s *Server, path string) ([]T, error) {
	var result struct {
		Data []T `json:"data"`
	}
	if err := s.call(ctx, http.MethodGet, path, nil, &result); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if result.Data == nil {
		return nil, fmt.Errorf("%s: opencode2: missing catalog data", path)
	}
	return result.Data, nil
}

func (s *Server) waitForPlugins(ctx context.Context) error {
	poll, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var empty bool
	for {
		// Only the size of the plugin inventory is needed.
		plugins, err := list[struct{}](poll, s, "/plugin")
		if empty && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return nil
		}
		if err != nil || len(plugins) > 0 {
			return err
		}
		empty = true
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-poll.Done():
			timer.Stop()
		case <-timer.C:
		}
		if poll.Err() != nil {
			return ctx.Err() // an empty inventory is valid after the polling window
		}
	}
}

// Keep this projection narrow. The API can include confidential provider
// settings, headers, and request body overrides.
type provider struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	IntegrationID string `json:"integrationID"`
}

type integration struct {
	ID          string `json:"id"`
	Connections []struct {
		Type string `json:"type"`
	} `json:"connections"`
}

func (i integration) source() string {
	source := "config"
	for _, c := range i.Connections {
		switch c.Type {
		case "credential":
			return "stored"
		case "env":
			source = "environment"
		}
	}
	return source
}

func classify(providers []provider, models []model, integrations []integration, rejected map[string]string) Status {
	st := Status{Providers: []ProviderRef{}, Rejected: []Rejection{}}
	sources := make(map[string]string, len(integrations))
	for _, i := range integrations {
		sources[i.ID] = i.source()
	}
	names := make(map[string]string, len(providers))
	for _, p := range providers {
		name := cmp.Or(p.Name, p.ID)
		names[p.ID] = name
		integrationID := cmp.Or(p.IntegrationID, p.ID)
		source := cmp.Or(sources[integrationID], "config")
		if _, bad := rejected[p.ID]; bad || (p.ID == FreeProvider && source == "config") {
			continue
		}
		st.Providers = append(st.Providers, ProviderRef{ID: p.ID, Name: name, Source: source})
	}
	for id, reason := range rejected {
		st.Rejected = append(st.Rejected, Rejection{ID: id, Name: cmp.Or(names[id], id), Reason: reason})
	}
	slices.SortFunc(st.Rejected, func(a, b Rejection) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(st.Providers, func(a, b ProviderRef) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	st.SignedIn = len(st.Providers) > 0
	_, hasFreeProvider := names[FreeProvider]
	st.Models = buildModels(models, st.Providers, hasFreeProvider)
	st.Free = len(st.Models.Free) > 0
	return st
}

// Has reports whether the provider counts as signed in.
func (s Status) Has(provider string) bool {
	return slices.ContainsFunc(s.Providers, func(p ProviderRef) bool { return p.ID == provider })
}
