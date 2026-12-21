package onboarding

import (
	"net"
	"net/url"
	"strconv"
	"strings"
)

// # Headless flows
//
// The CLI of a headless flow runs on another machine than the user's browser, as
// behind a relay. A method is then of use only if the user can carry its result
// over: by a code to paste or to type at the provider, or by a key. One that has
// the provider send the browser back to an address on the CLI's own loopback is
// refused, with the command and port for doing it in a terminal: in the user's
// browser that address is of their own computer, where anything may listen.

// HeadlessAction reports whether the action is a sign-in that can be done
// headlessly.
func HeadlessAction(runtime, id string) bool {
	a, ok := SignInAction(runtime, id)
	return ok && a.Callback == 0
}

// SignInAction returns an action that signs in.
func SignInAction(runtime, id string) (Action, bool) {
	for _, a := range Actions() {
		if a.ID == id && a.Runtime == runtime && !a.SkipSignIn {
			return a, true
		}
	}
	return Action{}, false
}

func (c *Controller) choices(runtime string) []Choice {
	all := Choices(runtime)
	if !c.opts.Headless {
		return all
	}
	var out []Choice
	for _, ch := range all {
		if HeadlessAction(runtime, ch.Action) {
			out = append(out, ch)
		}
	}
	return out
}

// inTerminal adds to a failure how to sign in without Lunar, unless the user
// ended it, or the runtime has to be installed first.
func (f *flow) inTerminal(ev Event) Event {
	switch ev.Reason {
	case ReasonCancelled, ReasonShutdown, ReasonNotReady:
	default:
		if ev.Command == "" {
			ev.Command = f.action.Terminal
		}
	}
	return ev
}

// Callback tells whether a provider's page would send the browser to its own
// machine, or is on it already, and to which port.
func Callback(raw string) (port int, ok bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return 0, false
	}
	if (u.Scheme == "http" || u.Scheme == "https") && loopback(u) {
		return portOf(u), true
	}
	for name, values := range u.Query() {
		switch strings.ToLower(name) {
		case "redirect_uri", "redirect_url", "redirecturi", "redirecturl", "callback", "callback_url", "return_to":
		default:
			continue
		}
		for _, v := range values {
			if to, err := url.Parse(v); err == nil && loopback(to) {
				return portOf(to), true
			}
		}
	}
	return 0, false
}

func loopback(u *url.URL) bool {
	h := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

func portOf(u *url.URL) int {
	if n, err := strconv.ParseUint(u.Port(), 10, 16); err == nil {
		return int(n)
	}
	if u.Scheme == "https" {
		return 443
	}
	return 80
}

// AcceptLink reports whether a page that a headless flow of the action asks for
// may be opened in the user's browser. The side that has the browser asks this
// too, as it need not trust the machine that sent the link.
func AcceptLink(action, raw string) bool {
	if !safeLink(raw) {
		return false
	}
	if _, ok := Callback(raw); ok {
		return false
	}
	p, known := prompts[action]
	return !known || p.link(raw) != ""
}

// AcceptCode does the same for a code to be typed at the provider's page.
func AcceptCode(action, code string) bool {
	return action == "codex.device" && deviceCode.MatchString(code)
}

// Released is closed once the flow holds no process any more. It is nil for an
// unknown flow.
func (c *Controller) Released(id string) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if f := c.flows[id]; f != nil {
		return f.reaped
	}
	return nil
}
