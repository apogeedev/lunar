package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

const (
	// CapabilitySignIn is advertised by a relay that serves the operations below.
	CapabilitySignIn = "signin.v1"
	// OpSignInStart has a runtime's CLI sign in to an account on the relay's
	// machine, where the credentials stay. The sign-in belongs to the connection:
	// no other can use it, and it is cancelled when the connection ends, or when
	// nothing was asked of it for SignInSilence. At most one of each runtime is
	// under way. Args: SignInArgs. Result: SignIn.
	OpSignInStart = "signin.start"
	// OpSignInStatus asks how it is going. Args: SignInFlow. Result: SignIn.
	OpSignInStatus = "signin.status"
	// OpSignInInput answers what it asks. Args: SignInInput, which may hold a
	// secret: no operation ID is taken, so that nothing of it is recorded.
	OpSignInInput = "signin.input"
	// OpSignInCancel ends it, and answers once its processes have ended.
	// Args: SignInFlow.
	OpSignInCancel = "signin.cancel"
)

// CodeNotExpecting refuses an input that the sign-in did not ask for, or not any
// more.
const CodeNotExpecting = "not_expecting"

// SignInSilence is how long a relay goes on with a sign-in that nobody asks
// about.
const SignInSilence = 45 * time.Second

// SignInArgs begin a sign-in.
type SignInArgs struct {
	// Flow is the controller's own ID for it, so that it can be cancelled also if
	// the answer is lost.
	Flow    string `json:"flow"`
	Runtime string `json:"runtime"`
	// Action is the method, from the fixed list of package onboarding.
	Action string `json:"action"`
}

// SignInFlow names a sign-in.
type SignInFlow struct {
	Flow string `json:"flow"`
}

// SignInInput answers a question.
type SignInInput struct {
	Flow string `json:"flow"`
	// Question is that of the event, if it has one.
	Question string `json:"question,omitempty"`
	Value    string `json:"value"`
}

// SignIn is the state of a sign-in.
type SignIn struct {
	Done  bool        `json:"done"`
	Event SignInEvent `json:"event"`
}

// SignInEvent is what the user should see or do now, as onboarding.Event has it.
// It never has anything that the user entered, nor a CLI's output. URL and Code
// let whoever has them take part in the sign-in: do not record or log them.
type SignInEvent struct {
	Question string         `json:"question,omitempty"`
	Kind     string         `json:"kind"`
	Choices  []SignInChoice `json:"choices,omitempty"`
	Label    string         `json:"label,omitempty"`
	Masked   bool           `json:"masked,omitempty"`
	Detail   string         `json:"detail,omitempty"`
	URL      string         `json:"url,omitempty"`
	Code     string         `json:"code,omitempty"`
	Reason   string         `json:"reason,omitempty"`
	// Command does the same in a terminal on the relay's machine, and Port is the
	// one there that the browser must then reach.
	Command string `json:"command,omitempty"`
	Port    int    `json:"port,omitempty"`
}

// SignInChoice is one answer to a choice, given by Action.
type SignInChoice struct {
	Action string `json:"action"`
	Label  string `json:"label"`
}

const (
	signInStartTimeout = time.Minute
	signInTimeout      = 20 * time.Second
)

// StartSignIn asks for OpSignInStart.
func StartSignIn(ctx context.Context, c Caller, args SignInArgs) (SignIn, error) {
	var out SignIn
	return out, callSignIn(ctx, c, signInStartTimeout, OpSignInStart, args, &out)
}

// SignInStatus asks for OpSignInStatus.
func SignInStatus(ctx context.Context, c Caller, flow string) (SignIn, error) {
	var out SignIn
	return out, callSignIn(ctx, c, signInTimeout, OpSignInStatus, SignInFlow{flow}, &out)
}

// AnswerSignIn asks for OpSignInInput.
func AnswerSignIn(ctx context.Context, c Caller, in SignInInput) error {
	return callSignIn(ctx, c, signInTimeout, OpSignInInput, in, nil)
}

// CancelSignIn asks for OpSignInCancel.
func CancelSignIn(ctx context.Context, c Caller, flow string) error {
	return callSignIn(ctx, c, signInTimeout, OpSignInCancel, SignInFlow{flow}, nil)
}

func callSignIn(ctx context.Context, c Caller, limit time.Duration, op string, args, out any) error {
	raw, err := json.Marshal(args)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	r, err := c.Call(ctx, Call{Op: op, Args: raw})
	if err != nil || out == nil {
		return err
	}
	if json.Unmarshal(r.Result, out) != nil {
		return fmt.Errorf("%s: the result is malformed", op) // without what it holds
	}
	return nil
}
