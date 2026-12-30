// Package codex runs the installed Codex CLI in a run's pane. What happened is
// read from the session's rollout; the screen only says what Codex is waiting
// for and verifies each key before it is pressed.
package codex

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

// opening is how Lunar's kickoff starts, before the card ID.
const opening = "You were started from Lunar on card "

// separator comes between Lunar's context and the user's first message.
const separator = "\n\n--- The user's message follows. ---\n\n"

// Options configures an Adapter. The zero value is the app's.
type Options struct {
	// Binary is the Codex executable, "codex" on PATH by default.
	Binary string
	// Home is Codex's directory, $CODEX_HOME or ~/.codex by default.
	Home string
	// Dir holds each run's effective Codex home across a Lunar restart.
	Dir string
	// Relay means the run store uses the run ID in place of the board card ID.
	Relay bool
	// Timeout bounds each wait for the screen to follow a key; 3s by default.
	Timeout time.Duration
}

// Adapter is the launch.Adapter of Codex.
type Adapter struct {
	opts Options

	mu sync.Mutex
	// places are the Home, Path, Dialog and Scripted of each run's cursor as last
	// observed, for Respond, which is given no cursor.
	places map[string]state
	// left are the dialogs of each run that were seen to leave.
	left map[string]map[string]bool
	// presses are the last answer to an approval that Respond sent for each run.
	presses   map[string]press
	asyncSent map[string]map[asyncIndex]bool

	now func() time.Time
}

var (
	_ launch.Adapter = (*Adapter)(nil)
	_ launch.Forker  = (*Adapter)(nil)
)

// New makes an Adapter.
func New(opts Options) *Adapter {
	if opts.Binary == "" {
		opts.Binary = "codex"
	}
	if opts.Timeout == 0 {
		opts.Timeout = 3 * time.Second
	}
	return &Adapter{opts: opts, places: map[string]state{}, left: map[string]map[string]bool{},
		presses: map[string]press{}, asyncSent: map[string]map[asyncIndex]bool{}, now: time.Now}
}

func (a *Adapter) home() (string, error) {
	if a.opts.Home != "" {
		return filepath.Abs(a.opts.Home)
	}
	if dir := os.Getenv("CODEX_HOME"); dir != "" {
		return filepath.Abs(dir)
	}
	dir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locate Codex home: %w", err)
	}
	return filepath.Join(dir, ".codex"), nil
}

var effort = regexp.MustCompile(`^[a-z]+$`)

// Command starts the TUI. It runs without the shared background server, so that
// the session and the environment of its tools are this process's own.
func (a *Adapter) Command(_ context.Context, s launch.Start) (runs.Command, error) {
	binary, err := exec.LookPath(a.opts.Binary)
	if err != nil {
		return runs.Command{}, fmt.Errorf("%w: %w", runs.ErrNoRuntime, err)
	}
	if binary, err = filepath.Abs(binary); err != nil {
		return runs.Command{}, err
	}
	home, err := a.home()
	if err != nil {
		return runs.Command{}, err
	}
	// Record the effective home before the worker can start. The first Observe
	// may never complete if Lunar crashes while the pane is booting.
	if a.opts.Dir != "" {
		dir := filepath.Join(a.opts.Dir, s.Run.ID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return runs.Command{}, fmt.Errorf("record Codex home: %w", err)
		}
		path := filepath.Join(dir, "home")
		if err := os.WriteFile(path+".new", []byte(home), 0o600); err != nil {
			return runs.Command{}, fmt.Errorf("record Codex home: %w", err)
		}
		if err := os.Rename(path+".new", path); err != nil {
			return runs.Command{}, fmt.Errorf("record Codex home: %w", err)
		}
	}
	// With NO_COLOR set, even empty, the composer has no rules to be recognized
	// by.
	argv := []string{"/usr/bin/env", "-u", "NO_COLOR", binary}
	fork := ""
	if s.Mode == runs.StartNative {
		// The session is the one recorded for the source run, never the latest
		// of the directory. No prompt is passed: Lunar's own send is the first turn.
		if s.Source == nil || a.opts.Dir == "" || !sessionID.MatchString(s.Source.RuntimeSession) {
			return runs.Command{}, fmt.Errorf("no session to fork: %w", launch.ErrNativeUnavailable)
		}
		fork = s.Source.RuntimeSession
		argv = append(argv, "fork")
	}
	argv = append(argv, "--no-daemon",
		// An animated screen would never hold still long enough to be written to.
		"-c", "tui.animations=false", "-c", "check_for_update_on_startup=false")
	switch s.Run.Mode {
	case "auto":
		argv = append(argv, "--sandbox", "workspace-write", "--ask-for-approval", "on-request")
	case "yolo":
		argv = append(argv, "--dangerously-bypass-approvals-and-sandbox")
	default:
		return runs.Command{}, fmt.Errorf("permission mode %q: %w", s.Run.Mode, runs.ErrInvalid)
	}
	if s.Run.Model != "" {
		argv = append(argv, "--model="+s.Run.Model)
	}
	if s.Run.Effort != "" {
		if !effort.MatchString(s.Run.Effort) {
			return runs.Command{}, fmt.Errorf("reasoning effort %q: %w", s.Run.Effort, runs.ErrInvalid)
		}
		argv = append(argv, "-c", `model_reasoning_effort="`+s.Run.Effort+`"`)
	}
	if fork != "" {
		if err := a.write(s.Run, "fork", fork); err != nil {
			return runs.Command{}, fmt.Errorf("record the forked session: %w", err)
		}
		// After "--", so that nothing in it can pass for an option.
		argv = append(argv, "--", fork)
	}
	return runs.Command{Argv: argv, Env: []string{"CODEX_HOME=" + home}}, nil
}

