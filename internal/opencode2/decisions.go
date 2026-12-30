package opencode2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

func (a *Adapter) Drive(ctx context.Context, run runs.Run) error {
	if !run.Live() || run.Disconnected {
		return nil
	}
	st, srv, err := a.open(run.ID)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, pollBound)
	defer cancel()
	l := a.run(run.ID)
	if !st.Created {
		if st.Fork != "" {
			return nil // Observe owns the fork and its inherited-message snapshot.
		}
		if err := srv.call(ctx, http.MethodGet, "/session/active", nil, nil); err != nil {
			return nil // The pane may still be starting.
		}
		return a.create(ctx, run, st, srv)
	}
	l.listen(srv, st.Session)
	if st.Prompt != nil && promptRecorded(ctx, srv, st) {
		st.Prompt = nil
		if err := a.save(run.ID, st); err != nil {
			return err
		}
	}
	if !st.Auto {
		return nil
	}
	pending, err := srv.pending(ctx, st.Session)
	if err != nil {
		return nil
	}
	for _, p := range pending {
		if p.source.Type != "permission" || l.refused[p.source.ID] {
			continue
		}
		err := a.sendDecision(ctx, run.ID, &st, srv, p.source, sentDecision{
			resolvedPayload: resolvedPayload{ID: p.source.ID, Outcome: "once"},
		})
		if err != nil {
			if l.refused == nil {
				l.refused = make(map[string]bool)
			}
			l.refused[p.source.ID] = true
		}
	}
	return nil
}

func (a *Adapter) Respond(ctx context.Context, run runs.Run, _ launch.Terminal, payload json.RawMessage, ans launch.Answer) error {
	var req requestPayload
	if err := json.Unmarshal(payload, &req); err != nil {
		return errors.Join(err, runs.ErrNotSent)
	}
	st, srv, err := a.open(run.ID)
	if err != nil || !st.Created || !run.Live() {
		return errors.Join(err, runs.ErrNotSent)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*pollBound)
	defer cancel()
	pending, err := srv.pending(ctx, st.Session)
	if err != nil {
		return errors.Join(err, runs.ErrNotSent)
	}
	i := slices.IndexFunc(pending, func(p pendingRequest) bool {
		return p.source.ID == req.ID && p.source.Session == req.Session && p.source.Type == req.Type && p.source.Type != "form"
	})
	if i == -1 {
		return errors.Join(launch.ErrStale, runs.ErrNotSent)
	}
	p := pending[i]
	decision := sentDecision{resolvedPayload: resolvedPayload{ID: req.ID, Outcome: ans.Outcome}}
	switch {
	case req.Type == "permission":
		if !slices.ContainsFunc(p.payload.Options, func(o option) bool { return o.ID == ans.Outcome }) {
			return invalidAnswer("not an offered action")
		}
	case ans.Outcome == "reject":
		decision.Outcome = "rejected"
	default:
		wire, answers, err := encodeAnswers(p.source.Fields, ans.Answers)
		if err != nil {
			return err
		}
		decision.Outcome, decision.Wire, decision.Answers = "answered", wire, answers
	}
	a.run(run.ID).listen(srv, st.Session)
	return a.sendDecision(ctx, run.ID, &st, srv, p.source, decision)
}

func invalidAnswer(reason string) error {
	return fmt.Errorf("%s: %w", reason, errors.Join(runs.ErrInvalid, runs.ErrNotSent))
}

