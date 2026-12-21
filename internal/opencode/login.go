package opencode

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/onboarding"
	"github.com/apogeedev/lunar/internal/runtimes"
)

func step(reason, detail string) error { return &onboarding.StepError{Reason: reason, Detail: detail} }

// manual is a step that the user can take in a terminal instead.
func manual(detail, provider string) error {
	return &onboarding.StepError{Reason: onboarding.ReasonStep, Detail: detail, Command: loginCommand(provider)}
}

var plainID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/@-]*$`)

// loginCommand leaves the choice of a provider to the CLI if its ID is not one
// to paste into a shell.
func loginCommand(provider string) string {
	if !plainID.MatchString(provider) {
		return "opencode auth login"
	}
	return "opencode auth login --provider " + provider
}

// unpublished explains why a link was not shown.
func unpublished(ctx context.Context, err error, provider string) error {
	if se := (*onboarding.StepError)(nil); errors.As(err, &se) {
		out := *se
		out.Command = loginCommand(provider)
		return &out
	}
	return failed(ctx, "login_failed", "The provider returned a sign-in link Lunar will not open.")
}

const maxAnswer = 512

// Login returns the driver for "opencode.login". It runs a private
// authenticated loopback server for the flow, renders the provider chooser
// and the methods and prompts the server declares, and stores the credential
// through the server (or, for plugin-specific API methods, through the
// CLI's own prompts on a private terminal). The server is reaped before the
// driver returns, on success, failure, cancellation and expiry alike. Existing
// credentials are never removed here. After the credential is stored, a fresh
// process must report the chosen provider as signed in; otherwise the failure
// is remembered against that provider in rej so the UI can offer "Log in
// again".
func Login(base []string, rej *Rejections) onboarding.Driver {
	return func(ctx context.Context, h onboarding.Handle) error {
		srv, err := StartServer(ctx, Env{Path: h.Path(), Env: base})
		if err != nil {
			return step("opencode_unavailable", "OpenCode's local helper could not start. Check the installation and try again.")
		}
		prov, err := srv.Providers(ctx)
		var methods map[string][]Method
		if err == nil {
			methods, err = srv.AuthMethods(ctx)
		}
		if err != nil {
			srv.Close()
			return step("opencode_unavailable", "OpenCode could not list its providers or sign-in methods. Try again.")
		}
		pid, err := chooseProvider(ctx, h, prov, methods)
		if err != nil {
			srv.Close()
			return err
		}
		name := pid
		for _, p := range prov.All {
			if p.ID == pid && p.Name != "" {
				name = p.Name
			}
		}
		ms := methodsFor(pid, methods)
		mi := 0
		if len(ms) > 1 {
			mc := make([]onboarding.Choice, len(ms))
			for i, m := range ms {
				mc[i] = onboarding.Choice{Action: strconv.Itoa(i), Label: m.Label}
			}
			v, err := h.Ask(ctx, onboarding.Event{Kind: onboarding.EventChoice, Label: "How do you want to sign in to " + name + "?", Choices: mc})
			if err == nil {
				if mi, err = strconv.Atoi(v); err != nil || mi < 0 || mi >= len(ms) {
					err = step("failed", "")
				}
			}
			if err != nil {
				srv.Close()
				return err
			}
		}
		m := ms[mi]
		if m.Type == "api" && !m.standard {
			// The CLI resolves --method by its label, first case-insensitive
			// match; refuse a label that would start a different method.
			for j, o := range ms {
				if j != mi && norm(o.Label) == norm(m.Label) {
					srv.Close()
					return manual("OpenCode lists more than one sign-in method named \""+m.Label+"\" for "+name+", so Lunar cannot pick the right one.", pid)
				}
			}
		}
		answers, err := askPrompts(ctx, h, m.Prompts)
		if err != nil {
			srv.Close()
			return err
		}
		switch {
		case m.Type == "api" && m.standard:
			err = apiKey(ctx, h, srv, pid, name)
			srv.Close()
		case m.Type == "api":
			// A plugin-specific method: its extra prompts and exchange belong to
			// the CLI. Only the server is not needed any more.
			srv.Close()
			err = terminalLogin(ctx, h, base, pid, m, answers, name)
		case m.Type == "oauth":
			err = oauth(ctx, h, srv, pid, mi, answers)
			srv.Close()
		default:
			srv.Close()
			return manual("This sign-in method is not supported by Lunar yet.", pid)
		}
		if err != nil {
			var se *onboarding.StepError
			if errors.As(err, &se) && se.Reason == "login_failed" {
				rej.Set(pid, ReasonRejected)
			}
			return err
		}
		// Recheck with a fresh process: the chosen provider itself must be
		// signed in, not just any provider.
		st, err := Inspect(ctx, Env{Path: h.Path(), Env: base}, nil)
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			return step("check_failed", "Sign-in finished but OpenCode could not confirm it. Check again in a moment.")
		}
		if !st.Has(pid) {
			rej.Set(pid, ReasonNotConnected)
			return step(onboarding.ReasonNotSigned, "OpenCode did not report "+name+" as signed in. Log in again.")
		}
		rej.Clear(pid)
		return nil
	}
}

// chooseProvider asks which provider to sign in to. Providers that advertise
// methods are offered with them; catalog providers that take an API key
// (and the free fallback, whose own key is optional) get the standard
// API-key path.
func chooseProvider(ctx context.Context, h onboarding.Handle, prov Providers, methods map[string][]Method) (string, error) {
	names := map[string]string{}
	var ids []string
	seen := map[string]bool{}
	add := func(id string) {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, p := range prov.All {
		names[p.ID] = p.Name
		if len(methods[p.ID]) > 0 || len(p.Env) > 0 {
			add(p.ID)
		}
	}
	for id, ms := range methods {
		if len(ms) > 0 {
			add(id)
		}
	}
	if len(ids) == 0 {
		return "", step("no_providers", "OpenCode offers no providers to sign in to.")
	}
	display := func(id string) string {
		if n := names[id]; n != "" {
			return n
		}
		return id
	}
	sort.Slice(ids, func(i, j int) bool {
		if a, b := norm(display(ids[i])), norm(display(ids[j])); a != b {
			return a < b
		}
		return ids[i] < ids[j]
	})
	choices := make([]onboarding.Choice, len(ids))
	for i, id := range ids {
		choices[i] = onboarding.Choice{Action: id, Label: display(id)}
	}
	return h.Ask(ctx, onboarding.Event{Kind: onboarding.EventChoice, Label: "Choose a provider", Choices: choices})
}

// methodsFor returns the provider's advertised methods, or the standard
// API-key method when it advertises none.
func methodsFor(id string, advertised map[string][]Method) []Method {
	if ms := advertised[id]; len(ms) > 0 {
		out := make([]Method, len(ms))
		copy(out, ms)
		for i := range out {
			out[i].standard = out[i].standard || standardAPIMethod(id, out[i])
		}
		return out
	}
	return []Method{{Type: "api", Label: "API key", standard: true}}
}

// standardAPIMethod recognizes the one advertised API-key method known to be
// a plain key entry: OpenAI's "Manually enter API Key" (on 1.19.6 the CLI goes
// straight to the key prompt, with no extra fields or exchange). Every other
// advertised API method, including exchange methods that declare no fields,
// is plugin-specific and stays on the private terminal path.
func standardAPIMethod(provider string, m Method) bool {
	return provider == "openai" && m.Type == "api" && len(m.Prompts) == 0 && norm(m.Label) == "manually enter api key"
}

// apiKey stores a standard API key through the loopback server.
func apiKey(ctx context.Context, h onboarding.Handle, srv *Server, pid, name string) error {
	key, err := h.Ask(ctx, onboarding.Event{Kind: onboarding.EventInput, Label: name + " API key", Masked: true})
	if err != nil {
		return err
	}
	if err := srv.SetAPIKey(ctx, pid, key); err != nil {
		return failed(ctx, "login_failed", "OpenCode did not accept the key. Check it and try again.")
	}
	return nil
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
				return nil, manual("This sign-in method declares an empty choice.", "")
			}
		case "text":
			ev = onboarding.Event{Kind: onboarding.EventInput, Label: p.Message, Detail: p.Placeholder}
		default:
			return nil, manual("This sign-in method has a step Lunar does not know.", "")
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
		return unpublished(ctx, err, pid)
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
// --method` value, or "" when it cannot tell. Package-manager ownership comes
// from the same resolution the update guidance uses, so the command and its
// instructions agree; OpenCode's own installer is the one native case.
func InstallMethod(path string) string {
	if ch := runtimes.ResolveChannel(path); ch != "" {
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
