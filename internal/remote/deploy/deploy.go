// Package deploy puts Lunar's relay on a Linux machine and connects to it. It
// joins the pieces that do the work: package openssh reaches the machine,
// package relayassets holds the relays that ship with Lunar, and package remote
// speaks to the one that runs.
//
// The user decides once for each profile and machine. Prepare looks at the
// machine without changing it and returns a Plan to show. Confirm turns the
// user's agreement into a Grant, which the caller stores with the profile.
// Connect needs that grant: it installs this Lunar's relay if it is not there
// yet, starts or joins the profile's supervisor, and returns the connection.
// Later versions are installed under the same grant.
//
// Everything runs as the connecting user, without sudo, in directories that
// are private to them; the relay comes from this program, never from a
// download. See docs/SSH_RELAY_SUPERVISOR.md.
package deploy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apogeedev/lunar/internal/relay"
	"github.com/apogeedev/lunar/internal/relayassets"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/openssh"
	"github.com/apogeedev/lunar/internal/sshtarget"
)

const (
	// PlanTTL is how long a plan can be confirmed.
	PlanTTL = 10 * time.Minute
	// DefaultTimeout bounds Connect as a whole. It leaves time to wait for
	// another installer and to send the relay over a slow line.
	DefaultTimeout = 10 * time.Minute
	// startTimeout bounds attaching and the handshake. The relay itself gives
	// up on starting a supervisor sooner, and says why.
	startTimeout = 45 * time.Second
	// holdMargin is how much longer than Connect an installer may hold the lock
	// on the machine, before it takes it that nobody is there any more.
	holdMargin = time.Minute
	// maxPlans bounds the plans waiting for an answer.
	maxPlans = 64
)

// Assets are the relays to install; *relayassets.Bundle has them.
type Assets interface {
	Artifact(arch string) (relayassets.Artifact, error)
	// Binary and Compressed return the relay and its gzip file, verified.
	Binary(arch string) ([]byte, error)
	Compressed(arch string) ([]byte, error)
}

// Target is one profile's relay on one machine.
type Target struct {
	Identity remote.Identity
	// Destination is the machine as ssh names it.
	Destination string
	// Hint is the profile's name. A sanitized form of it shows in the machine's
	// process listing, and nothing depends on it.
	Hint string
}

// Plan is what an installation would do, for the user to agree to.
type Plan struct {
	// ID confirms or declines the plan, once, until ExpiresAt.
	ID        string    `json:"id"`
	ExpiresAt time.Time `json:"expiresAt"`

	Destination string `json:"destination"`
	// Arch is "amd64" or "arm64".
	Arch    string `json:"arch"`
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	// Size is that of the installed relay in bytes, and TransferSize what is
	// sent for it.
	Size         int64 `json:"size"`
	TransferSize int64 `json:"transferSize"`
	// Path is where the relay goes on the machine.
	Path string `json:"path"`
	// Remote is the machine that was found, to which an agreement is bound.
	Remote Remote `json:"remote"`
	// Dir is the directory asked about with PrepareDir, or nil.
	Dir *openssh.Dir `json:"-"`
	// Present is set when the same relay is there already, as for another
	// profile, so that nothing would be sent.
	Present bool `json:"present"`
}

// Remote identifies the machine and account that a destination led to: where the
// user's SSH configuration points, and what answered there once ssh had checked
// its host key. Two are the same machine and account if they are equal.
type Remote struct {
	openssh.Route
	UID  string `json:"uid"`
	Home string `json:"home"`
	// Digest is that of openssh.Platform.Host.
	Digest string `json:"digest"`
}

