package launch

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

var (
	ErrUnsupported = errors.New("runtime cannot be launched")
	// ErrStale means the caller acted on a request or dialog that is no longer
	// the current one.
	ErrStale = errors.New("request is no longer current")
	// ErrQueued means a follow-up is waiting, so the turn was not interrupted.
	ErrQueued = errors.New("a follow-up is queued")
	// ErrUnconfirmed means something may have been written without effect.
	ErrUnconfirmed = errors.New("delivery is unconfirmed")
	// ErrModeChanged means the permission mode is no longer the one the caller
	// showed for the launch.
	ErrModeChanged = errors.New("permission mode has changed")
	// ErrUnsupportedInput means the runtime would change this input before it
	// reaches the agent. Nothing was written and the original text is retained.
	ErrUnsupportedInput = errors.New("runtime cannot deliver this input unchanged")
	// ErrNativeUnavailable means a run's own session cannot be forked. Its
	// record stays readable, and a handoff may still work.
	ErrNativeUnavailable = errors.New("native resume is unavailable")
	// Each of these is ErrUnsupportedInput for a reason the user can act on.
	ErrUnsupportedTabs  error = unsupported{"unsupported_tabs", "it replaces tabs"}
	ErrUnsupportedStart error = unsupported{"unsupported_start", "it runs text after a leading ! as a command"}
	// ErrUnsupportedEnd is for space, a line break or a backslash ending it.
	ErrUnsupportedEnd error = unsupported{"unsupported_end", "it changes how the text ends"}
	// ErrUnsupportedExit is for text the runtime takes as its command to quit.
	ErrUnsupportedExit error = unsupported{"unsupported_exit", "it quits on this text"}
	// ErrUnsupportedCommand is for text the runtime may take as another command.
	ErrUnsupportedCommand error = unsupported{"unsupported_command", "it takes this text as a command"}
	// ErrUnsupportedCharacters is for invisible or decomposed characters.
	ErrUnsupportedCharacters error = unsupported{"unsupported_characters", "it replaces some characters"}
)

type unsupported struct{ code, reason string }

func (u unsupported) Error() string { return u.reason + ": " + ErrUnsupportedInput.Error() }
func (u unsupported) Unwrap() error { return ErrUnsupportedInput }

// UnsupportedCode names, for the page, why an input is ErrUnsupportedInput.
func UnsupportedCode(err error) string {
	var u unsupported
	if errors.As(err, &u) {
		return u.code
	}
	return "unsupported_input"
}

// check refuses a text the adapter says its runtime would change.
func check(adapter Adapter, wire string) error {
	if c, ok := adapter.(TextChecker); ok {
		return c.CheckText(wire)
	}
	return nil
}

func trimEnd(adapter Adapter, text string) string {
	if t, ok := adapter.(EndTrimmer); ok {
		return t.TrimEnd(text)
	}
	return text
}

// Options configures a Controller.
type Options struct {
	// Workspace is the root of Lunar's product tracker, empty where there is
	// none.
	Workspace string
	// Environment, if set, prepares what the process of a reserved run needs
	// besides its runtime, and returns env, its environment, with the additions.
	// An error fails the launch.
	Environment func(run runs.Run, env []string) ([]string, error)
	// Adapters by runtime name.
	Adapters map[string]Adapter
	// AckTimeout is how long a sent input waits for its acknowledgment before
	// its delivery is unknown; 30s by default.
	AckTimeout time.Duration
	// TrustTimeout bounds each wait for a trust dialog to react; 3s by default.
	TrustTimeout time.Duration
	// StartTimeout is how long a run may show nothing Lunar recognizes before
	// the user is told; 30s by default. The run goes on.
	StartTimeout time.Duration
	// ContextBudget is the total size in bytes a handoff to a runtime may
	// spend; room for the user's first message is kept out of it, so the
	// context document itself is smaller.
	// A runtime without an entry has a default.
	ContextBudget map[string]int
	// ValidateTarget, if set, is asked whether a handoff's destination runtime
	// offers the model and effort, from its own catalog, when the handoff is
	// reserved. An error refuses it as runs.ErrInvalid before anything is
	// reserved, so that a source's model name is never taken for a target's.
	ValidateTarget func(ctx context.Context, runtime, model, effort string) error
	// Remote runs the agents of remote runs. Without it none can be launched or
	// ended here.
	Remote RemoteHost
	// GuardRemoteReservation serializes the final permission check and
	// reservation with maintenance of the selected machine or directory.
	GuardRemoteReservation func(context.Context, board.RemoteLaunch) (func(), error)
}

// Board is what a Controller reads of Lunar's board: the card and folder that
// Launch, LaunchRemote and Continue start from. Nothing else needs it.
type Board interface {
	Card(ctx context.Context, id string) (board.CardDetail, error)
	PrepareLaunch(ctx context.Context, folderID int64) (board.Launch, error)
}

// Controller drives the runs of one data root. It is safe for concurrent use.
type Controller struct {
	runs  *runs.Manager
	board Board
	opts  Options

	mu     sync.Mutex
	locks  map[string]*sync.Mutex
	prompt map[string]shownDialog
	// offScreen is the request each run's latest observation could not answer,
	// empty if it could answer any. A run without an entry has not been observed
	// since Lunar started, or could not be lately: nothing of it is offered.
	offScreen map[string]string
	// blocked is the Blocked of each run's latest observation.
	blocked map[string]string
	// composer are the ready runs whose latest observation showed a composer.
	composer map[string]bool
	// booting is since when each starting run has shown nothing recognized.
	booting map[string]time.Time
	// settling are the ended runs Tick is settling in the background, and
	// failures what went wrong there since the last Tick.
	settling map[string]bool
	failures []error
	settlers sync.WaitGroup
	slots    chan struct{}
	// cache holds normalized ancestors, which never change once ended.
	cache segCache
}

// maxSettling is how many ended runs Tick settles at a time.
const maxSettling = 4

// New makes a Controller. Its state is read back from the run store, so a new
// one carries on where an earlier process stopped. store may be nil where there
// is no board, as on a remote machine: runs are then started with LaunchPrepared
// alone.
func New(agents *runs.Manager, store Board, opts Options) *Controller {
	if opts.AckTimeout == 0 {
		opts.AckTimeout = 30 * time.Second
	}
	if opts.TrustTimeout == 0 {
		opts.TrustTimeout = 3 * time.Second
	}
	if opts.StartTimeout == 0 {
		opts.StartTimeout = 30 * time.Second
	}
	return &Controller{runs: agents, board: store, opts: opts,
		locks: map[string]*sync.Mutex{}, prompt: map[string]shownDialog{},
		offScreen: map[string]string{}, blocked: map[string]string{}, composer: map[string]bool{}, booting: map[string]time.Time{},
		settling: map[string]bool{}, slots: make(chan struct{}, maxSettling)}
}

func (c *Controller) lock(runID string) func() {
	l := c.runLock(runID)
	l.Lock()
	return l.Unlock
}

func (c *Controller) runLock(runID string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.locks[runID]
	if l == nil {
		l = &sync.Mutex{}
		c.locks[runID] = l
	}
	return l
}

// Request asks for a run on a card.
type Request struct {
	// Key makes retries of one launch return its run.
	Key      string         `json:"key"`
	CardID   string         `json:"-"`
	FolderID int64          `json:"folderId"`
	TargetID board.TargetID `json:"targetId"`
	Runtime  string         `json:"runtime"`
	Model    string         `json:"model"`
	Effort   string         `json:"effort"`
	Prompt   string         `json:"prompt"`
	// Mode, if set, is the permission mode the user was shown. A new run is
	// refused under any other.
	Mode board.PermissionMode `json:"mode"`
}

// kickoff is the Lunar-authored context of a local run.
func kickoff(card board.CardDetail) string {
	return introduce(card, "You were started from Lunar on card %s, in the %s column.",
		"BDD_WORKSPACE already selects Lunar's tracker, which holds this card even if this directory has a tracker of its own.")
}

