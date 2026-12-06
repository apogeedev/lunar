package opencode

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
)

var (
	ansi       = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	sectionHdr = regexp.MustCompile(`^[^\p{L}\p{N}]*\s*(Credentials|Environment)\b`)
)

// Credential is one entry of `opencode auth list`: a provider display name
// and where its credential comes from. Values are never printed by the CLI
// and never parsed.
type Credential struct {
	Name        string // display name, e.g. "OpenAI"
	Environment bool   // provided by an environment variable
}

// ParseAuthList reads the provider entries of `opencode auth list`, in both
// the stored-credential and environment sections.
func ParseAuthList(out string) []Credential {
	var creds []Credential
	section := ""
	for _, raw := range strings.Split(ansi.ReplaceAllString(out, ""), "\n") {
		line := strings.TrimRight(raw, " \r")
		if m := sectionHdr.FindStringSubmatch(line); m != nil {
			section = m[1]
			continue
		}
		if !strings.HasPrefix(strings.TrimSpace(line), "●") || section == "" {
			continue
		}
		body := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "●"))
		i := strings.LastIndex(body, " ")
		if i <= 0 {
			continue
		}
		creds = append(creds, Credential{Name: strings.TrimSpace(body[:i]), Environment: section == "Environment"})
	}
	return creds
}

// Status is the provider-aware sign-in result.
type Status struct {
	// SignedIn is true only with evidence of a configured credential or an
	// authenticated supported provider. The free built-in provider never counts.
	SignedIn bool `json:"signedIn"`
	// Providers are the IDs behind SignedIn, with display names.
	Providers []ProviderRef `json:"providers"`
	// Free reports the built-in free access separately from sign-in.
	Free   bool   `json:"free"`
	Models Models `json:"models"`
}

// ProviderRef names a signed-in provider; Source is "environment" or "stored".
type ProviderRef struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Source string `json:"source"`
}

// Classify combines the credential list with the server's provider metadata.
// A connected provider counts when the credential list names it, or the
// server reports it from an environment variable or a stored API key. The
// free provider is reported only as Free.
func Classify(creds []Credential, p Providers) Status {
	st := Status{Providers: []ProviderRef{}}
	byName := map[string]Credential{}
	for _, c := range creds {
		if prev, ok := byName[norm(c.Name)]; !ok || prev.Environment {
			byName[norm(c.Name)] = c
		}
	}
	conn := map[string]bool{}
	for _, id := range p.Connected {
		conn[id] = true
	}
	var ids []string
	for _, pr := range p.All {
		if !conn[pr.ID] {
			continue
		}
		if pr.ID == FreeProvider {
			st.Free = true
			continue
		}
		c, listed := byName[norm(pr.Name)]
		ref := ProviderRef{ID: pr.ID, Name: pr.Name, Source: "stored"}
		switch {
		case listed && c.Environment, !listed && pr.Source == "env":
			ref.Source = "environment"
		case listed, pr.Source == "api":
		default:
			continue // connected without evidence of a credential
		}
		st.Providers = append(st.Providers, ref)
		ids = append(ids, pr.ID)
	}
	sort.SliceStable(st.Providers, func(i, j int) bool { return st.Providers[i].Name < st.Providers[j].Name })
	sort.Strings(ids)
	ordered := make([]string, 0, len(ids))
	for _, r := range st.Providers {
		ordered = append(ordered, r.ID)
	}
	st.SignedIn = len(st.Providers) > 0
	st.Models = BuildModels(p.All, ordered)
	return st
}

// AuthList runs `opencode auth list` in a fresh process.
func AuthList(ctx context.Context, e Env) ([]Credential, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, e.Path, "auth", "list")
	cmd.Env = e.base()
	cmd.Dir = os.TempDir()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 500 * time.Millisecond
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	if cmd.Process != nil {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err != nil {
		return nil, err
	}
	return ParseAuthList(buf.String()), nil
}

// Inspect runs a fresh credential check: the CLI's credential list plus the
// metadata of a private loopback server, both reaped before it returns. A
// failed check reports an error and changes nothing.
func Inspect(ctx context.Context, e Env) (Status, error) {
	creds, err := AuthList(ctx, e)
	if err != nil {
		return Status{}, err
	}
	srv, err := StartServer(ctx, e)
	if err != nil {
		return Status{}, err
	}
	defer srv.Close()
	p, err := srv.Providers(ctx)
	if err != nil {
		return Status{}, err
	}
	return Classify(creds, p), nil
}
