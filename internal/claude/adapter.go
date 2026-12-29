// Package claude runs Claude Code for a card. It starts the interactive CLI in
// the run's pane under a session ID of its own, follows that session's
// transcript and the hooks it registers for this launch only, and drives the
// forms it recognizes. User settings are never written.
package claude

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

// Options configures an Adapter.
type Options struct {
	// Dir is an absolute directory for what each run needs across restarts.
	Dir string
	// SessionNamespace distinguishes relays sharing one Claude account and
	// transcript directory. Leave it empty for existing local sessions.
	SessionNamespace string
	// Bin is the executable; by default "claude" as found on PATH at launch.
	Bin string
	// Config is Claude Code's configuration directory; by default
	// $CLAUDE_CONFIG_DIR, or .claude in the home directory.
	Config string
	// Env holds KEY=VALUE additions for the worker.
	Env []string
	// Wait bounds each wait for the screen to react, 5s by default.
	Wait time.Duration
	// Settle is how long a dialog is on screen before it is offered or typed
	// into, 1s by default: Claude Code drops keys pressed as one appears.
	Settle time.Duration
}

// Adapter implements launch.Adapter for Claude Code.
type Adapter struct {
	opts Options

	mu sync.Mutex
	// inherited are the entry IDs of a forked session's source, by session.
	inherited map[string]map[string]bool
}

var (
	_ launch.Adapter     = (*Adapter)(nil)
	_ launch.Forker      = (*Adapter)(nil)
	_ launch.Checker     = (*Adapter)(nil)
	_ launch.TextChecker = (*Adapter)(nil)
)

// New makes an Adapter.
func New(opts Options) *Adapter {
	if opts.Config == "" {
		if opts.Config = os.Getenv("CLAUDE_CONFIG_DIR"); opts.Config == "" {
			home, _ := os.UserHomeDir()
			opts.Config = filepath.Join(home, ".claude")
		}
	}
	if opts.Wait == 0 {
		opts.Wait = 5 * time.Second
	}
	if opts.Settle == 0 {
		opts.Settle = time.Second
	}
	return &Adapter{opts: opts, inherited: map[string]map[string]bool{}}
}

var efforts = []string{"low", "medium", "high", "xhigh", "max"}

// sessionID is the run's own Claude session: a UUID made from the run's random
// ID and the relay namespace, so that it is known again after a restart.
func (a *Adapter) sessionID(run runs.Run) string {
	key := "lunar-claude-session:" + run.ID
	if a.opts.SessionNamespace != "" {
		key += "\x00" + a.opts.SessionNamespace
	}
	sum := sha256.Sum256([]byte(key))
	sum[6] = sum[6]&0x0f | 0x40
	sum[8] = sum[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

func (a *Adapter) dir(run runs.Run) string   { return filepath.Join(a.opts.Dir, run.ID) }
func (a *Adapter) hooks(run runs.Run) string { return filepath.Join(a.dir(run), "hooks") }

// hookEvents are the events recorded from the run's own session.
var hookEvents = []string{"UserPromptSubmit", "PreToolUse", "PermissionRequest", "PostToolUse", "PostToolUseFailure", "Stop", "StopFailure"}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'" }

// settings registers, for this launch, hooks that save what they are given. They
// decide nothing: they print nothing and always succeed.
func settings(dir string, yolo bool) (string, error) {
	command := "d=" + quote(dir) + `; f=$(mktemp "$d/new.XXXXXXXX") && cat >"$f" && mv "$f" "$f.json"; exit 0`
	hooks := map[string]any{}
	for _, event := range hookEvents {
		hooks[event] = []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command}}}}
	}
	config := map[string]any{"hooks": hooks, "tui": "default"}
	if yolo {
		config["skipDangerousModePermissionPrompt"] = true
	}
	b, err := json.Marshal(config)
	return string(b), err
}

