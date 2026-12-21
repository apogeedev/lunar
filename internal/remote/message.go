// Package remote is the versioned protocol between Lunar's local controller and
// the relay it runs on a Linux machine over SSH. It is shared by both ends and
// holds nothing specific to the desktop app, SSH or a runtime.
//
// A connection is a byte stream, such as an SSH session's stdin and stdout. Each
// direction begins with Preface and then carries length-prefixed JSON frames,
// each one Message. The controller opens with Hello; the relay answers Welcome,
// or Reject and closes. After that either side may Call the other, stream event
// Batches, Ack what it has stored and Cancel its own calls. See
// docs/SSH_RELAY_PROTOCOL.md for the lifecycle and compatibility rules.
//
// Nothing received is ever run as a command: operations are names looked up in
// a Handler's own table, and every string a peer sends is data.
package remote

import (
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"
)

// Protocol versions this build speaks. A new version is added for any change a
// peer of an older one would misread; fields a peer may ignore need none.
const (
	MinProtocol = 1
	MaxProtocol = 1
)

// Type is a message's kind.
type Type string

const (
	TypeHello   Type = "hello"
	TypeWelcome Type = "welcome"
	TypeReject  Type = "reject"
	TypeCall    Type = "call"
	TypeReply   Type = "reply"
	TypeError   Type = "error"
	TypeCancel  Type = "cancel"
	TypeEvents  Type = "events"
	TypeAck     Type = "ack"
	TypeGoodbye Type = "goodbye"
)

// Message is one frame. ID names the call a call, reply, error or cancel is
// about; Body is the kind's own struct.
type Message struct {
	Type Type            `json:"type"`
	ID   string          `json:"id,omitempty"`
	Body json.RawMessage `json:"body,omitempty"`
}

// Role is which end of a connection a side is.
type Role string

const (
	// Controller is Lunar on the user's computer. It opens the connection.
	Controller Role = "controller"
	// Relay is the supervisor on the remote machine.
	Relay Role = "relay"
)

// Identity names the relay a connection is for: there is one per profile
// installation and machine. Both are opaque IDs that Lunar assigns locally.
type Identity struct {
	// Installation is the profile installation's ID.
	Installation string `json:"installation"`
	// Machine is the ID of the SSH machine record in that profile.
	Machine string `json:"machine"`
}

func (i Identity) validate() error {
	if err := ValidID(i.Installation); err != nil {
		return fmt.Errorf("installation: %w", err)
	}
	if err := ValidID(i.Machine); err != nil {
		return fmt.Errorf("machine: %w", err)
	}
	return nil
}

// RunRef names one run on a relay. Generation counts the bindings of the run's
// process to the relay, starting at 1, so that a reply or an event from an
// earlier binding is never taken for the current one's.
type RunRef struct {
	Run        string `json:"run"`
	Generation uint64 `json:"generation"`
}

func (r RunRef) validate() error {
	if err := ValidID(r.Run); err != nil {
		return fmt.Errorf("run: %w", err)
	}
	if r.Generation == 0 {
		return errors.New("run generation must be at least 1")
	}
	return nil
}

// LaunchIdentity is everything that names one launch across Lunar's history
// and the relay: whose relay, which run and binding, and the operation that
// asked for it. It is the key a reservation is correlated by after a link
// failure.
type LaunchIdentity struct {
	Identity
	RunRef
	// Operation is the controller's ID for the launch request. Asking again
	// with the same Operation never starts a second run.
	Operation string `json:"operation"`
}

// Validate reports whether every part is present and well formed.
func (l LaunchIdentity) Validate() error {
	if err := l.Identity.validate(); err != nil {
		return err
	}
	if err := l.RunRef.validate(); err != nil {
		return err
	}
	if err := ValidID(l.Operation); err != nil {
		return fmt.Errorf("operation: %w", err)
	}
	return nil
}

// MaxIDLen is the longest ID accepted.
const MaxIDLen = 128

