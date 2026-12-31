package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tidwall/jsonc"
)

// OneShot checks an exact provider/model key and, if instructions are supplied,
// runs one isolated turn. The boolean reports whether the model was available.
func OneShot(ctx context.Context, env Env, key, instructions, input string) (string, bool, error) {
	provider, id, _ := strings.Cut(key, "/")
	if provider == "" || id == "" {
		return "", false, nil
	}
	dir, err := os.MkdirTemp("", "lunar-opencode-config-")
	if err != nil {
		return "", false, errors.New("opencode: cannot create private configuration")
	}
	defer os.RemoveAll(dir)
	env, err = turnEnv(env, dir)
	if err != nil {
		return "", false, errors.New("opencode: cannot prepare private configuration")
	}

	// Allow cancellation during startup and discovery. Once a session can
	// exist, keep the process alive until DELETE has finished.
	lifetime, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	detach := context.AfterFunc(ctx, stop)
	defer detach()
	s, err := StartServer(lifetime, env)
	if err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		return "", false, errors.New("opencode: server startup failed")
	}
	defer s.Close()
	if err := s.waitForPlugins(ctx); err != nil {
		return "", false, err
	}
	catalog, err := s.waitForCatalog(ctx)
	if err != nil {
		return "", false, err
	}
	found := slices.ContainsFunc(catalog.models, func(m model) bool {
		return m.ProviderID == provider && m.ID == id && m.Enabled && m.Status != "deprecated"
	})
	if !found || instructions == "" {
		return "", found, nil
	}
	if !detach() {
		return "", true, ctx.Err()
	}
	text, err := s.turn(ctx, modelRef{ProviderID: provider, ID: id}, instructions, input)
	return text, true, err
}

// OpenCode reads AGENTS.md even with project config disabled. Give it a
// private config root containing only provider configuration and sign-in
// plugins, leaving HOME and the credential database in place.
func turnEnv(env Env, dir string) (Env, error) {
	if env.Env == nil {
		env.Env = os.Environ()
	}
	values := map[string]string{}
	for _, kv := range env.Env {
		k, v, _ := strings.Cut(kv, "=")
		values[k] = v
	}
	root := values["OPENCODE_CONFIG_DIR"]
	if root == "" {
		base := values["XDG_CONFIG_HOME"]
		if base == "" {
			if values["HOME"] == "" {
				return Env{}, errors.New("missing profile home")
			}
			base = filepath.Join(values["HOME"], ".config")
		}
		root = filepath.Join(base, "opencode")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return Env{}, err
	}
	env.Env = append(slices.Clone(env.Env), "OPENCODE_CONFIG_DIR="+dir, "OPENCODE_CONFIG_PROJECT_DISABLE=1", "OPENCODE_DISABLE_CLAUDE_CODE=1")
	for _, name := range []string{"opencode.json", "opencode.jsonc", "config.json"} {
		raw, err := os.ReadFile(filepath.Join(root, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return Env{}, err
		}
		if err := writeTurnConfig(dir, name, root, raw); err != nil {
			return Env{}, err
		}
	}
	if path := values["OPENCODE_CONFIG"]; path != "" {
		path, err := filepath.Abs(path)
		if err != nil {
			return Env{}, err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return Env{}, err
		}
		if err := writeTurnConfig(dir, "explicit.json", filepath.Dir(path), raw); err != nil {
			return Env{}, err
		}
		env.Env = append(env.Env, "OPENCODE_CONFIG="+filepath.Join(dir, "explicit.json"))
	}
	settings, err := providerSettings([]byte(values["OPENCODE_CONFIG_CONTENT"]))
	if err != nil {
		return Env{}, err
	}
	settings["automations"] = json.RawMessage("false")
	settings["share"] = json.RawMessage(`"disabled"`)
	settings["compaction"] = json.RawMessage(`{"auto":false,"background":false}`)
	settings["agents"] = json.RawMessage(`{"lunar":{"system":"Follow the supplied instructions."}}`)
	var policies []json.RawMessage
	if raw := settings["policies"]; raw != nil {
		if err := json.Unmarshal(raw, &policies); err != nil {
			return Env{}, err
		}
	}
	policies = append(policies,
		json.RawMessage(`{"action":"mcp.use","resource":"*","effect":"deny"}`),
		json.RawMessage(`{"action":"skill.use","resource":"*","effect":"deny"}`),
		json.RawMessage(`{"action":"tool.use","resource":"*","effect":"deny"}`))
	settings["policies"], err = json.Marshal(policies)
	if err != nil {
		return Env{}, err
	}
	content, err := json.Marshal(settings)
	if err != nil {
		return Env{}, err
	}
	env.Env = append(env.Env, "OPENCODE_CONFIG_CONTENT="+string(content))
	return env, nil
}

func providerSettings(raw []byte) (map[string]json.RawMessage, error) {
	var config map[string]json.RawMessage
	if len(raw) > 0 {
		if err := json.Unmarshal(jsonc.ToJSON(raw), &config); err != nil {
			return nil, err
		}
	}
	out := make(map[string]json.RawMessage)
	for _, key := range []string{"providers", "identities", "plugins", "policies", "model"} {
		if v, ok := config[key]; ok {
			out[key] = v
		}
	}
	return out, nil
}

func writeTurnConfig(dir, name, base string, raw []byte) error {
	settings, err := providerSettings(raw)
	if err != nil {
		return err
	}
	// Local plugin paths are relative to the original document.
	if value := settings["plugins"]; value != nil {
		var plugins []any
		if err := json.Unmarshal(value, &plugins); err != nil {
			return err
		}
		resolve := func(path string) string {
			if strings.HasPrefix(path, "./") || strings.HasPrefix(path, "../") {
				return filepath.Join(base, path)
			}
			return path
		}
		for i, p := range plugins {
			switch v := p.(type) {
			case string:
				plugins[i] = resolve(v)
			case map[string]any:
				if path, ok := v["package"].(string); ok {
					v["package"] = resolve(path)
				}
			}
		}
		settings["plugins"], err = json.Marshal(plugins)
		if err != nil {
			return err
		}
	}
	data, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), data, 0600)
}

