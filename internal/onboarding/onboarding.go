// Package onboarding runs sign-in flows for the supported agent CLIs. A flow
// starts one allowlisted CLI action as a private child process, turns its
// output into typed events, and guarantees the child is released on cancel,
// expiry, completion or Close. Secrets only travel over the child's stdin; they
// are never put in argv, events, logs or stored state.
package onboarding

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/codexrpc"
)

// EventKind is the type of an Event.
type EventKind string

const (
	EventChoice  EventKind = "choice"  // pick one of Choices
	EventInput   EventKind = "input"   // masked input is expected
	EventBrowser EventKind = "browser" // open URL (and enter Code) in the provider's page
	EventSuccess EventKind = "success" // installed, supported and signed in
	EventFailure EventKind = "failure" // recoverable; Reason is a stable code
)

// Failure reasons.
const (
	ReasonNotReady  = "not_ready"  // CLI missing or unsupported
	ReasonFailed    = "failed"     // the CLI exited unsuccessfully
	ReasonNotSigned = "not_signed" // CLI exited cleanly but is still signed out
	ReasonTimeout   = "timeout"
	ReasonCancelled = "cancelled"
	ReasonShutdown  = "shutdown"
	// ReasonStep: the CLI asked for something that Lunar does not know.
	ReasonStep = "unsupported_step"
	// ReasonCallback: the provider would send the user's browser back to the
	// machine of the CLI, which it cannot reach (Options.Headless).
	ReasonCallback = "unsupported_callback"
)

// Choice is one allowed action offered to the user.
type Choice struct {
	Action string `json:"action"`
	Label  string `json:"label"`
}

// Event is what the UI sees; it never contains process output or secrets.
type Event struct {
	// Question identifies one published question. Answers to a managed flow
	// must carry it, so a delayed or duplicate submission for an earlier
	// question is rejected instead of answering the next one.
	Question string    `json:"question,omitempty"`
	Kind     EventKind `json:"kind"`
	Choices  []Choice  `json:"choices,omitempty"`
	Label    string    `json:"label,omitempty"`  // input prompt or choice question
	Masked   bool      `json:"masked,omitempty"` // input: the value is a secret
	Detail   string    `json:"detail,omitempty"` // short instruction or actionable error text
	URL      string    `json:"url,omitempty"`    // browser
	Code     string    `json:"code,omitempty"`   // browser, transient
	Reason   string    `json:"reason,omitempty"` // failure
	// Command, on a failure of a headless flow, does the same in a terminal on
	// the CLI's machine. Port is the one on that machine's loopback that the
	// browser has to reach then, if any.
	Command string `json:"command,omitempty"`
	Port    int    `json:"port,omitempty"`
}

// A failed sign-in that another method may fix (callback port taken, expired
// or rejected login, protocol error) lists those methods in Choices.

// Status is a snapshot of a flow.
type Status struct {
	Flow    string `json:"flow"`
	Runtime string `json:"runtime"`
	Done    bool   `json:"done"`
	Event   Event  `json:"event"`
}

// Started is returned by Start. Nonce must accompany Input and Cancel; it is
// only ever returned here.
type Started struct {
	Status
	Nonce string `json:"nonce"`
}

// Action is an allowlisted CLI invocation.
type Action struct {
	ID      string
	Runtime string
	Label   string
	Args    []string
	// SecretLabel, when set, asks for masked input delivered on stdin.
	SecretLabel string
	// Login, when set, runs the action over the runtime's app-server protocol
	// instead of a login subcommand: nothing is parsed from process output.
	Login codexrpc.LoginKind
	// CodeLabel, when set, means the child prints a manual authorization URL
	// and then reads a pasted code from stdin. The input event (carrying the
	// URL) is published once the URL is recognized, and the code goes to the
	// same child's private stdin.
	CodeLabel string
	// Managed actions run a Driver (see Options.Drivers) instead of a plain
	// child: the driver asks for choices and inputs through a Handle.
	Managed bool
	// SkipSignIn makes success mean installed and supported only.
	SkipSignIn bool
	// InstalledOnly lets the action start when the runtime is installed but
	// below its supported floor, for actions that fix that (an update). The
	// supported check still runs after the action exits.
	InstalledOnly bool
	// Callback is the loopback port that the provider sends the browser back to:
	// the action needs a browser on the CLI's machine.
	Callback int
	// Terminal is the command that does the same in a terminal, if there is one
	// to recommend.
	Terminal string
}

