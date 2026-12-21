package connmgr

import (
	"errors"

	"github.com/apogeedev/lunar/internal/remote/deploy"
	"github.com/apogeedev/lunar/internal/remote/openssh"
)

var codes = map[error]string{
	openssh.ErrSSHMissing:          "ssh_missing",
	openssh.ErrUnknownHostKey:      "unknown_host_key",
	openssh.ErrChangedHostKey:      "changed_host_key",
	openssh.ErrAuthentication:      "authentication",
	openssh.ErrDNS:                 "dns",
	openssh.ErrTimeout:             "timeout",
	openssh.ErrUnreachable:         "unreachable",
	openssh.ErrUnsupportedPlatform: "unsupported_platform",
	openssh.ErrRemote:              "remote",
	openssh.ErrSSH:                 "ssh",
}

// classify turns a failed attempt into a state and whether the manager may
// retry it by itself. Trust and authentication failures are never retried:
// repeating them achieves nothing and can lock an account.
func classify(err error) (State, Problem, bool) {
	var oe *openssh.Error
	if errors.As(err, &oe) {
		p := Problem{Code: codes[oe.Kind], Detail: oe.Detail, Guidance: oe.Guidance}
		switch oe.Kind {
		case openssh.ErrUnsupportedPlatform:
			return Unsupported, p, false
		case openssh.ErrDNS, openssh.ErrTimeout, openssh.ErrUnreachable, openssh.ErrSSH:
			return Disconnected, p, true
		}
		return ActionNeeded, p, false
	}
	var de *deploy.Error
	if errors.As(err, &de) {
		p := Problem{Code: de.Code(), Detail: de.Detail, Guidance: de.Guidance}
		if de.Retry {
			return Disconnected, p, true
		}
		return ActionNeeded, p, false
	}
	return Disconnected, Problem{Code: "error", Detail: err.Error()}, true
}

// Describe explains a failure of a Connector or of deploy.Prepare as a Snapshot
// does, and says whether trying again may help without the user doing anything.
func Describe(err error) (Problem, bool) {
	_, p, retry := classify(err)
	return p, retry
}