// RemoteKickoff is the Lunar-authored context of a run on an SSH machine, for
// remote.LaunchArgs.System. It counts on the bdd command that a relay with
// remote.CapabilityBoard gives its agents.
func RemoteKickoff(card board.CardDetail) string {
	return introduce(card, "You were started from Lunar on card %s, in the %s column. You work on a remote machine; Lunar and its tracker are on the user's computer.",
		`Here bdd is Lunar's own command, which reaches that tracker through Lunar, even if this directory has a tracker of its own. If your shell finds another bdd, run "$LUNAR_BDD" instead.
It works as usual, except that it sets the workspace and the actor itself and takes no file paths: pass text inline or with --stdin, add an attachment with "attachment add <card> - --filename <name>" and read one with "attachment show <id> --data". Paths it prints are on the user's computer, not here.
While Lunar is not connected, "bdd prime" and "bdd show" of this card answer from a copy that may be out of date, and "bdd note" on this card keeps the note and adds it once Lunar is back: do not write it again. Everything else says that nothing was done; go on and try again later. If it says that it is unknown whether a command took effect, look before you repeat it.`)
}

func introduce(card board.CardDetail, start, tracker string) string {
	policy := "Follow the user's request. If it is unclear whether they want the card refined or the work carried out, ask."
	if card.Column == board.Draft {
		policy = "The card is a draft: by default investigate and refine it. Implement it only when the user explicitly asks for implementation."
	}
	return fmt.Sprintf(start, card.ID, card.ColumnName) + fmt.Sprintf(`
Run "bdd prime" and "bdd show %s" for its current title, description, acceptance criteria and notes. Read the card again after it is edited. %s
%s
Starting this session did not claim, move or close the card.`, card.ID, tracker, policy)
}

// RunMark is the last line of a run's System text. A runtime's record that holds
// it is that run's own.
func RunMark(runID string) string { return "Lunar run: " + runID }

// clean normalizes user text, refusing what could not be sent as typed: control
// characters could end a paste early or act as keys.
func clean(text string) (string, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if !utf8.ValidString(text) || strings.TrimSpace(text) == "" || strings.ContainsFunc(text, func(r rune) bool {
		return r != '\n' && r != '\t' && unicode.IsControl(r)
	}) {
		return "", fmt.Errorf("text is blank or has control characters: %w", runs.ErrInvalid)
	}
	return text, nil
}

// Prompt prepares the generated bug report prompt and checks whether the
// runtime would accept it on launch.
func (c *Controller) Prompt(runtime, text string) (string, error) {
	adapter := c.opts.Adapters[runtime]
	if adapter == nil {
		return "", ErrUnsupported
	}
	text, err := clean(text)
	if err != nil {
		return "", err
	}
	if _, ok := adapter.(EndTrimmer); ok {
		text = trimEnd(adapter, text)
	} else {
		text = strings.TrimRightFunc(text, unicode.IsSpace)
	}
	return text, check(adapter, adapter.FirstTurn("", text))
}

// Launch starts a run on a card. It returns the run along with an error when one
// was reserved. The card is left as it is.
func (c *Controller) Launch(ctx context.Context, req Request) (runs.Run, error) {
	if req.TargetID != "" {
		if req.FolderID != 0 {
			return runs.Run{}, runs.ErrInvalid
		}
		return c.LaunchRemote(ctx, RemoteRequest{Key: req.Key, CardID: req.CardID, TargetID: req.TargetID,
			Runtime: req.Runtime, Model: req.Model, Effort: req.Effort, Prompt: req.Prompt, Mode: req.Mode})
	}
	prompt, err := clean(req.Prompt)
	if err != nil {
		return runs.Run{}, err
	}
	if req.Key == "" {
		return runs.Run{}, fmt.Errorf("launch needs a request key: %w", runs.ErrInvalid)
	}
	// A retry is answered from the first attempt, even if the folder or the
	// permission mode has changed since.
	if run, err := c.runs.ByKey(ctx, req.CardID, req.Key); err == nil {
		return run, c.sameLaunch(ctx, run, req, prompt)
	} else if !errors.Is(err, runs.ErrNotFound) {
		return runs.Run{}, err
	}
	adapter := c.opts.Adapters[req.Runtime]
	if adapter == nil {
		return runs.Run{}, ErrUnsupported
	}
	card, err := c.board.Card(ctx, req.CardID)
	if err != nil {
		return runs.Run{}, err
	}
	prepared, err := c.board.PrepareLaunch(ctx, req.FolderID)
	if err != nil {
		return runs.Run{}, err
	}
	if req.Mode != "" && req.Mode != prepared.PermissionMode {
		return runs.Run{}, ErrModeChanged
	}
	spec := runs.Spec{CardID: card.ID, Cwd: prepared.Dir, Runtime: req.Runtime, Model: req.Model,
		Effort: req.Effort, Mode: string(prepared.PermissionMode)}
	system := kickoff(card)
	runID, err := runs.NewRunID()
	if err != nil {
		return runs.Run{}, err
	}
	system += "\n" + RunMark(runID)
	wire := trimEnd(adapter, adapter.FirstTurn(system, prompt))
	if err := check(adapter, wire); err != nil {
		return runs.Run{}, err
	}
	first := runs.Kickstart{FolderID: req.FolderID, RunID: runID,
		Input: runs.Input{Text: prompt, Wire: wire}}
	run, err := c.runs.StartWithKickoff(ctx, spec, req.Key, first,
		c.command(ctx, adapter, Start{Mode: runs.StartFresh, System: system, Standing: system}))
	// The same key may have won while this request waited to reserve, which the
	// run store judges by the spec alone: compare what the winner was asked.
	if run.ID == "" && errors.Is(err, runs.ErrConflict) {
		if first, findErr := c.runs.ByKey(ctx, req.CardID, req.Key); findErr == nil {
			return first, c.sameLaunch(ctx, first, req, prompt)
		}
	}
	if err == nil {
		err = c.sameLaunch(ctx, run, req, prompt)
	}
	return run, err
}

// Prepared is a launch that was decided on elsewhere, with everything a run
// needs, so that starting it reads no board.
type Prepared struct {
	// RunID is the run's ID, and Key the request it is started under. A run ID is
	// started once: under another key it is an error.
	RunID, Key string
	// Dir is an existing directory, free of symbolic links.
	Dir                    string
	Runtime, Model, Effort string
	Mode                   board.PermissionMode
	// System is Lunar's context for the agent, to which the run's RunMark is
	// added, and Prompt the user's first message.
	System, Prompt string
}

// PreparedContinuation starts an empty composer on a relay after the relay has
// verified the source in its own store.
func (c *Controller) PreparedContinuation(ctx context.Context, p Prepared, mode runs.StartMode, source runs.Run, standing string) (runs.Run, error) {
	adapter := c.opts.Adapters[p.Runtime]
	if adapter == nil {
		return runs.Run{}, ErrUnsupported
	}
	system, err := clean(p.System)
	if err != nil {
		return runs.Run{}, err
	}
	standing, err = clean(standing)
	if err != nil {
		return runs.Run{}, err
	}
	mark := "\n" + RunMark(p.RunID)
	opening := runs.Opening{Mode: mode, SourceID: source.ID, SourceSession: source.RuntimeSession, System: system + mark}
	start := Start{Mode: mode, System: opening.System, Standing: standing + mark}
	if mode == runs.StartNative {
		start.Source = &source
	}
	spec := runs.Spec{CardID: source.CardID, Cwd: p.Dir, Runtime: p.Runtime, Model: p.Model, Effort: p.Effort, Mode: string(p.Mode)}
	return c.runs.StartWithKickoff(ctx, spec, p.Key, runs.Kickstart{RunID: p.RunID, Opening: &opening},
		c.command(ctx, adapter, start))
}

// ProbeNative checks the adapter and its recorded transcript boundary in this store.
func (c *Controller) ProbeNative(ctx context.Context, source runs.Run) (string, error) {
	adapter := c.opts.Adapters[source.Runtime]
	if _, ok := adapter.(Forker); !ok {
		return remote.CodeNoFork, nil
	}
	err := c.forkable(ctx, adapter, source)
	if errors.Is(err, ErrNativeUnavailable) {
		opening, err := c.runs.Opening(ctx, source.ID)
		if err != nil {
			return "", err
		}
		if opening != nil && opening.ContextPending {
			return remote.CodePendingContext, nil
		}
		return remote.CodeNoSession, nil
	}
	return "", err
}

