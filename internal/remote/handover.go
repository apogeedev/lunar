package remote

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// These names reserve the live handover contract. Neither endpoint advertises
// this capability until it implements its side of the full contract.
const (
	CapabilityLiveHandover = "handover.live.v1"
	OpLiveHandover         = "relay.handover_live"

	CodeHandoverIdentity  = "handover_identity"
	CodeHandoverFormat    = "handover_format"
	CodeHandoverStale     = "handover_stale"
	CodeHandoverExpired   = "handover_expired"
	CodeHandoverSameBuild = "handover_same_build"
	CodeHandoverNewer     = "handover_newer"
	CodeHandoverRetry     = "handover_retry_required"
)

// LiveHandoverFormat identifies the entire bidirectional state contract:
// SQLite stores, runtime and tmux recovery, and local clients of the relay.
type LiveHandoverFormat string

const LiveHandoverFormatV1 LiveHandoverFormat = "relay-state.v1"

// CompatibleWith requires a known format on both sides. Identical unknown
// strings and an omitted format carry no evidence of compatibility.
func (f LiveHandoverFormat) CompatibleWith(other LiveHandoverFormat) bool {
	return f == LiveHandoverFormatV1 && other == f
}

// RelayArtifact identifies an executable. The release label is for release
// ordering and lookup in the install store, and the digest identifies bytes.
type RelayArtifact struct {
	Software string `json:"software"`
	Build    string `json:"build"`
}

const RelaySoftwarePrefix = "lunar-relay/"

