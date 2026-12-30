package opencode2

import (
	"cmp"
	"context"
	"math"
	"reflect"
	"slices"
	"strconv"

	"github.com/apogeedev/lunar/internal/onboarding"
)

type formField struct {
	Key         string `json:"key"`
	Type        string `json:"type"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Placeholder string `json:"placeholder"`
	Required    bool   `json:"required"`
	Hidden      bool   `json:"hidden"`
	Default     any    `json:"default"`
	Custom      bool   `json:"custom"`
	MinItems    int    `json:"minItems"`
	Options     []struct {
		Value string `json:"value"`
		Label string `json:"label"`
	} `json:"options"`
	When []struct {
		Key   string `json:"key"`
		Op    string `json:"op"`
		Value any    `json:"value"`
	} `json:"when"`
}

func (f formField) active(answer map[string]any) bool {
	for _, w := range f.When {
		value, answered := answer[w.Key]
		if !answered {
			return false
		}
		match := reflect.DeepEqual(value, w.Value)
		if selected, ok := value.([]any); ok {
			match = slices.ContainsFunc(selected, func(item any) bool { return reflect.DeepEqual(item, w.Value) })
		}
		if !(w.Op == "eq" && match || w.Op == "neq" && !match) {
			return false
		}
	}
	return true
}

func askForm(ctx context.Context, h onboarding.Handle, i loginIntegration, m loginMethod) (map[string]any, error) {
	answer := make(map[string]any)
	for _, f := range m.Form {
		if !f.active(answer) {
			continue
		}
		value := f.Default
		if !f.Hidden {
			switch f.Type {
			case "boolean", "string", "number", "integer":
				if f.Required && f.Type == "string" && f.Options != nil && len(f.Options) == 0 && !f.Custom && value == nil {
					return nil, unsupportedField(i, m)
				}
				var err error
				value, err = askField(ctx, h, f)
				if err != nil {
					return nil, err
				}
			case "external":
				// OpenCode requires acknowledgement of every external field.
				return nil, unsupportedField(i, m)
			default:
				if f.Required {
					return nil, unsupportedField(i, m)
				}
			}
		}
		if value == nil && (f.Required || f.MinItems > 0) {
			return nil, unsupportedField(i, m)
		}
		if value != nil {
			answer[f.Key] = value
		}
	}
	return answer, nil
}

func unsupportedField(i loginIntegration, m loginMethod) error {
	return terminalStep(i, m, "This sign-in method has a field Lunar cannot ask for.")
}

func askField(ctx context.Context, h onboarding.Handle, f formField) (any, error) {
	label := cmp.Or(f.Title, f.Key)
	detail := f.Description
	var choices []onboarding.Choice
	var values []any
	add := func(name string, value any) {
		choices = append(choices, onboarding.Choice{Action: strconv.Itoa(len(values)), Label: name})
		values = append(values, value)
	}
	textInput := f.Type != "boolean" && (f.Options == nil || f.Custom)
	const custom = "custom"
	for _, option := range f.Options {
		add(cmp.Or(option.Label, option.Value), option.Value)
	}
	if f.Type == "boolean" {
		add("Yes", true)
		add("No", false)
	}
	if f.Default != nil {
		add("Use default", f.Default)
	}
	if !f.Required {
		add("Skip", nil)
	}
	if len(choices) > 0 {
		if textInput {
			choices = append(choices, onboarding.Choice{Action: custom, Label: "Enter a value"})
		}
		v, err := h.Ask(ctx, onboarding.Event{Kind: onboarding.EventChoice, Label: label, Detail: detail, Choices: choices})
		if err != nil {
			return nil, err
		}
		if v != custom || !textInput {
			index, err := strconv.Atoi(v)
			if err != nil || index < 0 || index >= len(values) {
				return nil, loginStep(ctx, onboarding.ReasonFailed, "")
			}
			return values[index], nil
		}
	}
	if f.Placeholder != "" {
		if detail != "" {
			detail += "\n"
		}
		detail += f.Placeholder
	}
	for {
		v, err := h.Ask(ctx, onboarding.Event{Kind: onboarding.EventInput, Label: label, Detail: detail})
		if err != nil {
			return nil, err
		}
		if f.Type == "string" {
			return v, nil
		}
		n, err := strconv.ParseFloat(v, 64)
		if err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) && (f.Type != "integer" || math.Trunc(n) == n) {
			return n, nil
		}
		detail = "Enter a valid " + f.Type + "."
	}
}
