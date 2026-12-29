// Package launch is the controller every runtime shares: it starts a card's
// run, fresh or continuing another, waits at folder trust, delivers the kickoff and follow-ups, and carries
// interrupts, decisions and the end of a run to a runtime Adapter.
//
// It never changes a card.
package launch

import (
	"context"
	"encoding/json"

	"github.com/apogeedev/lunar/internal/runs"
)

// Terminal is the owned pane of one run; see runs.Terminal. After a Frame, Keys
// and Paste write only while the screen is still that frame, and otherwise return
// runs.ErrNotSent. A frame is text only, without colors or other attributes, and
// so is that comparison: never take a selection from anything else. Solid is the
// last frame with faint text blanked, to tell a hint in an empty input box from
// the same words typed there.
type Terminal interface {
	Frame(ctx context.Context) (string, error)
	Solid(ctx context.Context) (string, error)
	Keys(ctx context.Context, keys ...string) error
	Paste(ctx context.Context, text string) error
}

// Phase is what the current frame of a run is waiting for.
type Phase string

const (
	// Booting is anything unrecognized. Nothing is ever written to it.
	Booting Phase = "booting"
	// Trust is a recognized folder trust dialog. Never report one as Selector,
	// which takes interrupts and decisions.
	Trust Phase = "trust"
	// Composer accepts a turn, whether or not one is running. It is never a
	// trust, permission, sign-in or other selector.
	Composer Phase = "composer"
	// Selector is a dialog that takes a decision and never free input.
	Selector Phase = "selector"
	// QuestionQueue is the open async question pane.
	QuestionQueue Phase = "question_queue"
)

// TrustPrompt is a folder trust dialog as it currently looks.
type TrustPrompt struct {
	// Dir is the directory the dialog asks about.
	Dir string
	// Text is everything the dialog says, leaving out which option is
	// highlighted. A dialog with another Text or Dir is another dialog.
	Text string
	// Highlighted is the row of the frame that a textual marker, such as ">",
	// shows as highlighted, exactly as it reads there; that row of Text is
	// without the marker. Leave it empty if only styling shows the highlight:
	// such a dialog cannot be verified, and nothing is pressed on it.
	Highlighted string
	// Selected means the highlighted option is the one that trusts Dir.
	Selected bool
	// Move are keys that bring the highlight to that option.
	Move []string
	// Confirm are keys that accept the highlighted option.
	Confirm []string
}

// Record is one entry for the run's transcript; see the kinds in package runs.
type Record struct {
	// SourceKey identifies the entry in the runtime, so that reading it again
	// adds nothing.
	SourceKey string
	Kind      string
	Payload   json.RawMessage
	// Accepts is set, exactly as passed to Submit, on the record by which the
	// runtime's own structured history shows that text as received. A display
	// echo is not such proof.
	Accepts string
	// Trimmed says the runtime records a message without its leading and
	// trailing white space. Accepts is then the text as recorded, and
	// acknowledges the oldest outstanding send that reads so when trimmed.
	Trimmed bool
}

// Observation is what an adapter sees of a run.
type Observation struct {
	Phase Phase
	// Trust is set in the Trust phase.
	Trust *TrustPrompt
	// SelectorRequestID names the recorded request verified to own the
	// captured Selector frame. Leave it empty when the mapping cannot be
	// verified. The latest request record alone does not identify the frame:
	// the runtime may still be showing the previous selector.
	SelectorRequestID string
	// OffScreen names a recorded request that takes an answer only on its form,
	// which this frame, if there is one, does not show ready for it. It stays
	// outstanding, for its result still to resolve, but is not offered for a
	// decision until a later frame does.
	OffScreen string
	// Blocked says, in the Booting phase, that the runtime waits on a screen
	// Lunar offers no control for, and what the user can do about it.
	Blocked string
	Records []Record
	// Cursor is where to read the runtime's record from next time.
	Cursor string
	// RuntimeSession is the runtime's own session ID, once known.
	RuntimeSession string
}

// Start is what an adapter builds a run's process from.
type Start struct {
	Run runs.Run
	// Mode says what the session begins from. Only a fresh run is ever given a
	// turn by Lunar; in the other modes the command must pass no prompt.
	Mode runs.StartMode
	// System is Lunar's card context, kept apart from the user's message. It
	// ends with RunMark, which no other run's does. A handoff's also holds the
	// earlier conversation.
	System string
	// Standing is System without the earlier conversation of a handoff, for a
	// runtime that sends it along with every turn.
	Standing string
	// Source is, in the native mode only, the ended run whose RuntimeSession is
	// to be forked.
	Source *runs.Run
}

