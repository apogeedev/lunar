package opencode

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/onboarding"
)

// The private terminal adapter drives `opencode auth login --provider ID
// --method LABEL` for plugin-specific API methods (extra prompts or an
// exchange the REST endpoints do not cover). The child runs on a private
// pseudo-terminal in a neutral directory. Only the CLI's own active prompts
// are recognized, and each answer is bound to one: a declared prompt of the
// chosen method, or the method's API-key prompt. Answers are written to the
// terminal and never to argv, events, logs or the environment. Anything else
// stops the flow with an actionable error.

// apiKeyPrompt is the CLI's own API-key question, matched by its complete
// normalized text. Any other undeclared prompt stops the flow.
const apiKeyPrompt = "enter your api key"

const (
	quiet      = 200 * time.Millisecond // output pause that means "waiting for input"
	keyDown    = "\x1b[B"
	keyUp      = "\x1b[A"
	enter      = "\r"
	maxScreen  = 64 << 10
	promptMark = "◆"
)

var (
	csi = regexp.MustCompile(`\x1b(\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\)|[@-Z\\-_])`)
	// exchangeFailure is the CLI's explicit outcome for a rejected plugin exchange.
	exchangeFailure = regexp.MustCompile(`(?i)failed to authorize`)
	pageURL         = regexp.MustCompile(`https://[^\s"'<>]+`)
	plainURL        = regexp.MustCompile(`http://[^\s"'<>]+`)
	// verifyCue marks a provider instruction to open a link. A URL that is
	// merely echoed from an answer (an enterprise URL field) has no cue.
	verifyCue = regexp.MustCompile(`(?i)\b(verify|verification|authori[sz]e|authori[sz]ation|approve|sign[ -]?in|log[ -]?in|go to|visit|open|browse|continue (at|in)|activate)\b`)
)

// screenPrompt is the CLI's active prompt as read from its output.
type screenPrompt struct {
	message string
	options []screenOption // select prompts
}

type screenOption struct {
	text   string // the rendered line, literal parentheses included
	active bool
}

// rendered is how a declared option appears in the terminal: its label, plus
// its hint in parentheses when it has one. Matching whole rendered lines
// against declared labels and hints keeps a label that itself ends in
// parentheses from being mistaken for a hint.
func rendered(o Option) string {
	if o.Hint != "" {
		return o.Label + " (" + o.Hint + ")"
	}
	return o.Label
}

// rowMatches reports whether a rendered select row can be the declared
// option: the active row shows label and hint, every other row its label.
func rowMatches(row screenOption, o Option) bool {
	if row.active {
		return norm(row.text) == norm(rendered(o))
	}
	return norm(row.text) == norm(o.Label)
}

// plainAnswer reports whether a value is safe to type into the terminal:
// no line breaks, escape sequences or other control characters that could
// submit or steer another prompt.
func plainAnswer(v string) bool {
	return !strings.ContainsFunc(v, func(r rune) bool { return r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == 0x2028 || r == 0x2029 })
}

// activePrompt returns the last prompt drawn on the screen when it is still
// waiting for an answer (◆); a submitted (◇) or failed one is not active.
func activePrompt(clean string) *screenPrompt {
	lines := strings.Split(clean, "\n")
	last := -1
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		for _, mark := range []string{"◆", "◇", "▲", "■"} {
			if strings.HasPrefix(t, mark) {
				last = i
			}
		}
	}
	if last < 0 {
		return nil
	}
	head := strings.TrimSpace(lines[last])
	if !strings.HasPrefix(head, promptMark) {
		return nil
	}
	p := &screenPrompt{message: strings.TrimSpace(strings.TrimPrefix(head, promptMark))}
	for _, l := range lines[last+1:] {
		t := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "│"))
		switch {
		case strings.HasPrefix(t, "●"):
			p.options = append(p.options, screenOption{strings.TrimSpace(strings.TrimPrefix(t, "●")), true})
		case strings.HasPrefix(t, "○"):
			p.options = append(p.options, screenOption{strings.TrimSpace(strings.TrimPrefix(t, "○")), false})
		}
	}
	return p
}