// ID is a digest that names this machine and account, for keeping with what
// happens there: two have the same ID if they are equal. That of no machine is
// empty.
func (r Remote) ID() string {
	if r == (Remote{}) {
		return ""
	}
	b, err := json.Marshal(r)
	if err != nil {
		panic(err) // it holds only text and a number
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func remoteOf(r openssh.Route, p openssh.Platform) Remote {
	return Remote{Route: r, UID: p.UID, Home: p.Home, Digest: p.Host}
}

// Grant is the user's agreement to have Lunar install and upgrade its relay on
// a machine for a profile. It holds for that installation, machine record,
// destination and remote identity only: Connect refuses with ErrIdentity when
// the destination leads elsewhere. It covers neither access to the board nor
// changes to the runtimes on the machine. It is no secret, but whoever stores it must not carry it
// over to a copy of the profile, which has another installation ID.
type Grant struct {
	Installation string    `json:"installation"`
	Machine      string    `json:"machine"`
	Destination  string    `json:"destination"`
	Remote       Remote    `json:"remote"`
	GrantedAt    time.Time `json:"grantedAt"`
}

// Covers reports whether the grant is for t. Whether the machine is still the
// one agreed to is only known on connecting.
func (g Grant) Covers(t Target) bool {
	return !g.GrantedAt.IsZero() && g.Installation == t.Identity.Installation &&
		g.Machine == t.Identity.Machine && g.Destination == t.Destination && t.Destination != ""
}

// Stage is a step of Connect, for showing progress.
type Stage string

const (
	// StageResolving asks the local ssh where the destination leads.
	StageResolving Stage = "resolving"
	StageProbing   Stage = "probing"
	// StageChecking looks for the relay on the machine, in Prepare only.
	StageChecking Stage = "checking"
	// StageWaiting means another installer is at work on the machine, on
	// this relay or another version.
	StageWaiting    Stage = "waiting"
	StageInstalling Stage = "installing"
	StageStarting   Stage = "starting"
	StageReady      Stage = "ready"
	StageUpdating   Stage = "updating"
)

// Session is a connection to a profile's relay, ready for calls.
type Session struct {
	Conn     *remote.Conn
	Platform openssh.Platform
	// Status is what the relay said of itself on connecting.
	Status remote.Status
	// Version and SHA256 are those of the relay installed for this Lunar.
	Version string
	SHA256  string
	// Installed is set when it was sent now rather than found there.
	Installed bool
	// UpgradePending means the upgrade is deferred, underway, or still
	// requires a confirmed recovery.
	UpgradePending bool
	UpgradeReason  UpgradeReason
	UpgradeState   UpgradeState
}

// UpgradeReason describes why the requested build is still pending.
type UpgradeReason string

const (
	UpgradeBusy         UpgradeReason = "handover_busy"
	UpgradeLegacyBusy   UpgradeReason = "handover_legacy_busy"
	UpgradeUnsupported  UpgradeReason = "handover_unsupported"
	UpgradeUnconfirmed  UpgradeReason = "handover_unconfirmed"
	UpgradeMismatch     UpgradeReason = "build_still_differs"
	UpgradeRecovery     UpgradeReason = "handover_recovery"
	UpgradeIncompatible UpgradeReason = "handover_incompatible"
)

type UpgradeState string

const (
	UpgradeReady            UpgradeState = "ready"
	UpgradeUpdating         UpgradeState = "updating"
	UpgradeDeferred         UpgradeState = "deferred"
	UpgradeRestored         UpgradeState = "restored"
	UpgradeRecoveryRequired UpgradeState = "recovery_required"
)

// RelayVersion is the version of the supervisor that answered.
func (s *Session) RelayVersion() string {
	return strings.TrimPrefix(s.Status.Software, remote.RelaySoftwarePrefix)
}

// Deployer installs relays and connects to them. It is safe for concurrent use.
type Deployer struct {
	SSH    *openssh.Client
	Assets Assets
	// Version is the version of the relays in Assets, which is Lunar's.
	Version string
	// Config is used for each connection, with the Identity of the target.
	Config remote.Config
	// Serve, if set, gives what answers the calls of a target's relay, in place
	// of Config.Handler. It is how a call is known to come from that relay, on the
	// machine and account that the connection was verified to lead to.
	Serve func(Target, Remote) remote.Handler
	// Timeout bounds Connect; zero means DefaultTimeout.
	Timeout time.Duration
	// Now is the clock, for tests; nil means time.Now.
	Now func() time.Time

	mu    sync.Mutex
	plans map[string]pendingPlan
}

type pendingPlan struct {
	target  Target
	remote  Remote
	expires time.Time
}

func (d *Deployer) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// build is one relay to install.
type build struct {
	artifact relayassets.Artifact
	dir      string // its directory in installRoot
}

func (d *Deployer) build(arch string) (build, error) {
	if !remote.ValidRelayRelease(d.Version) {
		return build{}, newError(ErrAssets, fmt.Sprintf("%q is not a version", d.Version), nil)
	}
	a, err := d.Assets.Artifact(arch)
	if err != nil {
		return build{}, newError(ErrAssets, err.Error(), err)
	}
	return build{artifact: a, dir: d.Version + "-" + a.SHA256}, nil
}

func (b build) path() string { return path.Join(installRoot, b.dir, programName) }

func (t Target) validate() error {
	if err := remote.ValidID(t.Identity.Installation); err != nil {
		return fmt.Errorf("installation: %w", err)
	}
	if err := remote.ValidID(t.Identity.Machine); err != nil {
		return fmt.Errorf("machine: %w", err)
	}
	return nil
}

// Prepare looks at the machine and says what an installation for t would do. It
// changes nothing there. A machine that cannot have a relay, and one that
// cannot be reached, are errors.
func (d *Deployer) Prepare(ctx context.Context, t Target) (Plan, error) {
	return d.PrepareDir(ctx, t, nil, nil)
}

// PrepareDir is Prepare that also looks at dir, if not nil, in the same
// connection. A directory that cannot be used is no error: see Plan.Dir.
// progress receives the route once resolved and may be nil.
func (d *Deployer) PrepareDir(ctx context.Context, t Target, dir *sshtarget.Dir, progress func(Stage, openssh.Route)) (Plan, error) {
	if err := t.validate(); err != nil {
		return Plan{}, err
	}
	if progress == nil {
		progress = func(Stage, openssh.Route) {}
	}
	progress(StageResolving, openssh.Route{})
	route, err := d.SSH.Resolve(ctx, t.Destination)
	if err != nil {
		return Plan{}, err
	}
	progress(StageProbing, route)
	platform, err := d.SSH.Probe(ctx, t.Destination, dir)
	if err != nil {
		return Plan{}, err
	}
	progress(StageChecking, route)
	b, err := d.build(platform.Arch)
	if err != nil {
		return Plan{}, err
	}
	// Before the user is asked to agree to it.
	if _, err := d.Assets.Binary(platform.Arch); err != nil {
		return Plan{}, newError(ErrAssets, err.Error(), err)
	}
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	x, err := d.script(ctx, t.Destination, checkScript, b, startTimeout)
	if err != nil {
		return Plan{}, err
	}
	defer x.stream.Close()
	answer, err := x.answer()
	if err != nil {
		return Plan{}, err
	}
	if answer != "present" && answer != "absent" {
		return Plan{}, unexpected(answer)
	}
	now := d.now()
	p := Plan{ID: rand.Text(), ExpiresAt: now.Add(PlanTTL), Destination: t.Destination, Arch: platform.Arch,
		Version: d.Version, SHA256: b.artifact.SHA256, Size: b.artifact.Size, TransferSize: b.artifact.Compressed.Size,
		Path: path.Join(platform.Home, b.path()), Present: answer == "present",
		Remote: remoteOf(route, platform), Dir: platform.Dir}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.plans == nil {
		d.plans = map[string]pendingPlan{}
	}
	maps.DeleteFunc(d.plans, func(_ string, q pendingPlan) bool { return !now.Before(q.expires) })
	if len(d.plans) >= maxPlans {
		return Plan{}, newError(ErrPlan, "too many requests are waiting for an answer", nil)
	}
	d.plans[p.ID] = pendingPlan{target: t, remote: p.Remote, expires: p.ExpiresAt}
	return p, nil
}

// Confirm records that the user agreed to the plan with this ID for t, the
// target it was prepared for. It contacts nothing: pass the grant to Connect.
// A plan is confirmed once.
func (d *Deployer) Confirm(id string, t Target) (Grant, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	p, ok := d.plans[id]
	if !ok || p.target.Identity != t.Identity || p.target.Destination != t.Destination {
		return Grant{}, newError(ErrPlan, "", nil)
	}
	delete(d.plans, id)
	now := d.now()
	if !now.Before(p.expires) {
		return Grant{}, newError(ErrPlan, "it expired", nil)
	}
	return Grant{Installation: t.Identity.Installation, Machine: t.Identity.Machine, Destination: t.Destination,
		Remote: p.remote, GrantedAt: now.UTC()}, nil
}

// Decline forgets a plan that the user did not agree to.
func (d *Deployer) Decline(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.plans, id)
}

// Connect returns a connection to the relay of t, installing this Lunar's relay
// first when it is not on the machine. Without a grant that covers t it fails
// with ErrNotAuthorized and contacts nothing, and with ErrIdentity when the
// machine is not the one the grant is for. progress may be nil.
//
// A compatible supervisor can transfer live work to the desired build. A
// legacy supervisor keeps serving until its idle handover is safe.
//
// ctx bounds Connect, not the connection. A failure leaves nothing that has to
// be cleaned up before trying again.
func (d *Deployer) Connect(ctx context.Context, t Target, g Grant, progress func(Stage)) (*Session, error) {
	return d.Refresh(ctx, t, g, progress, nil, false)
}

// Refresh rechecks the grant and artifact and can reuse a transport belonging
// to this registration. Reuse preserves the remote single-controller guard.
func (d *Deployer) Refresh(ctx context.Context, t Target, g Grant, progress func(Stage), current *Session, retryFailed bool) (*Session, error) {
	if err := t.validate(); err != nil {
		return nil, err
	}
	if !g.Covers(t) {
		return nil, newError(ErrNotAuthorized, "", nil)
	}
	if progress == nil {
		progress = func(Stage) {}
	}
	timeout := d.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// The user agreed to one machine and account. One that the destination does
	// not lead to any more is not contacted, and one that answers as another is
	// not touched.
	progress(StageResolving)
	route, err := d.SSH.Resolve(ctx, t.Destination)
	if err != nil {
		return nil, err
	}
	if route != g.Remote.Route {
		return nil, newError(ErrIdentity, "the SSH configuration now leads to another host, port or user", nil)
	}
	progress(StageProbing)
	platform, err := d.SSH.Probe(ctx, t.Destination, nil)
	if err != nil {
		return nil, err
	}
	if remoteOf(route, platform) != g.Remote {
		return nil, newError(ErrIdentity, "another machine or account answered", nil)
	}
	b, err := d.build(platform.Arch)
	if err != nil {
		return nil, err
	}
	installed, err := d.install(ctx, t.Destination, platform.Arch, b, progress)
	if err != nil {
		return nil, err
	}
	progress(StageStarting)
	s := &Session{Platform: platform, Version: d.Version, SHA256: b.artifact.SHA256, Installed: installed}
	argv := attachCommand(platform.Home, b, t)
	attach := func() error { return d.attach(ctx, t, g.Remote, argv, s) }
	if current != nil && current.Conn.Peer().Identity == t.Identity {
		if status, err := readStatus(ctx, current.Conn); err == nil {
			s.Conn, s.Status = current.Conn, status
		} else {
			current.Conn.Close()
		}
	}
	if s.Conn == nil {
		if err := attach(); err != nil {
			return nil, err
		}
	}
	s.UpgradeState = UpgradeReady
	switch {
	case s.Status.LiveHandover != nil:
		progress(StageUpdating)
		s.settleLive(ctx, s.Status.LiveHandover.Key)
		if s.UpgradeState == UpgradeReady && d.differs(s.Status, b) && !remote.NewerRelayRelease(s.Status.Software, d.Version) {
			s.upgrade(UpgradeDeferred, UpgradeUnconfirmed)
		}
	case d.differs(s.Status, b) && !remote.NewerRelayRelease(s.Status.Software, d.Version):
		if s.Conn.Peer().Has(remote.CapabilityLiveHandover) {
			if err := s.replaceLive(ctx, progress, attach, retryFailed); err != nil {
				return nil, err
			}
		} else {
			progress(StageUpdating)
			reason := handOver(ctx, s.Conn)
			if reason == "" {
				s.Conn.Close()
				if err := attach(); err != nil {
					return nil, err
				}
				if d.differs(s.Status, b) && !remote.NewerRelayRelease(s.Status.Software, d.Version) {
					reason = UpgradeMismatch
				}
			}
			if reason != "" {
				s.upgrade(UpgradeDeferred, reason)
			}
		}
	}
	progress(StageReady)
	return s, nil
}

// attachCommand names the relay by its absolute path when that needs no
// quoting, and otherwise relative to the home directory, where ssh starts.
func attachCommand(home string, b build, t Target) []string {
	program := path.Join(home, b.path())
	if openssh.ValidCommand([]string{program}) != nil {
		program = b.path()
	}
	argv := []string{program, "attach", "--installation", t.Identity.Installation, "--machine", t.Identity.Machine}
	if hint := relay.SanitizeHint(t.Hint); hint != "" {
		argv = append(argv, "--hint", hint)
	}
	return argv
}

// differs reports whether the relay that runs is another build than b.
func (d *Deployer) differs(st remote.Status, b build) bool {
	if st.Build != "" {
		return st.Build != b.artifact.SHA256
	}
	return st.Software != remote.RelaySoftwarePrefix+d.Version
}

// handOver asks the relay to make way. An empty reason means it agreed.
func handOver(ctx context.Context, c *remote.Conn) UpgradeReason {
	if !c.Peer().Has(remote.CapabilityHandover) {
		return UpgradeUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	_, err := c.Call(ctx, remote.Call{Op: remote.OpHandover})
	if err == nil {
		return ""
	}
	var refusal *remote.Error
	if errors.As(err, &refusal) && refusal.Code == remote.CodeBusy && refusal.Outcome == remote.NotApplied {
		return UpgradeLegacyBusy
	}
	return UpgradeUnconfirmed
}

// attach connects to the supervisor through the installed relay, which starts
// one if none runs, and fills in s. r is the machine that was found there.
func (d *Deployer) attach(ctx context.Context, t Target, r Remote, argv []string, s *Session) error {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	stream, err := d.SSH.Open(ctx, t.Destination, argv)
	if err != nil {
		return err
	}
	cfg := d.Config
	cfg.Identity = t.Identity
	cfg.Capabilities = append(append([]string(nil), cfg.Capabilities...), remote.CapabilityLiveHandover)
	if d.Serve != nil {
		cfg.Handler = d.Serve(t, r)
	}
	conn, err := remote.Dial(ctx, &attached{Stream: stream}, cfg)
	if err != nil {
		return attachFailure(ctx, stream, err)
	}
	status, err := readStatus(ctx, conn)
	if err != nil {
		conn.Close()
		return newError(ErrStart, "it did not give its status: "+err.Error(), err)
	}
	s.Conn, s.Status = conn, status
	return nil
}

func readStatus(ctx context.Context, conn *remote.Conn) (remote.Status, error) {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	var status remote.Status
	reply, err := conn.Call(ctx, remote.Call{Op: remote.OpStatus})
	if err == nil {
		err = json.Unmarshal(reply.Result, &status)
	}
	return status, err
}

// attached lets a relay that ended by itself be asked why. The protocol closes
// its stream as soon as that ends, which would kill ssh before it has passed on
// the relay's exit status.
type attached struct {
	*openssh.Stream
	ended atomic.Bool
}

func (a *attached) Read(b []byte) (int, error) {
	n, err := a.Stream.Read(b)
	if err != nil {
		a.ended.Store(true)
	}
	return n, err
}

func (a *attached) Close() error {
	if a.ended.Load() {
		select {
		case <-a.Done():
		case <-time.After(2 * time.Second):
		}
	}
	return a.Stream.Close()
}

// Exit statuses of "lunar-relay attach", from docs/SSH_RELAY_SUPERVISOR.md, and
// of the shell that starts it.
const (
	statusRefused  = 3
	statusStart    = 4
	statusRecovery = 5
	statusNoExec   = 126
	statusSSH      = 255
)

func attachFailure(ctx context.Context, stream *openssh.Stream, err error) error {
	var h *remote.HandshakeError
	if errors.As(err, &h) {
		if h.Code == remote.CodeUnsupportedVersion {
			return incompatible(h)
		}
		return newError(ErrStart, h.Error(), err)
	}
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		return newError(ErrStart, "it did not answer in time", err)
	}
	said := stream.Diagnostic("lunar-relay attach: ")
	switch stream.ExitStatus() {
	case statusSSH:
		return stream.Err()
	case statusRefused:
		return newError(ErrUnsafePath, said, err)
	case statusNoExec:
		return newError(ErrNoExec, said, err)
	case statusRecovery:
		return newError(ErrRecoveryRequired, said, err)
	case statusStart:
		return newError(ErrStart, said, err)
	}
	if said == "" {
		said = err.Error()
	}
	return newError(ErrStart, said, err)
}

// install makes sure that b is on the machine and whole, and reports whether it
// had to be sent.
func (d *Deployer) install(ctx context.Context, dest, arch string, b build, progress func(Stage)) (bool, error) {
	hold := DefaultTimeout
	if end, ok := ctx.Deadline(); ok {
		hold = time.Until(end)
	}
	x, err := d.script(ctx, dest, installScript, b, hold+holdMargin)
	if err != nil {
		return false, err
	}
	defer x.stream.Close()
	var answer string
	for waiting := false; ; waiting = true {
		if answer, err = x.answer(); err != nil {
			return false, err
		}
		if answer != "wait" {
			break
		}
		if !waiting {
			progress(StageWaiting)
		}
	}
	var payload []byte
	switch answer {
	case "present":
		return false, nil
	case "send gzip":
		// Also checks what the gzip file holds.
		if _, err = d.Assets.Binary(arch); err == nil {
			payload, err = d.Assets.Compressed(arch)
		}
	case "send raw":
		payload, err = d.Assets.Binary(arch)
	default:
		return false, unexpected(answer)
	}
	if err != nil {
		return false, newError(ErrAssets, err.Error(), err)
	}
	progress(StageInstalling)
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		// If this fails, the script or ssh has ended and says why.
		_, _ = io.Copy(x.stream, bytes.NewReader(payload))
		_ = x.stream.CloseWrite()
	}()
	answer, err = x.answer()
	x.stream.Close()
	<-sent
	if err != nil {
		return false, err
	}
	switch answer {
	case "installed":
		return true, nil
	case "present":
		return false, nil // another installer was first
	}
	return false, unexpected(answer)
}

