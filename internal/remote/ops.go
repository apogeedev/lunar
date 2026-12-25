package remote

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Operations a relay serves in protocol version 1. A relay answers any other
// Op with CodeUnsupportedOp and a NotApplied outcome, so a controller may try
// a newer one and fall back. Capabilities announce optional behavior within a
// version.
const (
	// OpStatus describes the relay and its runs. Args: none. Result: Status.
	OpStatus = "relay.status"
	// OpLaunch starts a run. Call.Operation is required, and Call.Run names
	// the run and its first generation. Args: LaunchArgs. Result: RunStatus,
	// or a Pending reply while the process is starting.
	OpLaunch = "run.launch"
	// OpOperation asks for the outcome of an earlier call by its Operation ID,
	// as after a cancellation or a transport failure. Args: OperationArgs. The
	// answer is the operation's own: its reply, a Pending reply while it runs,
	// or its error; CodeNotFound with NotApplied means it never arrived.
	OpOperation = "operation.status"
	// OpSubscribe starts streaming a run generation's events from after a
	// cursor. It is answered at once with an empty Reply; Batches then follow
	// on the connection until the run generation ends or the connection does.
	// A run generation is subscribed to once per connection. A relay that can
	// no longer send its next event closes the connection rather than skip it,
	// and answers the next subscription with the reason. Args: SubscribeArgs.
	OpSubscribe = "run.subscribe"
	// OpStop ends a run. Call.Operation is required. Args: none. Result:
	// RunStatus.
	OpStop = "run.stop"
)

// BoundStopOperation names a durable stop by its original launch operation.
// Such stops are acknowledged when journaled and check the launch binding
// again when recovered by a new relay process.
func BoundStopOperation(launch string) string { return "end-" + launch }

func StopLaunch(operation string) (string, bool) {
	if !strings.HasPrefix(operation, "end-launch-") {
		return "", false
	}
	return strings.TrimPrefix(operation, "end-"), true
}

// Handover, announced by CapabilityHandover, replaces a relay process by one
// of another version.
const (
	// CapabilityHandover is advertised by a relay that serves OpHandover.
	CapabilityHandover = "handover.v1"
	// OpHandover asks the relay to make way for the next one to be started,
	// typically by an upgraded binary. Args: none. Result: none.
	//
	// The relay agrees only when nothing would be interrupted: it has no live
	// work, no unsettled operation and no other controller. Otherwise it
	// answers CodeBusy with NotApplied, and goes on as before. Once it agreed
	// the caller closes the connection, on which the relay exits; whoever
	// attaches next starts and reaches the new one. Every record stays on disk.
	OpHandover         = "relay.handover"
	OpQuiesceUninstall = "relay.quiesce_uninstall"
)

const (
	CapabilityContinuation = "continuation.v1"
	OpCheckContinuation    = "run.check_continuation"
	CodeNoSession          = "no_session"
	CodeNoFork             = "no_fork"
	CodePendingContext     = "pending_context"
)

// ContinuationSource binds a continuation to one launch in the relay's store.
type ContinuationSource struct {
	Run       RunRef `json:"run"`
	Operation string `json:"operation"`
	Session   string `json:"session,omitempty"`
}

type ContinuationArgs struct {
	Source  ContinuationSource `json:"source"`
	Cwd     string             `json:"cwd"`
	Runtime string             `json:"runtime"`
	Start   string             `json:"start"`
}

// LaunchArgs are what a run is started with. The relay builds the process
// itself from these fields, never by passing them to a shell.
type LaunchArgs struct {
	// Cwd is the remote working directory: a path on the relay's machine,
	// never one on the controller's.
	Cwd     string `json:"cwd"`
	Runtime string `json:"runtime"`
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	// Mode is the permission mode, "auto" or "yolo". It is required and stays
	// the run's own for good.
	Mode string `json:"mode,omitempty"`
	// Empty Start means fresh. Continuations use an empty prompt.
	Start    string              `json:"start,omitempty"`
	Source   *ContinuationSource `json:"source,omitempty"`
	Standing string              `json:"standing,omitempty"`
	// System is Lunar's context for the agent, which may be empty, and Prompt
	// the user's first message. A retry must carry the same text.
	System string `json:"system,omitempty"`
	Prompt string `json:"prompt"`
	// Options are the runtime's own settings, which the protocol carries
	// without reading.
	Options json.RawMessage `json:"options,omitempty"`
}

