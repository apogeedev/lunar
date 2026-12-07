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
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"lunar/internal/launch"
	"lunar/internal/runs"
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
	// Timeout bounds each wait for the screen to follow a key; 3s by default.
	Timeout time.Duration
}

// Adapter is the launch.Adapter of Codex.
type Adapter struct {
	opts Options
	mu   sync.Mutex
	// sent holds, by run, what was written and has yet to reach a cursor.
	sent map[string][]string
}

var _ launch.Adapter = (*Adapter)(nil)

// New makes an Adapter.
func New(opts Options) *Adapter {
	if opts.Binary == "" {
		opts.Binary = "codex"
	}
	if opts.Timeout == 0 {
		opts.Timeout = 3 * time.Second
	}
	return &Adapter{opts: opts, sent: map[string][]string{}}
}

func (a *Adapter) home() (string, error) {
	if a.opts.Home != "" {
		return a.opts.Home, nil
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
	if err == nil {
		binary, err = filepath.Abs(binary)
	}
	if err != nil {
		return runs.Command{}, fmt.Errorf("find Codex: %w", err)
	}
	home, err := a.home()
	if err != nil {
		return runs.Command{}, err
	}
	argv := []string{binary, "--no-daemon",
		// An animated screen would never hold still long enough to be written to.
		"-c", "tui.animations=false", "-c", "check_for_update_on_startup=false"}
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
	return runs.Command{Argv: argv, Env: []string{"CODEX_HOME=" + home}}, nil
}

// FirstTurn puts Lunar's context ahead of the user's message, marked apart.
func (a *Adapter) FirstTurn(system, prompt string) string { return system + separator + prompt }

// received is a message as Codex records it.
func received(wire string) string { return strings.TrimSpace(wire) }

// Observe implements launch.Adapter.
func (a *Adapter) Observe(_ context.Context, run runs.Run, frame, cursor string) (launch.Observation, error) {
	var s state
	if cursor != "" {
		if err := json.Unmarshal([]byte(cursor), &s); err != nil {
			return launch.Observation{}, fmt.Errorf("read cursor: %w", err)
		}
	}
	a.mu.Lock()
	for _, wire := range a.sent[run.ID] {
		if !slices.Contains(s.Sent, wire) {
			s.Sent = append(s.Sent, wire)
		}
	}
	a.mu.Unlock()
	r := &recorder{state: &s}
	if s.Path == "" {
		home, err := a.home()
		if err != nil {
			return launch.Observation{}, err
		}
		if s.Path, s.Session, err = find(home, run.Cwd, run.CardID, run.CreatedAt); err != nil {
			return launch.Observation{}, err
		}
	}
	if s.Path != "" {
		if err := r.read(); err != nil {
			return launch.Observation{}, err
		}
	}
	seen := launch.Observation{Phase: launch.Booting, RuntimeSession: s.Session}
	if frame != "" {
		view(r, parse(frame), &seen)
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return seen, err
	}
	seen.Records, seen.Cursor = r.records, string(raw)
	return seen, nil
}

// view says what the screen waits for, and records the dialogs that only the
// screen shows.
func view(r *recorder, sc screen, seen *launch.Observation) {
	s := r.state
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
	case questionScreen:
		seen.Phase = launch.Selector
		r.dismiss()
		if s.Asking != nil && shows(sc, *s.Asking) >= 0 {
			seen.SelectorRequestID = s.Asking.ID
		}
	case approvalScreen, selectionScreen:
		seen.Phase = launch.Selector
		// Before the session has a turn, a selector is the CLI's own business,
		// such as sign-in or a model announcement.
		if len(s.Calls) == 0 && sc.kind == approvalScreen || s.Path == "" {
			seen.Phase = launch.Booting
			return
		}
		req := dialogRequest(s, sc)
		if s.Dialog != req.ID {
			r.dismiss()
			s.Dialog = req.ID
			r.addAs("codex:"+s.Session+":"+req.ID, runs.EventRequest, req, "")
		}
		seen.SelectorRequestID = req.ID
	}
}

// dismiss resolves a dialog that is no longer on screen.
func (r *recorder) dismiss() {
	if r.state.Dialog == "" {
		return
	}
	r.key, r.n = "closed:"+r.state.Dialog, 0
	r.close("closed")
}

