package runtimes

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// ProfileIsolated marks a catalog read from a neutral directory with no
// setting sources, which may differ from the worker profile.
const ProfileIsolated = "isolated"

// Model is one selectable model; only display fields and the effort levels it
// accepts are retained.
type Model struct {
	Value         string `json:"value"`
	DisplayName   string `json:"displayName"`
	ResolvedModel string `json:"resolvedModel,omitempty"`
	// SupportedEffortLevels is empty for a model without an effort choice.
	SupportedEffortLevels []string `json:"supportedEffortLevels,omitempty"`
}

const modelsRequestID = "models"

// ProbeClaudeModels asks one Claude Code child for its model catalog through
// the stream-json initialize handshake. It sends no user message, runs from a
// neutral directory without persisting a session, and reads the control
// response matched by request ID.
func ProbeClaudeModels(ctx context.Context, path string, env []string, timeout time.Duration) ([]Model, error) {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "lunar-models-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	cmd := exec.CommandContext(ctx, path, "-p", "--input-format", "stream-json", "--output-format", "stream-json",
		"--verbose", "--no-session-persistence", "--strict-mcp-config", "--setting-sources", "")
	cmd.Env = env
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.Stdin = strings.NewReader(`{"type":"control_request","request_id":"` + modelsRequestID + `","request":{"subtype":"initialize"}}` + "\n")
	var out limitedBuffer
	cmd.Stdout = &out
	runErr := cmd.Run()
	if cmd.Process != nil {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if ctx.Err() != nil {
		return nil, &timeoutError{}
	}
	models, err := parseModelsResponse(out.String())
	if err != nil && runErr != nil {
		return nil, runErr
	}
	return models, err
}

var errNoCatalog = errors.New("runtimes: no model catalog in output")

// parseModelsResponse finds the control response for the models request among
// newline-delimited JSON messages, skipping anything else, including a final
// truncated line.
func parseModelsResponse(out string) ([]Model, error) {
	sc := bufio.NewScanner(bytes.NewReader([]byte(out)))
	sc.Buffer(nil, maxOutput)
	for sc.Scan() {
		var msg struct {
			Type     string `json:"type"`
			Response struct {
				Subtype   string `json:"subtype"`
				RequestID string `json:"request_id"`
				Response  struct {
					Models json.RawMessage `json:"models"`
				} `json:"response"`
			} `json:"response"`
		}
		if json.Unmarshal(sc.Bytes(), &msg) != nil || msg.Type != "control_response" || msg.Response.RequestID != modelsRequestID {
			continue
		}
		if msg.Response.Subtype != "success" {
			return nil, errNoCatalog
		}
		// The catalog must be an actual array; a missing or null field is a
		// protocol failure, while an explicit empty array is a valid catalog.
		raw := bytes.TrimSpace(msg.Response.Response.Models)
		if len(raw) == 0 || raw[0] != '[' {
			return nil, errNoCatalog
		}
		var entries []struct {
			Model
			SupportsEffort *bool `json:"supportsEffort"`
		}
		if json.Unmarshal(raw, &entries) != nil {
			return nil, errNoCatalog
		}
		models := []Model{}
		for _, m := range entries {
			if m.Value == "" || m.DisplayName == "" {
				return nil, errNoCatalog // malformed entry
			}
			if m.SupportsEffort != nil && !*m.SupportsEffort {
				m.SupportedEffortLevels = nil
			}
			models = append(models, m.Model)
		}
		return models, nil
	}
	return nil, errNoCatalog
}
