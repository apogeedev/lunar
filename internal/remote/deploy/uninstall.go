package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/apogeedev/lunar/internal/remote"
)

var (
	ErrUninstallBusy        = errors.New("relay has live or unsettled work")
	ErrUninstallUnsafe      = errors.New("relay state failed its ownership or namespace check")
	ErrUninstallUnavailable = errors.New("the installed relay cannot perform uninstall")
	ErrUninstallIncomplete  = errors.New("the relay cleanup outcome is unknown or incomplete")
)

// Check the exact installed binary, then exec it in the same SSH session. The
// binary checks the original account and host again before reading its state.
const uninstallScript = scriptCommon +
	`for x in "$b" "$d"; do if [ -e "$x" ] || [ -L "$x" ]; then safe "$x" || { p unsafe; exit; }; fi; done; ` +
	`good || { p unavailable; exit; }; exec "$f" uninstall`

// Uninstall performs no relay installation or attach that could start a new
// supervisor. The exact saved destination and remote identity are required.
func (d *Deployer) Uninstall(ctx context.Context, t Target, g Grant) error {
	if err := t.validate(); err != nil {
		return err
	}
	if !g.Covers(t) {
		return ErrNotAuthorized
	}
	route, err := d.SSH.Resolve(ctx, t.Destination)
	if err != nil {
		return err
	}
	if route != g.Remote.Route {
		return ErrIdentity
	}
	platform, err := d.SSH.Probe(ctx, t.Destination, nil)
	if err != nil {
		return err
	}
	if remoteOf(route, platform) != g.Remote {
		return ErrIdentity
	}
	b, err := d.build(platform.Arch)
	if err != nil {
		return errors.Join(ErrUninstallUnavailable, err)
	}
	x, err := d.script(ctx, t.Destination, uninstallScript, b, 0)
	if err != nil {
		return err
	}
	defer x.stream.Close()
	if err := json.NewEncoder(x.stream).Encode(struct {
		Identity          remote.Identity
		Digest, Home, UID string
	}{t.Identity, g.Remote.Digest, g.Remote.Home, g.Remote.UID}); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		return errors.Join(ErrUninstallIncomplete, err)
	}
	x.stream.CloseWrite()
	answer, err := x.answer()
	if err != nil {
		return errors.Join(ErrUninstallIncomplete, err)
	}
	switch answer {
	case "uninstalled":
		return nil
	case "busy":
		return ErrUninstallBusy
	case "unsafe":
		return ErrUninstallUnsafe
	case "identity_changed":
		return ErrIdentity
	case "unavailable":
		return ErrUninstallUnavailable
	default:
		return ErrUninstallIncomplete
	}
}
