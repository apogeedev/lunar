package opencode

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

type sessionError struct {
	Type    string
	Message string
}

func (e *sessionError) text() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return e.Type
}

type message struct {
	ID      string
	Type    string
	Text    string
	Content []contentBlock
	Error   *sessionError
	Outcome string
	Finish  string
	Retry   *struct {
		Attempt int
		Error   *sessionError
	}
	Time struct {
		Created   int64
		Streamed  int64
		Completed int64
	}
}

type contentBlock struct {
	ID    string
	Type  string
	Name  string
	Text  string
	State struct {
		Status   string
		Input    json.RawMessage
		Content  []struct{ Type, Text string }
		Error    *sessionError
		Metadata struct{ Answers [][]string }
	}
}

// After is the most recent immutable idle marker. Seen holds records emitted
// since that marker, including partial snapshots. The cursor and source keys
// let a new controller pick up a running turn or unsettled request.
type cursor struct {
	After   string          `json:"after,omitempty"`
	Seen    map[string]bool `json:"seen,omitempty"`
	Open    []openRequest   `json:"open,omitempty"`
	Closing []openRequest   `json:"closing,omitempty"`
	Forms   []string        `json:"forms,omitempty"`
	Retries map[string]int  `json:"retries,omitempty"`
	Working bool            `json:"working,omitempty"`
	Archive *archivePoint   `json:"archive,omitempty"`
}

type archivePoint struct {
	Message string `json:"message"`
	Updated int64  `json:"updated"`
}

type batch struct {
	seen    map[string]bool
	records []launch.Record
	err     error
}

func (b *batch) add(key, kind string, payload any, accepts string) {
	if b.seen[key] {
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		b.err = errors.Join(b.err, err)
		return
	}
	b.seen[key] = true
	b.records = append(b.records, launch.Record{SourceKey: key, Kind: kind, Payload: raw, Accepts: accepts})
}

func textID(message string, ordinal int) string { return fmt.Sprintf("%s:%d", message, ordinal) }

// Start with ascending history. Once an idle boundary has been committed,
// read newest first until reaching it, then restore chronological order. This
// also works when more than a page arrived between polls.
func (s *Server) messages(ctx context.Context, session, after string) ([]message, error) {
	order := "asc"
	if after != "" {
		order = "desc"
	}
	query := url.Values{"order": {order}, "limit": {"200"}}
	path := sessionPath(session) + "/message?"
	var messages []message
	cursors := make(map[string]bool)
	for {
		var page struct {
			Data   []message
			Cursor struct{ Next string }
		}
		if err := s.call(ctx, http.MethodGet, path+query.Encode(), nil, &page); err != nil {
			return nil, err
		}
		for _, m := range page.Data {
			if m.ID == after {
				slices.Reverse(messages)
				return messages, nil
			}
			messages = append(messages, m)
		}
		if page.Cursor.Next == "" {
			if after != "" {
				// The runtime no longer lists the boundary. Replay the
				// remaining history using the same stable source keys.
				slices.Reverse(messages)
			}
			return messages, nil
		}
		if cursors[page.Cursor.Next] {
			return nil, errors.New("opencode: repeated message cursor")
		}
		cursors[page.Cursor.Next] = true
		query = url.Values{"cursor": {page.Cursor.Next}}
	}
}

