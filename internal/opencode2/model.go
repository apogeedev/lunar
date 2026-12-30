package opencode2

import (
	"cmp"
	"slices"
)

// FreeProvider is the built-in provider that offers credential-free models.
const FreeProvider = "opencode"

// MaxModels is the shared cutoff across provider groups.
const MaxModels = 9

// ModelPill is one selectable model, keyed provider/model.
type ModelPill struct {
	Key     string   `json:"key"`
	Name    string   `json:"name"`
	Efforts []string `json:"efforts,omitempty"`
}

// ModelGroup holds the pills of one provider.
type ModelGroup struct {
	Provider string      `json:"provider"`
	Name     string      `json:"name"`
	Models   []ModelPill `json:"models"`
}

// Models is the provider-scoped model choice. Free models are counted
// separately from the signed-in provider groups and their shared cutoff.
type Models struct {
	Groups []ModelGroup `json:"groups"`
	More   []ModelGroup `json:"more"`
	Free   []ModelPill  `json:"free"`
	Shown  int          `json:"shown"`
	Total  int          `json:"total"`
}

type model struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerID"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Enabled    bool   `json:"enabled"`
	Variants   []struct {
		ID string `json:"id"`
	} `json:"variants"`
	Cost []struct {
		Tier   *struct{} `json:"tier"`
		Input  *float64  `json:"input"`
		Output *float64  `json:"output"`
	} `json:"cost"`
	Time struct {
		Released float64 `json:"released"`
	} `json:"time"`
}

var effortOrder = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

func (m model) pill() ModelPill {
	var efforts []string
	for _, variant := range m.Variants {
		efforts = append(efforts, variant.ID)
	}
	rank := func(name string) int {
		if i := slices.Index(effortOrder, name); i >= 0 {
			return i
		}
		return len(effortOrder)
	}
	slices.SortFunc(efforts, func(a, b string) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a, b))
	})
	return ModelPill{
		Key:     m.ProviderID + "/" + m.ID,
		Name:    cmp.Or(m.Name, m.ID),
		Efforts: efforts,
	}
}

func (m model) free() bool {
	if m.ProviderID != FreeProvider {
		return false
	}
	for _, c := range m.Cost {
		if c.Tier == nil && c.Input != nil && c.Output != nil && *c.Input == 0 && *c.Output == 0 {
			return true
		}
	}
	return false
}

func buildModels(models []model, providers []ProviderRef, hasFreeProvider bool) Models {
	out := Models{Groups: []ModelGroup{}, More: []ModelGroup{}, Free: []ModelPill{}}
	slices.SortFunc(models, func(a, b model) int {
		return cmp.Or(cmp.Compare(b.Time.Released, a.Time.Released), cmp.Compare(a.ID, b.ID))
	})
	byProvider := make(map[string][]ModelPill)
	for _, m := range models {
		if !m.Enabled || m.Status == "deprecated" {
			continue
		}
		if m.free() {
			if hasFreeProvider {
				out.Free = append(out.Free, m.pill())
			}
			continue
		}
		byProvider[m.ProviderID] = append(byProvider[m.ProviderID], m.pill())
	}
	for _, p := range providers {
		pills := byProvider[p.ID]
		shown := min(len(pills), MaxModels-out.Shown)
		if shown > 0 {
			out.Groups = append(out.Groups, ModelGroup{Provider: p.ID, Name: p.Name, Models: pills[:shown]})
		}
		if shown < len(pills) {
			out.More = append(out.More, ModelGroup{Provider: p.ID, Name: p.Name, Models: pills[shown:]})
		}
		out.Shown += shown
		out.Total += len(pills)
	}
	return out
}
