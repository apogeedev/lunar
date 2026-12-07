package opencode

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
)

// Provider is the part of GET /provider Lunar reads.
type Provider struct {
	ID     string           `json:"id"`
	Name   string           `json:"name"`
	Source string           `json:"source"`
	Env    []string         `json:"env"`
	Models map[string]Model `json:"models"`
}

// Model is one catalog entry.
type Model struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Status      string `json:"status"`
	ReleaseDate string `json:"release_date"`
	Cost        *struct {
		Input  float64 `json:"input"`
		Output float64 `json:"output"`
	} `json:"cost,omitempty"`
	// Variants are the model's named settings, such as reasoning efforts. Only
	// the names are used.
	Variants map[string]struct {
		Disabled bool `json:"disabled"`
	} `json:"variants,omitempty"`
}

// effortOrder ranks the usual variant names from least to most effort.
var effortOrder = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// variants lists the model's enabled variant names, usual efforts first and in
// order, then any others by name.
func (m Model) variants() []string {
	var names []string
	for name, v := range m.Variants {
		if !v.Disabled {
			names = append(names, name)
		}
	}
	rank := func(name string) int {
		if i := slices.Index(effortOrder, name); i >= 0 {
			return i
		}
		return len(effortOrder)
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a, b))
	})
	return names
}

// freeAccess reports whether the model is the built-in provider's free
// access, which needs no credential. A model without cost data is not
// assumed to be free.
func freeAccess(providerID string, m Model) bool {
	return providerID == FreeProvider && m.Cost != nil && m.Cost.Input == 0 && m.Cost.Output == 0
}

// Providers is the GET /provider response.
type Providers struct {
	All       []Provider `json:"all"`
	Connected []string   `json:"connected"`
}

// Prompt is one declared field of a login method.
type Prompt struct {
	Type        string   `json:"type"` // "text" or "select"
	Key         string   `json:"key"`
	Message     string   `json:"message"`
	Placeholder string   `json:"placeholder,omitempty"`
	Options     []Option `json:"options,omitempty"`
	When        *When    `json:"when,omitempty"`
}

// Option is one choice of a select prompt.
type Option struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Hint  string `json:"hint,omitempty"`
}

// When makes a prompt conditional on an earlier answer.
type When struct {
	Key   string `json:"key"`
	Op    string `json:"op"` // "eq" or "neq"
	Value string `json:"value"`
}

// Active reports whether the prompt applies given earlier answers. An
// unknown operator hides the prompt rather than guessing.
func (p Prompt) Active(answers map[string]string) bool {
	if p.When == nil {
		return true
	}
	// OpenCode skips a conditional field whose referenced answer is undefined
	// (for example because an earlier condition skipped it), for both operators.
	got, ok := answers[p.When.Key]
	if !ok {
		return false
	}
	switch p.When.Op {
	case "eq":
		return got == p.When.Value
	case "neq":
		return got != p.When.Value
	}
	return false
}

// Method is one way to log in to a provider; its position in the provider's
// list is the index the server expects.
type Method struct {
	Type    string   `json:"type"` // "oauth" or "api"
	Label   string   `json:"label"`
	Prompts []Prompt `json:"prompts,omitempty"`

	// standard marks the synthetic API-key method offered for a catalog
	// provider that advertises no method: the key is stored with PUT /auth.
	standard bool
}

// Authorization is the response of oauth/authorize.
type Authorization struct {
	URL          string `json:"url"`
	Method       string `json:"method"` // "auto" or "code"
	Instructions string `json:"instructions"`
}

// Providers reads the catalog and connected providers.
func (s *Server) Providers(ctx context.Context) (Providers, error) {
	var p Providers
	err := s.call(ctx, "GET", "/provider", nil, &p)
	return p, err
}

// AuthMethods reads the login methods per provider ID.
func (s *Server) AuthMethods(ctx context.Context) (map[string][]Method, error) {
	var m map[string][]Method
	err := s.call(ctx, "GET", "/provider/auth", nil, &m)
	return m, err
}

// Authorize starts an OAuth method with its declared inputs.
func (s *Server) Authorize(ctx context.Context, provider string, method int, inputs map[string]string) (Authorization, error) {
	var a Authorization
	body := map[string]any{"method": method}
	if len(inputs) > 0 {
		body["inputs"] = inputs
	}
	err := s.call(ctx, "POST", "/provider/"+url.PathEscape(provider)+"/oauth/authorize", body, &a)
	return a, err
}

// Callback completes an OAuth method; code is empty for "auto" methods, where
// the call blocks until the provider redirects back.
func (s *Server) Callback(ctx context.Context, provider string, method int, code string) error {
	body := map[string]any{"method": method}
	if code != "" {
		body["code"] = code
	}
	var ok bool
	if err := s.callFor(ctx, 15*time.Minute, "POST", "/provider/"+url.PathEscape(provider)+"/oauth/callback", body, &ok); err != nil {
		return err
	}
	if !ok {
		return errors.New("opencode: sign-in was not completed")
	}
	return nil
}

