package summaries

import (
	"context"
	"time"

	"github.com/apogeedev/lunar/internal/opencode"
	"github.com/apogeedev/lunar/internal/runtimes"
)

// OpenCode uses only the explicitly selected provider/model key.
type OpenCode struct {
	Runtimes runtimes.Options
	Model    string
	Timeout  time.Duration
}

var _ Summarizer = OpenCode{}

func (c OpenCode) Select(ctx context.Context) (Model, error) {
	if _, err := c.ask(ctx, "", ""); err != nil {
		return Model{}, err
	}
	return Model{ID: c.Model, Generate: func(ctx context.Context, r Request) (string, error) {
		text, err := c.ask(ctx, summaryInstructions(r.Live), r.Transcript)
		if err != nil {
			return "", err
		}
		return clean(text)
	}}, nil
}

func (c OpenCode) Title(ctx context.Context, report string) (string, error) {
	text, err := c.ask(ctx, titleInstructions, report)
	if err != nil {
		return "", err
	}
	return cleanTitle(text)
}

func (c OpenCode) ask(ctx context.Context, instructions, input string) (string, error) {
	timeout := c.Timeout
	if timeout == 0 {
		timeout = defaultTurnTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	opts := c.Runtimes
	opts.Only, opts.ProbeModels, opts.SkipAuth = []string{"opencode"}, false, true
	row := runtimes.Detect(ctx, opts).Runtimes[0]
	if row.Install.State != runtimes.Installed || row.Version.State != runtimes.VersionSupported {
		return "", ErrUnavailable
	}
	text, found, err := opencode.OneShot(ctx, opencode.Env{Path: row.Install.Path, Env: opts.Env}, c.Model, instructions, input)
	if err != nil {
		return "", err
	}
	if !found {
		return "", ErrUnavailable
	}
	return text, nil
}