// OperationArgs name an earlier call.
type OperationArgs struct {
	Operation string `json:"operation"`
}

// SubscribeArgs say where to resume a run generation's events. An empty After
// starts from its first event. After acknowledges what comes before it, as an
// Ack that was lost would have, so it must be a cursor stored with its events.
type SubscribeArgs struct {
	After string `json:"after,omitempty"`
}

// CapabilityRuns is advertised by a relay that can run agents: one that serves
// OpLaunch and OpStop.
const CapabilityRuns = "runs.v1"

// Run states a relay reports.
const (
	RunStarting = "starting"
	RunReady    = "ready"
	RunEnded    = "ended"
)

// RunStatus is what a relay knows of one run.
type RunStatus struct {
	Run   RunRef `json:"run"`
	State string `json:"state"`
	// Operation is the launch's operation ID.
	Operation string `json:"operation"`
	// EndReason is set once ended, as runs.EndReason.
	EndReason string `json:"endReason,omitempty"`
	// Disconnected means the relay cannot tell now whether the run is alive, as
	// when its pane is gone and its process is not. The run has not ended.
	Disconnected bool `json:"disconnected,omitempty"`
	// Kickoff is how far delivery of the first message has got, as
	// runs.Delivery.
	Kickoff string `json:"kickoff,omitempty"`
	// LastSeq is the run generation's last event.
	LastSeq uint64 `json:"lastSeq"`
	// Complete means that LastSeq is final. A run that has just ended may still
	// have events to be recorded.
	Complete bool `json:"complete,omitempty"`
	// PendingNotes is how many notes of the run's agent wait to be sent with
	// OpBoardNote. The controller refuses them once it has recorded the run's end.
	PendingNotes int `json:"pendingNotes,omitempty"`
	// AcceptsInput means that the agent waits for its next message, so that
	// OpInput is worth calling. The relay looks again before it writes anything.
	AcceptsInput bool `json:"acceptsInput,omitempty"`
	// Input is the latest message taken by OpInput, if any.
	Input *InputStatus `json:"input,omitempty"`
	// RuntimeSession is the runtime's own session ID, once known.
	RuntimeSession string `json:"runtimeSession,omitempty"`
	// Prompts are what a live run waits for the user with. A relay without
	// CapabilityInteraction leaves them out.
	Prompts Prompts `json:"prompts,omitzero"`
}

// Follow-ups, announced by CapabilityInput. The controller keeps the queue, and
// hands over one message at a time when the run accepts it.
const (
	// CapabilityInput is advertised by a relay that serves OpInput and
	// OpInputVoid.
	CapabilityInput = "input.v1"
	// OpInput writes one message to a run that waits for it. Call.Operation is
	// required and names this attempt for good. Args: InputArgs. Result:
	// InputStatus, once the message was written or may have been, or a Pending
	// reply before. A message is never written twice, nor kept for later: if the
	// run is not waiting for one the answer is CodeNotReady, whose outcome is
	// Failed, so that no copy of the call can take effect afterwards.
	OpInput = "run.input"
	// OpInputVoid finds out what became of an OpInput whose answer was lost, and
	// makes sure that one which has not arrived never takes effect.
	// Call.Operation is that of the OpInput. Args: none. The answer is that
	// operation's own, as OpOperation gives it, or CodeCancelled with Failed if it
	// never arrived.
	OpInputVoid = "run.input.void"
)

// InputArgs are a message for a run.
type InputArgs struct {
	Text string `json:"text"`
}

// InputStatus is how far a message has got.
type InputStatus struct {
	// Operation is that of the OpInput.
	Operation string `json:"operation"`
	// State is as runs.Delivery: sending, delivered, unknown or failed.
	State string `json:"state"`
	// Error says why, for unknown and failed, as the errors of a local input.
	Error string `json:"error,omitempty"`
	// Ack is the SourceKey of the event that shows a delivered message.
	Ack string `json:"ack,omitempty"`
}