// Handle is what a Driver uses to talk to the user. All of it is a no-op or an
// error once the flow has ended.
type Handle interface {
	// Path is the resolved executable of the flow's runtime.
	Path() string
	// Publish shows a status event (for example a browser link). Browser URLs
	// must be https without credentials.
	Publish(Event) error
	// Ask shows a choice or input event and waits for the user's answer, which
	// goes straight back to the driver and is never stored. A choice answer is
	// always one of ev.Choices. Masked input values are redacted from events.
	Ask(ctx context.Context, ev Event) (string, error)
}

// Driver runs one managed action. It must terminate and reap every child it
// started before returning; a nil error means the sign-in check should run.
type Driver func(ctx context.Context, h Handle) error

// StepError is a recoverable driver failure with a stable reason and a fixed,
// secret-free explanation shown to the user. Command and Port are as in Event;
// a flow on the user's own machine has the command in its text instead.
type StepError struct {
	Reason, Detail string
	Command        string
	Port           int
}

func (e *StepError) Error() string { return "onboarding: " + e.Reason }

// Actions is the allowlist, in display order. Nothing else is ever executed.
func Actions() []Action {
	return []Action{
		{ID: "claude.subscription", Runtime: "claude", Label: "Sign in with Claude subscription", Args: []string{"auth", "login", "--claudeai"}, CodeLabel: "Authorization code", Terminal: "claude auth login --claudeai"},
		{ID: "claude.console", Runtime: "claude", Label: "Sign in with Anthropic Console", Args: []string{"auth", "login", "--console"}, CodeLabel: "Authorization code", Terminal: "claude auth login --console"},
		{ID: "codex.browser", Runtime: "codex", Label: "Continue with ChatGPT", Login: codexrpc.LoginBrowser, Callback: 1455, Terminal: "codex login"},
		{ID: "codex.device", Runtime: "codex", Label: "Use a device code", Login: codexrpc.LoginDevice, Terminal: "codex login --device-auth"},
		{ID: "codex.apikey", Runtime: "codex", Label: "Use an API key", Login: codexrpc.LoginAPIKey, SecretLabel: "OpenAI API key"},
		{ID: "opencode.login", Runtime: "opencode", Label: "Sign in to a provider", Managed: true, Terminal: "opencode auth login"},
		{ID: "opencode.upgrade", Runtime: "opencode", Label: "Update OpenCode", Managed: true, SkipSignIn: true, InstalledOnly: true},
	}
}

// Readiness reports whether a runtime is installed, supported, and signed in.
type Readiness struct {
	Path      string // resolved executable; empty when missing
	Supported bool
	SignedIn  bool
}

// Options configures a Controller. Ready is required.
type Options struct {
	// Ready probes one runtime by registry ID.
	Ready func(ctx context.Context, runtime string) Readiness
	// Hosts maps a runtime to the exact hostnames its browser URLs may point
	// at; nil uses each action's provider hosts (tests override it).
	Hosts map[string][]string
	// CloseWait bounds how long Close waits for children to be reaped; zero
	// means 5 seconds.
	CloseWait time.Duration
	// Drivers runs managed actions by action ID; a managed action without a
	// driver fails to start.
	Drivers map[string]Driver
	// Inspectors report a runtime's detailed, secret-free sign-in state (for
	// example providers and models) given its resolved executable.
	Inspectors map[string]func(ctx context.Context, path string) (any, error)
	// Env is the child environment base; nil means os.Environ().
	Env []string
	// Expiry bounds a flow; zero means 10 minutes.
	Expiry time.Duration
	// Grace is how long finished flows stay queryable; zero means 1 minute.
	Grace time.Duration
	// Headless is for a machine that the user is not at (see headless.go).
	Headless bool
	// PromptWait, if set, ends a flow whose CLI has not printed the prompt that
	// Lunar knows by then, with ReasonStep.
	PromptWait time.Duration
}

// Errors returned for bad requests.
var (
	ErrUnknownAction = errors.New("onboarding: unknown action")
	ErrUnknownFlow   = errors.New("onboarding: unknown flow")
	ErrBadNonce      = errors.New("onboarding: wrong attempt")
	ErrBusy          = errors.New("onboarding: runtime already has an active flow")
	ErrNotExpecting  = errors.New("onboarding: flow is not waiting for input")
	ErrClosed        = errors.New("onboarding: closed")
	ErrNotReady      = errors.New("onboarding: runtime is not installed or supported")
)

