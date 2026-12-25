package deploy

import (
	"errors"
	"fmt"
	"strings"

	"github.com/apogeedev/lunar/internal/relayassets"
	"github.com/apogeedev/lunar/internal/remote"
)

// Kinds of failure. An *Error matches exactly one of them with errors.Is. A
// failure to connect is an *openssh.Error instead, with guidance of its own.
var (
	// ErrNotAuthorized means the user has not agreed to install a relay on this
	// machine for this profile. Nothing was contacted.
	ErrNotAuthorized = errors.New("installing a relay on this machine is not authorized")
	// ErrIdentity means the destination leads to another machine or account
	// than the one the user agreed to. Nothing was changed there.
	ErrIdentity = errors.New("this is not the machine that was authorized")
	// ErrPlan means a plan to confirm is unknown, used, declined or expired.
	ErrPlan = errors.New("the installation request is no longer valid")
	// ErrAssets means this Lunar has no usable relay to install. The error also
	// matches one of package relayassets.
	ErrAssets = errors.New("this Lunar has no usable relay for the machine")
	// ErrTransfer means the relay did not arrive as it was sent.
	ErrTransfer = errors.New("the relay was damaged on its way to the machine")
	ErrDiskFull = errors.New("the machine has no room for the relay")
	// ErrPermission means the user cannot write where the relay goes.
	ErrPermission = errors.New("the relay cannot be written on the machine")
	// ErrNoExec means the machine does not run programs from the home directory.
	ErrNoExec = errors.New("the machine does not run programs from the home directory")
	// ErrUnsafePath means a directory or file of the relay is not the user's
	// alone. The relay never takes such a path over.
	ErrUnsafePath = errors.New("a relay path on the machine is not private")
	// ErrIncompatible means the relay that is running shares no protocol version
	// with this Lunar and still has work, so it was left alone.
	ErrIncompatible = errors.New("the running relay is not compatible with this version of Lunar")
	// ErrStart means the relay is installed but could not be started or reached.
	ErrStart            = errors.New("the relay did not start")
	ErrRecoveryRequired = errors.New("the relay upgrade requires recovery")
	// ErrInstall is any other failure to install.
	ErrInstall = errors.New("the relay could not be installed")
)

var codes = map[error]string{
	ErrNotAuthorized:    "not_authorized",
	ErrIdentity:         "identity_changed",
	ErrPlan:             "plan_invalid",
	ErrAssets:           "assets",
	ErrTransfer:         "transfer",
	ErrDiskFull:         "disk_full",
	ErrPermission:       "permission",
	ErrNoExec:           "noexec",
	ErrUnsafePath:       "unsafe_path",
	ErrIncompatible:     "incompatible",
	ErrStart:            "start",
	ErrRecoveryRequired: "recovery_required",
	ErrInstall:          "install",
}

// Error is a categorized failure with guidance for the user.
type Error struct {
	// Kind is one of the Err values above.
	Kind error
	// Detail is what the machine or the bundle said, if anything.
	Detail string
	// Guidance says what to do about it.
	Guidance string
	// Retry reports whether the same request may work later without the user
	// doing anything.
	Retry bool
	Err   error
}

// Code is a stable name of the kind, for an API.
func (e *Error) Code() string { return codes[e.Kind] }

func (e *Error) Error() string {
	if e.Detail != "" {
		return e.Kind.Error() + ": " + e.Detail
	}
	return e.Kind.Error()
}

func (e *Error) Unwrap() []error {
	if e.Err == nil {
		return []error{e.Kind}
	}
	return []error{e.Kind, e.Err}
}

const maxDetail = 300

func newError(kind error, detail string, err error) *Error {
	detail = strings.ToValidUTF8(strings.Join(strings.Fields(detail), " "), "")
	if len(detail) > maxDetail {
		detail = strings.ToValidUTF8(detail[:maxDetail], "") + "…"
	}
	return &Error{Kind: kind, Detail: detail, Err: err, Guidance: guidance[kind],
		Retry: kind == ErrTransfer || kind == ErrStart || kind == ErrIncompatible}
}