func (a *Adapter) Observe(ctx context.Context, run runs.Run, frame, mark string) (launch.Observation, error) {
	seen := launch.Observation{Phase: launch.Booting, Cursor: mark, RuntimeSession: run.RuntimeSession}
	if !run.Live() {
		st, err := a.state(run.ID)
		if err != nil || !st.Created {
			return seen, nil
		}
		seen.RuntimeSession = st.Session
		return a.final(ctx, run, st, seen)
	}
	st, srv, err := a.open(run.ID)
	if errors.Is(err, errLegacyRun) {
		seen.Records = []launch.Record{{
			SourceKey: "unsupported-opencode-1",
			Kind:      "notice",
			Payload:   json.RawMessage(`{"text":"This run started with OpenCode 1, which Lunar no longer supports. End this run and start a new one."}`),
		}}
		return seen, nil
	}
	if err != nil {
		return seen, nil
	}
	ctx, cancel := context.WithTimeout(ctx, pollBound)
	defer cancel()
	if !st.Created && st.Fork != "" && (st.Session != "" || strings.Contains(frame, "listening on "+srv.base)) {
		st, err = a.prepareFork(ctx, run.ID, st, srv)
		if err != nil {
			return seen, err
		}
	}
	if !st.Created {
		return seen, nil
	}
	seen.RuntimeSession = st.Session
	l := a.run(run.ID)
	l.listen(srv, st.Session)

	at, err := readCursor(mark)
	if err != nil {
		return seen, err
	}
	// Status is read first. Once the session is idle, the history read after
	// it can contain the terminal marker, even if the event stream was lost.
	var active map[string]json.RawMessage
	if err := dataCall(ctx, srv, http.MethodGet, "/session/active", nil, &active); err != nil {
		return seen, nil
	}
	messages, err := srv.messages(ctx, st.Session, at.After)
	if err != nil {
		return seen, nil
	}
	pending, err := srv.pending(ctx, st.Session)
	if err != nil {
		return seen, nil
	}

	messages = st.own(messages)
	if at.Seen == nil {
		at.Seen = make(map[string]bool)
	}
	b := &batch{seen: at.Seen}
	_, busy := active[st.Session]
	l.mu.Lock()
	stream := maps.Clone(l.text)
	retries := make(map[string]map[int]string)
	for _, m := range messages {
		if m.Type == "assistant" {
			retries[m.ID] = maps.Clone(l.retries[m.ID])
			if m.Time.Completed != 0 || m.Error != nil {
				delete(l.retries, m.ID)
			}
		}
	}
	for key, block := range l.text {
		if slices.ContainsFunc(messages, func(m message) bool {
			return m.ID == block.message && (m.Time.Completed != 0 || m.Error != nil)
		}) {
			delete(l.text, key)
		}
	}
	l.mu.Unlock()

	for i, m := range messages {
		b.message(m, stream)
		if m.Type == "user" {
			at.Working = true
		}
		if m.Type == "assistant" {
			if at.Retries == nil {
				at.Retries = make(map[string]int)
			}
			lastAttempt := b.retry(m, retries[m.ID], at.Retries[m.ID])
			if lastAttempt != 0 {
				at.Retries[m.ID] = lastAttempt
			}
		}
		if m.Type == "idle" && (i < len(messages)-1 || !busy) {
			b.idle(m)
			at.After = m.ID
			at.Working = false
			at.Retries = nil
			b.seen = make(map[string]bool)
		}
	}
	if len(messages) > 0 && !busy && len(pending) == 0 {
		last := messages[len(messages)-1]
		if last.Type == "assistant" && last.terminal() {
			b.idle(last)
			at.Working = false
		}
	}
	if busy && !at.Working {
		b.add("active:"+at.After, runs.EventStatus, map[string]string{"state": "working"}, "")
		at.Working = true
	}
	next := cursor{After: at.After, Seen: b.seen, Retries: at.Retries, Working: at.Working}
	next.Open, next.Closing, next.Forms = b.requests(ctx, st, srv, l, at, pending)
	if b.err != nil {
		return seen, b.err
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return seen, err
	}
	seen.Cursor, seen.Records = string(raw), b.records
	seen.Phase = launch.Composer
	if len(next.Open) != 0 {
		seen.Phase, seen.SelectorRequestID = launch.Selector, next.Open[len(next.Open)-1].ID
	}
	return seen, nil
}

func readCursor(mark string) (at cursor, err error) {
	if mark != "" {
		if err = json.Unmarshal([]byte(mark), &at); err != nil {
			err = fmt.Errorf("opencode cursor: %w", err)
		}
	}
	return at, err
}