func (s *Server) turn(ctx context.Context, model modelRef, instructions, input string) (text string, err error) {
	id := newID("ses_")
	path := sessionPath(id)
	// A non-default title suppresses OpenCode's separate title generation.
	request := map[string]any{"id": id, "title": "Lunar summary", "agent": "lunar", "model": model,
		"permissions": []map[string]string{{"action": "*", "resource": "*", "effect": "deny"}}}
	var created struct {
		ID    string
		Model modelRef
	}
	// Let creation settle even if the caller cancels, so a late POST cannot
	// recreate the session after cleanup.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if del := s.call(cleanup, http.MethodDelete, path, nil, nil); del != nil && statusCode(del) != 404 {
			text, err = "", errors.Join(err, del)
		}
	}()
	if err := dataCall(context.WithoutCancel(ctx), s, http.MethodPost, "/session", request, &created); err != nil {
		return "", err
	}
	if created.ID != id || created.Model.ID != model.ID || created.Model.ProviderID != model.ProviderID {
		return "", errors.New("opencode: unexpected session or model")
	}
	if err := s.call(ctx, http.MethodPut, "/experimental"+path+"/instructions/entries/"+standingKey, map[string]string{"value": instructions}, nil); err != nil {
		return "", err
	}
	if err := s.call(ctx, http.MethodPost, path+"/prompt", map[string]string{"id": newID("msg_"), "text": input}, nil); err != nil {
		return "", err
	}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		messages, err := s.messages(ctx, id, "")
		if err != nil {
			return "", err
		}
		for _, m := range messages {
			if m.Type != "assistant" || !m.terminal() {
				continue
			}
			if m.Error != nil || m.Outcome == "interrupted" || m.Finish == "error" {
				return "", errors.New("opencode: model turn failed")
			}
			var answer strings.Builder
			for _, block := range m.Content {
				if block.Type == "text" {
					answer.WriteString(block.Text)
				}
			}
			return answer.String(), nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-tick.C:
		}
	}
}
