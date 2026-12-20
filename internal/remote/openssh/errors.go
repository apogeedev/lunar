package openssh

import (
	"errors"
	"fmt"
	"strings"
)

// Kinds of failure. An *Error matches exactly one of them with errors.Is.
var (
	ErrSSHMissing          = errors.New("the ssh client is not installed")
	ErrUnknownHostKey      = errors.New("the machine's host key is not known yet")
	ErrChangedHostKey      = errors.New("the machine's host key does not match the known one")
	ErrAuthentication      = errors.New("authentication failed")
	ErrDNS                 = errors.New("the host name could not be resolved")
	ErrTimeout             = errors.New("the connection timed out")
	ErrUnreachable         = errors.New("the machine could not be reached")
	ErrUnsupportedPlatform = errors.New("the machine is not Linux on x86-64 or ARM64")
	// ErrRemote is a connection that worked to a remote side that did not
	// answer as expected, such as an account whose shell refuses commands.
	ErrRemote = errors.New("the remote side did not answer as expected")
	// ErrSSH is any other failure ssh reported.
	ErrSSH = errors.New("ssh failed")
)

// Error is a categorized connection failure. It names the destination as the
// user typed it, and carries guidance to show beside a refresh action.
type Error struct {
	Destination string
	// Kind is one of the Err values above.
	Kind error
	// Detail is the diagnostic line ssh printed for this failure, or a short
	// description of what went wrong; never other output of the session.
	Detail string
	// Guidance says what to do about it, usually in a terminal, before
	// trying again.
	Guidance string
	// MFA is set on ErrAuthentication when the server offered password or
	// keyboard-interactive authentication, which Lunar cannot answer.
	MFA bool
	// Err is the underlying error, such as ssh's exit status.
	Err error
}

func (e *Error) Error() string {
	s := fmt.Sprintf("ssh %s: %v", e.Destination, e.Kind)
	if e.Detail != "" {
		s += ": " + e.Detail
	}
	return s
}

func (e *Error) Unwrap() []error {
	if e.Err == nil {
		return []error{e.Kind}
	}
	return []error{e.Kind, e.Err}
}

const maxDetail = 300

func newError(dest string, kind error, detail string, err error) *Error {
	if len(detail) > maxDetail {
		detail = strings.ToValidUTF8(detail[:maxDetail], "") + "…"
	}
	e := &Error{Destination: dest, Kind: kind, Detail: detail, Err: err}
	if kind == ErrAuthentication {
		e.MFA = strings.Contains(detail, "keyboard-interactive") || strings.Contains(detail, "password")
	}
	e.Guidance = guidance(e)
	return e
}

func guidance(e *Error) string {
	try := "Run `ssh " + e.Destination + "` in a terminal"
	switch e.Kind {
	case ErrSSHMissing:
		return "Install the OpenSSH client, or make ssh reachable on Lunar's search path, then refresh."
	case ErrUnknownHostKey:
		return try + ", compare the host key fingerprint with one from the machine's administrator, and accept it only if they match. Then refresh."
	case ErrChangedHostKey:
		return "The machine presents a different host key than before. It may have been reinstalled, or someone may be intercepting the connection. " +
			try + " to see ssh's warning, confirm the new key with the machine's administrator, and only then replace the old entry in your known_hosts file. Then refresh."
	case ErrAuthentication:
		if e.MFA {
			return "The machine asks for a password or a one-time code, and Lunar never prompts. " + try +
				" with connection sharing (ControlMaster and ControlPersist in ~/.ssh/config) so Lunar can reuse that session, or use a key. Then refresh."
		}
		return "Lunar signs in without prompts: with ssh-agent, or a key without a passphrase. " + try +
			" to check which key the machine accepts, and add it to your agent with ssh-add. Then refresh."
	case ErrDNS:
		return "Check the host name, or the alias and its HostName in ~/.ssh/config, and your network or VPN. Then refresh."
	case ErrTimeout, ErrUnreachable:
		return "Check that the machine is on and reachable from this computer, including any VPN or ProxyJump host. " + try + " to see more, then refresh."
	case ErrUnsupportedPlatform:
		return "Lunar runs agents on Linux machines with x86-64 or ARM64 processors. Choose another machine."
	case ErrRemote:
		return try + " and check that the account has a working shell and the folder exists. Then refresh."
	}
	return try + " to see what fails, then refresh."
}

// A rule recognizes one of ssh's diagnostics. Rules are checked in order, and
// the first that matches any line wins, so the most specific come first: a
// changed key also prints "Host key verification failed", and a failed jump
// host also prints that the connection closed.
type rule struct {
	kind     error
	patterns []string
}

var rules = []rule{
	{ErrChangedHostKey, []string{
		"REMOTE HOST IDENTIFICATION HAS CHANGED",
		"POSSIBLE DNS SPOOFING DETECTED",
		"REVOKED HOST KEY DETECTED",
		"has changed and you have requested strict checking",
	}},
	{ErrUnknownHostKey, []string{
		"host key is known for",
		"Host key verification failed",
	}},
	{ErrAuthentication, []string{
		"Permission denied (",
		"Too many authentication failures",
		"No more authentication methods to try",
	}},
	{ErrDNS, []string{
		"Could not resolve hostname",
		"Name or service not known",
		"nodename nor servname provided",
		"Temporary failure in name resolution",
		"No address associated with hostname",
	}},
	{ErrTimeout, []string{
		"timed out",
		"Timeout, server",
	}},
	{ErrUnreachable, []string{
		"Connection refused",
		"No route to host",
		"Network is unreachable",
		"Host is down",
		"Connection closed by",
		"Connection reset by",
		"kex_exchange_identification",
		"Broken pipe",
		"UNKNOWN port 65535",
	}},
}

// classify finds the kind of failure in ssh's stderr and the line that says
// so. Only ssh's own diagnostics match; a login banner rarely uses their
// wording, and its text is never returned unless it does.
func classify(stderr string) (kind error, line string) {
	lines := strings.Split(stderr, "\n")
	for _, r := range rules {
		for _, l := range lines {
			l = strings.TrimSpace(strings.TrimRight(l, "\r"))
			for _, p := range r.patterns {
				if strings.Contains(l, p) {
					return r.kind, strings.Trim(l, "@ ")
				}
			}
		}
	}
	return ErrSSH, ""
}
