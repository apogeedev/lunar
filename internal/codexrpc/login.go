package codexrpc

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
)

// LoginKind selects a login method.
type LoginKind string

const (
	LoginBrowser LoginKind = "chatgpt"
	LoginDevice  LoginKind = "chatgptDeviceCode"
	LoginAPIKey  LoginKind = "apiKey"
)

// LoginStart is the validated response of account/login/start.
type LoginStart struct {
	LoginID string // empty for an API key, which completes immediately
	URL     string // authUrl or verificationUrl
	Code    string // device code
}

// StartLogin begins a login. The API key travels only in the request body on
// the child's stdin. A response of another type than requested, or one missing
// a required field, is a protocol error.
func (c *Client) StartLogin(ctx context.Context, kind LoginKind, apiKey string) (LoginStart, error) {
	params := map[string]any{"type": string(kind)}
	if kind == LoginAPIKey {
		params["apiKey"] = apiKey
	}
	c.mu.Lock()
	c.starting++
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.starting--
		c.mu.Unlock()
	}()
	var res struct {
		Type            string `json:"type"`
		LoginID         string `json:"loginId"`
		AuthURL         string `json:"authUrl"`
		VerificationURL string `json:"verificationUrl"`
		UserCode        string `json:"userCode"`
	}
	if err := c.Call(ctx, "account/login/start", params, &res); err != nil {
		return LoginStart{}, err
	}
	if res.Type != string(kind) {
		return LoginStart{}, ErrProtocol
	}
	switch kind {
	case LoginBrowser:
		if res.LoginID == "" || res.AuthURL == "" {
			return LoginStart{}, ErrProtocol
		}
		return LoginStart{LoginID: res.LoginID, URL: res.AuthURL}, nil
	case LoginDevice:
		if res.LoginID == "" || res.VerificationURL == "" || res.UserCode == "" {
			return LoginStart{}, ErrProtocol
		}
		return LoginStart{LoginID: res.LoginID, URL: res.VerificationURL, Code: res.UserCode}, nil
	}
	return LoginStart{}, nil
}

// CancelLogin asks the server to abandon a pending browser or device login.
func (c *Client) CancelLogin(ctx context.Context, loginID string) error {
	return c.Call(ctx, "account/login/cancel", map[string]any{"loginId": loginID}, nil)
}

// slot returns the slot for id, creating it when absent. Callers hold c.mu.
// Early completions that nobody waits for are kept in arrival order; when the
// cache is full the oldest unclaimed one is evicted, so a flood of unrelated
// IDs can never push out a newer completion. While a start request is in
// flight the cache is larger, so the completion for the login being started
// survives however many unrelated notifications precede the response.
func (c *Client) slot(id string, waiter bool) *loginSlot {
	s := c.logins[id]
	if s != nil {
		if waiter {
			s.waited = true
		}
		return s
	}
	limit := maxLoginSlot
	if c.starting > 0 {
		limit = maxLoginSlot * 32
	}
	for len(c.logins) >= limit {
		evicted := false
		for i, old := range c.order {
			if o := c.logins[old]; o != nil && !o.waited {
				delete(c.logins, old)
				c.dropped++
				c.order = append(c.order[:i], c.order[i+1:]...)
				evicted = true
				break
			}
		}
		if !evicted {
			break
		}
	}
	s = &loginSlot{done: make(chan struct{}), waited: waiter}
	c.logins[id] = s
	c.order = append(c.order, id)
	return s
}