func (m message) terminal() bool {
	return m.Error != nil || m.Time.Completed != 0 && m.Finish != "tool-calls" && m.Retry == nil
}

func (b *batch) idle(m message) {
	payload := map[string]string{"state": "idle"}
	if text := m.Error.text(); text != "" {
		payload["error"] = text
	} else if m.Outcome == "interrupted" {
		payload["error"] = "Interrupted."
	}
	b.add("idle:"+m.ID, runs.EventStatus, payload, "")
}

func (b *batch) message(m message, stream map[string]streamText) {
	switch m.Type {
	case "user":
		b.add("user:"+m.ID, "message", map[string]string{"id": m.ID, "role": "user", "text": m.Text}, m.Text)
		b.add("working:"+m.ID, runs.EventStatus, map[string]string{"state": "working"}, "")
	case "assistant":
		ordinal := 0
		for _, p := range m.Content {
			switch p.Type {
			case "text":
				id := textID(m.ID, ordinal)
				ordinal++
				text := p.Text
				block := stream[id]
				final := m.Time.Completed != 0 || m.Time.Streamed != 0 || m.Error != nil || block.ended && block.text == p.Text
				if !final && strings.HasPrefix(block.text, text) {
					text = block.text
				}
				b.text(id, text, !final)
			case "tool":
				b.tool(m.ID, p)
			}
		}
		// A text block may stream before the message API projects it.
		for ; ; ordinal++ {
			id := textID(m.ID, ordinal)
			block, exists := stream[id]
			if !exists || m.Time.Completed != 0 || m.Error != nil {
				break
			}
			b.text(id, block.text, true)
		}
		if m.Error != nil {
			b.add("error:"+m.ID, "notice", map[string]string{"text": m.Error.text()}, "")
		}
	}
}

// A retry is visible in message history during backoff. The live event also
// covers short backoffs that can start and end between two polls.
func (b *batch) retry(m message, live map[int]string, last int) int {
	if m.Retry != nil {
		if live == nil {
			live = make(map[int]string)
		}
		live[m.Retry.Attempt] = m.Retry.Error.text()
	}
	for _, attempt := range slices.Sorted(maps.Keys(live)) {
		key := fmt.Sprintf("%s:%d", m.ID, attempt)
		b.add("retry:"+key, runs.EventStatus,
			map[string]any{"state": "working", "stalled": true, "error": live[attempt]}, "")
		last = max(attempt, last)
	}
	if last != 0 && (m.Retry == nil || m.Time.Completed != 0 || m.Error != nil) {
		b.add(fmt.Sprintf("retry-finished:%s:%d", m.ID, last), runs.EventStatus,
			map[string]string{"state": "working"}, "")
	}
	return last
}

func (b *batch) text(id, text string, partial bool) {
	if text == "" {
		return
	}
	key := "text:" + id
	if partial {
		if b.seen[key] {
			return
		}
		key = fmt.Sprintf("partial:%s:%x", id, sha256.Sum256([]byte(text)))
	}
	b.add(key, "message", map[string]any{"id": id, "role": "assistant", "text": text, "partial": partial}, "")
}

func (b *batch) tool(messageID string, p contentBlock) {
	if p.State.Status == "streaming" {
		return
	}
	id := messageID + ":" + p.ID
	b.add("call:"+id, "tool_call", map[string]any{"id": id, "name": p.Name, "input": p.State.Input}, "")
	switch p.State.Status {
	case "completed":
		var text []string
		for _, c := range p.State.Content {
			if c.Type == "text" {
				text = append(text, c.Text)
			}
		}
		b.add("result:"+id, "tool_result", map[string]any{"id": id, "output": strings.Join(text, "\n")}, "")
	case "error":
		b.add("result:"+id, "tool_result", map[string]any{"id": id, "output": p.State.Error.text(), "error": true}, "")
	}
}
