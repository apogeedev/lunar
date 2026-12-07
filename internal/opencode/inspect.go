package opencode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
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
	// authenticated supported provider. The free built-in provider never
	// counts on its own, and a provider with a known rejection does not count.
	SignedIn bool `json:"signedIn"`
	// Providers are the IDs behind SignedIn, with display names. A stored key
	// or environment variable is evidence of configuration only: OpenCode
	// offers no way to prove a key's validity or entitlement without a model
	// request, so this is never reported as verified.
	Providers []ProviderRef `json:"providers"`
	// Rejected lists providers whose last sign-in attempt or check failed, so
	// the UI can offer "Log in again". Their stored credentials are untouched.
	Rejected []Rejection `json:"rejected"`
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

// Rejection is a known failure for one provider; Reason is a stable code.
type Rejection struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// Rejection reasons.
const (
	ReasonRejected     = "rejected"      // the provider or OpenCode refused the sign-in
	ReasonNotConnected = "not_connected" // sign-in ended but the provider is not connected afterwards
)

// Rejections remembers, in memory only, which providers last failed to sign
// in. It holds provider IDs and stable reason codes, never credentials.
type Rejections struct {
	mu sync.Mutex
	m  map[string]string
}

// Set records a rejection; Clear removes it. Both are safe on a nil receiver.
func (r *Rejections) Set(provider, reason string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m == nil {
		r.m = map[string]string{}
	}
	r.m[provider] = reason
}

func (r *Rejections) Clear(provider string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.m, provider)
}

func (r *Rejections) snapshot() map[string]string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]string, len(r.m))
	for k, v := range r.m {
		out[k] = v
	}
	return out
}

// Classify combines the credential list with the server's provider metadata.
// A connected provider counts when the credential list names it, or the
// server reports it from an environment variable or a stored API key. The
// free provider is reported as Free, and counts as signed in only when an
// explicit credential for it is configured. A provider in rejected is
// reported there instead of as signed in.
func Classify(creds []Credential, p Providers, rejected map[string]string) Status {
	st := Status{Providers: []ProviderRef{}, Rejected: []Rejection{}}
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
	names := map[string]string{}
	for _, pr := range p.All {
		names[pr.ID] = pr.Name
		if !conn[pr.ID] {
			continue
		}
		c, listed := byName[norm(pr.Name)]
		if pr.ID == FreeProvider {
			st.Free = true
			// The built-in fallback is connected on a fresh profile; only an
			// explicit credential makes it a login.
			if !listed && pr.Source != "api" {
				continue
			}
		}
		ref := ProviderRef{ID: pr.ID, Name: pr.Name, Source: "stored"}
		switch {
		case listed && c.Environment, !listed && pr.Source == "env" && pr.ID != FreeProvider:
			ref.Source = "environment"
		case listed, pr.Source == "api":
		default:
			continue // connected without evidence of a credential
		}
		if _, bad := rejected[pr.ID]; bad {
			continue
		}
		st.Providers = append(st.Providers, ref)
	}
	var bad []string
	for id := range rejected {
		bad = append(bad, id)
	}
	sort.Strings(bad)
	for _, id := range bad {
		n := names[id]
		if n == "" {
			n = id
		}
		st.Rejected = append(st.Rejected, Rejection{ID: id, Name: n, Reason: rejected[id]})
	}
	sort.SliceStable(st.Providers, func(i, j int) bool { return st.Providers[i].Name < st.Providers[j].Name })
	ordered := make([]string, 0, len(st.Providers))
	for _, r := range st.Providers {
		ordered = append(ordered, r.ID)
	}
	st.SignedIn = len(st.Providers) > 0
	st.Models = BuildModels(p.All, ordered)
	return st
}

// Has reports whether the provider counts as signed in.
func (s Status) Has(provider string) bool {
	for _, r := range s.Providers {
		if r.ID == provider {
			return true
		}
	}
	return false
}

// authListTimeout bounds `opencode auth list`; tests shorten it.
var authListTimeout = 15 * time.Second

// AuthList runs `opencode auth list` in a fresh process. An expired deadline
// is reported as context.DeadlineExceeded, not as the killed child's status.
func AuthList(ctx context.Context, e Env) ([]Credential, error) {
	ctx, cancel := context.WithTimeout(ctx, authListTimeout)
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
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("opencode: auth list: %w", context.DeadlineExceeded)
		}
		return nil, err
	}
	return ParseAuthList(buf.String()), nil
}

// Inspect runs a fresh credential check: the CLI's credential list plus the
// metadata of a private loopback server, both reaped before it returns. A
// failed check reports an error and changes nothing.
func Inspect(ctx context.Context, e Env, rej *Rejections) (Status, error) {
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
	return Classify(creds, p, rej.snapshot()), nil
}
