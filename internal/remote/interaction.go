package remote

import "encoding/json"

// Decisions of the user on a live run, announced by CapabilityInteraction. The
// controller sends each once, under an operation ID of its own, and never again:
// what it asks for is about the dialog, request or turn that the user saw. The
// relay reads its pane again just before it writes anything, and refuses what is
// no longer so with NotApplied. One whose answer was lost is settled with
// OpWithdraw.
const (
	// CapabilityInteraction is advertised by a relay that serves the operations
	// below and reports Prompts.
	CapabilityInteraction = "interaction.v1"
	// OpTrust answers a folder trust dialog. Call.Operation is required, as for
	// the next two. Args: TrustArgs. Result: RunStatus.
	OpTrust = "run.trust"
	// OpRespond answers a request of the runtime. Args: RespondArgs. Result:
	// RunStatus, which means that the answer was written: that the runtime took it
	// shows as a resolved event.
	OpRespond = "run.respond"
	// OpInterrupt stops the turn in progress. Args: InterruptArgs. Result:
	// RunStatus.
	OpInterrupt = "run.interrupt"
	// OpWithdraw settles an operation whose answer was lost. Args: OperationArgs.
	// It is answered like OpOperation, except that an operation that never arrived
	// never will: it is CodeWithdrawn from then on, however late its call comes.
	OpWithdraw = "operation.withdraw"
)

// Decisions on a folder trust dialog.
const (
	DecisionTrust = "trust"
	// DecisionCancel ends the run, which must not have become ready.
	DecisionCancel = "cancel"
)

// TrustArgs answer the dialog Request, a TrustPrompt.ID.
type TrustArgs struct {
	Request  string `json:"request"`
	Decision string `json:"decision"`
}

// RespondArgs answer the request with the ID Request, by launch.Answer.
type RespondArgs struct {
	Request string          `json:"request"`
	Answer  json.RawMessage `json:"answer"`
}

// InterruptArgs name what the user saw when they interrupted.
type InterruptArgs struct {
	// Request is the outstanding request, if any.
	Request string `json:"request,omitempty"`
	// Turn is the source key of the last status event seen that is not
	// "working", empty if there was none. Every turn ends with one, so the relay
	// refuses to interrupt a later turn.
	Turn string `json:"turn,omitempty"`
	// UnlessQueued refuses the interrupt, as CodeQueued, while a follow-up waits
	// at the relay.
	UnlessQueued bool `json:"unlessQueued,omitempty"`
}

// Prompts are what a live run waits for the user with, as its pane shows it now.
// The zero value is nothing. It is comparable.
type Prompts struct {
	Trust TrustPrompt `json:"trust,omitzero"`
	// Request is the ID of the outstanding request that can be answered now. What
	// it asks is in its event.
	Request string `json:"request,omitempty"`
	// Questions encodes the outstanding AsyncQuestion entries as JSON.
	Questions string `json:"questions,omitempty"`
	// Answered is the ID of the outstanding request that was answered, and Answer
	// how far that got, as runs.Delivery.
	Answered string `json:"answered,omitempty"`
	Answer   string `json:"answer,omitempty"`
	// Blocked says why a starting run cannot go on by itself. Slow means that it
	// is a guess.
	Blocked string `json:"blocked,omitempty"`
	Slow    bool   `json:"slow,omitempty"`
}

// AsyncQuestion identifies an outstanding request and its delivery state.
type AsyncQuestion struct {
	ID     string `json:"id"`
	Answer string `json:"answer,omitempty"`
	Error  string `json:"error,omitempty"`
}

func (p Prompts) AsyncQuestions() []AsyncQuestion {
	var out []AsyncQuestion
	if json.Unmarshal([]byte(p.Questions), &out) != nil {
		return nil
	}
	return out
}

// TrustPrompt is a folder trust dialog of the runtime. ID names one appearance of
// it.
type TrustPrompt struct {
	ID  string `json:"id"`
	Dir string `json:"dir"`
}