// SetAPIKey stores a standard API key for a provider.
func (s *Server) SetAPIKey(ctx context.Context, provider, key string) error {
	return s.call(ctx, "PUT", "/auth/"+url.PathEscape(provider), map[string]string{"type": "api", "key": key}, nil)
}

// FreeProvider is the built-in provider that is connected on a fresh profile.
// It never counts as a login.
const FreeProvider = "opencode"

// MaxModels is the shared cutoff across provider groups.
const MaxModels = 9

// ModelPill is one selectable model, keyed provider/model.
type ModelPill struct {
	Key  string `json:"key"`
	Name string `json:"name"`
	// Efforts are the variants the model accepts; empty if it has none.
	Efforts []string `json:"efforts,omitempty"`
}

// ModelGroup holds the pills of one provider.
type ModelGroup struct {
	Provider string      `json:"provider"`
	Name     string      `json:"name"`
	Models   []ModelPill `json:"models"`
}

// Models is the provider-scoped model choice. Groups only contain providers
// the user is logged in to; the free provider's models are never mixed in.
type Models struct {
	Groups []ModelGroup `json:"groups"`
	// More holds the choices past the shared cutoff, grouped by provider in
	// the same order, for a "more..." action. A provider whose models all
	// fall after the cutoff appears only here.
	More []ModelGroup `json:"more"`
	// Free lists the built-in provider's free models. They need no login, are
	// not part of any group, the total or the cutoff, even when OpenCode's own
	// provider is configured with a key and also exposes credential-scoped
	// models.
	Free  []ModelPill `json:"free"`
	Shown int         `json:"shown"`
	Total int         `json:"total"`
}

// BuildModels groups the models of the given providers and applies the
// shared cutoff across groups (in provider order, newest models first).
func BuildModels(all []Provider, providers []string) Models {
	byID := map[string]Provider{}
	for _, p := range all {
		byID[p.ID] = p
	}
	var out Models
	for _, id := range providers {
		p, ok := byID[id]
		if !ok {
			continue
		}
		var ms []Model
		for key, m := range p.Models {
			if m.Status == "deprecated" {
				continue
			}
			if m.ID == "" {
				m.ID = key
			}
			if freeAccess(p.ID, m) {
				continue
			}
			ms = append(ms, m)
		}
		sort.Slice(ms, func(i, j int) bool {
			if ms[i].ReleaseDate != ms[j].ReleaseDate {
				return ms[i].ReleaseDate > ms[j].ReleaseDate
			}
			return ms[i].ID < ms[j].ID
		})
		g := ModelGroup{Provider: p.ID, Name: p.Name, Models: []ModelPill{}}
		rest := ModelGroup{Provider: p.ID, Name: p.Name, Models: []ModelPill{}}
		for _, m := range ms {
			out.Total++
			name := m.Name
			if name == "" {
				name = m.ID
			}
			pill := ModelPill{Key: p.ID + "/" + m.ID, Name: name, Efforts: m.variants()}
			if out.Shown >= MaxModels {
				rest.Models = append(rest.Models, pill)
				continue
			}
			g.Models = append(g.Models, pill)
			out.Shown++
		}
		if len(g.Models) > 0 {
			out.Groups = append(out.Groups, g)
		}
		if len(rest.Models) > 0 {
			out.More = append(out.More, rest)
		}
	}
	out.Free = FreeModels(all)
	if out.Groups == nil {
		out.Groups = []ModelGroup{}
	}
	if out.More == nil {
		out.More = []ModelGroup{}
	}
	return out
}

func norm(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// FreeModels lists the built-in provider's free models, newest first.
func FreeModels(all []Provider) []ModelPill {
	out := []ModelPill{}
	for _, p := range all {
		if p.ID != FreeProvider {
			continue
		}
		var ms []Model
		for key, m := range p.Models {
			if m.ID == "" {
				m.ID = key
			}
			if m.Status != "deprecated" && freeAccess(p.ID, m) {
				ms = append(ms, m)
			}
		}
		sort.Slice(ms, func(i, j int) bool {
			if ms[i].ReleaseDate != ms[j].ReleaseDate {
				return ms[i].ReleaseDate > ms[j].ReleaseDate
			}
			return ms[i].ID < ms[j].ID
		})
		for _, m := range ms {
			name := m.Name
			if name == "" {
				name = m.ID
			}
			out = append(out, ModelPill{Key: p.ID + "/" + m.ID, Name: name, Efforts: m.variants()})
		}
	}
	return out
}
