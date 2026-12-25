package connmgr

import (
	"context"
	"errors"
	"time"

	"github.com/apogeedev/lunar/internal/remote/deploy"
)

// Key names one machine of one profile installation.
type Key struct {
	Installation string
	Machine      string
}

// State is what is known of a machine, as the settings show it.
type State string

const (
	// NeverChecked: no check was made since the machine was saved.
	NeverChecked State = "never_checked"
	// Probing: a check is under way.
	Probing State = "probing"
	// Reachable: the last check reached the relay.
	Reachable State = "reachable"
	// Disconnected: the machine could not be reached, or the link was lost. It
	// is retried when something needs it.
	Disconnected State = "disconnected"
	// Unsupported: the machine cannot run Lunar's relay.
	Unsupported State = "unsupported"
	// ActionNeeded: the user has to do something before another try can work,
	// such as accepting a host key. Only a refresh tries again.
	ActionNeeded State = "action_needed"
)

// Problem says why the last check failed.
type Problem struct {
	Code     string `json:"code"`
	Detail   string `json:"detail,omitempty"`
	Guidance string `json:"guidance,omitempty"`
}

// Snapshot is the cached state of a machine, safe to show without any I/O.
type Snapshot struct {
	Key         Key       `json:"key"`
	Destination string    `json:"destination"`
	State       State     `json:"state"`
	Connected   bool      `json:"connected"`
	LastCheck   time.Time `json:"lastCheck,omitzero"`
	LastSync    time.Time `json:"lastSync,omitzero"`
	Arch        string    `json:"arch,omitempty"`
	RelayDetails
	// NextRetry is when the next automatic attempt is due, if one is.
	NextRetry   time.Time `json:"nextRetry,omitzero"`
	LastCleanup time.Time `json:"lastCleanup,omitzero"`
	Problem     *Problem  `json:"problem,omitempty"`
	// Revision grows with each change of the machine; a consumer that stores
	// snapshots keeps the highest one.
	Revision uint64 `json:"revision"`
	// ConnectedAt is when the current link was established. Probes that
	// retain the same link leave it alone.
	ConnectedAt time.Time `json:"-"`
	// RemoteIdentity identifies the registered grant for this destination.
	RemoteIdentity string `json:"-"`
}

// RelayDetails records the last successful observation of the supervisor
// and the bundled artifact selected for that connection.
type RelayDetails struct {
	RelayVersion         string               `json:"relayVersion,omitempty"`
	RelayBuild           string               `json:"relayBuild,omitempty"`
	ExpectedRelayVersion string               `json:"expectedRelayVersion,omitempty"`
	ExpectedRelayBuild   string               `json:"expectedRelayBuild,omitempty"`
	UpgradePending       bool                 `json:"upgradePending,omitempty"`
	UpgradeState         deploy.UpgradeState  `json:"upgradeState,omitempty"`
	UpgradeReason        deploy.UpgradeReason `json:"upgradeReason,omitempty"`
}

// UpgradeBlocked reports whether the relay's writable ownership is unsettled.
func (r RelayDetails) UpgradeBlocked() bool {
	return r.UpgradeState == deploy.UpgradeUpdating || r.UpgradeState == deploy.UpgradeRecoveryRequired
}

func (r RelayDetails) retryUpgrade() bool {
	return r.UpgradeReason == deploy.UpgradeBusy || r.UpgradeReason == deploy.UpgradeLegacyBusy || r.UpgradeReason == deploy.UpgradeUnconfirmed
}

// Demand is what the profile has on a machine that needs a connection.
type Demand struct {
	// Live: runs that are running there.
	Live bool
	// Unresolved: runs whose outcome is not known yet.
	Unresolved bool
	// Terminating: termination requested and not confirmed.
	Terminating bool
	// Orphans: remote work that no run of the profile accounts for. It is
	// handled by the scheduled cleanup, and alone never connects at Start.
	Orphans bool
}

// Wants reports whether the machine needs a connection kept and retried.
func (d Demand) Wants() bool { return d.Live || d.Unresolved || d.Terminating }

// Inventory reports the demand on a machine. It is asked often and must be
// quick, and must not call the Manager.
type Inventory interface {
	Demand(Key) Demand
}

// InventoryFunc adapts a function to an Inventory.
type InventoryFunc func(Key) Demand

func (f InventoryFunc) Demand(k Key) Demand { return f(k) }

// Link is a live connection.
type Link interface {
	// Done is closed when the link ends, for any reason.
	Done() <-chan struct{}
	// Close ends the link. It must not stop the agents on the machine.
	Close() error
}

// Connector connects to the relay of a target.
type Connector interface {
	Connect(ctx context.Context, t deploy.Target, g deploy.Grant, progress func(deploy.Stage)) (Link, error)
}

// ConnectorFunc adapts a function to a Connector.
type ConnectorFunc func(ctx context.Context, t deploy.Target, g deploy.Grant, progress func(deploy.Stage)) (Link, error)

func (f ConnectorFunc) Connect(ctx context.Context, t deploy.Target, g deploy.Grant, p func(deploy.Stage)) (Link, error) {
	return f(ctx, t, g, p)
}

// Clock is time, for tests.
type Clock interface {
	Now() time.Time
	AfterFunc(d time.Duration, f func()) Timer
}

// Timer is a pending call of a Clock.
type Timer interface{ Stop() bool }

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }
func (realClock) AfterFunc(d time.Duration, f func()) Timer {
	return time.AfterFunc(d, f)
}

var (
	// ErrUnknown is a machine that is not registered, or whose profile stopped.
	ErrUnknown = errors.New("connmgr: unknown machine")
	// ErrClosed is a Manager that was closed, or a link that ended as it was
	// handed out.
	ErrClosed = errors.New("connmgr: closed")
	// ErrNeedsAction is background work refused because the last failure needs
	// the user; only a refresh tries again.
	ErrNeedsAction = errors.New("connmgr: the machine needs the user's action")
	// ErrRelayUpdating means control calls must wait for relay ownership.
	ErrRelayUpdating = errors.New("connmgr: relay ownership is unsettled")
	// ErrCoolingDown is an on-demand request refused during a retry delay.
	ErrCoolingDown = errors.New("connmgr: the last attempt failed a moment ago")
)

// Config configures a Manager. Connectors and Inventory are required.
type Config struct {
	// Connectors gives the connector of a profile installation. It is called
	// once for each, so that profiles share no SSH client or relay state.
	Connectors func(installation string) Connector
	Inventory  Inventory
	Clock      Clock

	// MaxParallel bounds checks under way at once; default 4.
	MaxParallel int
	// RetryInterval is the delay of automatic retries; default 60 s.
	RetryInterval time.Duration
	// IdleTimeout closes a link nobody needs; default 2 min.
	IdleTimeout time.Duration
	// OnDemandGap is how long after a failure another on-demand request is
	// answered with that failure; default 5 s.
	OnDemandGap time.Duration
	// CleanupInterval schedules orphan cleanup; default 5 min.
	CleanupInterval time.Duration
	// Cleanup removes orphans over a link. nil means none.
	Cleanup func(ctx context.Context, k Key, l Link) error
	// Notify is called with each changed snapshot, one call at a time and in
	// the order of the changes, outside the Manager's lock.
	Notify func(Snapshot)
}
