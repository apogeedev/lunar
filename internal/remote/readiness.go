package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

const (
	// CapabilityReadiness is advertised by a relay that serves OpReadiness.
	CapabilityReadiness = "readiness.v1"
	// OpReadiness looks for what an agent needs on the relay's machine: its tools
	// and runtimes, under the user and environment that a run started now would
	// have. It changes nothing there and asks no model anything. It can take
	// about a minute. Args: ReadinessArgs. Result: Readiness.
	OpReadiness = "runtime.readiness"
)

// ReadinessArgs restrict a check.
type ReadinessArgs struct {
	// Only names the runtimes to check. Empty means all.
	Only []string `json:"only,omitempty"`
}

// ReadyState is the verdict on a tool or runtime. Of several that hold, it is
// the one to deal with first, in the order given here.
type ReadyState string

const (
	// StateMissing: no such executable on the search path.
	StateMissing ReadyState = "missing"
	// StateOutdated: its version is below Floor.
	StateOutdated ReadyState = "outdated"
	// StateTimeout: it did not answer in time.
	StateTimeout ReadyState = "timeout"
	// StateUnknown: it failed, or its answer was not understood.
	StateUnknown ReadyState = "unknown"
	// StateSignedOut: it has no account.
	StateSignedOut ReadyState = "signed_out"
	// StateUnsupported: it works, but this relay cannot use it.
	StateUnsupported ReadyState = "unsupported"
	// StateReady: an agent can be started with it.
	StateReady ReadyState = "ready"
)

// Reasons for a StateTimeout, StateUnknown or StateUnsupported.
const (
	// ReasonInterpreter: the executable is a script whose interpreter, named in
	// RuntimeStatus.Interpreter, is not on the search path.
	ReasonInterpreter = "interpreter_missing"
	ReasonVersion     = "version"
	ReasonAuth        = "auth"
	// ReasonEnvironment: the environment that its agents would get could not be
	// read, so it was not asked anything.
	ReasonEnvironment = "environment"
	// ReasonNotServed: this relay cannot run agents of the runtime.
	ReasonNotServed = "not_served"
	// ReasonFeature: the tool lacks something Lunar needs of it.
	ReasonFeature = "feature"
)

// Readiness is what a relay found. Each entry stands by itself: one that failed
// says nothing about the others.
type Readiness struct {
	Tools    []ToolStatus    `json:"tools"`
	Runtimes []RuntimeStatus `json:"runtimes"`
}

// ToolStatus is one program that every run needs, "tmux" or "ps".
type ToolStatus struct {
	ID      string     `json:"id"`
	State   ReadyState `json:"state"`
	Reason  string     `json:"reason,omitempty"`
	Path    string     `json:"path,omitempty"`
	Version string     `json:"version,omitempty"`
	Floor   string     `json:"floor,omitempty"`
}

// RuntimeStatus is one agent CLI. State sums up the rest.
type RuntimeStatus struct {
	ID     string     `json:"id"`
	Name   string     `json:"name"`
	State  ReadyState `json:"state"`
	Reason string     `json:"reason,omitempty"`
	// Interpreter is set with ReasonInterpreter, such as "node".
	Interpreter string `json:"interpreter,omitempty"`
	Path        string `json:"path,omitempty"`
	Version     string `json:"version,omitempty"`
	Floor       string `json:"floor"`
	// Served says whether this relay can run agents of the runtime.
	Served bool          `json:"served"`
	Auth   RuntimeAuth   `json:"auth"`
	Models RuntimeModels `json:"models"`
}

// Auth states.
const (
	AuthSignedIn  = "signed_in"
	AuthSignedOut = "signed_out"
	AuthTimeout   = "timeout"
	AuthFailed    = "failed"
	AuthUnknown   = "unknown" // not asked, or the answer was not understood
)

// RuntimeAuth is whether the CLI has an account, and never anything of the
// credentials themselves.
type RuntimeAuth struct {
	State string `json:"state"`
	// Method is "chatgpt" or "apikey", if the CLI says so.
	Method string `json:"method,omitempty"`
	// ExpiresAt is when the login ends, if the CLI says so, in RFC 3339.
	ExpiresAt string `json:"expiresAt,omitempty"`
	// Providers are those signed in to, for a CLI that has several.
	Providers []RuntimeProvider `json:"providers,omitempty"`
	// ProvidersTruncated means that there are more than Providers has.
	ProvidersTruncated bool `json:"providersTruncated,omitempty"`
}

// RuntimeProvider is a model provider.
type RuntimeProvider struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Model list states. A list that could not be read leaves the runtime ready.
const (
	ModelsNotChecked = "not_checked"
	ModelsReady      = "ready"
	ModelsFailed     = "failed"
	ModelsTimeout    = "timeout"
)

// RuntimeModels are the models that the account may use.
type RuntimeModels struct {
	State string         `json:"state"`
	Items []RuntimeModel `json:"items,omitempty"`
	// Truncated means that the CLI offers more than Items has.
	Truncated bool `json:"truncated,omitempty"`
}

// RuntimeModel is one model. A launch names it by ID.
type RuntimeModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Resolved is the model that an alias stands for now, if known.
	Resolved string `json:"resolved,omitempty"`
	// Provider is the ID of its provider, for a CLI that has several.
	Provider string `json:"provider,omitempty"`
	// Free marks a model that needs no account.
	Free bool `json:"free,omitempty"`
	// Efforts are the efforts it accepts; empty if it has no such choice.
	Efforts []string `json:"efforts,omitempty"`
	// EffortsTruncated means that it accepts more than Efforts has.
	EffortsTruncated bool   `json:"effortsTruncated,omitempty"`
	DefaultEffort    string `json:"defaultEffort,omitempty"`
}

// ReadinessTimeout is enough for a relay to answer OpReadiness: each program it
// starts is given less.
const ReadinessTimeout = 90 * time.Second

// CheckReadiness asks a relay for OpReadiness, for the runtimes named in only or
// for all. A relay from before CapabilityReadiness answers with an *Error of
// CodeUnsupportedOp.
func CheckReadiness(ctx context.Context, c Caller, only ...string) (Readiness, error) {
	args, err := json.Marshal(ReadinessArgs{Only: only})
	if err != nil {
		return Readiness{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, ReadinessTimeout)
	defer cancel()
	r, err := c.Call(ctx, Call{Op: OpReadiness, Args: args})
	if err != nil {
		return Readiness{}, err
	}
	var out Readiness
	if err := json.Unmarshal(r.Result, &out); err != nil {
		return Readiness{}, fmt.Errorf("%s result: %w", OpReadiness, err)
	}
	return out, nil
}