var relayReleaseLabel = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+-]{0,63}$`)

// ValidRelayRelease reports whether version can name an installed release.
func ValidRelayRelease(version string) bool { return relayReleaseLabel.MatchString(version) }

func (a RelayArtifact) Valid() bool {
	version, prefixed := strings.CutPrefix(a.Software, RelaySoftwarePrefix)
	return prefixed && ValidRelayRelease(version) && lowerHex(a.Build, 32)
}

func lowerHex(value string, size int) bool {
	if len(value) != 2*size || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// CheckLiveHandoverCompatibility is the shared admission policy. The controller
// uses the negotiated source capability and status, and locally verified
// target metadata. The source uses its own metadata and verifies the installed
// target separately before reserving anything.
func CheckLiveHandoverCompatibility(sourceCapable bool, source, target RelayArtifact, sourceFormat, targetFormat LiveHandoverFormat) error {
	switch {
	case !sourceCapable:
		return Errorf(CodeUnsupportedOp, NotApplied, "source does not support live handover")
	case !source.Valid() || !target.Valid():
		return Errorf(CodeHandoverIdentity, NotApplied, "source or target artifact is unknown")
	case source.Build == target.Build:
		return Errorf(CodeHandoverSameBuild, NotApplied, "the target executable is already running")
	case NewerRelayRelease(source.Software, strings.TrimPrefix(target.Software, RelaySoftwarePrefix)):
		return Errorf(CodeHandoverNewer, NotApplied, "the running release is newer")
	case !sourceFormat.CompatibleWith(targetFormat):
		return Errorf(CodeHandoverFormat, NotApplied, "bidirectional state compatibility is unknown")
	}
	return nil
}

// NewerRelayRelease reports whether software names a release after version, which this Lunar
// must not replace: it does not know what that one records. Development
// versions have no order.
func NewerRelayRelease(software, version string) bool {
	a, ok := numbers(strings.TrimPrefix(software, RelaySoftwarePrefix))
	b, ok2 := numbers(version)
	if !ok || !ok2 {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

func numbers(version string) (n [3]int, ok bool) {
	version, _, _ = strings.Cut(version, "+")
	version, _, _ = strings.Cut(version, "-")
	parts := strings.Split(version, ".")
	if len(parts) != len(n) {
		return n, false
	}
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 {
			return n, false
		}
		n[i] = v
	}
	return n, true
}

type LiveHandoverSupervisor struct {
	Identity Identity      `json:"identity"`
	Instance string        `json:"instance"`
	Artifact RelayArtifact `json:"artifact"`
}

// LiveHandoverKey binds every request and result to one attempt. Attempt is
// a fresh random 128-bit ID in lowercase hex. It is a correlation ID.
type LiveHandoverKey struct {
	Attempt string                 `json:"attempt"`
	Source  LiveHandoverSupervisor `json:"source"`
	Target  RelayArtifact          `json:"target"`
	Format  LiveHandoverFormat     `json:"format"`
}

// CheckSource compares the prepare binding with the actual serving process.
func (k LiveHandoverKey) CheckSource(source LiveHandoverSupervisor) error {
	if k.Source != source {
		return Errorf(CodeHandoverIdentity, NotApplied, "source supervisor does not match")
	}
	return nil
}

type LiveHandoverAction string

const (
	LiveHandoverPrepare LiveHandoverAction = "prepare"
	LiveHandoverRelease LiveHandoverAction = "release"
	LiveHandoverCancel  LiveHandoverAction = "cancel"
	LiveHandoverStatus  LiveHandoverAction = "status"
	LiveHandoverConfirm LiveHandoverAction = "confirm"

	MaxLiveHandoverPreparation = 2 * time.Minute
)

// LiveHandoverArgs uses Key.Attempt for durable correlation. Call.Run and
// Call.Operation are omitted. Deadline is the source-clock expiry requested
// by prepare and is absent for the other actions.
type LiveHandoverArgs struct {
	Action   LiveHandoverAction `json:"action"`
	Key      LiveHandoverKey    `json:"key"`
	Deadline *time.Time         `json:"deadline,omitempty"`
	// RetryFailed is set on prepare only for an explicit retry after rollback.
	RetryFailed bool `json:"retryFailed,omitempty"`
}

// ParseLiveHandover checks the wire shape before a handler may examine or
// change a reservation. A target is named only by its verified artifact ID.
func ParseLiveHandover(call Call) (LiveHandoverArgs, error) {
	var args LiveHandoverArgs
	if call.Op != OpLiveHandover || call.Run != nil || call.Operation != "" || !isObject(call.Args) {
		return args, Errorf(CodeInvalidArgs, NotApplied, "invalid live handover call")
	}
	d := json.NewDecoder(bytes.NewReader(call.Args))
	d.DisallowUnknownFields()
	if err := d.Decode(&args); err != nil {
		return args, Errorf(CodeInvalidArgs, NotApplied, "invalid live handover arguments")
	}
	key := args.Key
	switch {
	case !lowerHex(key.Attempt, 16), key.Source.Identity.validate() != nil,
		ValidID(key.Source.Instance) != nil, !key.Source.Artifact.Valid(), !key.Target.Valid(),
		validText("format", string(key.Format), 128) != nil:
		return args, Errorf(CodeInvalidArgs, NotApplied, "invalid live handover binding")
	}
	switch args.Action {
	case LiveHandoverPrepare:
		if args.Deadline != nil && !args.Deadline.IsZero() {
			return args, nil
		}
	case LiveHandoverRelease, LiveHandoverCancel, LiveHandoverStatus, LiveHandoverConfirm:
		if args.Deadline == nil && !args.RetryFailed {
			return args, nil
		}
	}
	return args, Errorf(CodeInvalidArgs, NotApplied, "invalid live handover action or deadline")
}

func (a LiveHandoverArgs) CheckPreparationDeadline(now time.Time) error {
	if a.Action != LiveHandoverPrepare || a.Deadline == nil || a.Deadline.After(now.Add(MaxLiveHandoverPreparation)) {
		return Errorf(CodeInvalidArgs, NotApplied, "invalid live handover deadline")
	}
	if !a.Deadline.After(now) {
		return Errorf(CodeHandoverExpired, NotApplied, "live handover deadline expired")
	}
	return nil
}

// LiveHandoverReservation is the binding of a prepared attempt. The handler
// supplies connection ownership and calls CheckMutation under the same lock
// that admits work and changes the phase.
type LiveHandoverReservation struct {
	Key      LiveHandoverKey
	Deadline time.Time
}

// CheckMutation checks a parsed prepare retry, release, or cancel against a
// currently prepared attempt. Status is read-only and uses the recorded key.
func (r LiveHandoverReservation) CheckMutation(a LiveHandoverArgs, owner bool, now time.Time) error {
	switch {
	case a.Action != LiveHandoverPrepare && a.Action != LiveHandoverRelease && a.Action != LiveHandoverCancel:
		return Errorf(CodeInvalidArgs, NotApplied, "invalid handover mutation")
	case a.Key.Attempt != r.Key.Attempt:
		if a.Action == LiveHandoverPrepare {
			return Errorf(CodeBusy, NotApplied, "another handover is prepared")
		}
		return Errorf(CodeHandoverStale, NotApplied, "attempt does not match the reservation")
	case a.Key != r.Key:
		return Errorf(CodeHandoverIdentity, NotApplied, "attempt binding changed")
	case !owner:
		return Errorf(CodeBusy, NotApplied, "another controller owns the reservation")
	case !now.Before(r.Deadline):
		return Errorf(CodeHandoverExpired, NotApplied, "live handover deadline expired")
	case a.Action == LiveHandoverPrepare && (a.Deadline == nil || !a.Deadline.Equal(r.Deadline)):
		return Errorf(CodeInvalidArgs, NotApplied, "prepare retry changed the deadline")
	}
	return nil
}

type LiveHandoverPhase string

const (
	LiveHandoverPrepared         LiveHandoverPhase = "prepared"
	LiveHandoverReleased         LiveHandoverPhase = "released"
	LiveHandoverRecovered        LiveHandoverPhase = "recovered"
	LiveHandoverStartingTarget   LiveHandoverPhase = "starting_target"
	LiveHandoverStartingSource   LiveHandoverPhase = "starting_source"
	LiveHandoverRestarting       LiveHandoverPhase = "restarting"
	LiveHandoverRecoveryRequired LiveHandoverPhase = "recovery_required"
	LiveHandoverCancelled        LiveHandoverPhase = "cancelled"
	LiveHandoverExpired          LiveHandoverPhase = "expired"
	LiveHandoverRolledBack       LiveHandoverPhase = "rolled_back"
	LiveHandoverBlocked          LiveHandoverPhase = "blocked"
)

// LiveHandoverResult is returned as Reply.Result. Holder names the confirmed
// supervisor in recovered and rolled_back, and records the previous holder
// during a restart of that build. Deadline echoes prepare's
// accepted expiry in every result for the attempt.
type LiveHandoverResult struct {
	Key          LiveHandoverKey         `json:"key"`
	Phase        LiveHandoverPhase       `json:"phase"`
	Deadline     time.Time               `json:"deadline"`
	Holder       *LiveHandoverSupervisor `json:"holder,omitempty"`
	State        string                  `json:"state,omitempty"`
	Acknowledged bool                    `json:"acknowledged,omitempty"`
	Restarted    bool                    `json:"restarted,omitempty"`
}

// ConfirmsRecovery requires the exact attempt and target on a fresh process
// of the same namespace. The controller obtains holder from the negotiated
// peer and relay.status, independently of the recorded result.
func (r LiveHandoverResult) ConfirmsRecovery(key LiveHandoverKey, holder LiveHandoverSupervisor) bool {
	return r.Phase == LiveHandoverRecovered && holder.Artifact == key.Target && r.matchesHolder(key, holder)
}

// ConfirmsRollback verifies that a fresh instance of the source recovered.
func (r LiveHandoverResult) ConfirmsRollback(key LiveHandoverKey, holder LiveHandoverSupervisor) bool {
	return r.Phase == LiveHandoverRolledBack && holder.Artifact == key.Source.Artifact && r.matchesHolder(key, holder)
}

func (r LiveHandoverResult) matchesHolder(key LiveHandoverKey, holder LiveHandoverSupervisor) bool {
	return r.Key == key && r.Holder != nil && *r.Holder == holder && holder.Identity == key.Source.Identity &&
		ValidID(holder.Instance) == nil && holder.Instance != key.Source.Instance
}
