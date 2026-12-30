package opencode

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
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

// Rejections remembers provider and integration failures in memory.
type Rejections struct {
	mu            sync.Mutex
	m             map[string]string
	byIntegration map[string]Rejection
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

func (r *Rejections) setIntegration(id, name, reason string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byIntegration == nil {
		r.byIntegration = map[string]Rejection{}
	}
	r.byIntegration[id] = Rejection{ID: id, Name: name, Reason: reason}
}

func (r *Rejections) clearIntegration(id string, providers []provider) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.byIntegration, id)
	for _, p := range providers {
		if p.integrationID() == id {
			delete(r.m, p.ID)
		}
	}
}

// A rejected integration can have a different ID from its providers, or
// expose no provider at all. Never apply its failure to an unrelated provider.
func (r *Rejections) snapshot(providers []provider) (map[string]string, []Rejection) {
	if r == nil {
		return nil, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]string, len(r.m))
	for id, reason := range r.m {
		out[id] = reason
	}
	matched := make(map[string]bool)
	for _, p := range providers {
		if rejection, found := r.byIntegration[p.integrationID()]; found {
			out[p.ID] = rejection.Reason
			matched[rejection.ID] = true
		}
	}
	var unmatched []Rejection
	for id, rejection := range r.byIntegration {
		if !matched[id] {
			unmatched = append(unmatched, rejection)
		}
	}
	return out, unmatched
}

// Inspect reads the catalogs from a fresh private child and reaps it before
// returning. A failed check returns an error instead of a sign-in result.
func Inspect(ctx context.Context, env Env, rejections *Rejections) (Status, error) {
	catalog, err := inspectCatalog(ctx, env)
	if err != nil {
		return Status{}, err
	}
	rejected, unmatched := rejections.snapshot(catalog.providers)
	status := classify(catalog.providers, catalog.models, catalog.integrations, rejected)
	status.Rejected = append(status.Rejected, unmatched...)
	slices.SortFunc(status.Rejected, func(a, b Rejection) int { return cmp.Compare(a.ID, b.ID) })
	return status, nil
}

type catalog struct {
	providers    []provider
	models       []model
	integrations []integration
}

func inspectCatalog(ctx context.Context, env Env) (catalog, error) {
	s, err := StartServer(ctx, env)
	if err != nil {
		return catalog{}, err
	}
	defer s.Close()
	if err := s.waitForPlugins(ctx); err != nil {
		return catalog{}, err
	}
	return s.waitForCatalog(ctx)
}

func (s *Server) readCatalog(ctx context.Context) (catalog, error) {
	providers, err := list[provider](ctx, s, "/provider")
	if err != nil {
		return catalog{}, err
	}
	models, err := list[model](ctx, s, "/model")
	if err != nil {
		return catalog{}, err
	}
	integrations, err := list[integration](ctx, s, "/integration")
	if err != nil {
		return catalog{}, err
	}
	return catalog{providers: providers, models: models, integrations: integrations}, nil
}

func (s *Server) waitForCatalog(ctx context.Context) (catalog, error) {
	const (
		catalogPoll  = 200 * time.Millisecond
		catalogQuiet = 800 * time.Millisecond
		catalogLimit = 5 * time.Second
	)
	current, err := s.readCatalog(ctx)
	if err != nil {
		return catalog{}, err
	}
	// OpenCode publishes model lists in the background without a completion
	// signal. Once every visible sign-in provider has models, we wait for
	// 800 ms with no membership changes. A provider that is still invisible
	// after that quiet window may be missed. An incomplete catalog can wait
	// up to 5 seconds after the initial read.
	poll, cancel := context.WithTimeout(ctx, catalogLimit)
	defer cancel()
	members, incomplete := current.inventory()
	quietUntil := time.Now().Add(catalogQuiet)
	for {
		delay := catalogPoll
		if !incomplete {
			delay = min(delay, time.Until(quietUntil))
		}
		timer := time.NewTimer(delay)
		select {
		case <-poll.Done():
			timer.Stop()
		case <-timer.C:
		}
		if err := ctx.Err(); err != nil {
			return catalog{}, err
		}
		if poll.Err() != nil {
			return current, nil
		}
		next, err := s.readCatalog(poll)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) && poll.Err() != nil && ctx.Err() == nil {
				return current, nil
			}
			return catalog{}, err
		}
		nextMembers, nextIncomplete := next.inventory()
		now := time.Now()
		if !maps.Equal(members, nextMembers) || incomplete != nextIncomplete {
			quietUntil = now.Add(catalogQuiet)
		} else if !nextIncomplete && !now.Before(quietUntil) {
			return next, nil
		}
		current, members, incomplete = next, nextMembers, nextIncomplete
	}
}

func (c catalog) inventory() (members map[[2]string]struct{}, incomplete bool) {
	members = make(map[[2]string]struct{}, len(c.providers)+len(c.models))
	missing := make(map[string]bool, len(c.providers))
	for _, p := range c.providers {
		// An empty model ID marks the provider itself in the inventory.
		members[[2]string{p.ID, ""}] = struct{}{}
		if p.ID == FreeProvider && !slices.ContainsFunc(c.integrations, func(i integration) bool {
			return i.ID == p.integrationID() && i.source() != "config"
		}) {
			continue
		}
		missing[p.ID] = true
	}
	noProvider := len(missing) == 0
	for _, m := range c.models {
		members[[2]string{m.ProviderID, m.ID}] = struct{}{}
		delete(missing, m.ProviderID)
	}
	return members, noProvider || len(missing) > 0
}

func list[T any](ctx context.Context, s *Server, path string) ([]T, error) {
	var result struct {
		Data []T `json:"data"`
	}
	if err := s.call(ctx, http.MethodGet, path, nil, &result); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if result.Data == nil {
		return nil, fmt.Errorf("%s: opencode: missing catalog data", path)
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

func (p provider) integrationID() string { return cmp.Or(p.IntegrationID, p.ID) }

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
		source := cmp.Or(sources[p.integrationID()], "config")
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
