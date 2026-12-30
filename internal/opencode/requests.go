package opencode

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

type option struct {
	ID          string `json:"id,omitempty"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type question struct {
	Question string   `json:"question"`
	Header   string   `json:"header"`
	Options  []option `json:"options"`
	Multiple bool     `json:"multiple"`
	Custom   bool     `json:"custom"`
}

type requestPayload struct {
	ID        string     `json:"id"`
	Session   string     `json:"session"`
	Type      string     `json:"type"`
	Title     string     `json:"title,omitempty"`
	Command   string     `json:"command,omitempty"`
	Options   []option   `json:"options,omitempty"`
	Always    []string   `json:"always,omitempty"`
	Questions []question `json:"questions,omitempty"`
}

type resolvedPayload struct {
	ID      string         `json:"id"`
	Outcome string         `json:"outcome,omitempty"`
	Answers []launch.Reply `json:"answers,omitempty"`
	Error   string         `json:"error,omitempty"`
}

type sentDecision struct {
	resolvedPayload
	Wire      formAnswer `json:"wire,omitempty"`
	Confirmed bool       `json:"confirmed,omitempty"`
}

type form struct {
	ID        string
	SessionID string
	Title     string
	Metadata  json.RawMessage
	Fields    []questionFormField
}

type questionFormField struct {
	Key         string
	Type        string
	Title       string
	Description string
	Custom      bool
	Options     []formOption
}

type formOption struct {
	Value       string
	Label       string
	Description string
}

type formState struct {
	Status string
	Answer formAnswer
}

// Marshal both single-choice values and multi-choice arrays as their native
// JSON types. Keep the server's field keys and choice values off the UI wire.
type formAnswer map[string]json.RawMessage

type openRequest struct {
	ID        string              `json:"id"`
	Session   string              `json:"session"`
	Type      string              `json:"type"`
	Fields    []questionFormField `json:"fields,omitempty"`
	MessageID string              `json:"messageID,omitempty"`
	ToolID    string              `json:"toolID,omitempty"`
}

type pendingRequest struct {
	payload requestPayload
	source  openRequest
}

func sessionPath(id string) string { return "/session/" + url.PathEscape(id) }

func (req openRequest) path() string {
	resource := "form"
	if req.Type == "permission" {
		resource = "permission"
	}
	return sessionPath(req.Session) + "/" + resource + "/" + url.PathEscape(req.ID)
}

func (f form) pending() pendingRequest {
	p := pendingRequest{
		payload: requestPayload{ID: f.ID, Session: f.SessionID, Type: "form", Title: f.Title},
		source:  openRequest{ID: f.ID, Session: f.SessionID, Type: "form"},
	}
	var metadata struct {
		Kind string
		Tool struct {
			MessageID string
			ID        string
		}
	}
	if json.Unmarshal(f.Metadata, &metadata) != nil || metadata.Kind != "question" || len(f.Fields) == 0 {
		return p
	}
	questions := make([]question, 0, len(f.Fields))
	for _, field := range f.Fields {
		if field.Type != "string" && field.Type != "multiselect" {
			return p
		}
		q := question{Question: field.Description, Header: field.Title,
			Multiple: field.Type == "multiselect", Custom: field.Custom, Options: make([]option, 0, len(field.Options))}
		for _, o := range field.Options {
			q.Options = append(q.Options, option{Label: o.Label, Description: o.Description})
		}
		questions = append(questions, q)
	}
	p.payload.Title, p.payload.Type, p.payload.Questions = "", "question", questions
	p.source.Type, p.source.Fields = "question", f.Fields
	p.source.MessageID, p.source.ToolID = metadata.Tool.MessageID, metadata.Tool.ID
	return p
}

// pending walks only descendants of the run's session. Session lists can span
// locations, so children that changed directories are still accounted for.
func (s *Server) pending(ctx context.Context, root string) ([]pendingRequest, error) {
	var result []pendingRequest
	sessions := []string{root}
	seen := map[string]bool{root: true}
	for i := 0; i < len(sessions); i++ {
		id := sessions[i]
		path := sessionPath(id)
		var permissions []struct {
			ID        string
			SessionID string
			Action    string
			Resources []string
			Save      []string
			Metadata  map[string]json.RawMessage
			Source    struct{ Type, MessageID, ID string }
		}
		if err := dataCall(ctx, s, http.MethodGet, path+"/permission", nil, &permissions); err != nil {
			return nil, err
		}
		for _, p := range permissions {
			if p.SessionID != id {
				continue
			}
			choices := []option{{ID: "once", Label: "Allow once"}}
			if len(p.Save) != 0 {
				choices = append(choices, option{ID: "always", Label: "Always allow", Description: strings.Join(p.Save, ", ")})
			}
			choices = append(choices, option{ID: "reject", Label: "Reject"})
			source := openRequest{ID: p.ID, Session: id, Type: "permission"}
			if p.Source.Type == "tool" {
				source.MessageID, source.ToolID = p.Source.MessageID, p.Source.ID
			}
			result = append(result, pendingRequest{
				payload: requestPayload{ID: p.ID, Session: id, Type: "permission", Title: p.Action,
					Command: cmp.Or(asString(p.Metadata["command"]), asString(p.Metadata["filepath"]),
						asString(p.Metadata["path"]), strings.Join(p.Resources, "\n")),
					Options: choices, Always: p.Save},
				source: source,
			})
		}
		var forms []form
		if err := dataCall(ctx, s, http.MethodGet, path+"/form", nil, &forms); err != nil {
			return nil, err
		}
		for _, f := range forms {
			if f.SessionID == id {
				result = append(result, f.pending())
			}
		}
		query := url.Values{"parentID": {id}, "limit": {"200"}}
		for {
			var page struct {
				Data   []struct{ ID, ParentID string }
				Cursor struct{ Next string }
			}
			if err := s.call(ctx, http.MethodGet, "/session?"+query.Encode(), nil, &page); err != nil {
				return nil, err
			}
			for _, child := range page.Data {
				if child.ParentID == id && !seen[child.ID] {
					seen[child.ID] = true
					sessions = append(sessions, child.ID)
				}
			}
			if page.Cursor.Next == "" {
				break
			}
			if page.Cursor.Next == query.Get("cursor") {
				return nil, errors.New("opencode: repeated child session cursor")
			}
			query = url.Values{"cursor": {page.Cursor.Next}}
		}
	}
	return result, nil
}

func asString(raw json.RawMessage) string {
	var value string
	_ = json.Unmarshal(raw, &value)
	return value
}

// requests collects requests the user can act on and settles the ones that
// disappeared. A form's detail or its tool result can recover an answer missed
// while the event stream was disconnected.
func (b *batch) requests(ctx context.Context, st runState, srv *Server, l *liveRun, at cursor, pending []pendingRequest) (open, closing []openRequest, forms []string) {
	byID := make(map[string]pendingRequest, len(pending))
	for _, p := range pending {
		byID[p.source.ID] = p
	}
	for _, req := range at.Closing {
		if result, done := settle(ctx, st, srv, l, req, false); done {
			b.add("resolved:"+req.ID, runs.EventResolved, result, "")
		} else {
			closing = append(closing, req)
		}
	}
	for _, req := range at.Open {
		p, waiting := byID[req.ID]
		if waiting && p.source.Session == req.Session && p.source.Type == req.Type {
			open = append(open, req)
			continue
		}
		if result, done := settle(ctx, st, srv, l, req, false); done {
			b.add("resolved:"+req.ID, runs.EventResolved, result, "")
		} else {
			provisional := resolvedPayload{ID: req.ID, Outcome: "closed"}
			if sent, attempted := st.Sent[req.ID]; sent.Confirmed {
				provisional = sent.resolvedPayload
			} else if attempted {
				provisional = resolvedPayload{ID: req.ID, Error: "Lunar sent a reply, but OpenCode has not confirmed it."}
			}
			b.add("closed:"+req.ID, runs.EventResolved, provisional, "")
			closing = append(closing, req)
		}
	}
	for _, p := range pending {
		req := p.source
		switch {
		case req.Type == "form":
			forms = append(forms, req.ID)
			if !slices.Contains(at.Forms, req.ID) {
				title := cmp.Or(p.payload.Title, "Untitled form")
				b.add("form:"+req.ID, "notice", map[string]string{
					"text": fmt.Sprintf("OpenCode form %q must be answered in OpenCode or interrupted.", title),
				}, "")
			}
		case st.Auto && req.Type == "permission" && !l.refused[req.ID]:
		case slices.ContainsFunc(open, func(o openRequest) bool { return o.ID == req.ID }):
		default:
			b.add("request:"+req.ID, runs.EventRequest, p.payload, "")
			open = append(open, req)
		}
	}
	return open, closing, forms
}

func settle(ctx context.Context, st runState, srv *Server, l *liveRun, req openRequest, ended bool) (resolvedPayload, bool) {
	sent, attempted := st.Sent[req.ID]
	event := l.outcome(req)
	if req.Type == "permission" {
		switch {
		case event.outcome != "":
			if attempted && event.outcome != sent.Outcome {
				return resolvedPayload{ID: req.ID, Error: "OpenCode recorded a decision different from the one sent."}, true
			}
			return resolvedPayload{ID: req.ID, Outcome: event.outcome}, true
		case sent.Confirmed:
			return sent.resolvedPayload, true
		case ended:
			if tool := req.storedTool(ctx, srv); tool != nil && tool.State.Status == "error" &&
				tool.State.Error.text() == "The user declined this tool call" {
				return resolvedPayload{ID: req.ID, Outcome: "reject"}, true
			}
			return resolvedPayload{}, false
		case attempted:
			return resolvedPayload{ID: req.ID, Error: "Lunar sent a reply, but OpenCode has not confirmed it."}, true
		default:
			return resolvedPayload{ID: req.ID, Outcome: "closed"}, true
		}
	}
	switch event.outcome {
	case "answered":
		return recap(req, sent, event.answer), true
	case "rejected":
		return resolvedPayload{ID: req.ID, Outcome: "rejected"}, true
	}
	if !ended {
		var detail struct{ State formState }
		if dataCall(ctx, srv, http.MethodGet, req.path(), nil, &detail) == nil {
			switch detail.State.Status {
			case "answered":
				return recap(req, sent, detail.State.Answer), true
			case "cancelled":
				return resolvedPayload{ID: req.ID, Outcome: "rejected"}, true
			}
		}
	}
	if tool := req.storedTool(ctx, srv); tool != nil {
		switch tool.State.Status {
		case "completed":
			wire := make(formAnswer)
			answers := tool.State.Metadata.Answers
			for i, field := range req.Fields {
				if i < len(answers) {
					if field.Type == "multiselect" {
						wire[field.Key], _ = json.Marshal(answers[i])
					} else if len(answers[i]) == 1 {
						wire[field.Key], _ = json.Marshal(answers[i][0])
					}
				}
			}
			return recap(req, sent, wire), true
		case "error":
			if !ended {
				return resolvedPayload{ID: req.ID, Error: "OpenCode reported an error for this question."}, true
			}
			if tool.State.Error.text() == "The user dismissed this question" {
				return resolvedPayload{ID: req.ID, Outcome: "rejected"}, true
			}
			// An interrupted tool does not establish a decision.
		}
	}
	if sent.Confirmed && (ended || req.MessageID == "") {
		return sent.resolvedPayload, true
	}
	if ended || req.MessageID != "" {
		return resolvedPayload{}, false
	}
	return resolvedPayload{ID: req.ID, Outcome: "closed"}, true
}

func (req openRequest) storedTool(ctx context.Context, srv *Server) *contentBlock {
	if srv == nil || req.MessageID == "" || req.ToolID == "" {
		return nil
	}
	var m message
	path := sessionPath(req.Session) + "/message/" + url.PathEscape(req.MessageID)
	if dataCall(ctx, srv, http.MethodGet, path, nil, &m) == nil {
		for i := range m.Content {
			if p := &m.Content[i]; p.Type == "tool" && p.ID == req.ToolID {
				return p
			}
		}
	}
	return nil
}

func recap(req openRequest, sent sentDecision, wire formAnswer) resolvedPayload {
	unconfirmed := func(reason string) resolvedPayload { return resolvedPayload{ID: req.ID, Error: reason} }
	answers := make([]launch.Reply, len(req.Fields))
	same := len(wire) == len(sent.Wire)
	for i, field := range req.Fields {
		choices, valid := answerValues(field, wire[field.Key])
		if !valid {
			return unconfirmed("OpenCode recorded no usable answer to every question.")
		}
		expected, _ := answerValues(field, sent.Wire[field.Key])
		same = same && slices.Equal(slices.Sorted(slices.Values(choices)), slices.Sorted(slices.Values(expected)))
		var custom []string
		answers[i].Selected = []string{}
		for _, choice := range choices {
			j := slices.IndexFunc(field.Options, func(o formOption) bool { return o.Value == choice })
			switch {
			case j >= 0:
				answers[i].Selected = append(answers[i].Selected, field.Options[j].Label)
			case field.Custom:
				custom = append(custom, choice)
			default:
				return unconfirmed("OpenCode recorded an unavailable choice.")
			}
		}
		answers[i].Text = strings.Join(custom, "\n")
	}
	if sent.Outcome != "" {
		if sent.Outcome != "answered" || !same {
			return unconfirmed("OpenCode recorded answers that differ from those sent.")
		}
		// A custom answer can have the same value as a listed option.
		return sent.resolvedPayload
	}
	return resolvedPayload{ID: req.ID, Outcome: "answered", Answers: answers}
}

func answerValues(field questionFormField, raw json.RawMessage) ([]string, bool) {
	if field.Type == "multiselect" {
		var values []string
		err := json.Unmarshal(raw, &values)
		return values, err == nil && len(values) > 0
	}
	var value *string
	if json.Unmarshal(raw, &value) != nil || value == nil {
		return nil, false
	}
	return []string{*value}, true
}