// Status describes a relay.
type Status struct {
	Instance string `json:"instance"`
	Software string `json:"software,omitempty"`
	// Build is the SHA-256 of the relay's executable, in lowercase hex. Two
	// builds can have the same version during development. It is empty when the
	// relay cannot tell.
	Build string      `json:"build,omitempty"`
	Runs  []RunStatus `json:"runs"`
	// Storage is the state of the relay's record of events. An older relay
	// leaves it out.
	Storage *Storage `json:"storage,omitempty"`
	// HandoverFormat is set only by relays that support the live contract.
	HandoverFormat LiveHandoverFormat `json:"handoverFormat,omitempty"`
	// LiveHandover locates an unresolved reservation after controller restart.
	LiveHandover *LiveHandoverResult `json:"liveHandover,omitempty"`
}

// States of a relay's storage.
const (
	StorageOK = "ok"
	// StorageLowDisk means new events are refused until there is more room.
	// Those already recorded are kept.
	StorageLowDisk = "low_disk"
	// StorageFailed means the last write failed, or the record cannot be read.
	StorageFailed = "failed"
)

// Storage says whether a relay can record events.
type Storage struct {
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
	// Since is when writes began to fail, if they have.
	Since *time.Time `json:"since,omitempty"`
	// Unacked counts the events kept for a controller to store.
	Unacked uint64 `json:"unacked"`
}

// Path operations, announced by CapabilityPaths. They inspect and complete
// directories under the connected user's home with Linux path semantics. The
// relay never expands, globs or runs anything: every string is data.
const (
	// CapabilityPaths is advertised by a relay that serves OpPathInspect and
	// OpPathComplete.
	CapabilityPaths = "paths.v1"
	// OpPathInspect validates one directory. Args: PathArgs. Result: PathInfo.
	OpPathInspect = "path.inspect"
	// OpPathComplete lists directory-only suggestions for a prefix. Args:
	// PathArgs. Result: PathSuggestions.
	OpPathComplete = "path.complete"
)

// PathArgs name a directory as sshtarget.Dir does: Base is "/" or "~", Rel the
// slash-separated path below it (".." allowed, resolved by the relay).
type PathArgs struct {
	Base string `json:"base"`
	Rel  string `json:"rel"`
	// Limit bounds the suggestions returned; the relay applies its own cap.
	Limit int `json:"limit,omitempty"`
}

// Path states reported by OpPathInspect, distinct so the UI can say why.
const (
	PathOK           = "ok"
	PathAbsent       = "absent"
	PathNotDirectory = "not_directory"
	PathInaccessible = "inaccessible"
	PathInvalid      = "invalid"
)

// PathInfo is the verdict on one directory. Canonical is the symlink-resolved
// absolute working directory, set only when State is PathOK.
type PathInfo struct {
	State     string `json:"state"`
	Canonical string `json:"canonical,omitempty"`
}

// PathSuggestions are directory names (not paths) under the parent of the
// typed prefix, bounded and sorted.
type PathSuggestions struct {
	Names     []string `json:"names"`
	Truncated bool     `json:"truncated,omitempty"`
}

// Board access, announced by CapabilityBoard, lets the agents of a relay use the
// board of the profile it belongs to. The relay asks it of the controller, as it
// does OpBoardContext and OpBoardNote, and nothing else. The controller decides on each call whether the run may; the
// relay says only which run asks.
const (
	// CapabilityBoard is advertised by a controller that serves OpBoard, and by a
	// relay that gives its agents a bdd command that uses it.
	CapabilityBoard = "board.v1"
	// OpBoard runs one bdd command on the board. Call.Operation is required and
	// new for each command, and Call.Run names the run that asks. Args:
	// BoardArgs. Result: BoardResult, also of a command that failed. An error
	// with NotApplied means that nothing was run. The relay never repeats a call
	// that may have arrived, and a repeated Operation is not run again: it is
	// CodeOperationReused.
	OpBoard = "board.run"

	// Limits of one command, in bytes. In JSON it then fits MaxFrameLimit.
	MaxBoardArgs   = 256 << 10 // the arguments together
	MaxBoardArgc   = 1024      // how many arguments
	MaxBoardInput  = 8 << 20   // stdin
	MaxBoardOutput = 8 << 20   // stdout and stderr together
)