// render turns raw terminal output into plain lines.
func render(raw string) string {
	s := csi.ReplaceAllString(raw, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return s
}

// verificationURL returns the first HTTPS link that a recognized verification
// cue introduces: the cue is in the same line (outside the URL) or in the
// line just before it. A prompt heading and the block under it (the echoed
// answer or the option rows, up to the next blank line) are never candidates
// and never supply a cue.
func verificationURL(clean string, sent ...string) string {
	return introducedURL(clean, pageURL, func(string) bool { return true }, sent)
}

// loopbackURL returns the first plain HTTP link, introduced in the same way,
// that leads to the loopback of the machine the CLI runs on. It is never one to
// open for the user, but tells a headless flow that the method cannot work.
func loopbackURL(clean string, sent ...string) string {
	return introducedURL(clean, plainURL, func(u string) bool { _, ok := onboarding.Callback(u); return ok }, sent)
}

func introducedURL(clean string, link *regexp.Regexp, accept func(string) bool, sent []string) string {
	prev := ""
	inPrompt := false
	for _, l := range strings.Split(clean, "\n") {
		t := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "│"))
		if t == "" {
			inPrompt = false
			prev = ""
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(l), "◆") || strings.ContainsAny(t[:min(len(t), 3)], "◆◇▲■") {
			inPrompt = true
			prev = ""
			continue
		}
		if inPrompt || echoes(t, sent) {
			continue
		}
		if loc := link.FindStringIndex(t); loc != nil {
			around := t[:loc[0]] + " " + t[loc[1]:]
			if verifyCue.MatchString(around) || (strings.TrimSpace(t[:loc[0]]) == "" && verifyCue.MatchString(prev)) {
				if u := strings.TrimRight(t[loc[0]:loc[1]], ".,)"); accept(u) {
					return u
				}
			}
		}
		prev = t
	}
	return ""
}

// echoes reports whether a line is a standalone repeat of an answer Lunar
// itself typed (the terminal may echo it back outside any prompt block). The
// whole line must equal the answer once terminal decoration is removed, so a
// genuine instruction that merely contains the answer is never an echo.
func echoes(line string, sent []string) bool {
	line = strings.TrimSpace(strings.Trim(line, " \t│┃|◇◆└┌├"))
	if line == "" {
		return false
	}
	for _, a := range sent {
		if strings.TrimSpace(a) == line {
			return true
		}
	}
	return false
}