// ValidID accepts the IDs this protocol carries: 1 to MaxIDLen ASCII letters,
// digits, '_' or '-', not starting with a '-'. They need no quoting in a file
// name or a command argument. They hold neither ':' nor '.', which tmux reads
// as separators in a target, so an ID used whole as a tmux session name can be
// targeted exactly as "=" + ID. A name joined from several IDs, or made unique
// by a prefix, is the caller's to keep free of collisions.
func ValidID(s string) error {
	if s == "" {
		return errors.New("empty ID")
	}
	if len(s) > MaxIDLen {
		return fmt.Errorf("ID longer than %d bytes", MaxIDLen)
	}
	if s[0] == '-' {
		return errors.New("ID starts with '-'")
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
		if !ok {
			return fmt.Errorf("ID has a byte 0x%02x that is not allowed", c)
		}
	}
	return nil
}

// Limits bound what a side accepts. Each side advertises its own, and both use
// the lower of each pair.
type Limits struct {
	// MaxFrame is the largest frame body, in bytes.
	MaxFrame int `json:"maxFrame"`
	// MaxCalls is how many calls may be in flight towards a side at once.
	MaxCalls int `json:"maxCalls"`
	// EventWindow is how many event batches may be sent and not yet
	// acknowledged.
	EventWindow int `json:"eventWindow"`
	// MaxBatch is the most events in one batch.
	MaxBatch int `json:"maxBatch"`
}

// DefaultLimits are used for any limit left at zero.
var DefaultLimits = Limits{MaxFrame: DefaultMaxFrame, MaxCalls: 16, EventWindow: 8, MaxBatch: 256}

// Hard bounds on what may be advertised.
const (
	maxCallsLimit    = 256
	maxWindowLimit   = 256
	maxBatchLimit    = 4096
	maxCapabilities  = 64
	maxSoftwareLen   = 128
	maxCodeLen       = 64
	maxMessageLen    = 4096
	maxCursorLen     = 1024
	maxKindLen       = 64
	maxSourceKeyLen  = 512
	maxOpLen         = 64
	maxCapabilityLen = 64
)

func (l Limits) withDefaults() Limits {
	if l.MaxFrame == 0 {
		l.MaxFrame = DefaultLimits.MaxFrame
	}
	if l.MaxCalls == 0 {
		l.MaxCalls = DefaultLimits.MaxCalls
	}
	if l.EventWindow == 0 {
		l.EventWindow = DefaultLimits.EventWindow
	}
	if l.MaxBatch == 0 {
		l.MaxBatch = DefaultLimits.MaxBatch
	}
	return l
}

func (l Limits) validate() error {
	switch {
	case l.MaxFrame < MinFrameLimit || l.MaxFrame > MaxFrameLimit:
		return fmt.Errorf("frame limit %d is outside %d to %d", l.MaxFrame, MinFrameLimit, MaxFrameLimit)
	case l.MaxCalls < 1 || l.MaxCalls > maxCallsLimit:
		return fmt.Errorf("call limit %d is outside 1 to %d", l.MaxCalls, maxCallsLimit)
	case l.EventWindow < 1 || l.EventWindow > maxWindowLimit:
		return fmt.Errorf("event window %d is outside 1 to %d", l.EventWindow, maxWindowLimit)
	case l.MaxBatch < 1 || l.MaxBatch > maxBatchLimit:
		return fmt.Errorf("batch limit %d is outside 1 to %d", l.MaxBatch, maxBatchLimit)
	}
	return nil
}

func (l Limits) min(o Limits) Limits {
	return Limits{
		MaxFrame:    min(l.MaxFrame, o.MaxFrame),
		MaxCalls:    min(l.MaxCalls, o.MaxCalls),
		EventWindow: min(l.EventWindow, o.EventWindow),
		MaxBatch:    min(l.MaxBatch, o.MaxBatch),
	}
}

// Hello opens a connection, from the controller.
type Hello struct {
	// Min and Max are the protocol versions the controller speaks.
	Min  int  `json:"min"`
	Max  int  `json:"max"`
	Role Role `json:"role"`
	// Identity is the relay the controller means to reach. A relay of another
	// profile or machine rejects it.
	Identity Identity `json:"identity"`
	// Software is a free-form build description, for diagnostics only.
	Software     string   `json:"software,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	Limits       Limits   `json:"limits"`
}

// Welcome accepts a Hello.
type Welcome struct {
	// Protocol is the version both sides now speak: the highest they share.
	Protocol int      `json:"protocol"`
	Role     Role     `json:"role"`
	Identity Identity `json:"identity"`
	// Instance identifies this relay process, so the controller can tell a
	// restarted relay from the one it last spoke to.
	Instance     string   `json:"instance"`
	Software     string   `json:"software,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	Limits       Limits   `json:"limits"`
}

