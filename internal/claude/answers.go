package claude

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

// Claude Code records each answer as one string per question. A multiple choice
// joins them with ", ", in an order of its own, and may quote one.

// forms are the ways one chosen value can appear in a joined answer.
func forms(v string) []string {
	quoted, _ := json.Marshal(v)
	return []string{v, `"` + v + `"`, string(quoted)}
}

// joined reports whether s is exactly the values, in any order, joined.
func joined(s string, values []string) bool {
	if len(values) == 0 {
		return s == ""
	}
	for i, v := range values {
		for _, form := range forms(v) {
			rest, ok := strings.CutPrefix(s, form)
			if !ok {
				continue
			}
			others := slices.Delete(slices.Clone(values), i, i+1)
			if len(others) == 0 && rest == "" {
				return true
			}
			if rest, ok = strings.CutPrefix(rest, ", "); ok && len(others) > 0 && joined(rest, others) {
				return true
			}
		}
	}
	return false
}

// values are what a reply chooses: listed labels and then custom text. For a
// single choice, text replaces the label.
func values(q question, r launch.Reply) (selected []string, text string) {
	if strings.TrimSpace(r.Text) != "" {
		text = r.Text
	}
	if !q.MultiSelect && text != "" {
		return nil, text
	}
	for _, option := range q.Options {
		if slices.Contains(r.Selected, option.Label) {
			selected = append(selected, option.Label)
		}
	}
	return selected, text
}

// reply reads back one recorded answer. Labels are taken only whole, from the
// start; whatever is left is the custom text, commas and all.
func reply(q question, s string) launch.Reply {
	out := launch.Reply{Selected: []string{}}
	isLabel := func(v string) bool {
		return slices.ContainsFunc(q.Options, func(o option) bool { return o.Label == v })
	}
	if isLabel(s) {
		out.Selected = []string{s}
		return out
	}
	if !q.MultiSelect {
		out.Text = s
		return out
	}
	rest := s
	for rest != "" {
		best := ""
		for _, option := range q.Options {
			for _, form := range forms(option.Label) {
				after, ok := strings.CutPrefix(rest, form)
				if ok && (after == "" || strings.HasPrefix(after, ", ")) && len(form) > len(best) &&
					!slices.Contains(out.Selected, option.Label) {
					best = form
				}
			}
		}
		if best == "" {
			break
		}
		out.Selected = append(out.Selected, strings.Trim(best, `"`))
		rest = strings.TrimPrefix(strings.TrimPrefix(rest, best), ", ")
	}
	if len(rest) > 1 && strings.HasPrefix(rest, `"`) && strings.HasSuffix(rest, `"`) {
		rest = rest[1 : len(rest)-1]
	}
	out.Text = rest
	return out
}

// answered fills in the resolution of a question from its result, checked
// against what Lunar sent, if it sent anything.
func (a *Adapter) answered(run runs.Run, c *call, payload map[string]any, result json.RawMessage, rejected, failed bool, output string) {
	if rejected {
		payload["outcome"] = "declined"
		return
	}
	if failed {
		payload["error"] = cmp.Or(output, "Claude Code reported an error.")
		return
	}
	var recorded struct {
		Answers map[string]string `json:"answers"`
	}
	if json.Unmarshal(result, &recorded) != nil || recorded.Answers == nil {
		payload["error"] = "unconfirmed: the result does not say which answers arrived"
		return
	}
	all := questions(c.Input)
	expected := a.expected(run, c.ID)
	answers := []launch.Reply{}
	mismatch := false
	// Each question has its answer, and nothing else is answered.
	complete := len(all) > 0 && len(recorded.Answers) == len(all)
	for i, q := range all {
		got := recorded.Answers[q.Question]
		complete = complete && strings.TrimSpace(got) != ""
		answer := reply(q, got)
		if i < len(expected) {
			selected, text := values(q, expected[i])
			want := slices.Clone(selected)
			if text != "" {
				want = append(want, text)
			}
			// Claude Code may drop space around custom text.
			if joined(got, want) || text != "" && joined(strings.TrimSpace(got), append(selected, strings.TrimSpace(text))) {
				answer = launch.Reply{Selected: append([]string{}, selected...), Text: text}
			} else {
				mismatch = true
			}
		}
		answers = append(answers, answer)
	}
	switch {
	case len(recorded.Answers) == 0:
		payload["error"] = "no answers were recorded"
	case !complete:
		payload["error"] = "unconfirmed: the recorded answers do not match the questions"
	case mismatch:
		payload["error"] = "the recorded answers differ from what was sent"
	default:
		payload["answers"] = answers
	}
}

// Check implements launch.Checker: a call closed without a result says nothing
// of the answer sent to it, and a plan may be recorded as decided otherwise than
// Lunar was told to.
func (a *Adapter) Check(sent launch.Answer, resolved json.RawMessage) json.RawMessage {
	var got struct {
		ID      string `json:"id"`
		Outcome string `json:"outcome"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(resolved, &got) != nil {
		return resolved
	}
	plan := func(outcome string) bool { return outcome == "approved" || outcome == "declined" }
	var payload map[string]any
	switch {
	case got.Outcome == "closed" || got.Outcome == "interrupted":
		payload = map[string]any{"id": got.ID, "error": "Claude Code recorded no result for the answer sent."}
	case got.Error == "" && plan(sent.Outcome) && plan(got.Outcome) && sent.Outcome != got.Outcome:
		// What Claude Code did stands; what was sent does not.
		decision := map[string]string{"approved": "approval", "declined": "refusal"}[sent.Outcome]
		payload = map[string]any{"id": got.ID, "outcome": got.Outcome, "differs": true,
			"error": fmt.Sprintf("Your %s was not confirmed: Claude Code recorded the plan as %s.", decision, got.Outcome)}
	default:
		return resolved
	}
	// Every value here is a string or a bool.
	raw, _ := json.Marshal(payload)
	return raw
}