// Command implements launch.Adapter.
func (a *Adapter) Command(_ context.Context, s launch.Start) (runs.Command, error) {
	bin := a.opts.Bin
	if bin == "" {
		found, err := exec.LookPath("claude")
		if err != nil {
			return runs.Command{}, fmt.Errorf("%w: %w", runs.ErrNoRuntime, err)
		}
		if bin, err = filepath.Abs(found); err != nil {
			return runs.Command{}, err
		}
	}
	run := s.Run
	if err := os.MkdirAll(a.hooks(run), 0o700); err != nil {
		return runs.Command{}, err
	}
	config, err := settings(a.hooks(run), run.Mode == "yolo")
	if err != nil {
		return runs.Command{}, err
	}
	// A fork names its own session in advance, so that hooks, the transcript and
	// later resumes attach to the child and never to the source. No mode passes
	// a prompt: only Lunar's own send ever gives a session a turn.
	argv := []string{bin}
	session := a.sessionID(run)
	switch s.Mode {
	case runs.StartNative:
		if s.Source == nil || !uuid.MatchString(s.Source.RuntimeSession) || s.Source.RuntimeSession == session {
			return runs.Command{}, fmt.Errorf("no session to fork: %w", launch.ErrNativeUnavailable)
		}
		if err := a.note(run, "fork", s.Source.RuntimeSession); err != nil {
			return runs.Command{}, err
		}
		argv = append(argv, "--resume", s.Source.RuntimeSession, "--fork-session")
	}
	argv = append(argv, "--session-id", session, "--settings", config, "--append-system-prompt", s.System)
	if run.Model != "" {
		argv = append(argv, "--model", run.Model)
	}
	if run.Effort != "" {
		if !slices.Contains(efforts, run.Effort) {
			return runs.Command{}, fmt.Errorf("effort %q is not supported: %w", run.Effort, runs.ErrInvalid)
		}
		argv = append(argv, "--effort", run.Effort)
	}
	switch run.Mode {
	case "auto":
		argv = append(argv, "--permission-mode", "acceptEdits")
	case "yolo":
		argv = append(argv, "--dangerously-skip-permissions")
	default:
		return runs.Command{}, fmt.Errorf("permission mode %q: %w", run.Mode, runs.ErrInvalid)
	}
	return runs.Command{Argv: argv, Env: slices.Clone(a.opts.Env)}, nil
}

// uuid is the shape of a Claude Code session ID.
var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// sessionFile returns the one transcript of a session, or "" if there is none
// or it is ambiguous.
func (a *Adapter) sessionFile(session string) string {
	if !uuid.MatchString(session) {
		return ""
	}
	found, _ := filepath.Glob(filepath.Join(a.opts.Config, "projects", "*", session+".jsonl"))
	if len(found) != 1 {
		return ""
	}
	return found[0]
}

// CheckFork implements launch.Forker. The source's transcript must be there and
// be exactly what Lunar read of it: one that has grown, as by a resume in a
// terminal, no longer ends where the archive does.
func (a *Adapter) CheckFork(_ context.Context, source runs.Run, cursor string) error {
	path := a.sessionFile(source.RuntimeSession)
	if path == "" || cursor == "" {
		return launch.ErrNativeUnavailable
	}
	var st state
	if json.Unmarshal([]byte(cursor), &st) != nil {
		return launch.ErrNativeUnavailable
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != st.Offset {
		return launch.ErrNativeUnavailable
	}
	return nil
}

// forkedFrom is the source session of a forked run, or "".
func (a *Adapter) forkedFrom(run runs.Run) string {
	if run.Lineage == nil || run.Lineage.Kind != runs.Native {
		return ""
	}
	return a.lastNote(run, "fork")
}

// historic reports the entry IDs the fork copied from its source session. The
// source is no longer written to, so they are read once.
func (a *Adapter) historic(session string) (map[string]bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ids, ok := a.inherited[session]; ok {
		return ids, nil
	}
	path := a.sessionFile(session)
	if path == "" {
		return nil, fmt.Errorf("the transcript of the forked session is gone: %w", launch.ErrNativeUnavailable)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for line := range bytes.Lines(b) {
		var e struct {
			UUID string `json:"uuid"`
		}
		if json.Unmarshal(line, &e) == nil && e.UUID != "" {
			ids[e.UUID] = true
		}
	}
	a.inherited[session] = ids
	return ids, nil
}

// FirstTurn implements launch.Adapter: the context goes in at startup.
func (a *Adapter) FirstTurn(_, prompt string) string { return prompt }

// Claude Code escapes literal pasted_content tags inside its own folded-paste
// envelope. The model receives extra backslashes, and the transcript cannot
// acknowledge the original text. Refuse this input before touching the pane.
var literalPasteTag = regexp.MustCompile(`(?i)</?pasted_content`)

func hasLiteralPasteTag(text string) bool {
	// The CLI's escaping is not limited to lowercase ASCII. Normalize common
	// lookalikes and remove invisible format characters before checking.
	text = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, norm.NFKC.String(text))
	return literalPasteTag.MatchString(text)
}

// unfolded is the most UTF-16 units Claude Code pastes without folding, counted
// before it composes accents.
const unfolded = 800

// units is the length of text as Claude Code counts it.
func units(text string) int { return len(utf16.Encode([]rune(text))) }

// folds reports whether Claude Code folds a paste, which keeps more of it as it
// is: one with at least three line breaks, or over unfolded units.
func folds(text string) bool {
	return strings.Count(text, "\n") > 2 || units(text) > unfolded
}

// ignorable are the invisible characters Claude Code drops, or stops at to have
// Enter pressed again, and the separators it turns into line breaks.
func ignorable(r rune) bool {
	return unicode.Is(unicode.Cf, r) && !unicode.Is(unicode.Prepended_Concatenation_Mark, r) ||
		unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r) || unicode.Is(unicode.Variation_Selector, r) ||
		r == '\u2028' || r == '\u2029'
}

