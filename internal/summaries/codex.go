package summaries

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/apogeedev/lunar/internal/codexrpc"
	"github.com/apogeedev/lunar/internal/runtimes"
)

// effort is the reasoning effort for Codex summaries.
const effort = "medium"

// luna is a stable Luna model, such as gpt-6-luna or gpt-5.6-luna.
var luna = regexp.MustCompile(`^gpt-(\d{1,6}(?:\.\d{1,6})*)-luna$`)

// newestLuna picks the Luna with the highest version among the account's visible
// models that take the effort and that the installed CLI can prepare.
func newestLuna(models []codexrpc.Model, local func(id string) bool) (string, bool) {
	var id string
	var newest []int
	for _, m := range models {
		match := luna.FindStringSubmatch(m.ID)
		if match == nil || !slices.Contains(m.Efforts, effort) || !local(m.ID) {
			continue
		}
		var version []int
		for _, part := range strings.Split(match[1], ".") {
			n, _ := strconv.Atoi(part) // digits, few enough to fit
			version = append(version, n)
		}
		if id == "" || slices.Compare(version, newest) > 0 {
			id, newest = m.ID, version
		}
	}
	return id, id != ""
}

// Codex makes summaries with the installed Codex CLI and its signed-in account.
type Codex struct {
	Runtimes runtimes.Options
	// Timeout bounds one summary; 2 minutes by default.
	Timeout time.Duration
	// args are added to each summary's, for tests.
	args []string
}

// target is what a model turn runs with.
type target struct {
	path, id string
	catalog  []byte
	config   codexrpc.Config
}

// Select implements Options.Select. It takes no model turn.
func (c Codex) Select(ctx context.Context) (Model, error) {
	t, err := c.find(ctx)
	if err != nil {
		return Model{}, err
	}
	return Model{ID: t.id, Generate: func(ctx context.Context, r Request) (string, error) {
		return c.generate(ctx, t, r)
	}}, nil
}

// find finds the CLI and the model to use, or fails with ErrUnavailable. It takes
// no model turn.
func (c Codex) find(ctx context.Context) (target, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	opts := c.Runtimes
	opts.Only, opts.ProbeModels, opts.SkipAuth = []string{"codex"}, false, false
	row := runtimes.Detect(ctx, opts).Runtimes[0]
	if row.Install.State != runtimes.Installed || row.Version.State != runtimes.VersionSupported ||
		row.Auth.State != runtimes.AuthSignedIn {
		return target{}, ErrUnavailable
	}
	path := row.Install.Path
	client, err := codexrpc.Start(path, c.env())
	if err != nil {
		return target{}, fmt.Errorf("find a summary model: %w", err)
	}
	defer client.Close()
	if err := client.Initialize(ctx); err != nil {
		return target{}, fmt.Errorf("find a summary model: %w", err)
	}
	config, err := client.Config(ctx)
	if err != nil {
		return target{}, fmt.Errorf("find a summary model: %w", err)
	}
	// Transcripts go nowhere that the user's Codex does not.
	if config.Provider != "" && config.Provider != "openai" {
		return target{}, ErrUnavailable
	}
	models, err := client.Models(ctx)
	if err != nil {
		return target{}, fmt.Errorf("find a summary model: %w", err)
	}
	local, err := c.catalog(ctx, path)
	if err != nil {
		return target{}, err
	}
	id, ok := newestLuna(models, func(id string) bool { return local[id] != nil })
	if !ok {
		return target{}, ErrUnavailable
	}
	catalog, err := toolless(local[id])
	if err != nil {
		return target{}, err
	}
	return target{path, id, catalog, config}, nil
}

func (c Codex) env() []string {
	if c.Runtimes.Env != nil {
		return c.Runtimes.Env
	}
	return os.Environ()
}

// catalog is the installed CLI's own model catalog, by slug.
func (c Codex) catalog(ctx context.Context, path string) (map[string]map[string]any, error) {
	var out bytes.Buffer
	if err := runCLI(ctx, path, os.TempDir(), c.env(), []string{"debug", "models"}, "", &out); err != nil {
		return nil, fmt.Errorf("read the model catalog: %w", err)
	}
	var catalog struct {
		Models []map[string]any `json:"models"`
	}
	if json.Unmarshal(out.Bytes(), &catalog) != nil {
		return nil, errors.New("read the model catalog: not JSON")
	}
	bySlug := map[string]map[string]any{}
	for _, m := range catalog.Models {
		if slug, ok := m["slug"].(string); ok && m != nil {
			bySlug[slug] = m
		}
	}
	return bySlug, nil
}

