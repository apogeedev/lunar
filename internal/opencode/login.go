package opencode

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/onboarding"
	"github.com/apogeedev/lunar/internal/runtimes"
)

type loginIntegration struct {
	ID      string        `json:"id"`
	Name    string        `json:"name"`
	Methods []loginMethod `json:"methods"`
}

type loginMethod struct {
	ID    string      `json:"id"`
	Type  string      `json:"type"`
	Label string      `json:"label"`
	Form  []formField `json:"form"`
}

func (m loginMethod) methodID() string {
	if m.Type == "key" {
		return "key"
	}
	return m.ID
}

func (i loginIntegration) name() string { return cmp.Or(i.Name, i.ID) }
func (i loginIntegration) path() string { return "/integration/" + url.PathEscape(i.ID) }

// Login returns a managed onboarding driver for OpenCode 2. Each sign-in
// uses a private server, which is reaped before checking the stored result in
// a fresh process. Keys and authorization codes are sent only in JSON bodies.
func Login(base []string, rej *Rejections) onboarding.Driver {
	return func(ctx context.Context, h onboarding.Handle) error {
		env := Env{Path: h.Path(), Env: base}
		selected, err := login(ctx, h, env)
		if err != nil {
			var step *onboarding.StepError
			if errors.As(err, &step) && step.Reason == "login_failed" {
				rej.setIntegration(selected.ID, selected.name(), ReasonRejected)
			}
			return err
		}
		fresh, err := inspectCatalog(ctx, env)
		if err != nil {
			return loginStep(ctx, "check_failed", "Sign-in finished but OpenCode could not confirm it. Check again in a moment.")
		}
		connected := slices.ContainsFunc(fresh.integrations, func(i integration) bool {
			return i.ID == selected.ID && len(i.Connections) > 0
		})
		status := classify(fresh.providers, fresh.models, fresh.integrations, nil)
		if connected && slices.ContainsFunc(fresh.providers, func(p provider) bool {
			return p.integrationID() == selected.ID && status.Has(p.ID)
		}) {
			rej.clearIntegration(selected.ID, fresh.providers)
			return nil
		}
		rej.setIntegration(selected.ID, selected.name(), ReasonNotConnected)
		return loginStep(ctx, onboarding.ReasonNotSigned, "OpenCode did not report "+selected.name()+" as signed in. Log in again.")
	}
}

func login(ctx context.Context, h onboarding.Handle, env Env) (loginIntegration, error) {
	// Allow a bounded OAuth DELETE after the flow context has been cancelled.
	// Close still owns the process on every path, including startup failure.
	serverCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	stopStartup := context.AfterFunc(ctx, stop)
	srv, err := StartServer(serverCtx, env)
	stopStartup()
	if err != nil {
		return loginIntegration{}, loginStep(ctx, "opencode_unavailable", "OpenCode's local helper could not start. Check the installation and try again.")
	}
	defer srv.Close()
	if err := srv.waitForPlugins(ctx); err != nil {
		return loginIntegration{}, loginStep(ctx, "opencode_unavailable", "OpenCode could not load its sign-in methods. Try again.")
	}
	integrations, err := list[loginIntegration](ctx, srv, "/integration")
	if err != nil {
		return loginIntegration{}, loginStep(ctx, "opencode_unavailable", "OpenCode could not list its providers or sign-in methods. Try again.")
	}
	i, m, err := chooseLogin(ctx, h, integrations)
	if err != nil {
		return i, err
	}
	if m.Type == "command" || m.Type == "external" {
		return i, terminalStep(i, m, "This sign-in method needs to run in a terminal.")
	}
	answer, err := askForm(ctx, h, i, m)
	if err != nil {
		return i, err
	}
	if m.Type == "oauth" {
		return i, loginOAuth(ctx, h, srv, i, m, answer)
	}
	key, err := h.Ask(ctx, onboarding.Event{Kind: onboarding.EventInput, Label: i.name() + " API key", Masked: true})
	if err != nil {
		return i, err
	}
	payload := struct {
		Key    string         `json:"key"`
		Answer map[string]any `json:"answer,omitempty"`
	}{key, answer}
	if err := srv.call(ctx, http.MethodPost, i.path()+"/connect/key", payload, nil); err != nil {
		return i, loginStep(ctx, "login_failed", "OpenCode did not accept the key. Check it and try again.")
	}
	return i, nil
}