// joining are the scripts whose letters keep a joiner after them.
var joining = []*unicode.RangeTable{unicode.Arabic, unicode.Syriac, unicode.Devanagari, unicode.Bengali, unicode.Gurmukhi,
	unicode.Gujarati, unicode.Oriya, unicode.Tamil, unicode.Telugu, unicode.Kannada, unicode.Malayalam, unicode.Sinhala,
	unicode.Tibetan, unicode.Myanmar, unicode.Khmer}

// joins reports whether r is a letter of those scripts, in their main blocks.
func joins(r rune) bool { return r < 0x1D00 && unicode.IsLetter(r) && unicode.In(r, joining...) }

// flags are the only emoji whose tag characters arrive: England, Scotland, Wales.
var flags = regexp.MustCompile("\U0001F3F4\U000E0067\U000E0062(?:\U000E0065\U000E006E\U000E0067|" +
	"\U000E0073\U000E0063\U000E0074|\U000E0077\U000E006C\U000E0073)\U000E007F")

// hidden reports whether text has ignorable characters, folded or not, other
// than where Claude Code was seen to keep them: in emoji, and as joiners by
// letters of the scripts that use them.
func hidden(text string) bool {
	// The flag itself stands for the whole emoji, which nothing joins.
	runes := []rune(flags.ReplaceAllString(text, "\U0001F1E6"))
	at := func(i int) rune {
		if i < 0 || i >= len(runes) {
			return ' '
		}
		return runes[i]
	}
	pictograph := func(i int) bool { return unicode.Is(pictographs, at(i)) }
	for i, r := range runes {
		if !ignorable(r) {
			continue
		}
		before, after := at(i-1), at(i+1)
		// The letter that any marks before the joiner are on.
		base := i - 1
		for unicode.IsMark(at(base)) && !ignorable(at(base)) {
			base--
		}
		// What an emoji joined to the next ends in, past a skin tone.
		end := i - 1
		if before >= 0x1F3FB && before <= 0x1F3FF {
			end--
		}
		if at(end) == 0xFE0F {
			end--
		}
		kept := false
		switch r {
		case 0xFE0E, 0xFE0F:
			kept = pictograph(i-1) || after == 0x20E3 && strings.ContainsRune("0123456789#*", before)
		case 0x200C, 0x200D:
			kept = !ignorable(after) && joins(at(base)) ||
				r == 0x200C && joins(after) && !ignorable(before) && !unicode.IsSpace(before) ||
				r == 0x200D && pictograph(end) && pictograph(i+1)
		}
		if !kept {
			return true
		}
	}
	return false
}

// quits reports whether Claude Code would end the session on text instead of
// sending it: on a few bare words, and on its /exit and /quit commands, which
// Enter also completes from their first letters. A folded paste is never either.
func quits(text string) bool {
	if folds(text) {
		return false
	}
	switch strings.TrimSpace(text) {
	case "exit", "quit", ":q", ":q!", ":wq", ":wq!":
		return true
	}
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return false
	}
	name, ok := strings.CutPrefix(strings.ToLower(fields[0]), "/")
	return ok && name != "" && (name == "exit" || name == "quit" ||
		len(fields) == 1 && (strings.HasPrefix("exit", name) || strings.HasPrefix("quit", name)))
}