// exchange is a script at work on the machine.
type exchange struct {
	ctx    context.Context
	stream *openssh.Stream
	out    *bufio.Reader
}

func (d *Deployer) script(ctx context.Context, dest, script string, b build, hold time.Duration) (*exchange, error) {
	stream, err := d.SSH.OpenScript(ctx, dest, script)
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, func() { stream.Close() })
	if _, err := io.WriteString(stream, fmt.Sprintf("%s\n%s\n%d\n", b.dir, b.artifact.SHA256, int(hold.Seconds()))); err != nil {
		<-stream.Done()
		return nil, (&exchange{ctx: ctx, stream: stream}).ended()
	}
	return &exchange{ctx: ctx, stream: stream, out: bufio.NewReaderSize(stream, 4096)}, nil
}

// answer returns the script's next line. "fail" is an error, with everything
// that follows it.
func (x *exchange) answer() (string, error) {
	line, err := x.out.ReadSlice('\n')
	if err != nil {
		return "", x.ended()
	}
	text := strings.TrimSuffix(string(line), "\n")
	what, ok := strings.CutPrefix(text, "fail ")
	if !ok {
		return text, nil
	}
	rest, _ := io.ReadAll(io.LimitReader(x.out, 4096))
	return "", remoteFailure(strings.TrimSpace(what + "\n" + string(rest)))
}

// ended explains a script that ended without an answer.
func (x *exchange) ended() error {
	if err := x.ctx.Err(); errors.Is(err, context.DeadlineExceeded) {
		e := newError(ErrInstall, "it took too long", err)
		e.Retry = true
		e.Guidance = "The connection may be slow, or another Lunar may be installing the relay. Refresh to try again."
		return e
	} else if err != nil {
		return err
	}
	if err := x.stream.Err(); err != nil {
		return err
	}
	return newError(ErrInstall, "the machine gave no answer", nil)
}

func unexpected(answer string) error {
	return newError(ErrInstall, fmt.Sprintf("the machine answered %q", answer), nil)
}