// Controller owns all flows.
type Controller struct {
	opts   Options
	mu     sync.Mutex
	flows  map[string]*flow
	active map[string]*flow // by runtime
	closed bool
	// stop ends read-only app-server queries when the controller closes.
	stop context.Context
	halt context.CancelFunc
}

// New returns a Controller.
func New(opts Options) *Controller {
	if opts.Expiry <= 0 {
		opts.Expiry = 10 * time.Minute
	}
	if opts.Grace <= 0 {
		opts.Grace = time.Minute
	}
	c := &Controller{opts: opts, flows: map[string]*flow{}, active: map[string]*flow{}}
	c.stop, c.halt = context.WithCancel(context.Background())
	return c
}

type flow struct {
	id, nonce, runtime string
	action             Action
	path               string
	ctx                context.Context
	cancel             context.CancelFunc
	timer              *time.Timer

	// Guarded by Controller.mu.
	event   Event
	done    bool
	started bool          // process launched
	reaped  chan struct{} // closed once the slot is released (child reaped)
	freed   bool
	secrets []string
	stdin   io.WriteCloser // code-input actions: the child's private stdin
	answers chan string    // managed actions: the driver's pending answer
	pending string         // managed actions: the open question's ID, "" when none
}

// prompt describes the one login prompt an action's CLI prints. Only a URL
// (and code) introduced by the cue lines, on the expected host and path, is
// ever published; all other output is ignored.
type prompt struct {
	hosts      []string // exact hostnames
	pathPrefix []string // accepted URL path prefixes
	urlCue     string   // lowercase text of the line that introduces the URL
	codeCue    string   // lowercase text of the line that introduces the code; "" = no code
}

var prompts = map[string]prompt{
	"claude.subscription": {hosts: []string{"claude.ai", "claude.com", "platform.claude.com"}, pathPrefix: []string{"/oauth/authorize", "/cai/oauth/authorize"}, urlCue: "visit"},
	"claude.console":      {hosts: []string{"console.anthropic.com", "platform.claude.com"}, pathPrefix: []string{"/oauth/authorize"}, urlCue: "visit"},
	"codex.browser":       {hosts: []string{"auth.openai.com"}, pathPrefix: []string{"/oauth/authorize"}},
	"codex.device":        {hosts: []string{"auth.openai.com"}, pathPrefix: []string{"/codex/device"}},
}

// browserURL returns raw only when it is an https URL on the action's expected
// host and path, with no credentials in it.
func (c *Controller) browserURL(runtime string, p prompt, raw string) string {
	if c.opts.Hosts != nil {
		p.hosts = c.opts.Hosts[runtime]
	}
	if _, ok := callback(raw); ok && c.opts.Headless {
		return ""
	}
	return p.link(raw)
}

func (p prompt) link(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return ""
	}
	pathOK := false
	for _, pre := range p.pathPrefix {
		if strings.HasPrefix(u.Path, pre) {
			pathOK = true
		}
	}
	if !pathOK {
		return ""
	}
	h := strings.ToLower(u.Hostname())
	for _, d := range p.hosts {
		if h == d {
			return raw
		}
	}
	return ""
}

func newToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err) // the system random source failing is unrecoverable
	}
	return hex.EncodeToString(b)
}

// Choices lists the allowed actions of a runtime.
func Choices(runtime string) []Choice {
	var out []Choice
	for _, a := range Actions() {
		if a.Runtime == runtime {
			out = append(out, Choice{a.ID, a.Label})
		}
	}
	return out
}