const where = "~/" + installRoot

var guidance = map[error]string{
	ErrNotAuthorized: "Review what Lunar installs on this machine and agree to it.",
	ErrIdentity: "The SSH alias, or the machine behind it, has changed. If that is expected, review the machine and authorize it again. " +
		"If not, correct ~/.ssh/config, then refresh.",
	ErrPlan:       "Check the machine again, then confirm.",
	ErrAssets:     "Install Lunar again. If you built it yourself, " + relayassets.Rebuild + ".",
	ErrTransfer:   "Refresh to send it again. Nothing incomplete was installed.",
	ErrDiskFull:   "Free some space, or raise the quota, for the home directory on the machine. Then refresh.",
	ErrPermission: "Make sure that your account on the machine can write to " + where + ". Lunar needs no administrator rights. Then refresh.",
	ErrNoExec: "The home directory is probably mounted with noexec, or a security policy blocks programs in it. " +
		"Ask the machine's administrator to allow programs in " + where + ", then refresh.",
	ErrUnsafePath: "Lunar uses this path only if it is a real directory or file, belongs to you and is closed to other users. " +
		"Check what it is, then move it away or correct its owner and mode. Then refresh.",
	ErrRecoveryRequired: "Keep both installed relay builds and the existing stores. Inspect relay.log and the recorded handover on the machine before attempting recovery.",
	ErrStart:            "Refresh to try again. The relay's log is relay.log in ~/.local/state/lunar-relay on the machine.",
	ErrInstall:          "Run a command on the machine over ssh to see that the account works, then refresh.",
}

// incompatible explains a relay that is running and speaks other versions.
func incompatible(h *remote.HandshakeError) *Error {
	e := newError(ErrIncompatible, fmt.Sprintf("the relay speaks protocol versions %d to %d, and this Lunar %d to %d",
		h.Min, h.Max, remote.MinProtocol, remote.MaxProtocol), h)
	const kept = " Lunar left the relay and its conversations running, and kept their history on the machine and here."
	if h.Min > remote.MaxProtocol {
		e.Retry = false
		e.Guidance = "A newer Lunar started this relay. Update this Lunar, then refresh." + kept
	} else {
		e.Guidance = "An older Lunar started this relay. Finish its conversations with that version of Lunar. " +
			"The relay exits about ten minutes after the last one ended, and a refresh then starts the new one." + kept
	}
	return e
}

// remoteFailure turns the answer "fail WHAT TEXT" of a script into an error.
func remoteFailure(answer string) *Error {
	what, text, _ := strings.Cut(answer, " ")
	switch what {
	case "unsafe":
		return newError(ErrUnsafePath, text, nil)
	case "digest":
		return newError(ErrTransfer, "its SHA-256 does not match", nil)
	case "tool":
		e := newError(ErrInstall, text+" was not found", nil)
		e.Guidance = "Lunar verifies the relay with sha256sum, which is part of every common Linux. Make it available on the machine, then refresh."
		return e
	case "run":
		status, said, _ := strings.Cut(text, " ")
		if status == "126" {
			return newError(ErrNoExec, said, nil)
		}
		e := newError(ErrInstall, fmt.Sprintf("the relay does not run there (exit status %s): %s", status, said), nil)
		e.Guidance = "The machine started the relay, but it failed. Check for limits on your account, such as on memory, then refresh."
		return e
	}
	has := func(parts ...string) bool {
		for _, p := range parts {
			if strings.Contains(text, p) {
				return true
			}
		}
		return false
	}
	switch {
	case has("No space left", "quota exceeded", "Quota exceeded", "File too large"):
		return newError(ErrDiskFull, text, nil)
	case has("Permission denied", "Read-only file system", "Operation not permitted", "Not a directory", "File exists"):
		return newError(ErrPermission, text, nil)
	case has("unexpected end of file", "not in gzip format", "unknown compression format", "crc error", "invalid compressed data", "corrupted data", "invalid magic"):
		return newError(ErrTransfer, text, nil)
	}
	return newError(ErrInstall, text, nil)
}