// Answer is a decision on an outstanding request. Which fields apply depends on
// the request's type.
type Answer struct {
	Outcome string  `json:"outcome,omitempty"`
	Answers []Reply `json:"answers,omitempty"`
}

// Reply answers one question.
type Reply struct {
	Selected []string `json:"selected"`
	Text     string   `json:"text,omitempty"`
}

// Forker is an Adapter that can start a run on a fork of an ended run's native
// session. Without it a runtime has no native continuation.
//
// Its Command, given the native mode, forks Source's RuntimeSession, never
// resuming it in place, and Observe reports the fork's own ID as RuntimeSession,
// without the records copied from the source. It must learn that ID without a
// turn being sent: the run does not become ready before it does.
type Forker interface {
	// CheckFork reports as ErrNativeUnavailable a source whose session is gone,
	// or no longer ends where Lunar's record of it does. cursor is the one the
	// source's record was last read to. It starts nothing.
	CheckFork(ctx context.Context, source runs.Run, cursor string) error
}

// Briefer is an Adapter that sends context beside each turn rather than at
// startup or inside the turn. While a handoff's context is unacknowledged,
// SubmitBriefing is called in place of Submit, with the run's System; Submit
// then keeps to Standing.
type Briefer interface {
	SubmitBriefing(ctx context.Context, run runs.Run, term Terminal, system, text string) error
}

// Checker is implemented by an adapter whose record of a result does not by
// itself show whether it is the answer that was sent. Check returns the payload
// to record for a resolved event of a request that sent was written to.
type Checker interface {
	Check(sent Answer, resolved json.RawMessage) json.RawMessage
}

// Adapter runs one runtime. Calls for one run are never concurrent. Whatever an
// adapter must remember across a Lunar restart goes in its cursor or is found
// again from the run.
//
// A method that writes returns an error wrapping runs.ErrNotSent only when
// nothing reached the runtime (so not once a paste succeeded); any other error leaves delivery unknown, and the
// controller does not retry.
type Adapter interface {
	// Command builds the process to run; it resolves the installed binary and
	// applies the run's model, effort and permission mode.
	Command(ctx context.Context, s Start) (runs.Command, error)
	// FirstTurn is the text to submit first, in the fresh and handoff modes. A
	// runtime that takes System at startup returns prompt; another puts both in
	// the turn.
	FirstTurn(system, prompt string) string
	// Observe reads the frame and whatever the runtime recorded since cursor.
	// It never decides anything for the user: it is also how a run is read
	// before it is ended or before a decision is checked.
	// frame is empty while none can be read: the pane is gone, or scrolled back
	// in a tmux mode. Records are still to be reported then.
	Observe(ctx context.Context, run runs.Run, frame, cursor string) (Observation, error)
	// Submit sends one turn. It is called only on a Composer frame, and term
	// writes only while that frame shows. A paste changes the screen: before
	// submitting, wait until a new Frame shows a composer holding the text.
	Submit(ctx context.Context, run runs.Run, term Terminal, text string) error
	// Interrupt stops the turn in progress, keeping the process. Like Respond,
	// it is called only on a Composer or Selector frame, and term writes only
	// while that frame shows. Write against that binding without reading a new
	// frame. A Selector is passed only when its SelectorRequestID matches the
	// current request. After ErrNotSent on a Composer, the controller may retry
	// on a new frame of the same turn.
	Interrupt(ctx context.Context, run runs.Run, term Terminal) error
	// Respond delivers a decision on request, the payload of its event. It must
	// verify that the dialog it writes to is that request's. Success shows as a
	// resolved record, not as a nil error. Reading term.Frame again rebinds the
	// writes to it, so check what that frame shows.
	Respond(ctx context.Context, run runs.Run, term Terminal, request json.RawMessage, a Answer) error
	// End releases what the adapter holds for an ended run.
	End(ctx context.Context, run runs.Run) error
}

// TextChecker is an Adapter whose runtime changes some texts on their way to the
// model. CheckText reports one as ErrUnsupportedInput, so that it is refused before
// it is accepted. text is what Submit would be given.
type TextChecker interface {
	CheckText(text string) error
}

// EndTrimmer is an Adapter that removes endings its runtime would change.
// TrimEnd prepares the wire text without changing the stored input.
type EndTrimmer interface {
	TrimEnd(text string) string
}

// Driver is an Adapter that also acts on a run unprompted, as one that approves
// requests under the run's permission mode does. Drive is called only on a live
// run being driven forward, never while it is only being read or ended.
type Driver interface {
	Drive(ctx context.Context, run runs.Run) error
}