// toolless is a catalog entry of a model without the tools and the agent
// instructions that the entry brings whatever the configuration says.
func toolless(entry map[string]any) ([]byte, error) {
	if entry == nil {
		return nil, ErrUnavailable
	}
	m := maps.Clone(entry)
	for _, key := range []string{"multi_agent_version", "apply_patch_tool_type", "default_service_tier",
		"model_messages", "upgrade", "availability_nux"} {
		delete(m, key)
	}
	m["tool_mode"], m["shell_type"] = "direct", "disabled"
	m["experimental_supported_tools"], m["supports_search_tool"] = []string{}, false
	return json.Marshal(map[string]any{"models": []any{m}})
}

// generate makes one summary.
func (c Codex) generate(ctx context.Context, t target, r Request) (string, error) {
	text, err := c.ask(ctx, t, summaryInstructions(r.Live), "Summarize the conversation recorded in <stdin>.", r.Transcript)
	if err != nil {
		return "", fmt.Errorf("summarize: %w", err)
	}
	return text, nil
}

// Title makes a card title from a user's bug report, in one model turn. It fails
// with ErrUnavailable if there is no model to use.
func (c Codex) Title(ctx context.Context, report string) (string, error) {
	t, err := c.find(ctx)
	if err != nil {
		return "", err
	}
	text, err := c.ask(ctx, t, titleInstructions, "Write the title of the bug report in <stdin>.", report)
	if err == nil {
		text, err = cleanTitle(text)
	}
	if err != nil {
		return "", fmt.Errorf("make a title: %w", err)
	}
	return text, nil
}

// ask takes one model turn on input, in an empty directory, without the user's
// configuration (so without MCP servers, hooks and plugins), without any tool
// and without leaving a session behind.
func (c Codex) ask(ctx context.Context, t target, instructions, request, input string) (string, error) {
	timeout := c.Timeout
	if timeout == 0 {
		timeout = defaultTurnTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "lunar-summary-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	// Kept apart from the working directory, which stays empty.
	work, prompt := filepath.Join(dir, "work"), filepath.Join(dir, "instructions.md")
	models, answer := filepath.Join(dir, "models.json"), filepath.Join(dir, "answer.txt")
	err = errors.Join(os.Mkdir(work, 0o700), os.WriteFile(prompt, []byte(instructions), 0o600),
		os.WriteFile(models, t.catalog, 0o600))
	if err != nil {
		return "", err
	}
	args := []string{"exec", "--ephemeral", "--ignore-user-config", "--ignore-rules", "--skip-git-repo-check",
		"--sandbox", "read-only", "--color", "never", "--cd", work, "--model", t.id, "--output-last-message", answer}
	set := func(key, value string) { args = append(args, "-c", key+"="+value) }
	set("model_reasoning_effort", strconv.Quote(effort))
	set("approval_policy", `"never"`)
	set("model_instructions_file", strconv.Quote(prompt))
	set("model_catalog_json", strconv.Quote(models))
	set("web_search", `"disabled"`)
	set("project_doc_max_bytes", "0")
	set("skills.include_instructions", "false")
	set("include_environment_context", "false")
	set("include_permissions_instructions", "false")
	set("tools.experimental_request_user_input.enabled", "false")
	for _, feature := range []string{"shell_tool", "unified_exec", "shell_snapshot", "view_image", "image_generation",
		"multi_agent", "multi_agent_v2", "apps", "plugins", "hooks", "goals", "memories", "tool_suggest",
		"sleep_tool", "browser_use", "computer_use", "in_app_browser"} {
		set("features."+feature, "false")
	}
	// The account and endpoint stay those of the user's configuration.
	for key, value := range map[string]string{"cli_auth_credentials_store": t.config.AuthStore,
		"openai_base_url": t.config.OpenAIBaseURL, "chatgpt_base_url": t.config.ChatGPTBaseURL} {
		if value != "" {
			set(key, strconv.Quote(value))
		}
	}
	args = append(append(args, c.args...), request)
	if err := runCLI(ctx, t.path, work, c.env(), args, input, nil); err != nil {
		return "", err
	}
	text, err := os.ReadFile(answer)
	if err != nil {
		return "", errors.New("Codex gave no answer")
	}
	return string(text), nil
}
