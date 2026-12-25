package connmgr

import (
	"context"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/deploy"
)

// DeployLink is the Link of a deploy session; use Session for calls.
type DeployLink struct{ Session *deploy.Session }

func (l *DeployLink) Done() <-chan struct{} { return l.Session.Conn.Done() }
func (l *DeployLink) Close() error          { return l.Session.Conn.Close() }

type deployer struct{ d *deploy.Deployer }

// Deploy connects with d, which installs and starts the relay as needed.
func Deploy(d *deploy.Deployer) Connector { return deployer{d} }

func (c deployer) Connect(ctx context.Context, t deploy.Target, g deploy.Grant, p func(deploy.Stage)) (Link, error) {
	probe, _ := ctx.Value(deployProbeKey{}).(deployProbe)
	s, err := c.d.Refresh(ctx, t, g, p, probe.current, probe.manual)
	if err != nil {
		return nil, err
	}
	return &DeployLink{Session: s}, nil
}

// Relay is the connection itself.
func (l *DeployLink) Relay() *remote.Conn { return l.Session.Conn }

// MachineDetails is cached metadata from the platform probe and relay handshake.
func (l *DeployLink) MachineDetails() (string, RelayDetails) {
	s := l.Session
	return s.Platform.Arch, RelayDetails{
		RelayVersion: s.RelayVersion(), RelayBuild: s.Status.Build,
		ExpectedRelayVersion: s.Version, ExpectedRelayBuild: s.SHA256,
		UpgradePending: s.UpgradePending, UpgradeReason: s.UpgradeReason, UpgradeState: s.UpgradeState,
	}
}

// The manager supplies the transport of this registration through connector
// wrappers (including the wrapper that revalidates consent).
type deployProbeKey struct{}

type deployProbe struct {
	current *deploy.Session
	manual  bool
}