// Start begins a flow. With an empty action it only offers the runtime's
// choices and holds no process. Starting while the runtime has an active flow fails with ErrBusy.
func (c *Controller) Start(ctx context.Context, runtime, actionID string) (Started, error) {
	var action Action
	if actionID != "" {
		found := false
		for _, a := range Actions() {
			if a.ID == actionID && a.Runtime == runtime {
				action, found = a, true
			}
		}
		if !found || c.opts.Headless && !HeadlessAction(runtime, actionID) {
			return Started{}, ErrUnknownAction
		}
	} else if len(Choices(runtime)) == 0 {
		return Started{}, ErrUnknownAction
	}

	// Probe before taking the slot, so a slow probe never blocks others.
	var ready Readiness
	if actionID != "" {
		ready = c.opts.Ready(ctx, runtime)
		// A caller that went away during the probe must not leave a login
		// running that nobody can cancel.
		if err := ctx.Err(); err != nil {
			return Started{}, err
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return Started{}, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return Started{}, err
	}
	if c.active[runtime] != nil {
		return Started{}, ErrBusy
	}
	f := &flow{id: newToken(), nonce: newToken(), runtime: runtime, action: action, reaped: make(chan struct{})}
	c.flows[f.id] = f
	switch {
	case actionID == "":
		f.event = Event{Kind: EventChoice, Choices: c.choices(runtime)}
		c.finishLocked(f, f.event) // choosing holds no process; the next Start is a new flow
		return c.startedLocked(f), nil
	case ready.Path == "" || (!ready.Supported && !action.InstalledOnly):
		c.finishLocked(f, Event{Kind: EventFailure, Reason: ReasonNotReady})
		return c.startedLocked(f), nil
	}
	f.path = ready.Path
	c.active[runtime] = f
	f.ctx, f.cancel = context.WithCancel(context.Background())
	f.timer = time.AfterFunc(c.opts.Expiry, func() { c.end(f, Event{Kind: EventFailure, Reason: ReasonTimeout}) })
	if action.Managed {
		f.event = Event{Kind: EventBrowser}
		c.launchManagedLocked(f)
	} else if action.SecretLabel != "" {
		f.event = Event{Kind: EventInput, Label: action.SecretLabel, Masked: true}
	} else {
		f.event = Event{Kind: EventBrowser}
		c.launchLocked(f, "")
	}
	return c.startedLocked(f), nil
}

func (c *Controller) startedLocked(f *flow) Started {
	return Started{Status: c.statusLocked(f), Nonce: f.nonce}
}

func (c *Controller) statusLocked(f *flow) Status {
	return Status{Flow: f.id, Runtime: f.runtime, Done: f.done, Event: f.event}
}

// Inspect runs a runtime's inspector against a fresh probe. It never changes
// credentials; a failed check is an error, not a sign-out.
func (c *Controller) Inspect(ctx context.Context, runtime string) (any, error) {
	in := c.opts.Inspectors[runtime]
	if in == nil {
		return nil, ErrUnknownAction
	}
	r := c.opts.Ready(ctx, runtime)
	if r.Path == "" || !r.Supported {
		return nil, ErrNotReady
	}
	return in(ctx, r.Path)
}

// Status reports a flow's current event.
func (c *Controller) Status(id string) (Status, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f := c.flows[id]
	if f == nil {
		return Status{}, ErrUnknownFlow
	}
	return c.statusLocked(f), nil
}

// Page returns the provider page that a flow is asking the user to open.
func (c *Controller) Page(id, nonce string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, err := c.lookup(id, nonce)
	if err != nil {
		return "", err
	}
	if f.done || !safeLink(f.event.URL) {
		return "", ErrNotExpecting
	}
	return f.event.URL, nil
}

func (c *Controller) lookup(id, nonce string) (*flow, error) {
	f := c.flows[id]
	if f == nil {
		return nil, ErrUnknownFlow
	}
	if subtle.ConstantTimeCompare([]byte(nonce), []byte(f.nonce)) != 1 {
		return nil, ErrBadNonce
	}
	return f, nil
}

// Input delivers a masked value to the flow's child over stdin.
func (c *Controller) Input(id, nonce, value string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, err := c.lookup(id, nonce)
	if err != nil {
		return err
	}
	if f.done || value == "" || len(value) > maxCode {
		return ErrNotExpecting
	}
	if f.answers != nil {
		return ErrNotExpecting // managed flows need Answer, which names the question
	}
	if f.action.CodeLabel != "" {
		// The child is already running and has printed its URL prompt; the code
		// goes to its stdin once.
		if f.stdin == nil || f.event.Kind != EventInput {
			return ErrNotExpecting
		}
		in := f.stdin
		f.stdin = nil
		f.secrets = append(f.secrets, value)
		f.event = Event{Kind: EventBrowser} // waiting on the child
		go func() {
			io.WriteString(in, value+"\n")
			in.Close()
		}()
		return nil
	}
	if f.started || f.action.SecretLabel == "" {
		return ErrNotExpecting
	}
	f.secrets = append(f.secrets, value)
	f.event = Event{Kind: EventBrowser} // waiting on the child
	c.launchLocked(f, value)
	return nil
}

// Answer delivers the user's answer to a managed flow's open question. The
// question ID from the published event must match; an answer to an earlier
// question, or a second answer to the same one, is rejected.
func (c *Controller) Answer(id, nonce, question, value string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, err := c.lookup(id, nonce)
	if err != nil {
		return err
	}
	if f.done || f.answers == nil || value == "" || len(value) > maxCode ||
		question == "" || f.pending == "" || subtle.ConstantTimeCompare([]byte(question), []byte(f.pending)) != 1 {
		return ErrNotExpecting
	}
	return c.answerLocked(f, value)
}

// Cancel stops a flow and releases its child. Existing credentials are not
// touched; the child is only killed.
func (c *Controller) Cancel(id, nonce string) error {
	c.mu.Lock()
	f, err := c.lookup(id, nonce)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	c.end(f, Event{Kind: EventFailure, Reason: ReasonCancelled})
	return nil
}

// Close ends every flow and waits (bounded) until every child is reaped.
func (c *Controller) Close() {
	c.halt()
	c.mu.Lock()
	c.closed = true
	var all []*flow
	for _, f := range c.active {
		all = append(all, f)
	}
	c.mu.Unlock()
	for _, f := range all {
		c.end(f, Event{Kind: EventFailure, Reason: ReasonShutdown})
	}
	wait := c.opts.CloseWait
	if wait <= 0 {
		wait = 5 * time.Second
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for _, f := range all {
		select {
		case <-f.reaped:
		case <-deadline.C:
			return
		}
	}
}

// releaseLocked frees the runtime slot; it is called once the child is gone.
func (c *Controller) releaseLocked(f *flow) {
	if f.freed {
		return
	}
	f.freed = true
	if c.active[f.runtime] == f {
		delete(c.active, f.runtime)
	}
	close(f.reaped)
}

// end finishes f once; later callers and late callbacks are ignored.
func (c *Controller) end(f *flow, ev Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finishLocked(f, ev)
}

func (c *Controller) finishLocked(f *flow, ev Event) {
	if f.done {
		return
	}
	if ev.Kind == EventFailure && f.action.Login != "" && ev.Reason != ReasonCancelled && ev.Reason != ReasonShutdown {
		for _, ch := range c.choices(f.runtime) {
			if ch.Action != f.action.ID {
				ev.Choices = append(ev.Choices, ch)
			}
		}
	}
	if c.opts.Headless && ev.Kind == EventFailure {
		ev = f.inTerminal(ev)
	}
	f.done, f.event, f.secrets = true, ev, nil
	if !f.started {
		c.releaseLocked(f) // no child: nothing to reap
	}
	if f.timer != nil {
		f.timer.Stop()
	}
	if f.cancel != nil {
		f.cancel()
	}
	time.AfterFunc(c.opts.Grace, func() {
		c.mu.Lock()
		delete(c.flows, f.id)
		c.mu.Unlock()
	})
}

var (
	urlPattern  = regexp.MustCompile(`https://[^\s"'<>\x1b]+`)
	codePattern = regexp.MustCompile(`\b[A-Z0-9]{4,5}-[A-Z0-9]{4,5}\b`)
	deviceCode  = regexp.MustCompile(`^[A-Z0-9]{4,5}-[A-Z0-9]{4,5}$`)
	ansi        = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
)

const (
	maxLine = 8 << 10
	maxCode = 4 << 10
)

// launchLocked starts the child. Callbacks check f.done under the lock, so
// anything arriving after the flow ended is ignored.
func (c *Controller) launchLocked(f *flow, secret string) {
	f.started = true
	if f.runtime == "codex" && !ensureCodexProfile(c.opts.Env) {
		c.finishLocked(f, Event{Kind: EventFailure, Reason: ReasonFailed})
		c.releaseLocked(f)
		return
	}
	if f.action.Login != "" {
		go c.runAppServer(f, secret)
		return
	}
	cmd := exec.CommandContext(f.ctx, f.path, f.action.Args...)
	env := c.opts.Env
	if env == nil {
		env = os.Environ()
	}
	cmd.Env = env
	cmd.Dir = os.TempDir()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 500 * time.Millisecond
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	var codeIn io.WriteCloser
	if secret != "" {
		cmd.Stdin = strings.NewReader(secret + "\n")
	} else if f.action.CodeLabel != "" {
		w, err := cmd.StdinPipe()
		if err != nil {
			c.finishLocked(f, Event{Kind: EventFailure, Reason: ReasonFailed})
			c.releaseLocked(f)
			return
		}
		codeIn = w
	}
	if err := cmd.Start(); err != nil {
		pw.Close()
		c.finishLocked(f, Event{Kind: EventFailure, Reason: ReasonFailed})
		c.releaseLocked(f)
		return
	}
	f.stdin = codeIn
	if codeIn != nil && c.opts.PromptWait > 0 {
		time.AfterFunc(c.opts.PromptWait, func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if f.stdin != nil && f.event.URL == "" {
				c.finishLocked(f, Event{Kind: EventFailure, Reason: ReasonStep, Detail: "The sign-in asked for something Lunar does not know."})
			}
		})
	}
	go c.scan(f, pr, f.action.SecretLabel == "")
	go func() {
		err := cmd.Wait()
		// Reap descendants that outlive the CLI.
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		pw.Close()
		c.complete(f, err == nil)
		// The slot is only free once the child is reaped and the check is over.
		c.mu.Lock()
		c.releaseLocked(f)
		c.mu.Unlock()
	}()
}

// scan turns the recognized login prompt of the child into one browser event.
// Output of secret-bearing actions is never published: the child could echo or
// transform the key. The first recognized URL wins and later output (help
// links, diagnostics) cannot replace it; a code is accepted once, only after
// the URL and only from the line its cue introduces.
func (c *Controller) scan(f *flow, r io.Reader, publish bool) {
	p, ok := prompts[f.action.ID]
	if !publish || !ok {
		io.Copy(io.Discard, r)
		return
	}
	var link, code string
	urlArmed, codeArmed := false, false
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), maxLine)
	for sc.Scan() {
		line := strings.TrimSpace(ansi.ReplaceAllString(sc.Text(), ""))
		if line == "" {
			continue
		}
		low := strings.ToLower(line)
		changed := false
		// A cue arms the same line and the next non-empty line.
		if link == "" {
			if strings.Contains(low, p.urlCue) {
				urlArmed = true
			}
			if urlArmed {
				if l := c.browserURL(f.runtime, p, strings.TrimRight(urlPattern.FindString(line), ".,)")); l != "" {
					link, changed = l, true
					urlArmed = false
				} else if !strings.Contains(low, p.urlCue) {
					urlArmed = false
				}
			}
		} else if code == "" && p.codeCue != "" {
			if strings.Contains(low, p.codeCue) {
				codeArmed = true
			}
			if codeArmed {
				if m := codePattern.FindString(line); m != "" {
					code, changed = m, true
					codeArmed = false
				} else if !strings.Contains(low, p.codeCue) {
					codeArmed = false
				}
			}
		}
		if !changed {
			continue
		}
		c.mu.Lock()
		if !f.done {
			ev := f.event
			ev.Kind = EventBrowser
			ev.Label = ""
			ev.URL, ev.Code = redact(link, f.secrets), redact(code, f.secrets)
			if f.action.CodeLabel != "" && f.stdin != nil && ev.URL != "" {
				// URL recognized: ask for the code the provider page shows.
				ev.Kind, ev.Label, ev.Masked = EventInput, f.action.CodeLabel, true
			}
			f.event = ev
		}
		c.mu.Unlock()
	}
	io.Copy(io.Discard, r) // never block the child on a long line
}

