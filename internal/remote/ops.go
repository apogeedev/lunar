package remote

import "encoding/json"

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
	// Args: SubscribeArgs.
	OpSubscribe = "run.subscribe"
	// OpStop ends a run. Call.Operation is required. Args: none. Result:
	// RunStatus.
	OpStop = "run.stop"
)

// LaunchArgs are what a run is started with. The relay builds the process
// itself from these fields, never by passing them to a shell.
type LaunchArgs struct {
	// Cwd is the remote working directory: a path on the relay's machine,
	// never one on the controller's.
	Cwd     string `json:"cwd"`
	Runtime string `json:"runtime"`
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	Mode    string `json:"mode,omitempty"`
	// Start says what the session begins from, as runs.StartMode does.
	Start string `json:"start,omitempty"`
	// Options are the runtime's own settings, which the protocol carries
	// without reading.
	Options json.RawMessage `json:"options,omitempty"`
}

// OperationArgs name an earlier call.
type OperationArgs struct {
	Operation string `json:"operation"`
}

// SubscribeArgs say where to resume a run generation's events. An empty After
// starts from its first event.
type SubscribeArgs struct {
	After string `json:"after,omitempty"`
}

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
	// LastSeq is the run generation's last event.
	LastSeq uint64 `json:"lastSeq"`
	// RuntimeSession is the runtime's own session ID, once known.
	RuntimeSession string `json:"runtimeSession,omitempty"`
}

// Status describes a relay.
type Status struct {
	Instance string      `json:"instance"`
	Software string      `json:"software,omitempty"`
	Runs     []RunStatus `json:"runs"`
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
