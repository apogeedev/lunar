package summaries

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/apogeedev/lunar/internal/runtimes"
)

const haiku = "haiku"

// Claude makes summaries with the installed Claude Code CLI and its signed-in account.
type Claude struct {
	Runtimes runtimes.Options
	// Timeout bounds one model turn; 2 minutes by default.
	Timeout time.Duration
}

// Select finds the CLI without taking a model turn. Haiku is resolved by the
// CLI at the time of the request.
func (c Claude) Select(ctx context.Context) (Model, error) {
	path, err := c.find(ctx)
	if err != nil {
		return Model{}, err
	}
	return Model{ID: haiku, Generate: func(ctx context.Context, r Request) (string, error) {
		text, err := c.ask(ctx, path, summaryInstructions(r.Live), r.Transcript)
		if err == nil {
			text, err = clean(text)
		}
		if err != nil {
			return "", fmt.Errorf("summarize: %w", err)
		}
		return text, nil
	}}, nil
}

// Title makes a card title in one model turn.
func (c Claude) Title(ctx context.Context, report string) (string, error) {
	path, err := c.find(ctx)
	if err != nil {
		return "", err
	}
	text, err := c.ask(ctx, path, titleInstructions, report)
	if err == nil {
		text, err = cleanTitle(text)
	}
	if err != nil {
		return "", fmt.Errorf("make a title: %w", err)
	}
	return text, nil
}

func (c Claude) find(ctx context.Context) (string, error) {
	opts := c.Runtimes
	opts.Only, opts.ProbeModels, opts.SkipAuth = []string{"claude"}, false, false
	row := runtimes.Detect(ctx, opts).Runtimes[0]
	if row.Install.State != runtimes.Installed || row.Version.State != runtimes.VersionSupported ||
		row.Auth.State != runtimes.AuthSignedIn {
		return "", ErrUnavailable
	}
	return row.Install.Path, nil
}

func (c Claude) ask(ctx context.Context, path, instructions, input string) (string, error) {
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
	env := c.Runtimes.Env
	if env == nil {
		env = os.Environ()
	}
	searchPath := c.Runtimes.Path
	if searchPath == "" {
		searchPath = os.Getenv("PATH")
	}
	env = append(slices.Clone(env), "PATH="+searchPath, "CLAUDE_CODE_DISABLE_MODEL_ACCESS_FALLBACK=1")

	// Safe mode skips user customizations while the CLI still loads auth and
	// gateway configuration from the user's profile. Clear the user's fallback
	// chain as well as disabling the CLI's implicit model-access fallback.
	args := []string{"-p", "--model", haiku, "--safe-mode", "--tools", "", "--strict-mcp-config",
		"--disable-slash-commands", "--no-session-persistence", "--permission-mode", "default",
		"--settings", `{"fallbackModel":[]}`, "--system-prompt", instructions, "--output-format", "json"}
	var out bytes.Buffer
	if err := runCLI(ctx, path, dir, env, args, input, &out); err != nil {
		return "", err
	}
	var result struct {
		Type    string `json:"type"`
		Subtype string `json:"subtype"`
		IsError *bool  `json:"is_error"`
		Text    string `json:"result"`
	}
	if json.Unmarshal(out.Bytes(), &result) != nil || result.Type != "result" ||
		result.IsError == nil || *result.IsError || result.Subtype != "success" || result.Text == "" {
		return "", errors.New("Claude gave no successful result")
	}
	return result.Text, nil
}