// loginCompleted records an account/login/completed notification. Only a
// notification with a non-empty string loginId and a boolean success counts;
// the server's error text is discarded.
func (c *Client) loginCompleted(params json.RawMessage) {
	var p struct {
		LoginID *string         `json:"loginId"`
		Success *bool           `json:"success"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal(params, &p) != nil || p.LoginID == nil || *p.LoginID == "" || p.Success == nil {
		return
	}
	// The schema allows only a string or null error; anything else is a
	// malformed envelope and must not complete the login.
	if e := bytes.TrimSpace(p.Error); len(e) > 0 && string(e) != "null" && e[0] != '"' {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.slot(*p.LoginID, false)
	select {
	case <-s.done:
		return // first completion wins
	default:
	}
	s.success = *p.Success
	close(s.done)
}

// WaitLogin blocks until the completion notification for loginID arrives, the
// context ends or the server exits. Notifications for other IDs never satisfy
// it. A completion that arrived before the call is honored.
func (c *Client) WaitLogin(ctx context.Context, loginID string) (bool, error) {
	c.mu.Lock()
	s := c.slot(loginID, true)
	c.mu.Unlock()
	select {
	case <-s.done:
		return s.success, nil
	case <-ctx.Done():
		return false, ctx.Err()
	case <-c.exited:
		select {
		case <-s.done: // delivered just before exit
			return s.success, nil
		default:
		}
		return false, ErrClosed
	}
}

// Model is a visible model entry.
type Model struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Efforts are the reasoning efforts the model accepts; empty if it has no
	// such choice.
	Efforts       []string `json:"efforts,omitempty"`
	DefaultEffort string   `json:"defaultEffort,omitempty"`
}

const maxModelPages = 100

// Models lists the account's visible models, following nextCursor until it is
// exhausted. Hidden entries and entries without an ID are omitted, duplicates
// collapse, and a repeated cursor is a protocol error.
func (c *Client) Models(ctx context.Context) ([]Model, error) {
	var out []Model
	seenIDs := map[string]bool{}
	seenCursors := map[string]bool{}
	cursor := ""
	for page := 0; page < maxModelPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var res struct {
			Data []struct {
				ID          string `json:"id"`
				DisplayName string `json:"displayName"`
				Hidden      bool   `json:"hidden"`
				Efforts     []struct {
					ReasoningEffort string `json:"reasoningEffort"`
				} `json:"supportedReasoningEfforts"`
				DefaultEffort string `json:"defaultReasoningEffort"`
			} `json:"data"`
			NextCursor *string `json:"nextCursor"`
		}
		if err := c.Call(ctx, "model/list", params, &res); err != nil {
			return nil, err
		}
		for _, m := range res.Data {
			if m.Hidden || m.ID == "" || seenIDs[m.ID] {
				continue
			}
			seenIDs[m.ID] = true
			name := m.DisplayName
			if name == "" {
				name = m.ID
			}
			model := Model{ID: m.ID, Name: name}
			for _, e := range m.Efforts {
				if e.ReasoningEffort != "" {
					model.Efforts = append(model.Efforts, e.ReasoningEffort)
				}
			}
			if slices.Contains(model.Efforts, m.DefaultEffort) {
				model.DefaultEffort = m.DefaultEffort
			}
			out = append(out, model)
		}
		if res.NextCursor == nil || *res.NextCursor == "" {
			return out, nil
		}
		cursor = *res.NextCursor
		if seenCursors[cursor] {
			return nil, ErrProtocol
		}
		seenCursors[cursor] = true
	}
	return nil, ErrProtocol
}

// DecodeCatalog decodes the JSON printed by `codex debug models`, keeping only
// entries marked visible ("list"). A bundled catalog describes the CLI build,
// not an account's access, so it must never stand in for Models.
func DecodeCatalog(raw []byte) ([]Model, error) {
	var cat struct {
		Models []struct {
			Slug        string `json:"slug"`
			DisplayName string `json:"display_name"`
			Visibility  string `json:"visibility"`
		} `json:"models"`
	}
	if json.Unmarshal(raw, &cat) != nil || cat.Models == nil {
		return nil, ErrProtocol
	}
	var out []Model
	seen := map[string]bool{}
	for _, m := range cat.Models {
		if m.Visibility != "list" || m.Slug == "" || seen[m.Slug] {
			continue
		}
		seen[m.Slug] = true
		name := m.DisplayName
		if name == "" {
			name = m.Slug
		}
		out = append(out, Model{ID: m.Slug, Name: name})
	}
	return out, nil
}