// sessionID is the shape of a Codex session ID.
var sessionID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// write replaces one of the files kept for a run across a restart.
func (a *Adapter) write(run runs.Run, name, value string) error {
	dir := filepath.Join(a.opts.Dir, run.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path+".new", []byte(value), 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// forkedFrom is the source session of a native continuation, "" for any other
// run. A native one whose source cannot be read is an error.
func (a *Adapter) forkedFrom(run runs.Run) (string, error) {
	if run.Lineage == nil || run.Lineage.Kind != runs.Native {
		return "", nil
	}
	b, err := os.ReadFile(filepath.Join(a.opts.Dir, run.ID, "fork"))
	if err != nil || !sessionID.Match(b) {
		return "", fmt.Errorf("the session this run forked is not recorded: %w", launch.ErrNativeUnavailable)
	}
	return string(b), nil
}

// CheckFork implements launch.Forker. The source's rollout must be where Lunar
// read it, in the Codex home that a fork would use, and unchanged since: one
// that has grown, as by a resume in a terminal, no longer ends where the
// archive does.
func (a *Adapter) CheckFork(_ context.Context, source runs.Run, cursor string) error {
	var st state
	home, err := a.home()
	if err != nil || cursor == "" || json.Unmarshal([]byte(cursor), &st) != nil ||
		!sessionID.MatchString(source.RuntimeSession) || st.Session != source.RuntimeSession ||
		st.Path == "" || filepath.Dir(st.Path) == st.Path || !strings.HasPrefix(st.Path, filepath.Join(home, "sessions")+string(filepath.Separator)) {
		return launch.ErrNativeUnavailable
	}
	info, err := os.Stat(st.Path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != st.Offset {
		return launch.ErrNativeUnavailable
	}
	if meta, ok := firstMeta(st.Path); !ok || meta.ID != source.RuntimeSession {
		return launch.ErrNativeUnavailable
	}
	return nil
}

// FirstTurn puts Lunar's context ahead of the user's message, marked apart.
func (a *Adapter) FirstTurn(system, prompt string) string { return system + separator + prompt }

// Observe implements launch.Adapter.
func (a *Adapter) Observe(_ context.Context, run runs.Run, frame, cursor string) (launch.Observation, error) {
	// The frame was read before this, and the rollout is read after.
	now := a.now().UnixMilli()
	var s state
	if cursor != "" {
		if err := json.Unmarshal([]byte(cursor), &s); err != nil {
			return launch.Observation{}, fmt.Errorf("read cursor: %w", err)
		}
	}
	r := &recorder{run: run.ID, handoff: run.Lineage != nil && run.Lineage.Kind == runs.Handoff, state: &s}
	if s.Path == "" {
		if err := a.locate(&s, run); err != nil {
			return launch.Observation{}, err
		}
	}
	a.place(run, s)
	a.mu.Lock()
	s.pressed(a.presses[run.ID])
	for key := range a.asyncSent[run.ID] {
		if q := s.async(key.id); q != nil {
			if q.Submitted[key.index] || q.Outcome != "" {
				delete(a.asyncSent[run.ID], key)
			}
			q.Submitted[key.index] = true
		}
	}
	a.mu.Unlock()
	sc := parse(frame)
	if r.waiting = true; frame != "" {
		r.look(sc, now)
	}
	if s.Path != "" {
		if err := r.read(); err != nil {
			return launch.Observation{}, err
		}
	}
	seen := launch.Observation{Phase: launch.Booting, RuntimeSession: s.Session}
	r.lookAsync(sc, now)
	if !run.Live() {
		r.withdrawAsync()
	}
	if frame != "" {
		view(r, sc, now, &seen)
		if sc.kind == announcementScreen {
			seen.Blocked = a.announced(run)
		}
	}
	a.place(run, s)
	// A request can stay open while this frame, or the lack of one, gives no way
	// to answer it. A dialog is always the later of the two.
	open := s.Dialog
	if open == "" && s.Asking != nil {
		open = s.Asking.ID
	}
	if seen.SelectorRequestID != open {
		seen.OffScreen = open
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return seen, err
	}
	seen.Records, seen.Cursor = r.records, string(raw)
	return seen, nil
}

// place keeps what Respond needs of the cursor.
func (a *Adapter) place(run runs.Run, s state) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if was := a.places[run.ID].Dialog; was != "" && was != s.Dialog {
		if a.left[run.ID] == nil {
			a.left[run.ID] = map[string]bool{}
		}
		a.left[run.ID][was] = true
	}
	// An older cursor, where the last one was not kept, can bring one back.
	delete(a.left[run.ID], s.Dialog)
	a.places[run.ID] = state{Home: s.Home, Path: s.Path, Dialog: s.Dialog, Scripted: slices.Clone(s.Scripted),
		Session: s.Session, Offset: s.Offset, Async: s.Async}
}

// locate looks for the run's rollout in the home the run was first observed
// with. Lunar may since have been restarted with another.
func (a *Adapter) locate(s *state, run runs.Run) (err error) {
	if s.Home == "" {
		if a.opts.Dir != "" {
			b, readErr := os.ReadFile(filepath.Join(a.opts.Dir, run.ID, "home"))
			switch {
			case readErr == nil:
				s.Home = string(b)
				if !filepath.IsAbs(s.Home) {
					return fmt.Errorf("recorded Codex home is not absolute")
				}
			case !errors.Is(readErr, os.ErrNotExist):
				return fmt.Errorf("read Codex home: %w", readErr)
			}
		}
		if s.Home == "" {
			if s.Home, err = a.home(); err != nil {
				return err
			}
		}
	}
	from, err := a.forkedFrom(run)
	if err != nil {
		return err
	}
	if from != "" {
		return forked(s, run, from)
	}
	s.Path, s.Session, err = a.find(s.Home, run)
	return err
}

// announced is what to tell the user at a model announcement. Choosing is left
// to them: Codex remembers the choice in their own configuration.
func (a *Adapter) announced(run runs.Run) string {
	if a.opts.Relay {
		return "Codex is offering a new model and waits for your choice. To keep the selected model, end the run and dismiss the announcement in Codex on the SSH machine before trying again."
	}
	return fmt.Sprintf("Codex is offering a new model and waits for your choice, so your message has not been sent. "+
		"In a terminal, run: %s and choose “Use existing model” to keep the model you "+
		"selected. Or end the run.", run.Attach())
}

// view says what the screen waits for, and records the dialogs that only the
// screen shows.
func view(r *recorder, sc screen, now int64, seen *launch.Observation) {
	s := r.state
	if r.replaced {
		r.dismiss()
	}
	switch sc.kind {
	case trustScreen:
		seen.Phase = launch.Trust
		seen.Trust = &launch.TrustPrompt{
			Dir: sc.dir, Text: sc.dialog, Highlighted: sc.rows[sc.row],
			Selected: sc.cursor == 0 && strings.HasPrefix(sc.options[0].text, "Trust"),
			Move:     slices.Repeat([]string{"Up"}, max(sc.cursor, 1)), Confirm: []string{"Enter"},
		}
	case composerScreen:
		seen.Phase = launch.Composer
		r.dismiss()
	case asyncScreen:
		seen.Phase = launch.QuestionQueue
		r.dismiss()
	case questionScreen:
		seen.Phase = launch.Selector
		r.dismiss()
		if s.Asking == nil {
			break
		}
		if i := shows(sc, *s.Asking); i >= 0 {
			if !s.Asked {
				q := &s.Asking.Questions[i]
				q.Other = len(sc.options) > len(q.Options)
			}
			r.ask()
			if answerable(sc, *s.Asking) {
				seen.SelectorRequestID = s.Asking.ID
			}
		}
	case approvalScreen, selectionScreen:
		seen.Phase = launch.Selector
		// Before the session has a turn, a selector is the CLI's own business,
		// such as sign-in or a model announcement.
		if len(s.Calls) == 0 && sc.kind == approvalScreen || s.Path == "" {
			seen.Phase = launch.Booting
			return
		}
		bound := ""
		if sc.kind == approvalScreen {
			// A dialog that cannot be tied to one call takes no decision.
			if bound = bind(s, sc); bound == "" {
				r.dismiss()
				return
			}
		}
		req := dialogRequest(s, sc, bound)
		// The ID of an approval holds for as long as it says the same of the
		// same call.
		if s.Dialog != "" && sc.kind == approvalScreen && s.Bound == bound && s.Fingerprint == req.Dialog {
			req.ID = s.Dialog
		}
		if s.Dialog != req.ID {
			r.dismiss()
			req = dialogRequest(s, sc, bound)
			s.Dialog, s.Bound, s.Fingerprint = req.ID, bound, req.Dialog
			if s.Script = sc.kind == approvalScreen && s.script() == bound; s.Script {
				d := shown{ID: req.ID, Call: bound, Rows: whole(sc), First: now}
				if sc.shell {
					d.Heads, d.Height = heads(sc), len(sc.rows)
				}
				s.Scripted = append(s.Scripted, d)
			}
			r.addAs("codex:"+s.Session+":"+req.ID, runs.EventRequest, req)
		}
		s.seen(now)
		// A script can ask for the same again. A request that could not be told
		// from the next one takes no answer here.
		if d := s.asked(req.ID); !s.Script || d != nil && d.traceable() {
			seen.SelectorRequestID = req.ID
		}
	}
}

// bind returns the one open call an approval is about, or "" if that cannot be
// told. Only what the dialog shows ties it to a call: its command, the file it
// edits (all of them), or for edits that name no file, there being one patch. A call that
// already has its result is past being approved. What no call asks for itself is
// put down to the script that is running, if there is just one: it can ask for
// anything, and what it asks for is not told from its text.
func bind(s *state, sc screen) string {
	var found []call
	for _, c := range s.Calls {
		if slices.Contains(s.Shown, c.ID) {
			continue
		}
		var matches bool
		switch {
		case sc.cut:
			// Part of a path is not the path.
		case sc.shell:
			matches = c.Command != "" && proves(sc.commandRows, c.Command)
		case len(sc.destinations) > 0:
			matches = edits(c, sc.destinations)
		case sc.title == editsTitle:
			matches = len(c.Files) > 0
		}
		if matches {
			found = append(found, c)
		}
	}
	if len(found) == 0 && !sc.cut {
		return s.script()
	}
	// Two calls alike but for their reason are told apart by it.
	if len(found) > 1 {
		found = slices.DeleteFunc(found, func(c call) bool {
			return !slices.Equal(strings.Fields(c.Reason), strings.Fields(sc.reason))
		})
	}
	if len(found) != 1 {
		return ""
	}
	return found[0].ID
}

// script returns the one open call that runs a script, or "" if there is none or
// more than one. A call that says what it runs is no script.
func (s *state) script() string {
	var found []call
	for _, c := range s.Calls {
		if c.Name == scriptTool && !slices.Contains(s.Shown, c.ID) {
			found = append(found, c)
		}
	}
	if len(found) != 1 || found[0].Command != "" {
		return ""
	}
	return found[0].ID
}

// whole returns the rows of the command that a dialog shows, indentation kept,
// or nil if it shows none or the indentation of some could not be told.
func whole(sc screen) []string {
	if len(sc.commandRows) != 1+strings.Count(sc.command, "\n") {
		return nil
	}
	return sc.commandRows
}

// edits reports whether the files shown are, one for one, those the patch c
// touches.
func edits(c call, shown []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(shown)), c.Files)
}