// LaunchPrepared starts a run from p. Like Launch, it returns the run along with
// an error when one was reserved. The run stands in for a card of its own.
func (c *Controller) LaunchPrepared(ctx context.Context, p Prepared) (runs.Run, error) {
	if p.RunID == "" || p.Key == "" || p.Mode != board.ModeAuto && p.Mode != board.ModeYOLO {
		return runs.Run{}, fmt.Errorf("launch needs a run ID, a request key and a permission mode: %w", runs.ErrInvalid)
	}
	prompt, err := clean(p.Prompt)
	if err != nil {
		return runs.Run{}, err
	}
	system := RunMark(p.RunID)
	if p.System != "" {
		text, err := clean(p.System)
		if err != nil {
			return runs.Run{}, err
		}
		system = text + "\n" + system
	}
	adapter := c.opts.Adapters[p.Runtime]
	if adapter == nil {
		return runs.Run{}, ErrUnsupported
	}
	wire := trimEnd(adapter, adapter.FirstTurn(system, prompt))
	if err := check(adapter, wire); err != nil {
		return runs.Run{}, err
	}
	spec := runs.Spec{CardID: p.RunID, Cwd: p.Dir, Runtime: p.Runtime, Model: p.Model, Effort: p.Effort, Mode: string(p.Mode)}
	return c.runs.StartWithKickoff(ctx, spec, p.Key,
		runs.Kickstart{RunID: p.RunID, Input: runs.Input{Text: prompt, Wire: wire}},
		c.command(ctx, adapter, Start{Mode: runs.StartFresh, System: system, Standing: system}))
}

func (c *Controller) sameLaunch(ctx context.Context, run runs.Run, req Request, prompt string) error {
	if run.Remote != nil {
		return fmt.Errorf("request key reused with a local folder: %w", runs.ErrConflict)
	}
	state, err := c.runs.Interaction(ctx, run.ID)
	if err != nil {
		return err
	}
	first, err := c.runs.Input(ctx, run.ID, runs.Kickoff)
	if err != nil {
		return err
	}
	if run.Runtime != req.Runtime || run.Model != req.Model || run.Effort != req.Effort ||
		state.FolderID != req.FolderID || first == nil || first.Text != prompt {
		return fmt.Errorf("request key reused with other selections: %w", runs.ErrConflict)
	}
	return nil
}

// command builds the process of a run once it is reserved.
func (c *Controller) command(ctx context.Context, adapter Adapter, s Start) func(runs.Run) (runs.Command, error) {
	return func(run runs.Run) (runs.Command, error) {
		s.Run = run
		command, err := adapter.Command(context.WithoutCancel(ctx), s)
		if err != nil {
			return command, err
		}
		return c.commandEnvironment(run, command)
	}
}

func (c *Controller) commandEnvironment(run runs.Run, command runs.Command) (runs.Command, error) {
	if c.opts.Workspace != "" {
		command.Env = append(command.Env, "BDD_WORKSPACE="+c.opts.Workspace)
	}
	var err error
	if c.opts.Environment != nil {
		command.Env, err = c.opts.Environment(run, command.Env)
	}
	return command, err
}

// Continuation asks for a run that continues an ended one of the same card, in
// that run's folder.
type Continuation struct {
	// Key makes retries of one continuation return its run.
	Key      string
	CardID   string
	SourceID string
	TargetID board.TargetID
	// Mode is runs.StartNative or runs.StartHandoff.
	Mode runs.StartMode
	// Runtime, Model and Effort are the destination of a handoff. A native
	// continuation takes the source's, and these are ignored.
	Runtime, Model, Effort string
	// Context, if set, is the earlier conversation a handoff gives the new
	// session. Left empty, it is built from the source's branch, as Briefing
	// shows it; a branch with nothing readable is refused, rather than start
	// an empty conversation.
	Context string
	// Permission, if set, is the permission mode the user was shown.
	Permission      board.PermissionMode
	recoveryPeerKey string
}

// Continue starts a run that continues another and sends it nothing: it becomes
// ready with an empty composer, and Send gives it its first turn. The new run
// takes the current permission mode. As with Launch, it returns the run along
// with an error when one was reserved.
func (c *Controller) Continue(ctx context.Context, req Continuation) (runs.Run, error) {
	if req.Key == "" || req.Mode != runs.StartNative && req.Mode != runs.StartHandoff {
		return runs.Run{}, fmt.Errorf("continuation needs a request key and a mode: %w", runs.ErrInvalid)
	}
	if run, err := c.runs.ByKey(ctx, req.CardID, req.Key); err == nil {
		return c.confirmContinuation(ctx, run, req)
	} else if !errors.Is(err, runs.ErrNotFound) {
		return runs.Run{}, err
	}
	source, err := c.runs.Run(ctx, req.SourceID)
	if err != nil {
		return runs.Run{}, err
	}
	if source.CardID != req.CardID {
		return runs.Run{}, runs.ErrNotFound
	}
	if req.TargetID != "" && (source.Remote == nil || string(req.TargetID) != source.Remote.Target) {
		return runs.Run{}, ErrContinuationTarget
	}
	if source.Live() {
		return source, runs.ErrCardBusy
	}
	// Whoever holds the card is named before anything is built; the reservation
	// below stays the judge of a race.
	if holder, err := c.runs.Latest(ctx, req.CardID); err == nil && holder.Live() {
		if first, err := c.runs.ByKey(ctx, req.CardID, req.Key); err == nil {
			return c.confirmContinuation(ctx, first, req)
		}
		return holder, runs.ErrCardBusy
	} else if err != nil && !errors.Is(err, runs.ErrNotFound) {
		return runs.Run{}, err
	}
	if source.Remote != nil {
		return c.continueRemote(ctx, req, source)
	}
	runtime, model, effort := req.Runtime, req.Model, req.Effort
	if req.Mode == runs.StartNative {
		runtime, model, effort = source.Runtime, source.Model, source.Effort
	}
	adapter := c.opts.Adapters[runtime]
	if adapter == nil {
		return runs.Run{}, ErrUnsupported
	}
	if (req.Mode == runs.StartHandoff || req.recoveryPeerKey != "") && c.opts.ValidateTarget != nil {
		if err := c.opts.ValidateTarget(ctx, runtime, model, effort); err != nil {
			return runs.Run{}, fmt.Errorf("%w: %w", err, runs.ErrInvalid)
		}
	}
	opening := runs.Opening{Mode: req.Mode, SourceID: source.ID, SourceSession: source.RuntimeSession}
	var history string
	cutoff := int64(-1)
	if req.Mode == runs.StartNative {
		if err := c.forkable(ctx, adapter, source); err != nil {
			return runs.Run{}, err
		}
	} else if history, cutoff, err = c.handoffContext(ctx, req, source); err != nil {
		return runs.Run{}, fmt.Errorf("handoff context: %w", err)
	} else {
		opening.ContextDigest = contextDigest(history)
	}
	card, err := c.board.Card(ctx, req.CardID)
	if err != nil {
		return runs.Run{}, err
	}
	from, err := c.runs.Interaction(ctx, source.ID)
	if err != nil {
		return runs.Run{}, err
	}
	prepared, err := c.board.PrepareLaunch(ctx, from.FolderID)
	if err != nil {
		return runs.Run{}, err
	}
	// The folder may since have come to mean another directory.
	if prepared.Dir != source.Cwd {
		return runs.Run{}, fmt.Errorf("the folder no longer leads to %s: %w", source.Cwd, runs.ErrNoDirectory)
	}
	if req.Permission != "" && req.Permission != prepared.PermissionMode {
		return runs.Run{}, ErrModeChanged
	}
	runID, err := runs.NewRunID()
	if err != nil {
		return runs.Run{}, err
	}
	system, mark := kickoff(card), "\n"+RunMark(runID)
	start := Start{Mode: req.Mode, Standing: system + mark}
	if history != "" {
		system += "\n\n" + history
	}
	opening.System = system + mark
	start.System = opening.System
	if req.Mode == runs.StartNative {
		start.Source = &source
	}
	spec := runs.Spec{CardID: card.ID, Cwd: prepared.Dir, Runtime: runtime, Model: model,
		Effort: effort, Mode: string(prepared.PermissionMode)}
	build := c.command(ctx, adapter, start)
	if req.recoveryPeerKey != "" && req.Mode == runs.StartNative {
		build = c.recoveryCommand(ctx, adapter, source, start)
	}
	run, err := c.runs.StartWithKickoff(ctx, spec, req.Key,
		runs.Kickstart{FolderID: from.FolderID, RunID: runID, Opening: &opening,
			RecoveryPeerKey: req.recoveryPeerKey}, c.frozen(cutoff, build))
	if run.ID == "" && errors.Is(err, runs.ErrConflict) {
		if first, findErr := c.runs.ByKey(ctx, req.CardID, req.Key); findErr == nil {
			return first, c.sameContinuation(ctx, first, req)
		}
	}
	if err == nil {
		err = c.sameContinuation(ctx, run, req)
	}
	return run, err
}

