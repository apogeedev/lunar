package opencode

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"lunar/internal/onboarding"
)

func step(reason, detail string) error { return &onboarding.StepError{Reason: reason, Detail: detail} }

const maxAnswer = 512

// Login returns the driver for "opencode.login". It runs a private
// authenticated loopback server for the flow, renders the provider chooser
// and the methods and prompts the server declares, and stores the credential
// through the server. The server is reaped before the driver returns, on
// success, failure, cancellation and expiry alike. Existing credentials are
// never removed here.
func Login(base []string) onboarding.Driver {
	return func(ctx context.Context, h onboarding.Handle) error {
		srv, err := StartServer(ctx, Env{Path: h.Path(), Env: base})
		if err != nil {
			return step("opencode_unavailable", "OpenCode's local helper could not start. Check the installation and try again.")
		}
		defer srv.Close()
		prov, err := srv.Providers(ctx)
		if err != nil {
			return step("opencode_unavailable", "OpenCode could not list its providers. Try again.")
		}
		methods, err := srv.AuthMethods(ctx)
		if err != nil {
			return step("opencode_unavailable", "OpenCode could not list its sign-in methods. Try again.")
		}
		names := map[string]string{}
		for _, p := range prov.All {
			names[p.ID] = p.Name
		}
		var ids []string
		for id, ms := range methods {
			if len(ms) > 0 && id != FreeProvider {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			return step("no_providers", "OpenCode offers no providers to sign in to.")
		}
		display := func(id string) string {
			if n := names[id]; n != "" {
				return n
			}
			return id
		}
		sort.Slice(ids, func(i, j int) bool { return norm(display(ids[i])) < norm(display(ids[j])) })
		choices := make([]onboarding.Choice, len(ids))
		for i, id := range ids {
			choices[i] = onboarding.Choice{Action: id, Label: display(id)}
		}
		pid, err := h.Ask(ctx, onboarding.Event{Kind: onboarding.EventChoice, Label: "Choose a provider", Choices: choices})
		if err != nil {
			return err
		}
		ms := methods[pid]
		mi := 0
		if len(ms) > 1 {
			mc := make([]onboarding.Choice, len(ms))
			for i, m := range ms {
				mc[i] = onboarding.Choice{Action: strconv.Itoa(i), Label: m.Label}
			}
			v, err := h.Ask(ctx, onboarding.Event{Kind: onboarding.EventChoice, Label: "How do you want to sign in to " + display(pid) + "?", Choices: mc})
			if err != nil {
				return err
			}
			if mi, err = strconv.Atoi(v); err != nil || mi < 0 || mi >= len(ms) {
				return step("failed", "")
			}
		}
		m := ms[mi]

		answers, err := askPrompts(ctx, h, m.Prompts)
		if err != nil {
			return err
		}
		switch m.Type {
		case "api":
			if len(m.Prompts) > 0 {
				// A plugin API method with extra prompts or an exchange needs the
				// CLI's own terminal flow, which Lunar does not drive yet.
				return step("unsupported_step", "This sign-in method needs extra steps Lunar cannot run yet. In a terminal, run: opencode auth login --provider "+pid)
			}
			key, err := h.Ask(ctx, onboarding.Event{Kind: onboarding.EventInput, Label: display(pid) + " API key", Masked: true})
			if err != nil {
				return err
			}
			if err := srv.SetAPIKey(ctx, pid, key); err != nil {
				return failed(ctx, "login_failed", "OpenCode did not accept the key. Check it and try again.")
			}
			return nil
		case "oauth":
			return oauth(ctx, h, srv, pid, mi, answers)
		}
		return step("unsupported_step", "This sign-in method is not supported by Lunar yet. In a terminal, run: opencode auth login --provider "+pid)
	}
}

// failed reports a step failure, or the context's error when the flow ended.
func failed(ctx context.Context, reason, detail string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return step(reason, detail)
}

// askPrompts renders the declared select/text fields in order, honouring each
// field's condition on earlier answers.
func askPrompts(ctx context.Context, h onboarding.Handle, prompts []Prompt) (map[string]string, error) {
	answers := map[string]string{}
	for _, p := range prompts {
		if !p.Active(answers) {
			continue
		}
		var ev onboarding.Event
		switch p.Type {
		case "select":
			ev = onboarding.Event{Kind: onboarding.EventChoice, Label: p.Message}
			for _, o := range p.Options {
				ev.Choices = append(ev.Choices, onboarding.Choice{Action: o.Value, Label: o.Label})
			}
			if len(ev.Choices) == 0 {
				return nil, step("unsupported_step", "This sign-in method declares an empty choice. In a terminal, run: opencode auth login")
			}
		case "text":
			ev = onboarding.Event{Kind: onboarding.EventInput, Label: p.Message, Detail: p.Placeholder}
		default:
			return nil, step("unsupported_step", "This sign-in method has a step Lunar does not know. In a terminal, run: opencode auth login")
		}
		v, err := h.Ask(ctx, ev)
		if err != nil {
			return nil, err
		}
		if len(v) > maxAnswer {
			return nil, step("failed", "")
		}
		answers[p.Key] = v
	}
	return answers, nil
}

func oauth(ctx context.Context, h onboarding.Handle, srv *Server, pid string, mi int, answers map[string]string) error {
	auth, err := srv.Authorize(ctx, pid, mi, answers)
	if err != nil {
		return failed(ctx, "login_failed", "The provider could not start sign-in. Check your answers and try again.")
	}
	if err := h.Publish(onboarding.Event{Kind: onboarding.EventBrowser, URL: auth.URL, Detail: auth.Instructions}); err != nil {
		return failed(ctx, "login_failed", "The provider returned a sign-in link Lunar will not open.")
	}
	code := ""
	if auth.Method == "code" {
		if code, err = h.Ask(ctx, onboarding.Event{Kind: onboarding.EventInput, Label: "Authorization code", Masked: true, URL: auth.URL, Detail: auth.Instructions}); err != nil {
			return err
		}
	}
	if err := srv.Callback(ctx, pid, mi, code); err != nil {
		return failed(ctx, "login_failed", "Sign-in was not completed. Try again.")
	}
	return nil
}

// Upgrade returns the driver for "opencode.upgrade": it runs `opencode
// upgrade` through the install method detected from the executable's
// location, never with --major, so it stays on the supported major.
func Upgrade(base []string) onboarding.Driver {
	return func(ctx context.Context, h onboarding.Handle) error {
		method := InstallMethod(h.Path())
		if method == "" {
			return step("unsupported_install", "Lunar cannot tell how OpenCode was installed. Update it with the tool you used to install it.")
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, h.Path(), "upgrade", "--method", method)
		cmd.Env = Env{Env: base}.base()
		cmd.Dir = os.TempDir()
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		cmd.WaitDelay = 500 * time.Millisecond
		err := cmd.Run()
		if cmd.Process != nil {
			syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return step("upgrade_failed", "The update did not finish. Try again with "+method+".")
		}
		return nil
	}
}

// InstallMethod maps an executable's location to an `opencode upgrade
// --method` value, or "" when it cannot tell.
func InstallMethod(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		if m := installMethod(resolved); m != "" {
			return m
		}
	}
	return installMethod(path)
}

func installMethod(path string) string {
	p := filepath.ToSlash(path)
	switch {
	case strings.Contains(p, "/Cellar/"), strings.Contains(p, "/homebrew/"), strings.Contains(p, "/linuxbrew/"):
		return "brew"
	case strings.Contains(p, "/.bun/"):
		return "bun"
	case strings.Contains(p, "/pnpm/"):
		return "pnpm"
	case strings.Contains(p, "/node_modules/"), strings.Contains(p, "/.npm"), strings.Contains(p, "/npm/"):
		return "npm"
	case strings.Contains(p, "/.opencode/bin/"):
		return "curl"
	}
	return ""
}