// BoardArgs is a bdd command: the arguments after its name, and its stdin.
type BoardArgs struct {
	Args []string `json:"args"`
	// Stdin is nil if it was not read, which is not the same as empty. Only bdd
	// knows which commands read it: one that does is then refused with
	// CodeInputNeeded.
	Stdin []byte `json:"stdin"`
}

// Validate checks a against the limits.
func (a BoardArgs) Validate() error {
	size := 0
	for _, arg := range a.Args {
		if !utf8.ValidString(arg) {
			return errors.New("an argument is not valid UTF-8")
		}
		size += len(arg)
	}
	switch {
	case len(a.Args) > MaxBoardArgc:
		return fmt.Errorf("more than %d arguments", MaxBoardArgc)
	case size > MaxBoardArgs:
		return fmt.Errorf("the arguments are over %d KiB; pass long text with --stdin", MaxBoardArgs>>10)
	case len(a.Stdin) > MaxBoardInput:
		return fmt.Errorf("the input is over %d MiB", MaxBoardInput>>20)
	}
	return nil
}

// BoardResult is what a bdd command did.
type BoardResult struct {
	Exit   int    `json:"exit"`
	Stdout []byte `json:"stdout,omitempty"`
	Stderr []byte `json:"stderr,omitempty"`
}

// Board access that survives a lost connection, announced by CapabilityBoardSync.
// The relay keeps what a run needs to read of its own card, and nothing else of
// the board, and the notes the run wrote for that card until they are delivered.
const (
	// CapabilityBoardSync is advertised by a controller that serves
	// OpBoardContext and OpBoardNote.
	CapabilityBoardSync = "board.sync.v1"
	// OpBoardContext reads what the relay may keep for Call.Run. Args: none.
	// Result: BoardContext.
	OpBoardContext = "board.context"
	// OpBoardNote adds a note to the card of Call.Run. Args: BoardNote. Result:
	// BoardResult, as of the bdd command. Call.Operation is durable: unlike
	// OpBoard, a call whose outcome is not known is sent again, by any process and
	// at any time, and the note is added once. A refusal of a queued note is for
	// good, whatever is asked later, if its code is CodeNotAuthorized,
	// CodeNotFound (the card is gone) or CodeInvalidArgs.
	OpBoardNote = "board.note"

	// MaxBoardContext bounds the outputs of a BoardContext together, in bytes.
	MaxBoardContext = 8 << 20
)

// BoardContext is what a run needs at its start and may read while offline.
type BoardContext struct {
	// Card is the run's card.
	Card string `json:"card"`
	// Removed means that the board no longer has the card. There are no Outputs.
	Removed bool          `json:"removed,omitempty"`
	Outputs []BoardOutput `json:"outputs,omitempty"`
}

// BoardOutput is what a bdd command that succeeded printed.
type BoardOutput struct {
	Args   []string `json:"args"`
	Stdout []byte   `json:"stdout"`
}

// BoardNote is a note for the card of the run that sends it.
type BoardNote struct {
	// Card is the card the run meant, which must be its own.
	Card string `json:"card"`
	Body []byte `json:"body"`
	// JSON asks for the output that --json gives. It is not part of the note.
	JSON bool `json:"json,omitempty"`
	// Queued is when the run wrote the note, if it is no longer waiting for the
	// answer. What becomes of it is then the user's to know as well.
	Queued *time.Time `json:"queued,omitempty"`
}

// Validate checks n against the limits.
func (n BoardNote) Validate() error {
	switch {
	case n.Card == "":
		return errors.New("a note needs a card")
	case len(n.Body) > MaxBoardInput:
		return fmt.Errorf("the note is over %d MiB", MaxBoardInput>>20)
	}
	return nil
}