// handoffContext is the context of a handoff, with the last event of the source
// it covers, or -1 for context the caller wrote.
func (c *Controller) handoffContext(ctx context.Context, req Continuation, source runs.Run) (string, int64, error) {
	if req.Context != "" {
		text, err := clean(req.Context)
		return text, -1, err
	}
	b, err := c.Briefing(ctx, req.CardID, source.ID, req.Runtime)
	return b.Text, b.SourceSeq, err
}

// frozen refuses to start a session whose context was built from a source that
// has gained events since, so that the context and the lineage the run is
// reserved with always cover the same record. Nothing is spawned then.
func (c *Controller) frozen(cutoff int64, build func(runs.Run) (runs.Command, error)) func(runs.Run) (runs.Command, error) {
	return func(run runs.Run) (runs.Command, error) {
		if cutoff >= 0 && run.Lineage != nil && run.Lineage.SourceSeq != cutoff {
			return runs.Command{}, fmt.Errorf("the source conversation changed while the context was built: %w", runs.ErrConflict)
		}
		return build(run)
	}
}

// forkable checks that the source's own session can be forked. The session is
// only ever the one recorded for that run, never one guessed.
func (c *Controller) forkable(ctx context.Context, adapter Adapter, source runs.Run) error {
	forker, ok := adapter.(Forker)
	if !ok || source.RuntimeSession == "" {
		return ErrNativeUnavailable
	}
	// A handoff that never delivered its context has a session without it.
	opening, err := c.runs.Opening(ctx, source.ID)
	if err != nil {
		return err
	}
	if opening != nil && opening.ContextPending {
		return ErrNativeUnavailable
	}
	from, err := c.runs.Interaction(ctx, source.ID)
	if err != nil {
		return err
	}
	return forker.CheckFork(ctx, source, from.Cursor)
}

func (c *Controller) sameContinuation(ctx context.Context, run runs.Run, req Continuation) error {
	opening, err := c.runs.Opening(ctx, run.ID)
	if err != nil {
		return err
	}
	if req.TargetID != "" && (run.Remote == nil || run.Remote.Target != string(req.TargetID)) {
		return ErrContinuationTarget
	}
	if run.Recovery != (req.recoveryPeerKey != "") || opening == nil || opening.Mode != req.Mode || opening.SourceID != req.SourceID ||
		run.Remote != nil && req.Permission != "" && string(req.Permission) != run.Mode ||
		req.Mode == runs.StartHandoff && (run.Runtime != req.Runtime || run.Model != req.Model || run.Effort != req.Effort ||
			req.Context != "" && opening.ContextDigest != contextDigest(req.Context)) {
		return fmt.Errorf("request key reused with other selections: %w", runs.ErrConflict)
	}
	return nil
}

// contextDigest identifies a handoff's context as it would be stored, or is
// empty for one that would be refused.
func contextDigest(text string) string {
	history, err := clean(text)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(history)))
}

// Tick brings every live run forward: it records what the runtimes report and
// delivers what is due. It needs no browser. Runs that have ended are settled in
// the background, under ctx, because reading their last records can take long;
// a failure there is returned by a later Tick, which tries again.
func (c *Controller) Tick(ctx context.Context) error {
	live, err := c.runs.Live(ctx)
	if err != nil {
		return err
	}
	ended, err := c.runs.Unclosed(ctx)
	if err != nil {
		return err
	}
	c.mu.Lock()
	errs := c.failures
	c.failures = nil
	c.mu.Unlock()
	for _, run := range ended {
		c.settle(ctx, run.ID)
	}
	for _, run := range live {
		errs = append(errs, c.drive(ctx, run.ID))
	}
	return errors.Join(errs...)
}

// Wait returns once nothing Tick started is still running. It must not overlap
// with Tick.
func (c *Controller) Wait() { c.settlers.Wait() }

// Settling reports whether an asynchronous reader started by Tick can still
// change run state. Fence Tick before using this to quiesce a controller.
func (c *Controller) Settling() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.settling) > 0
}

// settle starts settling an ended run, unless that is already under way.
func (c *Controller) settle(ctx context.Context, runID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.settling[runID] {
		return
	}
	c.settling[runID] = true
	c.settlers.Go(func() {
		c.slots <- struct{}{}
		err := c.Step(ctx, runID)
		<-c.slots
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.settling, runID)
		if err != nil {
			c.failures = append(c.failures, err)
		}
	})
}

// drive is Step for a live run, without holding up the others: a run that
// another call is busy with, or that has ended since, is left to the next Tick.
func (c *Controller) drive(ctx context.Context, runID string) error {
	l := c.runLock(runID)
	if !l.TryLock() {
		return nil
	}
	defer l.Unlock()
	run, err := c.runs.Run(ctx, runID)
	if err != nil || !run.Live() {
		return err
	}
	return c.advance(ctx, run, true)
}

// Step is Tick for one run.
func (c *Controller) Step(ctx context.Context, runID string) error {
	defer c.lock(runID)()
	return c.step(ctx, runID, true)
}

// Recover rebuilds the observation of a run without driving its runtime or
// sending any command. The caller excludes concurrent ticks and commands.
func (c *Controller) Recover(ctx context.Context, runID string) error {
	defer c.lock(runID)()
	return c.step(ctx, runID, false)
}

// step records and settles one run, whose lock is held. Nothing is written to
// its pane or decided by its adapter unless send is set.
func (c *Controller) step(ctx context.Context, runID string, send bool) error {
	run, err := c.runs.Run(ctx, runID)
	if err != nil {
		return err
	}
	return c.advance(ctx, run, send)
}

