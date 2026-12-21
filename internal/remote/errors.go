package remote

import (
	"errors"
	"fmt"
)

// Codes carried by Reject, Error and Goodbye.
const (
	// Handshake.
	CodeUnsupportedVersion = "unsupported_version"
	CodeWrongProfile       = "wrong_profile"
	CodeWrongMachine       = "wrong_machine"
	CodeWrongRole          = "wrong_role"

	// Calls.
	CodeUnsupportedOp    = "unsupported_op"
	CodeInvalidArgs      = "invalid_args"
	CodeBusy             = "busy"
	CodeOperationPending = "operation_pending"
	CodeNotFound         = "not_found"
	CodeStaleGeneration  = "stale_generation"
	CodeCancelled        = "cancelled"
	CodeFailed           = "failed"

	// Launches.

	// CodeUnsupportedRuntime is a runtime this relay cannot run.
	CodeUnsupportedRuntime = "unsupported_runtime"
	// CodeInvalidDirectory is a working directory that is missing, cannot be
	// entered and listed, or is not the canonical path of one.
	CodeInvalidDirectory = "invalid_directory"
	// CodeUnsupportedInput is a first message the runtime would change.
	CodeUnsupportedInput = "unsupported_input"
	// CodeMissingTool means the machine lacks a program the relay needs, tmux.
	CodeMissingTool = "missing_tool"
	// CodeLaunchFailed means the run was recorded but its process never started.
	CodeLaunchFailed = "launch_failed"
	// CodeRunExists refuses to launch a run ID that another operation launched.
	CodeRunExists = "run_exists"
	// CodeOperationReused is an operation ID used before for another request.
	// That request's outcome is what operation.status answers.
	CodeOperationReused = "operation_reused"

	// CodeNotReady refuses a message to a run that does not wait for one.
	// Nothing was written.
	CodeNotReady = "not_ready"

	// Decisions of the user.

	// CodeStale refuses a decision on a dialog, request or turn that is not the
	// current one.
	CodeStale = "stale"
	// CodeNotSent refuses one that the screen did not allow to be written.
	CodeNotSent = "not_sent"
	// CodeQueued refuses an interrupt because a follow-up is waiting.
	CodeQueued = "queued"
	// CodeUnconfirmed, with the outcome Failed, means that something may have been
	// written and that its effect will not be known from this operation.
	CodeUnconfirmed = "unconfirmed"
	// CodeWithdrawn, with the outcome Failed, is an operation that never arrived
	// before OpWithdraw did. It had no effect and never will.
	CodeWithdrawn = "withdrawn"

	// Board access.

	// CodeNotAuthorized refuses a run that may not use the board, or no longer.
	CodeNotAuthorized = "not_authorized"
	// CodeInputNeeded means that the command reads stdin, which the call did not
	// carry. Nothing was done: the command is asked for again with it.
	CodeInputNeeded = "input_needed"

	// Event streams.

	// CodeHistoryGone refuses a cursor whose following events were already
	// acknowledged and deleted: the subscriber must have a later cursor.
	CodeHistoryGone = "history_gone"
	// CodeUnknownCursor refuses a cursor this relay's record did not give, as
	// after the relay's state was lost.
	CodeUnknownCursor = "unknown_cursor"
	// CodeEventTooLarge means the next event does not fit the negotiated frame
	// limit.
	CodeEventTooLarge = "event_too_large"
	// CodeStorage means the relay cannot read or write its own record.
	CodeStorage = "storage_failed"

	// Connection.
	CodeMalformed = "malformed"
	CodeClosing   = "closing"
)

var (
	// ErrUnsupportedVersion means the two sides share no protocol or framing
	// version. Retrying does not help; one side must be updated.
	ErrUnsupportedVersion = errors.New("no protocol version in common with the peer")
	// ErrWrongProfile means the relay reached belongs to another profile
	// installation, or to another machine record.
	ErrWrongProfile = errors.New("the relay belongs to another profile or machine")
	// ErrOutcomeUnknown is a call whose effect cannot be known from this
	// connection: it was cancelled after being sent, or the transport failed
	// first. Ask for it again by its operation ID.
	ErrOutcomeUnknown = errors.New("the outcome of the call is unknown")
	// ErrClosed is the use of a connection after it ended.
	ErrClosed = errors.New("relay connection is closed")
)

// HandshakeError is a refused handshake, from either side.
type HandshakeError struct {
	Code    string
	Message string
	// Min and Max are the peer's protocol versions, when it said.
	Min, Max int
}

func (e *HandshakeError) Error() string {
	s := "relay handshake refused: " + e.Code
	if e.Message != "" {
		s += ": " + e.Message
	}
	if e.Max > 0 {
		s += fmt.Sprintf(" (peer speaks versions %d to %d)", e.Min, e.Max)
	}
	return s
}

func (e *HandshakeError) Is(target error) bool {
	switch target {
	case ErrUnsupportedVersion:
		return e.Code == CodeUnsupportedVersion
	case ErrWrongProfile:
		return e.Code == CodeWrongProfile || e.Code == CodeWrongMachine
	case ErrMalformed:
		return e.Code == CodeMalformed || e.Code == CodeWrongRole
	}
	return false
}

// Outcome says what a failed call did.
type Outcome string

const (
	// NotApplied means the call certainly had no effect: it may be retried.
	NotApplied Outcome = "not_applied"
	// Failed means the operation ran and ended in failure. It is terminal.
	Failed Outcome = "failed"
	// Unknown means the call may or may not have taken effect.
	Unknown Outcome = "unknown"
	// StillPending means the operation is still in progress under its ID.
	StillPending Outcome = "pending"
)

// Error is the body of an error message, and the error a call returns for it.
type Error struct {
	Code    string  `json:"code"`
	Message string  `json:"message,omitempty"`
	Outcome Outcome `json:"outcome"`
}

func (e *Error) Error() string {
	s := "relay call failed: " + e.Code
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s + " (" + string(e.Outcome) + ")"
}

func (e *Error) Is(target error) bool {
	return target == ErrOutcomeUnknown && e.Outcome == Unknown
}

// Errorf makes an Error for a Handler to return.
func Errorf(code string, outcome Outcome, format string, args ...any) *Error {
	return &Error{Code: code, Outcome: outcome, Message: fmt.Sprintf(format, args...)}
}

func (e *Error) validate() error {
	if e.Code == "" || len(e.Code) > maxCodeLen {
		return fmt.Errorf("error code must be 1 to %d bytes", maxCodeLen)
	}
	if len(e.Message) > maxMessageLen {
		return fmt.Errorf("error message longer than %d bytes", maxMessageLen)
	}
	switch e.Outcome {
	case NotApplied, Failed, Unknown, StillPending:
		return nil
	}
	return fmt.Errorf("unknown outcome %q", e.Outcome)
}