func redact(s string, secrets []string) string {
	for _, sec := range secrets {
		if sec != "" {
			s = strings.ReplaceAll(s, sec, "[redacted]")
		}
	}
	return s
}

// complete verifies the outcome with a fresh probe, so success always means
// installed, supported and signed in.
func (c *Controller) complete(f *flow, exitedOK bool) {
	c.mu.Lock()
	if f.done {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	if !exitedOK {
		c.end(f, Event{Kind: EventFailure, Reason: ReasonFailed})
		return
	}
	ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
	defer cancel()
	r := c.opts.Ready(ctx, f.runtime)
	if r.Path == "" || !r.Supported {
		c.end(f, Event{Kind: EventFailure, Reason: ReasonNotReady})
		return
	}
	// A managed driver confirms the sign-in itself against the provider the
	// user chose, so an unrelated existing login cannot satisfy it here.
	if r.SignedIn || f.action.SkipSignIn || f.action.Managed {
		c.end(f, Event{Kind: EventSuccess})
		return
	}
	c.end(f, Event{Kind: EventFailure, Reason: ReasonNotSigned})
}

// runAppServer drives a Codex login through a private app-server child. The
// attempt's link or code is published only if it passes the same host, path and
// shape checks as scanned prompts. Completion counts only for this attempt's
// login ID, and success is confirmed by a fresh readiness probe. The slot is
// released after the child is reaped.
func (c *Controller) runAppServer(f *flow, secret string) {
	defer func() {
		c.mu.Lock()
		c.releaseLocked(f)
		c.mu.Unlock()
	}()
	fail := func(reason string) { c.end(f, Event{Kind: EventFailure, Reason: reason}) }
	env := c.opts.Env
	if env == nil {
		env = os.Environ()
	}
	cl, err := codexrpc.Start(f.path, env)
	if err != nil {
		fail(ReasonFailed)
		return
	}
	defer cl.Close()
	call := func() (context.Context, context.CancelFunc) { return context.WithTimeout(f.ctx, 30*time.Second) }

	ctx, cancel := call()
	err = cl.Initialize(ctx)
	cancel()
	if err != nil {
		fail(ReasonFailed)
		return
	}
	ctx, cancel = call()
	st, err := cl.StartLogin(ctx, f.action.Login, secret)
	cancel()
	if err != nil {
		fail(ReasonFailed)
		return
	}
	if st.LoginID == "" { // an API key completes immediately
		c.complete(f, true)
		return
	}
	cancelPending := func() {
		bg, stop := context.WithTimeout(context.Background(), 2*time.Second)
		defer stop()
		cl.CancelLogin(bg, st.LoginID)
	}
	p := prompts[f.action.ID]
	link := c.browserURL(f.runtime, p, st.URL)
	if link == "" || (f.action.Login == codexrpc.LoginDevice && !deviceCode.MatchString(st.Code)) {
		cancelPending()
		fail(ReasonFailed)
		return
	}
	c.mu.Lock()
	if !f.done {
		f.event = Event{Kind: EventBrowser, URL: link, Code: st.Code}
	}
	c.mu.Unlock()

	ok, err := cl.WaitLogin(f.ctx, st.LoginID)
	switch {
	case err == codexrpc.ErrClosed:
		fail(ReasonFailed)
	case err != nil: // cancelled, expired or shut down: stop the pending login
		cancelPending()
	default:
		c.complete(f, ok)
	}
}

// ErrNoModels is returned when models cannot be listed: the runtime has no
// model protocol here, or it is not installed, supported and signed in.
var ErrNoModels = errors.New("onboarding: models unavailable")

// Models lists the signed-in Codex account's visible models through a private,
// short-lived app-server. It is read-only and never takes the flow slot. A
// bundled catalog cannot show what an account may use, so nothing is returned
// without a signed-in account.
func (c *Controller) Models(ctx context.Context, runtime string) ([]codexrpc.Model, error) {
	if runtime != "codex" {
		return nil, ErrNoModels
	}
	r := c.opts.Ready(ctx, runtime)
	if r.Path == "" || !r.Supported || !r.SignedIn {
		return nil, ErrNoModels
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	go func() { // a closing controller ends the query
		select {
		case <-c.stop.Done():
			cancel()
		case <-ctx.Done():
		}
	}()
	env := c.opts.Env
	if env == nil {
		env = os.Environ()
	}
	cl, err := codexrpc.Start(r.Path, env)
	if err != nil {
		return nil, ErrNoModels
	}
	defer cl.Close()
	if err := cl.Initialize(ctx); err != nil {
		return nil, ErrNoModels
	}
	models, err := cl.Models(ctx)
	if err != nil {
		return nil, ErrNoModels
	}
	return models, nil
}

// ensureCodexProfile creates an explicitly configured but missing CODEX_HOME
// (private, empty) because Codex exits before replying when it is absent. It
// never touches an existing directory or the default profile location, and
// refuses relative paths. env nil means the process environment.
func ensureCodexProfile(env []string) bool {
	if env == nil {
		env = os.Environ()
	}
	home := ""
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "CODEX_HOME="); ok {
			home = v // the last assignment wins
		}
	}
	if home == "" {
		return true
	}
	if !filepath.IsAbs(home) {
		return false
	}
	if _, err := os.Stat(home); err == nil {
		return true
	}
	return os.MkdirAll(home, 0o700) == nil
}