// advance is step for a run just read, taking it as live or ended as it was then.
func (c *Controller) advance(ctx context.Context, run runs.Run, send bool) error {
	runID := run.ID
	adapter := c.opts.Adapters[run.Runtime]
	// Local adapters read local panes and files: a remote run has neither.
	if adapter == nil || run.Remote != nil {
		return nil
	}
	state, err := c.runs.Interaction(ctx, runID)
	if errors.Is(err, runs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !run.Live() {
		c.setTrust(run, nil)
		c.setBooting(runID, false)
		c.setComposer(runID, false)
		// Another call may have settled it while this one waited for the lock.
		if state.Closed {
			return nil
		}
		if !run.ForkRefused {
			if _, err := c.observe(ctx, adapter, run, "", state.Cursor); err != nil {
				if !unreadyNativeRecovery(run) || run.EndReason != runs.Exited || !definitiveForkRefusal(err) {
					return err
				}
				if _, err := c.runs.RefuseFork(ctx, run.ID); err != nil {
					return err
				}
			}
		}
		if err := adapter.End(ctx, run); err != nil {
			return err
		}
		return c.runs.CloseInteraction(ctx, runID)
	}
	if driver, ok := adapter.(Driver); ok && send && !run.Disconnected {
		if err := driver.Drive(ctx, run); err != nil {
			return fmt.Errorf("drive run %s: %w", run.ID, err)
		}
	}
	// Without a pane to read, what the runtime records still counts and
	// overdue sends still expire; only readiness and writes need a frame.
	var frame string
	term, err := c.runs.Terminal(ctx, runID)
	if err == nil {
		frame, err = term.Peek(ctx)
	}
	readable := err == nil
	if err != nil && !errors.Is(err, runs.ErrNotSent) {
		c.unobserved(runID)
		return err
	}
	seen, err := c.observe(ctx, adapter, run, frame, state.Cursor)
	if err != nil {
		if run.State == runs.Starting && unreadyNativeRecovery(run) && definitiveForkRefusal(err) {
			_, err = c.runs.RefuseFork(ctx, run.ID)
		}
		return err
	}
	// observe stored it; a send on this same tick has to see it too.
	if seen.RuntimeSession != "" {
		run.RuntimeSession = seen.RuntimeSession
	}
	if !readable {
		seen.Phase, seen.Trust = Booting, nil
	}
	c.setTrust(run, seen.Trust)
	ready := seen.Phase == Composer && run.State == runs.Starting
	// A fork is not ready, and so is sent nothing, until its own session is
	// recorded: until then its composer could be anyone's.
	if ready && run.RuntimeSession == "" {
		opening, err := c.runs.Opening(ctx, runID)
		if err != nil {
			return err
		}
		ready = opening == nil || opening.Mode != runs.StartNative
	}
	if ready {
		if err := c.runs.MarkReady(ctx, runID); err != nil {
			return err
		}
		run.State = runs.Ready
	}
	c.setBooting(runID, run.State == runs.Starting && (seen.Phase == Booting || seen.Phase == Composer ||
		(seen.Phase == Selector && seen.SelectorRequestID == "")))
	c.setComposer(runID, run.State == runs.Ready && seen.Phase == Composer)
	if err := c.expire(ctx, runID); err != nil {
		return err
	}
	if !send || seen.Phase != Composer || run.State != runs.Ready {
		return nil
	}
	return c.deliver(ctx, adapter, run, term, frame)
}

// observe records what the adapter reports. The cursor moves only after the
// records are stored; reading them again adds nothing.
func (c *Controller) observe(ctx context.Context, adapter Adapter, run runs.Run, frame, cursor string) (Observation, error) {
	seen, err := adapter.Observe(ctx, run, frame, cursor)
	if err != nil {
		c.unobserved(run.ID)
		return seen, fmt.Errorf("observe run %s: %w", run.ID, err)
	}
	if seen.RuntimeSession != "" && seen.RuntimeSession != run.RuntimeSession {
		opening, err := c.runs.Opening(ctx, run.ID)
		if err != nil {
			return seen, err
		}
		// Writing to the source's session would change it for every other fork.
		if opening != nil && opening.Mode == runs.StartNative && seen.RuntimeSession == opening.SourceSession {
			c.unobserved(run.ID)
			return seen, fmt.Errorf("observe run %s: it is in the session of the run it forked", run.ID)
		}
		if err := c.runs.SetRuntimeSession(ctx, run.ID, seen.RuntimeSession); err != nil {
			return seen, err
		}
	}
	for _, r := range seen.Records {
		if err := c.check(ctx, adapter, run.ID, &r); err != nil {
			return seen, err
		}
		ev, _, err := c.runs.Append(ctx, run.ID, r.SourceKey, r.Kind, r.Payload)
		if err != nil {
			return seen, err
		}
		if r.Accepts != "" {
			if err := c.runs.Accept(ctx, run.ID, r.Accepts, ev.Seq, r.Trimmed); err != nil {
				return seen, err
			}
		}
	}
	c.mu.Lock()
	c.offScreen[run.ID] = seen.OffScreen
	c.blocked[run.ID] = seen.Blocked
	c.mu.Unlock()
	if seen.Cursor != cursor {
		err = c.runs.SetCursor(ctx, run.ID, seen.Cursor)
	}
	return seen, err
}

// check lets an adapter compare the resolution of a request with the answer
// Lunar sent to it.
func (c *Controller) check(ctx context.Context, adapter Adapter, runID string, r *Record) error {
	checker, ok := adapter.(Checker)
	if !ok || r.Kind != runs.EventResolved {
		return nil
	}
	raw, err := c.runs.SentAnswer(ctx, runID, requestIDs(r.Payload).ID)
	if err != nil || raw == nil {
		return err
	}
	var sent Answer
	if err := json.Unmarshal(raw, &sent); err != nil {
		return err
	}
	r.Payload = checker.Check(sent, r.Payload)
	return nil
}

// unobserved forgets what the run's last observation allowed.
func (c *Controller) unobserved(runID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.offScreen, runID)
	delete(c.blocked, runID)
	delete(c.composer, runID)
}

func (c *Controller) setBooting(runID string, booting bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !booting {
		delete(c.booting, runID)
	} else if c.booting[runID].IsZero() {
		c.booting[runID] = time.Now()
	}
}

// Blocked says why a starting run needs the user outside Lunar, or is empty.
// slow means only that nothing recognized has shown for long.
func (c *Controller) Blocked(run runs.Run) (reason string, slow bool) {
	if run.State != runs.Starting {
		return "", false
	}
	if run.Remote != nil {
		if p := run.Remote.Prompts; p.Blocked != "" && !run.Disconnected {
			return "On " + run.Remote.Label + ": " + p.Blocked, p.Slow
		}
		return "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.blocked[run.ID] != "" {
		return c.blocked[run.ID], false
	}
	if since, ok := c.booting[run.ID]; !ok || time.Since(since) < c.opts.StartTimeout {
		return "", false
	}
	return "Nothing has been sent to the agent. The runtime may be showing a sign-in, an update or an error that Lunar doesn’t recognize. " +
		"To see it, run in a terminal: " + run.Attach() + " — or end the session.", true
}

// expire gives up waiting for acknowledgments that are overdue.
func (c *Controller) expire(ctx context.Context, runID string) error {
	if err := c.runs.ExpireAnswers(ctx, runID, time.Now().Add(-c.opts.AckTimeout)); err != nil {
		return err
	}
	for _, slot := range []runs.Slot{runs.Kickoff, runs.Queue} {
		in, err := c.runs.Input(ctx, runID, slot)
		if err != nil {
			return err
		}
		if in != nil && in.State == runs.Sending && time.Since(in.SentAt) > c.opts.AckTimeout {
			if err := c.runs.SettleInput(ctx, runID, in.ID, runs.Unknown, "no_acknowledgment"); err != nil {
				return err
			}
		}
	}
	return nil
}

// deliver sends the input that is due on a ready composer, if any. The kickoff
// comes first, and holds the queue until it is delivered or dismissed. A run
// without one is sent only what the user queues.
func (c *Controller) deliver(ctx context.Context, adapter Adapter, run runs.Run, term Terminal, peek string) error {
	first, err := c.runs.Input(ctx, run.ID, runs.Kickoff)
	if err != nil {
		return err
	}
	next := first
	if first == nil || first.State == runs.Delivered || first.State == runs.Cancelled {
		if next, err = c.runs.Input(ctx, run.ID, runs.Queue); err != nil || next == nil {
			return err
		}
	}
	if next.State != runs.Queued {
		return nil
	}
	if next != first {
		if idle, err := c.idle(ctx, run); err != nil || !idle {
			return err
		}
	}
	submit := adapter.Submit
	if next != first {
		wire, briefing, err := c.wire(ctx, adapter, run.ID, next.Text)
		if briefer, ok := adapter.(Briefer); ok && briefing != "" {
			submit = func(ctx context.Context, run runs.Run, term Terminal, text string) error {
				return briefer.SubmitBriefing(ctx, run, term, briefing, text)
			}
		}
		if err != nil {
			return err
		}
		if wire != next.Wire {
			if err := c.runs.SetWire(ctx, run.ID, next.ID, wire); err != nil {
				return err
			}
			next.Wire = wire
		}
	}
	frame, err := term.Frame(ctx)
	if errors.Is(err, runs.ErrNotSent) {
		return nil
	}
	if err != nil {
		return err
	}
	if frame != peek {
		state, err := c.runs.Interaction(ctx, run.ID)
		if err != nil {
			return err
		}
		seen, err := adapter.Observe(ctx, run, frame, state.Cursor)
		if err != nil || seen.Phase != Composer {
			return err
		}
	}
	if ok, err := c.runs.ClaimInput(ctx, run.ID, next.ID); err != nil || !ok {
		return err
	}
	err = submit(ctx, run, term, next.Wire)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrUnsupportedInput):
		return errors.Join(err, c.runs.SettleInput(ctx, run.ID, next.ID, runs.Failed, UnsupportedCode(err)))
	case errors.Is(err, runs.ErrNotSent):
		return c.runs.SettleInput(ctx, run.ID, next.ID, runs.Queued, "not_sent")
	default:
		return errors.Join(err, c.runs.SettleInput(ctx, run.ID, next.ID, runs.Unknown, "send_failed"))
	}
}

// idle reports whether a run waits for its next message: nothing is asked of the
// user, and after anything was written that turn has been reported over.
func (c *Controller) idle(ctx context.Context, run runs.Run) (bool, error) {
	activity, err := c.runs.Activity(ctx, run)
	if err != nil || activity.State != runs.ActivityIdle {
		return false, err
	}
	return c.runs.TurnOver(ctx, run.ID)
}

// wire is what to write for a follow-up of text: the text itself, except that a
// handoff's context goes with it until one such message is acknowledged. While
// it does, briefing is that context.
func (c *Controller) wire(ctx context.Context, adapter Adapter, runID, text string) (wire, briefing string, err error) {
	opening, err := c.runs.Opening(ctx, runID)
	if err != nil || opening == nil || !opening.ContextPending {
		return trimEnd(adapter, text), "", err
	}
	return trimEnd(adapter, adapter.FirstTurn(opening.System, text)), opening.System, nil
}