func chooseLogin(ctx context.Context, h onboarding.Handle, integrations []loginIntegration) (loginIntegration, loginMethod, error) {
	slices.SortFunc(integrations, func(a, b loginIntegration) int {
		return cmp.Or(strings.Compare(strings.ToLower(a.name()), strings.ToLower(b.name())), strings.Compare(a.ID, b.ID))
	})
	var choices []onboarding.Choice
	for j := range integrations {
		i := &integrations[j]
		i.Methods = slices.DeleteFunc(i.Methods, func(m loginMethod) bool {
			switch m.Type {
			case "key", "oauth", "command", "external":
				return false
			default:
				return true
			}
		})
		if i.ID != "" && len(i.Methods) > 0 {
			choices = append(choices, onboarding.Choice{Action: i.ID, Label: i.name()})
		}
	}
	if len(choices) == 0 {
		return loginIntegration{}, loginMethod{}, loginStep(ctx, "no_providers", "OpenCode offers no providers to sign in to.")
	}
	id, err := h.Ask(ctx, onboarding.Event{Kind: onboarding.EventChoice, Label: "Choose a provider", Choices: choices})
	if err != nil {
		return loginIntegration{}, loginMethod{}, err
	}
	index := slices.IndexFunc(integrations, func(i loginIntegration) bool { return i.ID == id && len(i.Methods) > 0 })
	if index < 0 {
		return loginIntegration{}, loginMethod{}, loginStep(ctx, onboarding.ReasonFailed, "")
	}
	i := integrations[index]
	if len(i.Methods) == 1 {
		return i, i.Methods[0], nil
	}
	choices = nil
	for j, m := range i.Methods {
		label := cmp.Or(m.Label, m.ID, "API key")
		choices = append(choices, onboarding.Choice{Action: strconv.Itoa(j), Label: label})
	}
	value, err := h.Ask(ctx, onboarding.Event{Kind: onboarding.EventChoice, Label: "How do you want to sign in to " + i.name() + "?", Choices: choices})
	if err != nil {
		return i, loginMethod{}, err
	}
	index, err = strconv.Atoi(value)
	if err != nil || index < 0 || index >= len(i.Methods) {
		return i, loginMethod{}, loginStep(ctx, onboarding.ReasonFailed, "")
	}
	return i, i.Methods[index], nil
}

func loginStep(ctx context.Context, reason, detail string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return &onboarding.StepError{Reason: reason, Detail: detail}
}

func terminalStep(i loginIntegration, m loginMethod, detail string) *onboarding.StepError {
	command := "opencode auth login"
	method := m.methodID()
	// The CLI also matches labels case-insensitively. Leave ambiguous IDs
	// to its interactive method picker.
	matches := 0
	for _, candidate := range i.Methods {
		if candidate.ID == method || strings.EqualFold(candidate.Label, method) ||
			(candidate.Type == "key" && strings.EqualFold(method, "key")) {
			matches++
		}
	}
	if method != "" && matches == 1 {
		if strings.HasPrefix(method, "-") {
			command += " " + shellArg("--method="+method)
		} else {
			command += " --method " + shellArg(method)
		}
	}
	command += " -- " + shellArg(i.ID)
	return &onboarding.StepError{Reason: onboarding.ReasonStep, Detail: detail, Command: command}
}

var plainArg = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/@-]*$`)

func shellArg(value string) string {
	if plainArg.MatchString(value) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

// Upgrade runs the OpenCode 2 updater for installations it owns.
func Upgrade(base []string) onboarding.Driver {
	return func(ctx context.Context, h onboarding.Handle) error {
		_, version := runtimes.ProbeOpenCodeVersion(ctx, h.Path(), base)
		if runtimes.OpenCodeLegacy(version) {
			return loginStep(ctx, "major_upgrade_required", runtimes.OpenCodeMigrationGuidance)
		}
		if version == "" || strings.HasPrefix(version, "0.") {
			return loginStep(ctx, "unsupported_install", "Check the installed OpenCode version, then try again.")
		}
		method := InstallMethod(h.Path())
		if method == "" {
			return loginStep(ctx, "unsupported_install", "Lunar cannot tell how OpenCode was installed. Update it with the tool you used to install it.")
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, h.Path(), "upgrade", "--method", method)
		cmd.Env = base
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
			return loginStep(ctx, "upgrade_failed", "The update did not finish. Try again with "+method+".")
		}
		return nil
	}
}

// InstallMethod maps an executable's location to an `opencode upgrade
// --method` value, or "" when it cannot tell. Package-manager ownership comes
// from the same resolution the update guidance uses, so the command and its
// instructions agree; OpenCode's own installer is the one native case.
func InstallMethod(path string) string {
	switch ch := runtimes.ResolveChannel(path); ch {
	case runtimes.ChannelBrew:
		// The upstream updater uses a bare formula name for Homebrew core.
		// Give a qualified command so an installed tap cannot change its meaning.
		return ""
	case runtimes.ChannelNPM, runtimes.ChannelPNPM, runtimes.ChannelBun:
		return string(ch)
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil && isNativeInstall(resolved) {
		return "curl"
	}
	if isNativeInstall(path) {
		return "curl"
	}
	return ""
}

func isNativeInstall(path string) bool {
	return strings.Contains(filepath.ToSlash(path), "/.opencode/bin/")
}
