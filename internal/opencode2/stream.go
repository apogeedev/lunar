package opencode2

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type liveRun struct {
	client *http.Client

	mu       sync.Mutex
	cancel   context.CancelFunc
	text     map[string]streamText
	outcomes map[string]streamOutcome
	retries  map[string]map[int]string
	// Only the serialized adapter calls touch refused.
	refused         map[string]bool
	storageFailures int
}

type streamText struct {
	message string
	text    string
	ended   bool
}

type streamOutcome struct {
	session string
	outcome string
	answer  map[string]json.RawMessage
}

func (l *liveRun) stop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cancel != nil {
		l.cancel()
	}
}

// Wait for the stream before sending input so the start of the first text
// block can be seen. The dispatcher's context may end before the turn does.
func (l *liveRun) listen(srv *Server, root string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	filter := url.Values{"types": {
		"session.text.started", "session.text.delta", "session.text.ended",
		"session.retry.scheduled", "permission.replied", "form.replied", "form.cancelled",
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.base+"/api/event?"+filter.Encode(), nil)
	if err != nil {
		cancel()
		return
	}
	req.SetBasicAuth("opencode", srv.password)
	timer := time.AfterFunc(pollBound, cancel)
	resp, err := srv.client.Do(req)
	if !timer.Stop() || err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		cancel()
		return
	}
	l.cancel = cancel
	l.text = make(map[string]streamText)
	if l.outcomes == nil {
		l.outcomes = make(map[string]streamOutcome)
		l.retries = make(map[string]map[int]string)
	}
	go func() {
		defer resp.Body.Close()
		defer cancel()
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 4096), 32<<20)
		for scanner.Scan() {
			if data, ok := strings.CutPrefix(scanner.Text(), "data:"); ok {
				l.event(root, []byte(data))
			}
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		// Deltas after a gap cannot extend a block whose start was missed.
		l.cancel, l.text = nil, nil
	}()
}

func (l *liveRun) event(root string, data []byte) {
	var event struct {
		Type string
		Data struct {
			SessionID          string
			AssistantMessageID string
			Ordinal            int
			Delta              string
			Text               string
			RequestID          string
			Reply              string
			ID                 string
			Answer             map[string]json.RawMessage
			Attempt            int
			Error              *sessionError
		}
	}
	if json.Unmarshal(data, &event) != nil {
		return
	}
	d := event.Data
	l.mu.Lock()
	defer l.mu.Unlock()
	switch event.Type {
	case "session.text.started", "session.text.delta", "session.text.ended":
		if d.SessionID != root {
			return
		}
		key := textID(d.AssistantMessageID, d.Ordinal)
		block, started := l.text[key]
		switch event.Type {
		case "session.text.started":
			l.text[key] = streamText{message: d.AssistantMessageID}
		case "session.text.delta":
			if started && !block.ended {
				block.text += d.Delta
				l.text[key] = block
			}
		case "session.text.ended":
			if started {
				block.ended, block.text = true, d.Text
				l.text[key] = block
			}
		}
	case "session.retry.scheduled":
		if d.SessionID == root {
			if l.retries[d.AssistantMessageID] == nil {
				l.retries[d.AssistantMessageID] = make(map[int]string)
			}
			l.retries[d.AssistantMessageID][d.Attempt] = d.Error.text()
		}
	case "permission.replied":
		l.outcomes[d.RequestID] = streamOutcome{session: d.SessionID, outcome: d.Reply}
	case "form.replied":
		l.outcomes[d.ID] = streamOutcome{session: d.SessionID, outcome: "answered", answer: d.Answer}
	case "form.cancelled":
		l.outcomes[d.ID] = streamOutcome{session: d.SessionID, outcome: "rejected"}
	}
}

func (l *liveRun) outcome(req openRequest) streamOutcome {
	l.mu.Lock()
	defer l.mu.Unlock()
	if out := l.outcomes[req.ID]; out.session == req.Session {
		return out
	}
	return streamOutcome{}
}