// dialogRequest names an approval or selection by what it says and the calls it
// can be about, so the ID holds while the cursor moves.
func dialogRequest(s *state, sc screen) request {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q\n%d\n%s", s.Calls, s.Items, sc.dialog))
	req := request{ID: fmt.Sprintf("dialog-%x", sum[:12]), Type: "selection", Title: sc.title, Command: sc.command}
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
	if squash(q.Question) != squash(sc.question) || len(sc.options) < len(q.Options) {
		return -1
	}
	for j, o := range q.Options {
		if !strings.HasPrefix(squash(sc.options[j].text), squash(o.Label)) {
			return -1
		}
	}
	return i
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

// holds reports whether the composer holds text: all of it, the end of it when
// it scrolls, or the placeholder Codex folds a long paste into.
func holds(input, text string) bool {
	if input == fmt.Sprintf("[Pasted Content %d chars]", utf8.RuneCountInString(text)) {
		return true
	}
	shown, want := squash(input), squash(text)
	return input != placeholder && shown != "" && strings.HasSuffix(want, shown)
}

// Submit implements launch.Adapter.
func (a *Adapter) Submit(ctx context.Context, run runs.Run, term launch.Terminal, text string) error {
	frame, err := term.Frame(ctx)
	if err != nil {
		return err
	}
	// Text already in the box would be sent along with ours.
	if sc := parse(frame); sc.kind != composerScreen || sc.input != placeholder {
		return fmt.Errorf("composer is not empty: %w", runs.ErrNotSent)
	}
	paste := text
	trimmed := received(text)
	// A leading ! runs a shell command and / a Codex command; a space keeps
	// the message a message, and Codex trims it off again.
	if strings.HasPrefix(trimmed, "!") || strings.HasPrefix(trimmed, "/") {
		paste = " " + trimmed
	}
	// A trailing @file or $skill opens a menu that would take the Enter.
	if words := strings.Fields(paste); len(words) > 0 && strings.ContainsAny(words[len(words)-1], "@$") {
		paste = strings.TrimRight(paste, " \t\n") + " "
	}
	if trimmed != text {
		a.mu.Lock()
		a.sent[run.ID] = append(a.sent[run.ID], text)
		a.mu.Unlock()
	}
	if err := term.Paste(ctx, paste); err != nil {
		return err
	}
	if _, err := a.await(ctx, term, func(sc screen) bool {
		return sc.kind == composerScreen && holds(sc.input, paste)
	}); err != nil {
		return fmt.Errorf("pasted text did not show: %w", err)
	}
	return written(term.Keys(ctx, "Enter"))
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
func (a *Adapter) Respond(ctx context.Context, _ runs.Run, term launch.Terminal, raw json.RawMessage, answer launch.Answer) error {
	var req request
	if err := json.Unmarshal(raw, &req); err != nil {
		return errors.Join(err, runs.ErrNotSent)
	}
	frame, err := term.Frame(ctx)
	if err != nil {
		return err
	}
	sc := parse(frame)
	if req.Type == "question" {
		return a.answer(ctx, term, sc, req, answer)
	}
	// The ID covers the calls, which only the cursor knows; the controller has
	// just matched them, so what the dialog says is what is checked here.
	if sc.kind != approvalScreen && sc.kind != selectionScreen || !sameDialog(sc, req) {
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
	if _, err := a.highlight(ctx, term, sc, target, &wrote, func(sc screen) bool { return sameDialog(sc, req) }); err != nil {
		return err
	}
	return after(wrote, term.Keys(ctx, "Enter"))
}

func after(wrote bool, err error) error {
	if wrote {
		return written(err)
	}
	return err
}

func sameDialog(sc screen, req request) bool {
	title, _, _ := strings.Cut(req.Title, "\n")
	return sc.title == title && sc.command == req.Command && slices.EqualFunc(sc.options, req.Options,
		func(o option, c choice) bool { return label(o) == c.Label })
}

// highlight moves the cursor to the option target one key at a time, checking
// each screen, and leaves term bound to the one that shows it there.
func (a *Adapter) highlight(ctx context.Context, term launch.Terminal, sc screen, target int, wrote *bool,
	same func(screen) bool) (screen, error) {
	for sc.cursor != target {
		key, next := "Down", sc.cursor+1
		if target < sc.cursor {
			key, next = "Up", sc.cursor-1
		}
		if err := term.Keys(ctx, key); err != nil {
			return sc, after(*wrote, err)
		}
		*wrote = true
		var err error
		if sc, err = a.await(ctx, term, func(sc screen) bool { return same(sc) && sc.cursor == next }); err != nil {
			return sc, written(err)
		}
	}
	return sc, nil
}

// answer fills in a request_user_input form, a question at a time.
func (a *Adapter) answer(ctx context.Context, term launch.Terminal, sc screen, req request, answer launch.Answer) error {
	if len(answer.Answers) != len(req.Questions) {
		return fmt.Errorf("each question needs an answer: %w", runs.ErrNotSent)
	}
	// The rollout records a question just before the form is drawn.
	if sc.kind == composerScreen {
		if drawn, err := a.await(ctx, term, func(sc screen) bool { return shows(sc, req) >= 0 }); err == nil {
			sc = drawn
		}
	}
	if shows(sc, req) != 0 || sc.notes {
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
		on := func(sc screen) bool { return shows(sc, req) == i }
		if i > 0 {
			var err error
			if sc, err = a.await(ctx, term, on); err != nil {
				return written(err)
			}
		}
		target := targets[i]
		if target >= len(sc.options) || target == len(req.Questions[i].Options) &&
			!strings.HasPrefix(sc.options[target].text, "None of the above") {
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
			if _, err := a.await(ctx, term, func(sc screen) bool {
				return on(sc) && sc.notes && sc.cursor == target && sc.input == notesHint
			}); err != nil {
				return written(err)
			}
			if err := term.Paste(ctx, note); err != nil {
				return written(err)
			}
			if _, err := a.await(ctx, term, func(sc screen) bool {
				return on(sc) && sc.notes && sc.cursor == target && holds(sc.input, note)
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

// End implements launch.Adapter.
func (a *Adapter) End(_ context.Context, run runs.Run) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.sent, run.ID)
	return nil
}