// terminalLogin runs the CLI's login for one plugin API method.
func terminalLogin(ctx context.Context, h onboarding.Handle, base []string, provider string, m Method, answers map[string]string, name string) error {
	master, slave, err := openPty()
	if err != nil {
		return manual("Lunar could not open a private terminal for this sign-in method.", provider)
	}
	cmd := exec.CommandContext(ctx, h.Path(), "auth", "login", "--provider", provider, "--method", m.Label)
	cmd.Env = Env{Env: base}.base()
	cmd.Dir = os.TempDir()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 500 * time.Millisecond
	if err := cmd.Start(); err != nil {
		slave.Close()
		master.Close()
		return step("opencode_unavailable", "OpenCode's sign-in could not start. Check the installation and try again.")
	}
	slave.Close()

	// The reader has its own context so finish can release it even when it is
	// blocked handing output to a driver that has already returned.
	readCtx, stopReader := context.WithCancel(ctx)
	defer stopReader()
	out := make(chan []byte, 16)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer close(out)
		buf := make([]byte, 4096)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				select {
				case out <- append([]byte(nil), buf[:n]...):
				case <-readCtx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // reap descendants
		exited <- err
	}()
	// On every path: kill the group, close the terminal, wait for both goroutines.
	var waitErr error
	finished := false
	finish := func() {
		if finished {
			return
		}
		finished = true
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		// Release the reader and the terminal before waiting: a child with
		// unread output can sit in exit until its terminal is closed.
		stopReader()
		master.Close()
		waitErr = <-exited
		<-readerDone
	}
	defer finish()

	var screen strings.Builder
	used := map[string]bool{}
	keyAsked := false
	published := ""
	var typed []string // text answers written to the terminal, never link candidates
	eof := false
	exchangeFailed := false
	for !eof {
		// Collect output until the CLI pauses (waiting for input) or exits.
		for paused := false; !paused && !eof; {
			select {
			case b, ok := <-out:
				if !ok {
					eof = true
					break
				}
				screen.Write(b)
				if screen.Len() > maxScreen {
					s := screen.String()
					screen.Reset()
					screen.WriteString(s[len(s)-maxScreen/2:])
				}
			case <-time.After(quiet):
				paused = true
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		clean := render(screen.String())
		if u := verificationURL(clean, typed...); u != "" && u != published {
			if err := h.Publish(onboarding.Event{Kind: onboarding.EventBrowser, URL: u}); err != nil {
				return unpublished(ctx, err, provider)
			}
			published = u
		} else if u == "" && published == "" {
			// Only a headless flow refuses the method for such a link. On the
			// user's own computer the CLI's page works without Lunar's help.
			if u := loopbackURL(clean, typed...); u != "" {
				err := h.Publish(onboarding.Event{Kind: onboarding.EventBrowser, URL: u})
				if se := (*onboarding.StepError)(nil); errors.As(err, &se) {
					return unpublished(ctx, err, provider)
				}
			}
		}
		if exchangeFailure.MatchString(clean) {
			exchangeFailed = true
		}
		p := activePrompt(clean)
		if p == nil {
			continue
		}
		reply, err := answerPrompt(ctx, h, provider, m, answers, used, &keyAsked, p, name)
		if err != nil {
			return err
		}
		if reply == "" {
			return manual("This sign-in method has a step Lunar does not know.", provider)
		}
		if v := strings.TrimSuffix(reply, enter); v != "" && !strings.HasPrefix(v, "\x1b") {
			typed = append(typed, v)
		}
		if _, err := io.WriteString(master, reply); err != nil {
			return failed(ctx, "login_failed", "Sign-in was not completed. Try again.")
		}
		screen.Reset()
	}
	// The terminal closed: let the CLI report its own exit status.
	select {
	case waitErr = <-exited:
		exited <- waitErr // finish collects it again
	case <-time.After(5 * time.Second):
	case <-ctx.Done():
	}
	finish()
	if err := ctx.Err(); err != nil {
		return err
	}
	// The CLI reports a failed plugin exchange and still exits normally.
	if exchangeFailed {
		return step("login_failed", "The provider did not accept the sign-in. Log in again.")
	}
	if waitErr != nil {
		return step("login_failed", "Sign-in was not completed. Check your answers and try again.")
	}
	return nil
}

// answerPrompt maps the recognized prompt to its keystrokes. An empty result
// with a nil error means the prompt is not one of the method's steps.
func answerPrompt(ctx context.Context, h onboarding.Handle, provider string, m Method, answers map[string]string, used map[string]bool, keyAsked *bool, p *screenPrompt, name string) (string, error) {
	for _, d := range m.Prompts {
		if used[d.Key] || !d.Active(answers) || norm(d.Message) != norm(p.message) {
			continue
		}
		// The rendered prompt must be the declared type: a select has option
		// rows, a text prompt has none. Mismatches write nothing.
		if (d.Type == "select") != (len(p.options) > 0) {
			return "", manual("OpenCode asked a different kind of question than this method declares.", provider)
		}
		used[d.Key] = true
		v := answers[d.Key]
		if d.Type != "select" {
			if !plainAnswer(v) {
				return "", step("invalid_input", "That value contains line breaks or control characters. Enter plain text and try again.")
			}
			return v + enter, nil
		}
		cur, want := -1, -1
		for i, o := range p.options {
			if o.active {
				cur = i
			}
		}
		var chosen *Option
		for i := range d.Options {
			if d.Options[i].Value == v {
				chosen = &d.Options[i]
			}
		}
		// The renderer prints a hint only on the active row; other rows show
		// the literal label. Resolve every row against the declared options
		// and stop when the chosen option is not exactly one row, or when a
		// row could be another declared option too.
		matches := 0
		if chosen != nil {
			for i, o := range p.options {
				var hits []*Option
				for j := range d.Options {
					if rowMatches(o, d.Options[j]) {
						hits = append(hits, &d.Options[j])
					}
				}
				for _, h := range hits {
					if h == chosen {
						want = i
						matches++
						matches += len(hits) - 1
					}
				}
			}
		}
		if matches > 1 {
			return "", manual("OpenCode listed the same choice twice, so Lunar cannot pick one safely.", provider)
		}
		if cur < 0 || want < 0 {
			return "", nil
		}
		keys := ""
		for i := cur; i < want; i++ {
			keys += keyDown
		}
		for i := cur; i > want; i-- {
			keys += keyUp
		}
		return keys + enter, nil
	}
	if m.Type == "api" && !*keyAsked && len(p.options) == 0 && norm(p.message) == apiKeyPrompt {
		*keyAsked = true
		key, err := h.Ask(ctx, onboarding.Event{Kind: onboarding.EventInput, Label: name + " API key", Masked: true})
		if err != nil {
			return "", err
		}
		if !plainAnswer(key) {
			return "", step("invalid_input", "That key contains line breaks or control characters. Paste only the key and try again.")
		}
		return key + enter, nil
	}
	return "", nil
}