func (a *Adapter) sendDecision(ctx context.Context, id string, st *runState, srv *Server, req openRequest, decision sentDecision) error {
	if err := ctx.Err(); err != nil {
		return errors.Join(err, runs.ErrNotSent)
	}
	if _, sent := st.Sent[req.ID]; sent {
		return errors.Join(errors.New("OpenCode has already been sent a decision for this request"), launch.ErrStale, runs.ErrNotSent)
	}
	if st.Sent == nil {
		st.Sent = make(map[string]sentDecision)
	}
	st.Sent[req.ID] = decision
	if err := a.save(id, *st); err != nil {
		delete(st.Sent, req.ID)
		return errors.Join(err, runs.ErrNotSent)
	}

	method, path := http.MethodPost, req.path()+"/reply"
	var body any
	switch {
	case req.Type == "permission":
		body = map[string]string{"decision": decision.Outcome}
	case decision.Outcome == "rejected":
		method, path = http.MethodDelete, req.path()
	default:
		body = map[string]formAnswer{"answer": decision.Wire}
	}
	err := srv.call(ctx, method, path, body, nil)
	if err == nil {
		decision.Confirmed = true
		st.Sent[req.ID] = decision
		_ = a.save(id, *st)
		return nil
	}
	if code := statusCode(err); code >= 400 && code < 500 {
		delete(st.Sent, req.ID)
		err = errors.Join(err, runs.ErrNotSent, a.save(id, *st))
		if code == http.StatusNotFound || code == http.StatusConflict {
			err = errors.Join(err, launch.ErrStale)
		}
	}
	return err
}

func (a *Adapter) Interrupt(ctx context.Context, run runs.Run, _ launch.Terminal) error {
	st, srv, err := a.open(run.ID)
	if err != nil || !st.Created {
		return errors.Join(err, runs.ErrNotSent)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*pollBound)
	defer cancel()
	pending, err := srv.pending(ctx, st.Session)
	if err != nil {
		return errors.Join(err, runs.ErrNotSent)
	}
	// Interrupt first. Snapshot requests before it so cleanup cannot dismiss
	// an unrelated request created after the interrupt.
	if err := srv.call(ctx, http.MethodPost, sessionPath(st.Session)+"/interrupt", nil, nil); err != nil {
		return err
	}
	var failed error
	interrupted := map[string]bool{st.Session: true}
	for _, p := range pending {
		session := p.source.Session
		if !interrupted[session] {
			interrupted[session] = true
			failed = errors.Join(failed, srv.call(ctx, http.MethodPost, sessionPath(session)+"/interrupt", nil, nil))
		}
	}
	for _, p := range pending {
		outcome := "rejected"
		if p.source.Type == "permission" {
			outcome = "reject"
		}
		decision := sentDecision{resolvedPayload: resolvedPayload{ID: p.source.ID, Outcome: outcome}}
		if _, sent := st.Sent[p.source.ID]; sent {
			// A pending request with an ambiguous reply might still be
			// waiting. The interrupt remains authoritative for the turn.
			continue
		}
		err := a.sendDecision(ctx, run.ID, &st, srv, p.source, decision)
		if err != nil && !errors.Is(err, launch.ErrStale) {
			// The interrupt was already sent, so do not retry it.
			failed = errors.Join(failed, errors.New(err.Error()))
		}
	}
	return failed
}

func encodeAnswers(fields []questionFormField, given []launch.Reply) (formAnswer, []launch.Reply, error) {
	if len(fields) != len(given) {
		return nil, nil, invalidAnswer("every question needs one reply")
	}
	wire := make(formAnswer)
	accepted := make([]launch.Reply, len(given))
	for i, f := range fields {
		values := []string{}
		accepted[i].Selected = []string{}
		for _, label := range given[i].Selected {
			j := slices.IndexFunc(f.Options, func(o formOption) bool {
				return o.Label == label
			})
			if j == -1 {
				return nil, nil, invalidAnswer("not an offered choice")
			}
			value := f.Options[j].Value
			if !slices.Contains(values, value) {
				values = append(values, value)
				accepted[i].Selected = append(accepted[i].Selected, label)
			}
		}
		multi := f.Type == "multiselect"
		if text := given[i].Text; strings.TrimSpace(text) != "" {
			if !f.Custom {
				return nil, nil, invalidAnswer("the question takes no custom answer")
			}
			if !multi {
				values, accepted[i].Selected = values[:0], accepted[i].Selected[:0]
			}
			values = append(values, text)
			accepted[i].Text = text
		}
		if len(values) == 0 || !multi && len(values) != 1 {
			return nil, nil, invalidAnswer("wrong number of choices")
		}
		var value any = values
		if !multi {
			value = values[0]
		}
		wire[f.Key], _ = json.Marshal(value)
	}
	return wire, accepted, nil
}