// command is what Claude Code may take as one of its commands, or a skill's, and
// not as text. After a space it does so only for those it has, and the name of a
// folder in / is text unless it is one too: which they are is not known here.
var command = regexp.MustCompile(`^/(?:[A-Za-z0-9_][A-Za-z0-9_:-]*)?(?:[\s\p{Z}]|$)`)

// commands reports whether Claude Code may run text as a command. Many start no
// turn, open a screen of their own or, as /clear, another session, so Lunar could
// not tell when to send the next message. A folded paste is never one.
func commands(text string) bool { return !folds(text) && command.MatchString(strings.TrimSpace(text)) }

// shortcode is a final word that may open the emoji picker.
var shortcode = regexp.MustCompile(`(?:^|[\s\p{Z}]):[a-z0-9_+-]+$`)

// typed is what to paste for text, in order. The emoji picker would take the
// Enter; a space closes it, and is dropped again from the end of a paste that is
// not folded. At the fold boundary, split before the shortcode so the first
// paste can be verified while the picker is closed.
func typed(text string) []string {
	match := shortcode.FindStringIndex(text)
	if match == nil || folds(text) {
		return []string{text}
	}
	if !folds(text + " ") {
		return []string{text + " "}
	}
	split := match[0] + strings.IndexByte(text[match[0]:], ':')
	if strings.TrimSpace(text[:split]) == "" {
		// With no visible prefix, keep the colon in the first paste so it
		// produces a visible draft without a shortcode to complete.
		split++
	}
	return []string{text[:split], text[split:] + " "}
}

// changesEnd reports when Claude drops trailing whitespace or interprets a
// final backslash as a request for a new line.
func changesEnd(text string) bool {
	last, _ := utf8.DecodeLastRuneInString(text)
	return last == '\n' || last == '\\' || unicode.IsSpace(last) && !folds(text)
}

// TrimEnd implements launch.EndTrimmer. A final tab needs trimming even in a
// folded paste, where Claude would expand it into spaces.
func (a *Adapter) TrimEnd(text string) string {
	if !strings.HasSuffix(text, "\t") && !changesEnd(text) {
		return text
	}
	if trimmed := strings.TrimRightFunc(text, func(r rune) bool {
		return r == '\\' || unicode.IsSpace(r)
	}); trimmed != "" {
		return trimmed
	}
	return text
}

// CheckText implements launch.TextChecker: it refuses what Claude
// Code 2.1.339 was seen to change between its composer and the model.
func (a *Adapter) CheckText(text string) error {
	var err error
	switch {
	case hasLiteralPasteTag(text):
		return fmt.Errorf("Claude Code escapes literal pasted_content markup: %w", launch.ErrUnsupportedInput)
	// Each becomes four spaces, folded or not.
	case strings.Contains(text, "\t"):
		err = launch.ErrUnsupportedTabs
	// This would make the composer a shell prompt.
	case strings.HasPrefix(text, "!"):
		err = launch.ErrUnsupportedStart
	case quits(text):
		err = launch.ErrUnsupportedExit
	case commands(text):
		err = launch.ErrUnsupportedCommand
	case changesEnd(text):
		err = launch.ErrUnsupportedEnd
	case hidden(text), !folds(text) && !norm.NFC.IsNormalString(text):
		err = launch.ErrUnsupportedCharacters
	default:
		return nil
	}
	return fmt.Errorf("Claude Code: %w", err)
}

// await reads frames until ok, or fails after the adapter's wait.
func (a *Adapter) await(ctx context.Context, term launch.Terminal, ok func(screen) bool) (screen, error) {
	var last screen
	var err error
	for deadline := time.Now().Add(a.opts.Wait); ; time.Sleep(30 * time.Millisecond) {
		var frame string
		frame, err = term.Frame(ctx)
		if err == nil {
			if last = parseScreen(frame); ok(last) {
				return last, nil
			}
		} else if !errors.Is(err, runs.ErrNotSent) {
			return last, err
		}
		if time.Now().After(deadline) {
			return last, launch.ErrUnconfirmed
		}
	}
}