// Reject refuses a Hello; the relay closes the connection after it.
type Reject struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
	// Min and Max are the versions the relay speaks, so the controller can
	// tell whether to update itself or the relay.
	Min int `json:"min"`
	Max int `json:"max"`
}

// Call asks the peer to perform Op. The message's ID names the call on this
// connection only; Operation names the request across connections.
type Call struct {
	Op string `json:"op"`
	// Operation, when set, is the caller's durable ID for the request. A peer
	// that already has it in flight answers CodeOperationPending; a handler
	// that keeps outcomes answers again with the first outcome.
	Operation string          `json:"operation,omitempty"`
	Run       *RunRef         `json:"run,omitempty"`
	Args      json.RawMessage `json:"args,omitempty"`
}

// Reply is a call's successful answer.
type Reply struct {
	// Pending means the operation was accepted and has not finished; its
	// outcome is asked for later by its Operation ID (see OpOperation).
	// Otherwise the operation is complete.
	Pending bool            `json:"pending,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	// Sent, if set by a Handler, is called once the reply is queued, so that
	// what it sends follows the reply. It must neither block nor use the
	// connection itself; it may start a goroutine that does.
	Sent func() `json:"-"`
}

// Event is one entry of a run's record as the relay read it. Kind and Payload
// follow package runs; Payload is a JSON object whose runtime-specific fields
// are carried as they are.
type Event struct {
	// Seq numbers the run generation's events from 1, without gaps.
	Seq       uint64          `json:"seq"`
	SourceKey string          `json:"sourceKey"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload"`
}

// Batch is a run of consecutive events of one run generation.
type Batch struct {
	Run    RunRef  `json:"run"`
	Events []Event `json:"events"`
	// Cursor is the sender's durable position after the last event: resuming
	// from it later sends nothing already in this batch.
	Cursor string `json:"cursor"`
}

// Ack tells the sender that every event of Run up to Seq is stored durably,
// so it may forget them and resume after Cursor.
type Ack struct {
	Run    RunRef `json:"run"`
	Seq    uint64 `json:"seq"`
	Cursor string `json:"cursor"`
}

// Goodbye ends a connection, with why.
type Goodbye struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

func (b Batch) validate(maxBatch int) error {
	if err := b.Run.validate(); err != nil {
		return err
	}
	if len(b.Events) == 0 {
		return errors.New("empty batch")
	}
	if len(b.Events) > maxBatch {
		return fmt.Errorf("batch of %d events, limit %d", len(b.Events), maxBatch)
	}
	if err := validText("cursor", b.Cursor, maxCursorLen); err != nil {
		return err
	}
	for i, e := range b.Events {
		if e.Seq == 0 {
			return errors.New("event seq must be at least 1")
		}
		if i > 0 && e.Seq != b.Events[i-1].Seq+1 {
			return fmt.Errorf("event seq %d does not follow %d", e.Seq, b.Events[i-1].Seq)
		}
		if err := validText("event kind", e.Kind, maxKindLen); err != nil {
			return err
		}
		if err := validText("event source key", e.SourceKey, maxSourceKeyLen); err != nil {
			return err
		}
		if !isObject(e.Payload) {
			return fmt.Errorf("event %d payload is not a JSON object", e.Seq)
		}
	}
	return nil
}

// validText checks a string the peer compares as sent: 1 to max bytes of valid
// UTF-8. JSON would replace invalid bytes with U+FFFD on the wire, so the peer
// would see, and send back, a different string. Binary tokens must be encoded
// as text (for example base64) first.
func validText(what, s string, max int) error {
	if s == "" || len(s) > max {
		return fmt.Errorf("%s must be 1 to %d bytes", what, max)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("%s is not valid UTF-8", what)
	}
	return nil
}

func isObject(raw json.RawMessage) bool {
	var v map[string]json.RawMessage
	return json.Unmarshal(raw, &v) == nil && v != nil
}

func validCapabilities(cs []string) error {
	if len(cs) > maxCapabilities {
		return fmt.Errorf("more than %d capabilities", maxCapabilities)
	}
	for _, c := range cs {
		if err := validText("capability", c, maxCapabilityLen); err != nil {
			return err
		}
	}
	return nil
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