func fingerprint(sc screen) string {
	sum := sha256.Sum256([]byte(sc.dialog))
	return fmt.Sprintf("%x", sum[:12])
}

// dismiss resolves a dialog that is no longer on screen, of which nothing more
// is known yet.
func (r *recorder) dismiss() {
	if r.state.Dialog == "" {
		return
	}
	r.key, r.n = "closed:"+r.state.Dialog, 0
	r.close("closed")
}

// dialogRequest names an approval by what it says and the call it is about, and
// a selection by what it says and where the session has got to, so the ID holds
// while the cursor moves.
func dialogRequest(s *state, sc screen, bound string) request {
	about := bound
	if about == "" {
		about = fmt.Sprint(s.Items)
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%q\n%d\n%s", about, s.Closed, sc.dialog))
	req := request{ID: fmt.Sprintf("dialog-%x", sum[:12]), Type: "selection", Title: sc.title, Command: sc.command,
		Dialog: fingerprint(sc), Call: bound, Items: s.Items}
	if rows := whole(sc); rows != nil {
		req.Command = strings.Join(rows, "\n")
	}
	// The user decides on the command as asked, not as it was wrapped.
	if i := slices.IndexFunc(s.Calls, func(c call) bool { return c.ID == bound }); i >= 0 && s.Calls[i].Command != "" {
		req.Command = s.Calls[i].Command
	}
	if sc.kind == approvalScreen {
		req.Type = "permission"
		if sc.reason != "" {
			req.Title += "\n" + sc.reason
		}
	}
	for _, o := range sc.options {
		req.Options = append(req.Options, choice{Label: label(o)})
	}
	return req
}

// shows returns which question of req the form is on, or -1 if it is not one of
// them with its options.
func shows(sc screen, req request) int {
	i := sc.number - 1
	if sc.kind != questionScreen || sc.total != len(req.Questions) || i < 0 || i >= sc.total {
		return -1
	}
	q := req.Questions[i]
	extra := len(sc.options) - len(q.Options)
	if !asks(sc.questionRows, q.Question) || extra < 0 || extra > 1 {
		return -1
	}
	// Descriptions share one column, which sets them apart from the labels.
	column := 0
	for j, o := range q.Options {
		if !reads(sc.options[j], o, &column) {
			return -1
		}
	}
	if extra == 1 && !reads(sc.options[len(q.Options)], choice{noneOfTheAbove, "Optionally, add details in notes (tab)"}, &column) {
		return -1
	}
	return i
}

// answerable reports whether Lunar can fill in req from this screen: it starts
// at the first question, with the notes box closed.
func answerable(sc screen, req request) bool { return shows(sc, req) == 0 && !sc.notes }

// reads reports whether the row shows exactly this option: the whole label on
// its first line, then the description set apart in the column all of them
// share, where it also wraps. A label that wraps cannot be told from its
// description and is not accepted.
func reads(row option, want choice, column *int) bool {
	after, ok := strings.CutPrefix(row.first, want.Label)
	if !ok || strings.Contains(want.Label, "  ") {
		return false
	}
	if want.Description == "" {
		return after == "" && len(row.rest) == 0
	}
	shown := strings.TrimLeft(after, " ")
	gap := len(after) - len(shown)
	at := row.column + utf8.RuneCountInString(want.Label) + gap
	if gap < 2 || *column != 0 && at != *column {
		return false
	}
	*column = at
	words := strings.Fields(shown)
	// width is that of the row before the one being read.
	width := row.column + utf8.RuneCountInString(row.first)
	for _, r := range row.rest {
		if full(width, r) || len(r)-len(strings.TrimLeft(r, " ")) != at {
			return false
		}
		words = append(words, strings.Fields(r)...)
		width = utf8.RuneCountInString(r)
	}
	return slices.Equal(words, strings.Fields(want.Description))
}

// rowWidth is the last column Codex writes dialog text in, in the run's 200
// column pane. A word too long for a row is split there.
const rowWidth = 198

// full reports whether a row of this width, followed by next, reaches so far
// that the break between them may be inside a word.
func full(width int, next string) bool { return next != "" && width >= rowWidth }

// asks reports whether the rows of a form read as question. Within a row every
// character counts, and a break between rows stands for white space in the
// question, never for nothing.
func asks(rows []string, question string) bool {
	if len(rows) == 0 {
		return false
	}
	rest, ok := strings.CutPrefix(strings.TrimSpace(question), rows[0])
	for i := 1; ok && i < len(rows); i++ {
		// The rows are without the two columns the form is indented by.
		if full(utf8.RuneCountInString(rows[i-1])+2, rows[i]) {
			return false
		}
		next := strings.TrimLeft(rest, " ")
		if after, broke := strings.CutPrefix(next, "\n"); broke {
			rest, ok = strings.CutPrefix(after, rows[i])
			continue
		}
		if len(next) == len(rest) || rows[i-1] == "" || rows[i] == "" {
			return false
		}
		rest, ok = strings.CutPrefix(next, rows[i])
	}
	return ok && rest == ""
}

// commandWidth is how many characters of a command Codex puts on a row of the
// run's 200 column pane, the "$ " of the first one included.
const commandWidth = 196

// proves reports whether the rows of an approval can only be read as command.
// Within a row every character counts. Between rows the command has a line
// break, or spaces that separate words outside any quoting where the next word
// did not fit. Codex drops tabs and splits long words, so neither is proof.
func proves(rows []string, command string) bool {
	command = strings.TrimRight(command, " \n")
	if len(rows) == 0 || strings.ContainsFunc(command, func(r rune) bool { return r < ' ' && r != '\n' }) {
		return false
	}
	rest, ok := strings.CutPrefix(command, rows[0])
	for i := 1; ok && i < len(rows); i++ {
		next := strings.TrimLeft(rest, " ")
		if after, broke := strings.CutPrefix(next, "\n"); broke {
			rest, ok = strings.CutPrefix(after, rows[i])
			continue
		}
		width := utf8.RuneCountInString(rows[i-1])
		if i == 1 {
			width += len("$ ")
		}
		word, _, _ := strings.Cut(rows[i], " ")
		if len(next) == len(rest) || width >= commandWidth || width+1+utf8.RuneCountInString(word) <= commandWidth ||
			!unquoted(command[:len(command)-len(rest)]) {
			return false
		}
		rest, ok = strings.CutPrefix(next, rows[i])
	}
	return ok && strings.TrimLeft(rest, " ") == ""
}

// unquoted reports whether a space after this much of a shell command surely
// only separates words. Anything that would take a shell parser to tell is not.
func unquoted(before string) bool {
	for _, unsure := range []string{"#", "<<", "`", "$'"} {
		if strings.Contains(before, unsure) {
			return false
		}
	}
	var quote rune
	escaped := false
	for _, r := range before {
		switch {
		case escaped:
			escaped = false
		case r == '\\' && quote != '\'':
			escaped = true
		case quote == 0 && (r == '\'' || r == '"'):
			quote = r
		case r == quote:
			quote = 0
		}
	}
	return quote == 0 && !escaped
}

// await reads the screen until ok accepts it, binding later writes to it.
func (a *Adapter) await(ctx context.Context, term launch.Terminal, ok func(screen) bool) (screen, error) {
	for deadline := time.Now().Add(a.opts.Timeout); ; time.Sleep(20 * time.Millisecond) {
		frame, err := term.Frame(ctx)
		if err != nil && !errors.Is(err, runs.ErrNotSent) {
			return screen{}, err
		}
		if sc := parse(frame); err == nil && ok(sc) {
			return sc, nil
		}
		if time.Now().After(deadline) {
			return screen{}, launch.ErrUnconfirmed
		}
	}
}

var errAsyncModal = errors.New("a dialog interrupted the question queue")

func asyncModal(sc screen) bool {
	return sc.kind == approvalScreen || sc.kind == selectionScreen || sc.kind == trustScreen
}

func (a *Adapter) awaitAsync(ctx context.Context, term launch.Terminal, ok func(screen) bool) (screen, error) {
	sc, err := a.await(ctx, term, func(sc screen) bool { return asyncModal(sc) || ok(sc) })
	if err == nil && asyncModal(sc) {
		err = errors.Join(errAsyncModal, launch.ErrUnconfirmed)
	}
	return sc, err
}

// asyncWrite retries only an explicit prewrite rejection, and only while
// the refreshed frame still takes the same key or paste. Codex's working
// timer can redraw the pane while the question itself stays put.
func (a *Adapter) asyncWrite(ctx context.Context, term launch.Terminal, same func(screen) bool, write func() error) error {
	err := write()
	for deadline := time.Now().Add(a.opts.Timeout); errors.Is(err, runs.ErrNotSent) && time.Now().Before(deadline); {
		frame, readErr := term.Frame(ctx)
		if readErr != nil {
			return errors.Join(err, readErr)
		}
		sc := parse(frame)
		if asyncModal(sc) {
			return errors.Join(err, errAsyncModal)
		}
		if !same(sc) {
			return err
		}
		err = write()
	}
	return err
}

// hinted reports whether the input box of the last frame of term holds only a
// hint: Codex draws those faint, and what was typed it does not. Much else is
// faint too, so only the box is read, the last row with a composer mark.
func hinted(ctx context.Context, term launch.Terminal, sc screen) (bool, error) {
	solid, err := term.Solid(ctx)
	if err != nil {
		return false, err
	}
	rows := strings.Split(solid, "\n")
	if sc.kind == asyncScreen {
		if sc.cursor == len(sc.options)-1 && len(sc.options) != 0 && sc.input == asyncOther {
			return sc.row < len(rows) && strings.TrimSpace(rows[sc.row]) == fmt.Sprintf("› %d.", len(sc.options)), nil
		}
		line := len(sc.asyncBody) - 1
		return sc.input == asyncTextHint && line >= 0 && line < len(rows) && strings.TrimSpace(rows[line]) == "", nil
	}
	for i := len(rows) - 2; i >= 0; i-- {
		row := strings.TrimSpace(rows[i])
		if mark := composerMark(row); mark != "" {
			return row == mark && isRule(strings.TrimSpace(rows[i+1])), nil
		}
	}
	return false, nil
}

// holds reports whether the composer holds text: all of it, the end of it when
// it scrolls, or the placeholder Codex folds a long paste into.
func holds(input, text string) bool {
	if input == fmt.Sprintf("[Pasted Content %d chars]", utf8.RuneCountInString(text)) {
		return true
	}
	want := squash(text)
	ends := func(input string) bool {
		shown := squash(input)
		return shown != "" && strings.HasSuffix(want, shown)
	}
	// A box that scrolls has an arrow at the end of its first row.
	first, rest, tall := strings.Cut(input, "\n")
	first, scrolls := strings.CutSuffix(first, "↑")
	return ends(input) || tall && scrolls && ends(first+"\n"+rest)
}

// Submit implements launch.Adapter.
func (a *Adapter) Submit(ctx context.Context, _ runs.Run, term launch.Terminal, text string) error {
	frame, err := term.Frame(ctx)
	if err != nil {
		return err
	}
	// Text already in the box would be sent along with ours.
	sc := parse(frame)
	empty := sc.kind == composerScreen && sc.input == placeholder
	if empty {
		if empty, err = hinted(ctx, term, screen{}); err != nil {
			return err
		}
	}
	if !empty {
		return fmt.Errorf("composer is not empty: %w", runs.ErrNotSent)
	}
	paste := text
	trimmed := strings.TrimSpace(text)
	// A leading ! runs a shell command and / a Codex command; a space keeps
	// the message a message, and Codex trims it off again.
	if strings.HasPrefix(trimmed, "!") || strings.HasPrefix(trimmed, "/") {
		paste = " " + trimmed
	}
	// A trailing @file or $skill opens a menu that would take the Enter.
	if words := strings.Fields(paste); len(words) > 0 && strings.ContainsAny(words[len(words)-1], "@$") {
		paste = strings.TrimRight(paste, " \t\n") + " "
	}
	if err := term.Paste(ctx, paste); err != nil {
		return err
	}
	// A long paste can take a busy Codex a while to draw, and a redraw between
	// reading the screen and pressing Enter has the press refused. Nothing was
	// written then, so the screen is read again.
	for deadline := time.Now().Add(5 * a.opts.Timeout); ; time.Sleep(20 * time.Millisecond) {
		frame, err := term.Frame(ctx)
		if err != nil && !errors.Is(err, runs.ErrNotSent) {
			return fmt.Errorf("read pasted text: %w", err)
		}
		sc := parse(frame)
		ready := err == nil && sc.kind == composerScreen && holds(sc.input, paste)
		// The message may read like the hint of a box still empty.
		if ready && sc.input == placeholder {
			var empty bool
			empty, err = hinted(ctx, term, screen{})
			if err != nil && !errors.Is(err, runs.ErrNotSent) {
				return fmt.Errorf("read pasted text: %w", err)
			}
			ready = err == nil && !empty
		}
		if ready {
			if err = term.Keys(ctx, "Enter"); !errors.Is(err, runs.ErrNotSent) {
				return err
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("pasted text was not submitted: %w", launch.ErrUnconfirmed)
		}
	}
}

// written hides ErrNotSent once something has reached the runtime.
func written(err error) error {
	if errors.Is(err, runs.ErrNotSent) {
		return fmt.Errorf("%v: %w", err, launch.ErrUnconfirmed)
	}
	return err
}

// Interrupt implements launch.Adapter.
func (a *Adapter) Interrupt(ctx context.Context, _ runs.Run, term launch.Terminal) error {
	// The controller bound term to a composer or a selector. With the notes of
	// a question open, which Lunar leaves none, Escape only clears them.
	return term.Keys(ctx, "Escape")
}

// Respond implements launch.Adapter.
func (a *Adapter) Respond(ctx context.Context, run runs.Run, term launch.Terminal, raw json.RawMessage, answer launch.Answer) error {
	var req request
	if err := json.Unmarshal(raw, &req); err != nil {
		return errors.Join(err, runs.ErrNotSent)
	}
	frame, err := term.Frame(ctx)
	if err != nil {
		return err
	}
	sc := parse(frame)
	if req.Async && req.Type == "question" {
		return a.answerAsync(ctx, run, term, sc, req, answer)
	}
	if req.Type == "question" {
		return a.answer(ctx, run, term, sc, req, answer)
	}
	// A later call can show the very same dialog, so the rollout is asked again
	// with every screen what it is about. One script can too, as another request.
	a.mu.Lock()
	left, place := a.left[run.ID][req.ID], a.places[run.ID]
	a.mu.Unlock()
	same := func(sc screen) bool {
		return sameDialog(sc, req) && a.live(run, req, sc) && still(place, req, sc)
	}
	if left {
		return fmt.Errorf("the dialog has left: %w", runs.ErrNotSent)
	}
	if sc.kind != approvalScreen && sc.kind != selectionScreen || !same(sc) {
		return fmt.Errorf("another dialog is showing: %w", runs.ErrNotSent)
	}
	target := -1
	switch {
	case len(answer.Answers) == 1 && len(answer.Answers[0].Selected) == 1:
		target = slices.IndexFunc(req.Options, func(o choice) bool { return o.Label == answer.Answers[0].Selected[0] })
	case req.Type == "permission" && answer.Outcome == "allow":
		target = slices.IndexFunc(req.Options, func(o choice) bool { return o.Label == "Yes, proceed" })
	case req.Type == "permission" && answer.Outcome == "deny":
		target = slices.IndexFunc(req.Options, func(o choice) bool { return strings.HasPrefix(o.Label, "No") })
	}
	if target < 0 {
		return fmt.Errorf("no such choice: %w", runs.ErrNotSent)
	}
	wrote := false
	if sc, err = a.highlight(ctx, term, sc, target, &wrote, same); err != nil {
		return err
	}
	at, outcome := a.now().UnixMilli(), "allowed"
	if strings.HasPrefix(req.Options[target].Label, "No") {
		outcome = "denied"
	}
	if err := term.Keys(ctx, "Enter"); err != nil {
		return after(wrote, err)
	}
	if req.Type != "permission" {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.presses[run.ID] = press{ID: req.ID, At: at, Outcome: outcome, Label: req.Options[target].Label,
		Dialog: req.Dialog, Heads: heads(sc), Height: len(sc.rows)}
	return nil
}

// still reports whether sc, which reads like the dialog of req, surely shows that
// one and not a later one just like it. Only a script asks for the same again
// under one call. place is where the run was last observed, with req on screen.
func still(place state, req request, sc screen) bool {
	d := place.asked(req.ID)
	if d == nil {
		return true
	}
	decided, sure := d.receipts(sc)
	return decided == "" && sure
}

func after(wrote bool, err error) error {
	if wrote {
		return written(err)
	}
	return err
}

// live reports whether the run's rollout, read anew, still has what req is
// about: its question open, its call the one the dialog binds to, or for a
// selection no result since. It must be asked after sc was read.
func (a *Adapter) live(run runs.Run, req request, sc screen) bool {
	a.mu.Lock()
	s := a.places[run.ID]
	a.mu.Unlock()
	seen := s.asked(req.ID) != nil
	s.Scripted, s.Async, s.Offset = nil, nil, 0
	if run.Lineage != nil && run.Lineage.Kind == runs.Native {
		// A fork's rollout opens with a copy of the source's, so it is not
		// recognized by its own kickoff: it is located again, as a fork, which
		// also starts the read after the copy.
		s = state{Home: s.Home}
		if a.locate(&s, run) != nil {
			return false
		}
	} else if s.Path != "" {
		s.Session = a.started(s.Path, run)
	} else if a.locate(&s, run) != nil {
		return false
	}
	if s.Session == "" {
		return false
	}
	if (&recorder{state: &s}).read() != nil {
		return false
	}
	switch req.Type {
	case "question":
		return s.Asking != nil && s.Asking.ID == req.ID
	case "permission":
		// What a script asked for is only told from the next by when it was seen.
		return req.Call != "" && bind(&s, sc) == req.Call && (seen || s.script() != req.Call)
	}
	return s.Items == req.Items
}

func sameDialog(sc screen, req request) bool {
	return (sc.kind == approvalScreen) == (req.Type == "permission") && fingerprint(sc) == req.Dialog
}

// highlight moves the cursor to the option target one key at a time, checking
// each screen, and leaves term bound to the one that shows it there.
func (a *Adapter) highlight(ctx context.Context, term launch.Terminal, sc screen, target int, wrote *bool,
	same func(screen) bool) (screen, error) {
	wait := a.await
	if sc.kind == asyncScreen {
		wait = a.awaitAsync
	}
	for sc.cursor != target {
		key, next := "Down", sc.cursor+1
		if target < sc.cursor {
			key, next = "Up", sc.cursor-1
		}
		write := func() error { return term.Keys(ctx, key) }
		var err error
		if sc.kind == asyncScreen {
			err = a.asyncWrite(ctx, term, func(f screen) bool { return same(f) && f.cursor == sc.cursor }, write)
		} else {
			err = write()
		}
		if err != nil {
			if errors.Is(err, errAsyncModal) {
				return sc, errors.Join(errAsyncModal, after(*wrote, err))
			}
			return sc, after(*wrote, err)
		}
		*wrote = true
		if sc, err = wait(ctx, term, func(sc screen) bool { return same(sc) && sc.cursor == next }); err != nil {
			return sc, written(err)
		}
	}
	return sc, nil
}

// answer fills in a request_user_input form, a question at a time.
func (a *Adapter) answer(ctx context.Context, run runs.Run, term launch.Terminal, sc screen, req request, answer launch.Answer) error {
	if len(answer.Answers) != len(req.Questions) {
		return fmt.Errorf("each question needs an answer: %w", runs.ErrNotSent)
	}
	if !answerable(sc, req) || !a.live(run, req, sc) {
		return fmt.Errorf("the first question is not showing: %w", runs.ErrNotSent)
	}
	// Everything is checked before the first key.
	targets := make([]int, len(req.Questions))
	for i, reply := range answer.Answers {
		q := req.Questions[i]
		note := strings.TrimSpace(reply.Text)
		switch {
		case strings.ContainsFunc(note, func(r rune) bool { return r < ' ' && r != '\n' && r != '\t' || r == 0x7f }):
			return fmt.Errorf("notes have control characters: %w", runs.ErrNotSent)
		case len(reply.Selected) == 1:
			targets[i] = slices.IndexFunc(q.Options, func(o choice) bool { return o.Label == reply.Selected[0] })
		case len(reply.Selected) == 0 && note != "":
			// Text alone goes with "None of the above", if the form offers it.
			targets[i] = len(q.Options)
		default:
			targets[i] = -1
		}
		if targets[i] < 0 {
			return fmt.Errorf("question %d takes one of its options: %w", i+1, runs.ErrNotSent)
		}
	}
	wrote := false
	for i, reply := range answer.Answers {
		on := func(sc screen) bool { return shows(sc, req) == i && a.live(run, req, sc) }
		if i > 0 {
			var err error
			if sc, err = a.await(ctx, term, on); err != nil {
				return written(err)
			}
		}
		target := targets[i]
		if target >= len(sc.options) || target == len(req.Questions[i].Options) &&
			!strings.HasPrefix(sc.options[target].text, noneOfTheAbove) {
			return after(wrote, fmt.Errorf("question %d takes no free text: %w", i+1, runs.ErrNotSent))
		}
		var err error
		if sc, err = a.highlight(ctx, term, sc, target, &wrote, on); err != nil {
			return err
		}
		if note := strings.TrimSpace(reply.Text); note != "" {
			if err := term.Keys(ctx, "Tab"); err != nil {
				return after(wrote, err)
			}
			wrote = true
			_, err := a.await(ctx, term, func(sc screen) bool {
				return on(sc) && sc.notes && sc.cursor == target && sc.input == notesHint
			})
			if err != nil {
				return written(err)
			}
			if empty, err := hinted(ctx, term, screen{}); err != nil || !empty {
				return fmt.Errorf("the notes box is not empty: %v: %w", err, launch.ErrUnconfirmed)
			}
			if err := term.Paste(ctx, note); err != nil {
				return written(err)
			}
			if _, err := a.await(ctx, term, func(sc screen) bool {
				if !on(sc) || !sc.notes || sc.cursor != target || !holds(sc.input, note) {
					return false
				}
				if sc.input != notesHint {
					return true
				}
				empty, err := hinted(ctx, term, screen{})
				return err == nil && !empty
			}); err != nil {
				return written(err)
			}
		}
		if err := term.Keys(ctx, "Enter"); err != nil {
			return after(wrote, err)
		}
		wrote = true
	}
	return nil
}

type asyncIndex struct {
	id    string
	index int
}

type queuedQuestion struct {
	key      asyncIndex
	question question
}

func asyncQueue(s state) (out []queuedQuestion) {
	for _, batch := range s.Async {
		if batch.Outcome != "" {
			continue
		}
		for i, q := range batch.Request.Questions {
			if batch.Answers[i] == nil && !batch.Submitted[i] {
				out = append(out, queuedQuestion{asyncIndex{batch.Request.ID, i}, q})
			}
		}
	}
	return out
}

var (
	asyncLinks = regexp.MustCompile(`!?\[([^]\n]+)\]\(([^)\n]+)\)`)
	asyncSpans = []*regexp.Regexp{
		regexp.MustCompile("`+([^`\n]+)`+"),
		regexp.MustCompile(`\*\*(.+?)\*\*`),
		regexp.MustCompile(`__(.+?)__`),
		regexp.MustCompile(`~~(.+?)~~`),
		regexp.MustCompile(`\*([^*\n]+)\*`),
		regexp.MustCompile(`\b_([^_\n]+)_\b`),
	}
)

func asyncText(text string) string {
	text = asyncLinks.ReplaceAllString(text, "$1 ($2)")
	for _, span := range asyncSpans {
		text = span.ReplaceAllString(text, "$1")
	}
	return squash(text)
}

func asyncScreenPosition(sc screen, total int) int {
	if total == 1 {
		return 0
	}
	if sc.number > 0 {
		return sc.number - 1
	}
	for i := len(sc.asyncBody) - 1; i >= 0; i-- {
		if m := asyncPosition.FindStringSubmatch(strings.TrimSpace(sc.asyncBody[i])); m != nil && m[2] == fmt.Sprint(total) {
			n, _ := strconv.Atoi(m[1])
			return n - 1
		}
	}
	return -1
}

func matchesAsync(sc screen, queue []queuedQuestion, pos int) bool {
	if sc.kind != asyncScreen || pos < 0 || pos >= len(queue) {
		return false
	}
	q := queue[pos].question
	if len(q.Options) == 0 {
		_, ok := asyncFree(sc, q.Question, pos, len(queue))
		return ok
	}
	if sc.number != pos+1 || sc.total != len(queue) || asyncText(q.Question) != squash(strings.Join(sc.questionRows, "\n")) ||
		len(sc.options) != len(q.Options)+1 {
		return false
	}
	for i, o := range q.Options {
		if asyncText(o.Label) != squash(sc.options[i].text) {
			return false
		}
	}
	return sc.cursor == len(q.Options) || sc.options[len(q.Options)].text == asyncOther
}

// asyncFree finds the verified title of a free-text question directly above
// the input block. The position marker, when present, binds it to the queue.
func asyncFree(sc screen, title string, pos, total int) (string, bool) {
	want := asyncText(title)
	marker := fmt.Sprintf("%d of %d", pos+1, total)
	rows := sc.asyncBody
	var input string
	found := false
	for i, row := range rows {
		if !strings.HasPrefix(row, "  ") || i > 0 && rows[i-1] != "" && strings.TrimSpace(rows[i-1]) != marker {
			continue
		}
		before := i - 1
		for before >= 0 && rows[before] == "" {
			before--
		}
		if total > 1 && (before < 0 || strings.TrimSpace(rows[before]) != marker) ||
			total == 1 && before >= 0 && asyncPosition.MatchString(strings.TrimSpace(rows[before])) {
			continue
		}
		for end := i + 1; end+1 < len(rows); end++ {
			if rows[end] == "" && squash(strings.Join(rows[i:end], "\n")) == want {
				if found {
					return "", false
				}
				input, found = strings.TrimSpace(strings.Join(rows[end+1:], "\n")), true
				break
			}
		}
	}
	return input, found
}

// clearRecovered clears a draft only if its complete visible text agrees
// exactly with the question and the text just pasted by Lunar.
func (a *Adapter) clearRecovered(ctx context.Context, term launch.Terminal, title, text string) {
	want := "> " + title + "\n\n" + text
	sc, err := a.await(ctx, term, func(sc screen) bool {
		if asyncModal(sc) {
			return true
		}
		if sc.kind != composerScreen || sc.asyncCount != 0 || len(sc.inputRows) == 0 {
			return false
		}
		rows := slices.Clone(sc.inputRows)
		rows[0] = strings.TrimPrefix(rows[0], composerMark(rows[0])+" ")
		for i := 1; i < len(rows); i++ {
			rows[i] = strings.TrimPrefix(rows[i], "  ")
		}
		return strings.Join(rows, "\n") == want
	})
	if err == nil && sc.kind == composerScreen {
		if term.Keys(ctx, "C-c") == nil {
			_, _ = term.Frame(ctx)
		}
	}
}

func (a *Adapter) asyncState(run runs.Run) (state, bool) {
	a.mu.Lock()
	s := a.places[run.ID]
	s.Scripted = nil
	s.Async = slices.Clone(s.Async)
	for i := range s.Async {
		q := &s.Async[i]
		q.Answers = slices.Clone(q.Answers)
		q.Submitted = slices.Clone(q.Submitted)
		for j := range q.Submitted {
			q.Submitted[j] = q.Submitted[j] || a.asyncSent[run.ID][asyncIndex{q.Request.ID, j}]
		}
	}
	a.mu.Unlock()
	if s.Session == "" || s.Path == "" {
		return state{}, false
	}
	err := (&recorder{state: &s}).read()
	return s, err == nil
}

func (a *Adapter) tookAsync(run runs.Run, key asyncIndex) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.asyncSent[run.ID] == nil {
		a.asyncSent[run.ID] = make(map[asyncIndex]bool)
	}
	a.asyncSent[run.ID][key] = true
}

func asyncTargets(req request, a launch.Answer) ([]int, error) {
	if len(a.Answers) != len(req.Questions) {
		return nil, fmt.Errorf("each question needs an answer: %w", runs.ErrNotSent)
	}
	targets := make([]int, len(req.Questions))
	for i, reply := range a.Answers {
		q := req.Questions[i]
		text := strings.TrimSpace(reply.Text)
		target := -1
		switch {
		case strings.ContainsFunc(reply.Text, func(r rune) bool { return unicode.IsControl(r) && r != '\n' }):
		case len(reply.Selected) == 0 && text != "":
			target = len(q.Options)
		case len(reply.Selected) == 1 && text == "":
			target = slices.IndexFunc(q.Options, func(c choice) bool { return c.Label == reply.Selected[0] })
		}
		if target < 0 {
			return nil, fmt.Errorf("question %d requires one option or free text: %w", i+1, runs.ErrNotSent)
		}
		targets[i] = target
	}
	return targets, nil
}

func (a *Adapter) answerAsync(ctx context.Context, run runs.Run, term launch.Terminal, sc screen, req request, answer launch.Answer) (err error) {
	targets, err := asyncTargets(req, answer)
	if err != nil {
		return err
	}
	s, ok := a.asyncState(run)
	queue := asyncQueue(s)
	for i := range req.Questions {
		if !ok || !slices.ContainsFunc(queue, func(q queuedQuestion) bool { return q.key == (asyncIndex{req.ID, i}) }) {
			return fmt.Errorf("the question is no longer pending: %w", runs.ErrNotSent)
		}
	}
	wrote := false
	// Verify the whole queue after reading the frame. A new call or a removal
	// in the rollout can invalidate the displayed position before a key.
	match := func(current screen, position int) bool {
		if !matchesAsync(current, queue, position) {
			return false
		}
		fresh, ok := a.asyncState(run)
		return ok && slices.EqualFunc(asyncQueue(fresh), queue, func(a, b queuedQuestion) bool { return a.key == b.key })
	}
	sameInput := func(f screen) bool {
		if sc.kind == composerScreen {
			return f.kind == composerScreen && f.asyncCount == sc.asyncCount && f.openKey == sc.openKey &&
				slices.Equal(f.inputRows, sc.inputRows)
		}
		pos := asyncScreenPosition(sc, len(queue))
		if !match(f, pos) || f.cursor != sc.cursor || f.asyncSubmit != sc.asyncSubmit ||
			f.closeKey != sc.closeKey || f.nextKey != sc.nextKey {
			return false
		}
		q := queue[pos].question
		if len(q.Options) == 0 {
			before, _ := asyncFree(sc, q.Question, pos, len(queue))
			after, _ := asyncFree(f, q.Question, pos, len(queue))
			return before == after
		}
		return f.input == sc.input
	}
	step := func(key string, check func(screen) bool) error {
		if key == "" {
			return fmt.Errorf("unsupported question key: %w", runs.ErrNotSent)
		}
		if err := a.asyncWrite(ctx, term, sameInput, func() error { return term.Keys(ctx, key) }); err != nil {
			return err
		}
		wrote = true
		var err error
		sc, err = a.awaitAsync(ctx, term, check)
		return err
	}
	closeQueue := func() error {
		for sc.kind == asyncScreen {
			pos := asyncScreenPosition(sc, len(queue))
			if !match(sc, pos) {
				return runs.ErrNotSent
			}
			if err := step(sc.closeKey, func(next screen) bool {
				if pos == 0 {
					return next.kind == composerScreen && next.asyncCount == len(queue)
				}
				return match(next, pos-1)
			}); err != nil {
				return err
			}
		}
		return nil
	}
	defer func() {
		if err != nil {
			// Read again after a failed wait. Close only a queue we can still
			// identify. A different pane or approval receives no keys.
			if wrote && !asyncModal(sc) && !errors.Is(err, errAsyncModal) {
				if frame, frameErr := term.Frame(ctx); frameErr == nil {
					sc = parse(frame)
					_ = closeQueue()
				}
			}
			err = after(wrote, err)
		}
	}()
	switch sc.kind {
	case composerScreen:
		if sc.asyncCount != len(queue) || sc.openKey == "" {
			return runs.ErrNotSent
		}
		if err := step(sc.openKey, func(next screen) bool { return match(next, 0) }); err != nil {
			return err
		}
	case asyncScreen:
		if !sc.asyncSubmit || !match(sc, asyncScreenPosition(sc, len(queue))) {
			return runs.ErrNotSent
		}
	default:
		return runs.ErrNotSent
	}
	for i, target := range targets {
		key := asyncIndex{req.ID, i}
		pos := slices.IndexFunc(queue, func(q queuedQuestion) bool { return q.key == key })
		for current := asyncScreenPosition(sc, len(queue)); current != pos; current = asyncScreenPosition(sc, len(queue)) {
			move, next := sc.nextKey, current+1
			if current > pos {
				move, next = sc.closeKey, current-1
			}
			if err := step(move, func(frame screen) bool { return match(frame, next) }); err != nil {
				return err
			}
		}
		on := func(f screen) bool { return f.asyncSubmit && match(f, pos) }
		if !on(sc) {
			return runs.ErrNotSent
		}
		q := req.Questions[i]
		if len(q.Options) != 0 {
			sc, err = a.highlight(ctx, term, sc, target, &wrote, on)
			if err != nil {
				return err
			}
		}
		text := strings.TrimSpace(answer.Answers[i].Text)
		if text != "" {
			pasteScreen := sc
			occupied := false
			if err := a.asyncWrite(ctx, term, func(f screen) bool {
				pasteScreen = f
				return !occupied && sameInput(f)
			}, func() error {
				if len(q.Options) == 0 {
					pasteScreen.input, pasteScreen.asyncInput = asyncFree(pasteScreen, q.Question, pos, len(queue))
				}
				empty, err := hinted(ctx, term, pasteScreen)
				if err != nil {
					return err
				}
				if !empty {
					occupied = true
					return fmt.Errorf("the answer box is not empty: %w", runs.ErrNotSent)
				}
				return term.Paste(ctx, text)
			}); err != nil {
				return err
			}
			wrote = true
			sc, err = a.awaitAsync(ctx, term, func(f screen) bool {
				if len(q.Options) == 0 {
					f.input, f.asyncInput = asyncFree(f, q.Question, pos, len(queue))
				}
				if !on(f) || !f.asyncInput || !holds(f.input, text) {
					return false
				}
				if f.input != asyncOther && f.input != asyncTextHint {
					return true
				}
				empty, err := hinted(ctx, term, f)
				return err == nil && !empty
			})
			if err != nil {
				if !asyncModal(sc) {
					a.clearRecovered(ctx, term, q.Question, text)
				}
				return err
			}
		}
		remaining := slices.Delete(slices.Clone(queue), pos, pos+1)
		if err := a.asyncWrite(ctx, term, sameInput, func() error { return term.Keys(ctx, "Enter") }); err != nil {
			if text != "" && !errors.Is(err, errAsyncModal) {
				a.clearRecovered(ctx, term, q.Question, text)
			}
			return err
		}
		wrote = true
		sc, err = a.awaitAsync(ctx, term, func(f screen) bool {
			if len(remaining) == 0 {
				return f.kind == composerScreen && f.asyncCount == 0
			}
			return matchesAsync(f, remaining, pos%len(remaining))
		})
		if err != nil {
			return err
		}
		fresh, ok := a.asyncState(run)
		batch := fresh.async(key.id)
		if !ok || batch == nil || batch.Outcome != "" && batch.Answers[i] == nil {
			if text != "" {
				a.clearRecovered(ctx, term, q.Question, text)
			}
			return launch.ErrUnconfirmed
		}
		a.tookAsync(run, key)
		queue = remaining
	}
	return closeQueue()
}

// End implements launch.Adapter.
func (a *Adapter) End(_ context.Context, run runs.Run) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.places, run.ID)
	delete(a.left, run.ID)
	delete(a.presses, run.ID)
	delete(a.asyncSent, run.ID)
	return nil
}