// TrustRequest is a folder trust dialog waiting for the user.
type TrustRequest struct {
	// ID names one appearance of a dialog. A later one, even about the same
	// folder, has another, so consent never carries over to it.
	ID      string `json:"id"`
	Runtime string `json:"runtime"`
	Dir     string `json:"dir"`
}

// shownDialog is a TrustRequest and what its dialog read as.
type shownDialog struct {
	request   TrustRequest
	dir, text string
}

// trustDir is the directory of a dialog that can be answered: only one asking
// about the run's own directory.
func trustDir(run runs.Run, p *TrustPrompt) (string, bool) {
	if p == nil {
		return "", false
	}
	dir, err := filepath.EvalSymlinks(p.Dir)
	return dir, err == nil && dir == run.Cwd
}

// setTrust records the dialog a run now shows, if any, and returns its ID. The
// ID lasts while the same dialog stays in view.
func (c *Controller) setTrust(run runs.Run, p *TrustPrompt) string {
	dir, ok := trustDir(run, p)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !ok {
		delete(c.prompt, run.ID)
		return ""
	}
	// The path is compared as the dialog spells it, before resolving.
	shown, held := c.prompt[run.ID]
	if !held || shown.dir != p.Dir || shown.text != p.Text {
		shown = shownDialog{TrustRequest{ID: "trust-" + rand.Text(), Runtime: run.Runtime, Dir: dir}, p.Dir, p.Text}
		c.prompt[run.ID] = shown
	}
	return shown.request.ID
}

// PendingTrust returns the trust dialog a run is waiting at, or nil.
func (c *Controller) PendingTrust(runID string) *TrustRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	if shown, ok := c.prompt[runID]; ok {
		return &shown.request
	}
	return nil
}