// Submit implements launch.Adapter. Enter is pressed only on a composer that
// the paste changed to show the text and nothing else, so a draft already there
// is never sent along.
func (a *Adapter) Submit(ctx context.Context, run runs.Run, term launch.Terminal, text string) error {
	frame, err := term.Frame(ctx)
	if err != nil {
		return err
	}
	before := parseScreen(frame)
	if before.kind != composerScreen {
		return fmt.Errorf("no composer: %w", runs.ErrNotSent)
	}
	if err := a.CheckText(text); err != nil {
		return err
	}
	// A folded paste, or this very text, would pass for the new one.
	if strings.Contains(before.text, "[Pasted text #") || holds(before.text, text) {
		return fmt.Errorf("the composer already holds a draft: %w", runs.ErrNotSent)
	}
	// Noted first, so that the transcript can be matched even after a crash.
	if err := a.note(run, "sent", text); err != nil {
		return errors.Join(err, runs.ErrNotSent)
	}
	parts := typed(text)
	if err := term.Paste(ctx, parts[0]); err != nil {
		return err
	}
	shown := strings.TrimSuffix(parts[0], " ")
	for _, part := range parts[1:] {
		if err := a.then(ctx, term, before, shown, func() error { return term.Paste(ctx, part) }); err != nil {
			return err
		}
		shown = text
	}
	return a.then(ctx, term, before, shown, func() error { return term.Keys(ctx, "Enter") })
}

// then writes once the composer, changed from before, shows exactly text. The
// write is refused, having written nothing, if the screen redraws after it was
// read, as a starting CLI does: read it again.
func (a *Adapter) then(ctx context.Context, term launch.Terminal, before screen, text string, write func() error) error {
	for deadline := time.Now().Add(a.opts.Wait); ; time.Sleep(30 * time.Millisecond) {
		_, err := a.await(ctx, term, func(s screen) bool { return s.kind == composerScreen && s.text != before.text && holds(s.text, text) })
		if err != nil {
			return fmt.Errorf("the composer does not show the pasted text alone: %w", err)
		}
		if err = write(); err == nil {
			return nil
		}
		if !errors.Is(err, runs.ErrNotSent) || time.Now().After(deadline) {
			// The text is in the composer, so this is not "nothing sent".
			return fmt.Errorf("pasted but not submitted: %v: %w", err, launch.ErrUnconfirmed)
		}
	}
}

// Interrupt implements launch.Adapter. Claude Code puts a prompt it had not yet
// answered back in the composer, which is then cleared for the next one.
func (a *Adapter) Interrupt(ctx context.Context, run runs.Run, term launch.Terminal) error {
	if err := term.Keys(ctx, "Escape"); err != nil {
		return err
	}
	// An interrupted turn runs no hook; Observe reports it over from this.
	if err := a.note(run, "interrupt", time.Now().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	last := a.lastNote(run, "sent")
	restored := func(s screen) bool {
		return last != "" && s.kind == composerScreen && !s.working && holds(s.text, last)
	}
	deadline := time.Now().Add(min(a.opts.Wait, time.Second))
	for time.Now().Before(deadline) {
		frame, err := term.Frame(ctx)
		if err == nil && restored(parseScreen(frame)) {
			// Once only: Ctrl-C on an empty composer starts to quit.
			_ = term.Keys(ctx, "C-c")
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

// End implements launch.Adapter.
func (a *Adapter) End(_ context.Context, run runs.Run) error { return os.RemoveAll(a.dir(run)) }

// note appends one value to a run's list of that name.
func (a *Adapter) note(run runs.Run, name string, value any) error {
	if err := os.MkdirAll(a.dir(run), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(a.dir(run), name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return errors.Join(err, f.Close())
}

// notes returns the values of a list, oldest first.
func (a *Adapter) notes(run runs.Run, name string) (out []json.RawMessage, err error) {
	b, err := os.ReadFile(filepath.Join(a.dir(run), name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	for line := range strings.Lines(string(b)) {
		if json.Valid([]byte(line)) {
			out = append(out, json.RawMessage(strings.TrimSpace(line)))
		}
	}
	return out, err
}

func (a *Adapter) lastNote(run runs.Run, name string) (value string) {
	all, _ := a.notes(run, name)
	if len(all) > 0 {
		_ = json.Unmarshal(all[len(all)-1], &value)
	}
	return value
}
