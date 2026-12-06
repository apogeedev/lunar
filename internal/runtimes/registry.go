// Package runtimes detects the agent CLIs Lunar supports. For each one it
// reports installation, version support, sign-in and models as independent
// fields, so a failure in one never hides the others.
package runtimes

import (
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// Spec describes one supported CLI. The registry below is the only place the
// executable names and minimum versions are written down.
type Spec struct {
	ID         string
	Name       string
	Executable string
	// Floor is the lowest supported version, measured 5 December 2026.
	Floor       string
	VersionArgs []string
	AuthArgs    []string
	// UpdateArgs is the CLI's own self-update command; empty when the CLI has
	// none Lunar may run. Only these exact arguments are ever started.
	UpdateArgs []string
	// parseAuth maps a successful or failed auth probe to a state.
	parseAuth func(out string, exitOK bool) AuthState
	// parseExpiry extracts a reported login expiry, if the CLI has one.
	parseExpiry func(out string) string
	// probeModels says the CLI can list models without a user turn.
	probeModels bool
	// parseMethod maps a signed-in probe output to a whitelisted method
	// ("chatgpt" or "apikey"); nil or an unrecognized output yields "".
	parseMethod func(out string) string
}

// Registry lists the supported CLIs in display order.
func Registry() []Spec {
	return []Spec{
		{
			ID: "claude", Name: "Claude Code", Executable: "claude", Floor: "2.1.337",
			VersionArgs: []string{"--version"},
			AuthArgs:    []string{"auth", "status", "--json"},
			UpdateArgs:  []string{"update"},
			parseAuth:   parseClaudeAuth,
			parseExpiry: parseClaudeExpiry,
			probeModels: true,
		},
		{
			ID: "codex", Name: "Codex", Executable: "codex", Floor: "0.174.0",
			VersionArgs: []string{"--version"},
			AuthArgs:    []string{"login", "status"},
			UpdateArgs:  []string{"update"},
			parseAuth:   parseCodexAuth,
			parseMethod: parseCodexMethod,
		},
		{
			ID: "opencode", Name: "OpenCode", Executable: "opencode", Floor: "1.19.6",
			VersionArgs: []string{"--version"},
			AuthArgs:    []string{"auth", "list"},
			parseAuth:   parseOpenCodeAuth,
		},
	}
}

func parseClaudeAuth(out string, _ bool) AuthState {
	var v struct {
		LoggedIn *bool `json:"loggedIn"`
	}
	if json.Unmarshal([]byte(out), &v) != nil || v.LoggedIn == nil {
		return AuthUnknown
	}
	if *v.LoggedIn {
		return AuthSignedIn
	}
	return AuthSignedOut
}

// parseClaudeExpiry returns the reported login expiry as an RFC 3339 time, or
// "" when absent or malformed. Nothing else from the status is retained.
func parseClaudeExpiry(out string) string {
	var v struct {
		LoginExpiresAt string `json:"loginExpiresAt"`
	}
	if json.Unmarshal([]byte(out), &v) != nil {
		return ""
	}
	if _, err := time.Parse(time.RFC3339, v.LoginExpiresAt); err != nil {
		return ""
	}
	return v.LoginExpiresAt
}

func parseCodexAuth(out string, exitOK bool) AuthState {
	switch {
	case exitOK && (strings.HasPrefix(out, "Logged in") || strings.HasPrefix(out, "API key configured")):
		return AuthSignedIn
	case strings.Contains(out, "Not logged in"):
		return AuthSignedOut
	}
	return AuthUnknown
}

// parseCodexMethod keeps only the whitelisted sign-in method; the rest of the
// status text (which may name an account or a key fragment) is discarded.
func parseCodexMethod(out string) string {
	switch {
	case strings.HasPrefix(out, "Logged in using ChatGPT"):
		return "chatgpt"
	case strings.HasPrefix(out, "Logged in using an API key"), strings.HasPrefix(out, "API key configured"):
		return "apikey"
	}
	return ""
}

var (
	ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	// The summary is a line holding only drawing characters and the count;
	// headings that merely contain a path never match.
	credentialCount = regexp.MustCompile(`(?m)^[^\p{L}\p{N}]*(\d+) credentials?\s*$`)
	// Provider credentials supplied by environment variables are listed in a
	// second section with its own summary line.
	environmentCount = regexp.MustCompile(`(?m)^[^\p{L}\p{N}]*(\d+) environment variables?\s*$`)
)

func parseOpenCodeAuth(out string, exitOK bool) AuthState {
	if !exitOK {
		return AuthUnknown
	}
	all := credentialCount.FindAllStringSubmatch(ansiEscape.ReplaceAllString(out, ""), -1)
	if len(all) == 0 {
		return AuthUnknown
	}
	// An environment credential counts as signed in; the free built-in
	// provider is never listed in either section.
	for _, m := range environmentCount.FindAllStringSubmatch(ansiEscape.ReplaceAllString(out, ""), -1) {
		if m[1] != "0" {
			return AuthSignedIn
		}
	}
	if m := all[len(all)-1]; m[1] == "0" {
		return AuthSignedOut
	}
	return AuthSignedIn
}