// dialog reads the pane of a run again, without recording anything, and returns
// its trust dialog if that is still the one named requestID.
func (c *Controller) dialog(ctx context.Context, adapter Adapter, run runs.Run, term Terminal, requestID string) (*TrustPrompt, error) {
	state, err := c.runs.Interaction(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	frame, err := term.Frame(ctx)
	if err != nil {
		return nil, err
	}
	seen, err := adapter.Observe(ctx, run, frame, state.Cursor)
	if err != nil {
		return nil, err
	}
	if seen.Phase != Trust {
		seen.Trust = nil
	}
	if id := c.setTrust(run, seen.Trust); id == "" || id != requestID {
		return nil, nil
	}
	if seen.Trust != nil && !verifiable(frame, seen.Trust) {
		seen.Trust.Highlighted = ""
	}
	return seen.Trust, nil
}

// verifiable reports whether the highlight of a dialog is part of the frame's
// text, which is all that is compared when keys are written.
func verifiable(frame string, p *TrustPrompt) bool {
	has := func(text string) bool {
		return slices.ContainsFunc(strings.Split(text, "\n"), func(row string) bool {
			return strings.TrimRight(row, " \r") == strings.TrimRight(p.Highlighted, " \r")
		})
	}
	return strings.TrimSpace(p.Highlighted) != "" && p.Text != "" && has(frame) && !has(p.Text)
}

// press answers the dialog last read from term. Nothing is pressed if the screen
// has changed since, and a replacement dialog needs consent of its own.
func press(ctx context.Context, term Terminal, keys []string) error {
	return stale(term.Keys(ctx, keys...))
}

// Trust accepts the dialog requestID on the user's behalf, whatever the
// permission mode. The frame is read again before anything is pressed, and
// confirmation is pressed only on a frame that highlights trusting this folder.
func (c *Controller) Trust(ctx context.Context, runID, requestID string) error {
	if run, err := c.remoteRun(ctx, runID); err != nil || run != nil {
		_, err := c.trustRemote(ctx, run, requestID, remote.DecisionTrust, err)
		return err
	}
	defer c.lock(runID)()
	ctx = context.WithoutCancel(ctx)
	run, err := c.runs.Run(ctx, runID)
	if err != nil {
		return err
	}
	adapter := c.opts.Adapters[run.Runtime]
	if adapter == nil || !run.Live() {
		return ErrStale
	}
	term, err := c.runs.Terminal(ctx, runID)
	if err != nil {
		return stale(err)
	}
	state, err := c.runs.Interaction(ctx, runID)
	if err != nil {
		return err
	}
	prompt, err := c.dialog(ctx, adapter, run, term, requestID)
	if err != nil {
		return stale(err)
	}
	if prompt == nil || prompt.Highlighted == "" {
		return ErrStale
	}
	if !prompt.Selected {
		if err := press(ctx, term, prompt.Move); err != nil {
			return err
		}
		for deadline := time.Now().Add(c.opts.TrustTimeout); ; time.Sleep(20 * time.Millisecond) {
			if prompt, err = c.dialog(ctx, adapter, run, term, requestID); err != nil {
				return stale(err)
			}
			if prompt == nil || prompt.Highlighted == "" {
				return ErrStale
			}
			if prompt.Selected {
				break
			}
			if time.Now().After(deadline) {
				return ErrUnconfirmed
			}
		}
	}
	// One consent confirms once: whatever shows from here on needs another.
	c.setTrust(run, nil)
	if err := press(ctx, term, prompt.Confirm); err != nil {
		return err
	}
	// Wait for the dialog to go, so that success means it was accepted.
	for deadline := time.Now().Add(c.opts.TrustTimeout); ; time.Sleep(20 * time.Millisecond) {
		frame, err := term.Frame(ctx)
		// A pane that cannot be read does not show that the dialog went.
		if err != nil && !errors.Is(err, runs.ErrNotSent) {
			return err
		}
		if err == nil {
			seen, err := adapter.Observe(ctx, run, frame, state.Cursor)
			if err != nil {
				return err
			}
			if _, ok := trustDir(run, seen.Trust); !ok || seen.Phase != Trust {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return ErrUnconfirmed
		}
	}
}

// CancelLaunch ends a run that has not become ready, from its trust dialog
// requestID. It presses nothing, and ends the run only while the pane still
// shows that dialog: a replaced or unreadable one is stale.
func (c *Controller) CancelLaunch(ctx context.Context, runID, requestID string) (runs.Run, error) {
	if run, err := c.remoteRun(ctx, runID); err != nil || run != nil {
		return c.trustRemote(ctx, run, requestID, remote.DecisionCancel, err)
	}
	defer c.lock(runID)()
	ctx = context.WithoutCancel(ctx)
	run, err := c.runs.Run(ctx, runID)
	if err != nil {
		return run, err
	}
	adapter := c.opts.Adapters[run.Runtime]
	if adapter == nil || !run.Live() || run.State == runs.Ready {
		return run, ErrStale
	}
	// Save what the runtime has recorded first, so that nothing slow comes
	// between reading the dialog and ending the run.
	_ = c.step(ctx, runID, false)
	term, err := c.runs.Terminal(ctx, runID)
	if err != nil {
		return run, stale(err)
	}
	prompt, err := c.dialog(ctx, adapter, run, term, requestID)
	if err != nil {
		return run, stale(err)
	}
	if prompt == nil {
		return run, ErrStale
	}
	run, err = c.runs.EndShowing(ctx, runID, term)
	if err != nil {
		return run, stale(err)
	}
	_ = c.step(ctx, runID, false)
	return run, nil
}

// stale marks a refusal to touch a screen that is not the one the caller saw.
func stale(err error) error {
	if errors.Is(err, runs.ErrNotSent) {
		return errors.Join(ErrStale, err)
	}
	return err
}

// End saves what the runtime has recorded, ends one run and no other, and
// settles it. A queued input is not sent on the way.
func (c *Controller) End(ctx context.Context, runID string) (runs.Run, error) {
	if c.opts.Remote != nil {
		// Not under the run's lock: this may wait for the machine.
		if run, err := c.runs.Run(ctx, runID); err != nil || run.Remote != nil {
			if err != nil || !run.Live() {
				return run, err
			}
			return c.opts.Remote.End(ctx, run)
		}
	}
	defer c.lock(runID)()
	return c.end(ctx, runID)
}

func (c *Controller) end(ctx context.Context, runID string) (runs.Run, error) {
	// A failure to read the runtime must not keep the user from ending it.
	_ = c.step(ctx, runID, false)
	run, err := c.runs.End(ctx, runID)
	if err != nil {
		return run, err
	}
	// Tick retries a flush that fails here.
	_ = c.step(ctx, runID, false)
	return run, nil
}

// refresh records what a live run, whose lock is held, has reported since the
// last tick, sending nothing. It comes before checking a caller's request ID.
func (c *Controller) refresh(ctx context.Context, runID string) error {
	run, err := c.runs.Run(ctx, runID)
	if err != nil || !run.Live() {
		return err
	}
	return c.step(ctx, runID, false)
}

// bound returns the pane of a run, whose lock is held, bound to a frame that may
// take a decision or an interrupt: a composer or a selector, never a trust
// dialog or anything unrecognized. Writes to it fail once the screen changes.
func (c *Controller) bound(ctx context.Context, adapter Adapter, run runs.Run) (Terminal, Observation, error) {
	term, err := c.runs.Terminal(ctx, run.ID)
	if err != nil {
		return nil, Observation{}, err
	}
	frame, err := term.Frame(ctx)
	if err != nil {
		return nil, Observation{}, err
	}
	state, err := c.runs.Interaction(ctx, run.ID)
	if err != nil {
		return nil, Observation{}, err
	}
	seen, err := c.observe(ctx, adapter, run, frame, state.Cursor)
	if err != nil {
		return nil, Observation{}, err
	}
	c.setTrust(run, seen.Trust)
	if seen.Phase != Composer && seen.Phase != Selector && seen.Phase != QuestionQueue {
		return nil, Observation{}, ErrStale
	}
	return term, seen, nil
}

// actionable returns the outstanding request that can be decided on, or nil.
func (c *Controller) actionable(ctx context.Context, runID string) (*runs.Event, error) {
	pending, err := c.runs.Pending(ctx, runID)
	if err != nil || pending == nil {
		return nil, err
	}
	if run, err := c.remoteRun(ctx, runID); err != nil || run != nil {
		// The relay says what its screen can take. A run out of sight takes nothing.
		if err != nil || run.Disconnected || run.Remote.Prompts.Request != requestIDs(pending.Payload).ID {
			return nil, err
		}
		return pending, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if id, seen := c.offScreen[runID]; !seen || id != "" && id == requestIDs(pending.Payload).ID {
		return nil, nil
	}
	return pending, nil
}

// current checks that requestID names the run's actionable request, or that
// there is none when it is empty.
func (c *Controller) current(ctx context.Context, runID, requestID string) (*runs.Event, error) {
	pending, err := c.actionable(ctx, runID)
	if err != nil {
		return nil, err
	}
	id := ""
	if pending != nil {
		id = requestIDs(pending.Payload).ID
	}
	if id != requestID {
		return nil, ErrStale
	}
	return pending, nil
}

// responseRequest also accepts open async questions. Interrupt uses current
// directly so only blocking requests can affect its turn checks.
func (c *Controller) responseRequest(ctx context.Context, run runs.Run, requestID string) (*runs.Event, error) {
	if run.Remote != nil && run.Disconnected {
		return nil, ErrStale
	}
	if run.Remote == nil || slices.ContainsFunc(run.Remote.Prompts.AsyncQuestions(), func(q remote.AsyncQuestion) bool {
		return q.ID == requestID && (q.Answer == "" || q.Answer == string(runs.Failed))
	}) {
		questions, err := c.runs.Questions(ctx, run.ID)
		if err != nil {
			return nil, err
		}
		for _, q := range questions {
			if requestIDs(q.Payload).ID == requestID {
				return &q, nil
			}
		}
	}
	return c.current(ctx, run.ID, requestID)
}

type ids struct {
	ID       string `json:"id"`
	Replaces string `json:"replaces"`
}

func requestIDs(payload json.RawMessage) (out ids) {
	// A request without ids is matched by the empty one.
	_ = json.Unmarshal(payload, &out)
	return out
}

// Input is a follow-up from one browser tab.
type Input struct {
	// ID is new for each message, and repeated when its request is retried.
	ID string `json:"id"`
	// Replaces is the queued item the tab saw, if any.
	Replaces string `json:"replaces"`
	// Request is the outstanding request the tab saw, if any.
	Request string `json:"request"`
	Text    string `json:"text"`
}

// Send queues a follow-up, which is delivered at once if the run is idle.
func (c *Controller) Send(ctx context.Context, runID string, in Input) error {
	text, err := clean(in.Text)
	if err != nil {
		return err
	}
	if in.ID == "" {
		return runs.ErrInvalid
	}
	err = func() error {
		defer c.lock(runID)()
		// A retry of an accepted send does not depend on the request.
		accepted, err := c.runs.WasQueued(ctx, runID, in.ID)
		if err != nil {
			return err
		}
		if !accepted {
			if err := c.refresh(ctx, runID); err != nil {
				return err
			}
			if _, err := c.current(ctx, runID, in.Request); err != nil {
				return err
			}
			run, err := c.runs.Run(ctx, runID)
			if err != nil {
				return err
			}
			if adapter := c.opts.Adapters[run.Runtime]; adapter != nil && (run.Remote == nil || run.Lineage == nil) {
				wire, _, err := c.wire(ctx, adapter, runID, text)
				if err != nil {
					return err
				}
				if err := check(adapter, wire); err != nil {
					return err
				}
			}
		}
		return c.runs.PutQueued(ctx, runID, in.ID, in.Replaces, text)
	}()
	if err != nil {
		return err
	}
	// The item is stored; a failure to deliver now shows on it or on a tick.
	_ = c.Step(context.WithoutCancel(ctx), runID)
	return nil
}

// Cancel withdraws a queued or unresolved input and returns it. op identifies
// the withdrawal across retries.
func (c *Controller) Cancel(ctx context.Context, runID, inputID, op string) (runs.Input, error) {
	defer c.lock(runID)()
	return c.runs.CancelInput(ctx, runID, inputID, op)
}

// Interrupt stops the turn in progress. requestID is the outstanding request the
// caller saw, if any. A composer that changes before the interrupt is written, as
// a working one may, is read and checked again for the turn recorded before
// refresh. A selector is interrupted only for its verified request, and once.
func (c *Controller) Interrupt(ctx context.Context, runID, requestID string) error {
	if run, err := c.remoteRun(ctx, runID); err != nil || run != nil {
		return c.interruptRemote(ctx, run, requestID, false, err)
	}
	defer c.lock(runID)()
	return c.stopTurn(ctx, runID, requestID)
}

// InterruptUnlessQueued is Interrupt for a caller that means to take back a
// queued follow-up first: if one is waiting it is ErrQueued and the turn goes
// on. No follow-up can be queued between that check and the interrupt.
func (c *Controller) InterruptUnlessQueued(ctx context.Context, runID, requestID string) error {
	defer c.lock(runID)()
	if err := c.noneQueued(ctx, runID); err != nil {
		return err
	}
	if run, err := c.remoteRun(ctx, runID); err != nil || run != nil {
		return c.interruptRemote(ctx, run, requestID, true, err)
	}
	return c.stopTurn(ctx, runID, requestID)
}

// InterruptTurn is Interrupt for a caller whose view of the run may be late: it is
// ErrStale unless the run is still in turn, as runs.Manager.Turn has it. With
// unlessQueued it is InterruptUnlessQueued.
func (c *Controller) InterruptTurn(ctx context.Context, runID, requestID string, turn int64, unlessQueued bool) error {
	defer c.lock(runID)()
	if unlessQueued {
		if err := c.noneQueued(ctx, runID); err != nil {
			return err
		}
	}
	ctx = context.WithoutCancel(ctx)
	if err := c.refresh(ctx, runID); err != nil {
		return err
	}
	now, err := c.runs.Turn(ctx, runID)
	if err != nil {
		return err
	}
	if now != turn {
		return ErrStale
	}
	return c.stopTurn(ctx, runID, requestID)
}

// noneQueued is ErrQueued while a follow-up waits in a run whose lock is held.
func (c *Controller) noneQueued(ctx context.Context, runID string) error {
	in, err := c.runs.Input(ctx, runID, runs.Queue)
	if err != nil {
		return err
	}
	if in != nil && in.State == runs.Queued {
		return ErrQueued
	}
	return nil
}

// stopTurn is Interrupt on a run whose lock is held.
func (c *Controller) stopTurn(ctx context.Context, runID, requestID string) error {
	ctx = context.WithoutCancel(ctx)
	turn, err := c.runs.Turn(ctx, runID)
	if err != nil {
		return err
	}
	if err := c.refresh(ctx, runID); err != nil {
		return err
	}
	deadline := time.Now().Add(c.opts.TrustTimeout)
	for retry := false; ; retry = true {
		phase, err := c.interrupt(ctx, runID, requestID, turn, retry)
		if phase == Selector {
			// A selector that changed may be asking something else.
			return stale(err)
		}
		if !errors.Is(err, runs.ErrNotSent) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// interrupt makes one attempt, on a run whose lock is held, to stop turn. It
// returns the phase of the frame it acted on, if it read one.
func (c *Controller) interrupt(ctx context.Context, runID, requestID string, turn int64, retry bool) (Phase, error) {
	run, err := c.runs.Run(ctx, runID)
	if err != nil {
		return "", err
	}
	adapter := c.opts.Adapters[run.Runtime]
	if adapter == nil || run.State != runs.Ready {
		return "", ErrStale
	}
	term, seen, err := c.bound(ctx, adapter, run)
	if err != nil {
		return "", err
	}
	if _, err := c.current(ctx, runID, requestID); err != nil {
		return "", err
	}
	if seen.Phase == Selector {
		if retry || requestID == "" || requestID != seen.SelectorRequestID {
			return "", ErrStale
		}
	} else if requestID != "" {
		return "", ErrStale
	}
	if now, err := c.runs.Turn(ctx, runID); err != nil {
		return "", err
	} else if now != turn {
		return "", ErrStale
	}
	activity, err := c.runs.Activity(ctx, run)
	if err != nil {
		return "", err
	}
	// An idle run has no turn to stop, and the key could mean something else.
	if !slices.Contains([]string{runs.ActivityWorking, runs.ActivityAttention}, activity.State) {
		return "", ErrStale
	}
	return seen.Phase, adapter.Interrupt(ctx, run, term)
}

// Respond delivers one decision on the outstanding request requestID. A second
// answer is refused unless the first certainly was not delivered.
func (c *Controller) Respond(ctx context.Context, runID, requestID string, a Answer) error {
	if run, err := c.remoteRun(ctx, runID); err != nil || run != nil {
		return c.respondRemote(ctx, run, requestID, a, err)
	}
	defer c.lock(runID)()
	ctx = context.WithoutCancel(ctx)
	if err := c.refresh(ctx, runID); err != nil {
		return err
	}
	run, err := c.runs.Run(ctx, runID)
	if err != nil {
		return err
	}
	adapter := c.opts.Adapters[run.Runtime]
	if adapter == nil || !run.Live() || requestID == "" {
		return ErrStale
	}
	term, _, err := c.bound(ctx, adapter, run)
	if err != nil {
		return err
	}
	pending, err := c.responseRequest(ctx, run, requestID)
	if err != nil {
		return err
	}
	ok, err := c.runs.ClaimAnswer(ctx, runID, requestID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrUnconfirmed
	}
	sent, err := json.Marshal(a)
	if err == nil {
		err = c.runs.NoteAnswer(ctx, runID, requestID, sent)
	}
	if err != nil {
		return errors.Join(err, c.runs.SettleAnswer(ctx, runID, requestID, runs.Failed, "not_sent"))
	}
	var req struct{ Async bool }
	_ = json.Unmarshal(pending.Payload, &req)
	err = adapter.Respond(ctx, run, term, pending.Payload, a)
	if err != nil {
		state, reason := runs.Unknown, "send_failed"
		if errors.Is(err, runs.ErrNotSent) {
			state, reason = runs.Failed, "not_sent"
		}
		err = errors.Join(err, c.runs.SettleAnswer(ctx, runID, requestID, state, reason))
	}
	if req.Async && !errors.Is(err, runs.ErrNotSent) {
		// Persist the questions that visibly left the queue even if delivery
		// failed after taking some of the answers. A later tick retries a
		// failed flush. Delivery itself has already been claimed.
		_ = c.refresh(ctx, runID)
	}
	return err
}

// View is what the app shows of a run beside its transcript.
type View struct {
	Run runs.Run `json:"run"`
	// Activity is what a live run is doing, as in runs.Activity.
	Activity string `json:"activity,omitempty"`
	// LastSeq is an event from before the rest was read, 0 if there was none: no
	// input shown as queued is recorded at or before it.
	LastSeq   int64           `json:"lastSeq"`
	Trust     *TrustRequest   `json:"trust"`
	Kickoff   *runs.Input     `json:"kickoff"`
	Queue     *runs.Input     `json:"queue"`
	Request   *RequestState   `json:"request"`
	Questions []*RequestState `json:"questions"`
	// Opening is set for a continuation, which has no kickoff.
	Opening *runs.Opening `json:"opening,omitempty"`
	// Awaiting is an outstanding request that was answered and can no longer be
	// decided on, so that how its delivery went stays in view, or one of a remote
	// run that is out of sight, which can be decided on once it is back.
	Awaiting *RequestState `json:"awaiting,omitempty"`
	// Blocked says why a starting run cannot go on by itself, if it is known.
	Blocked string `json:"blocked,omitempty"`
	// Slow means Blocked is a guess: the run has only taken long to start.
	Slow bool `json:"slow,omitempty"`
}

// RequestState is the outstanding request and how answering it has gone.
type RequestState struct {
	ID     string        `json:"id"`
	Answer runs.Delivery `json:"answer,omitempty"`
	Error  string        `json:"error,omitempty"`
	// Payload is the request event, which may be older than the events a page
	// has loaded.
	Payload json.RawMessage `json:"payload"`
}

// View reads a run's interaction state.
func (c *Controller) View(ctx context.Context, runID string) (View, error) {
	v := View{Questions: []*RequestState{}}
	var err error
	if v.Run, err = c.runs.Run(ctx, runID); err != nil {
		return v, err
	}
	if v.Opening, err = c.runs.Opening(ctx, runID); err != nil {
		return v, err
	}
	if v.LastSeq, err = c.runs.LastSeq(ctx, runID); err != nil {
		return v, err
	}
	// Read before the inputs: one that is sent meanwhile then shows as sent, not
	// as waiting for the very turn it started.
	if v.Run.Live() {
		activity, err := c.runs.Activity(ctx, v.Run)
		if err != nil {
			return v, err
		}
		v.Activity = activity.State
	}
	v.Trust = c.TrustOf(v.Run)
	v.Blocked, v.Slow = c.Blocked(v.Run)
	if v.Kickoff, err = c.runs.Input(ctx, runID, runs.Kickoff); err != nil {
		return v, err
	}
	if v.Queue, err = c.runs.Input(ctx, runID, runs.Queue); err != nil {
		return v, err
	}
	if !v.Run.Live() {
		return v, nil
	}
	questions, err := c.runs.Questions(ctx, runID)
	if err != nil {
		return v, err
	}
	var offered []remote.AsyncQuestion
	if v.Run.Remote != nil {
		offered = v.Run.Remote.Prompts.AsyncQuestions()
	}
	for _, q := range questions {
		id := requestIDs(q.Payload).ID
		i := slices.IndexFunc(offered, func(item remote.AsyncQuestion) bool { return item.ID == id })
		if v.Run.Remote != nil && i < 0 {
			continue
		}
		state, err := c.requestState(ctx, runID, &q)
		if err != nil {
			return v, err
		}
		if i >= 0 && (state.Answer == "" || state.Answer == runs.Failed) && offered[i].Answer != "" {
			state.Answer, state.Error = runs.Delivery(offered[i].Answer), offered[i].Error
		}
		v.Questions = append(v.Questions, state)
	}
	pending, err := c.actionable(ctx, runID)
	if err != nil {
		return v, err
	}
	if pending != nil {
		v.Request, err = c.requestState(ctx, runID, pending)
		return v, err
	}
	if pending, err = c.runs.Pending(ctx, runID); err != nil || pending == nil {
		return v, err
	}
	state, err := c.requestState(ctx, runID, pending)
	if err == nil && (state.Answer != "" && state.Answer != runs.Failed || v.Run.Remote != nil && v.Run.Disconnected) {
		v.Awaiting = state
	}
	return v, err
}

func (c *Controller) requestState(ctx context.Context, runID string, pending *runs.Event) (*RequestState, error) {
	s := &RequestState{ID: requestIDs(pending.Payload).ID, Payload: pending.Payload}
	var err error
	s.Answer, s.Error, err = c.runs.Answer(ctx, runID, s.ID)
	return s, err
}
