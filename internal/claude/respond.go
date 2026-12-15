package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

// Every key is pressed only on a frame that was just recognized, and the next
// step waits for the screen to show its effect. Errors say how far it got:
// runs.ErrNotSent that the answer certainly did not reach Claude, so it may be
// given again; launch.ErrStale that the dialog is not the request's;
// runs.ErrInvalid that the form cannot take that answer.

// asked is the part of a request payload Respond reads.
type asked struct {
	ID        string     `json:"id"`
	Type      string     `json:"type"`
	Title     string     `json:"title"`
	Command   string     `json:"command"`
	Questions []question `json:"questions"`
	Options   []struct {
		Label string `json:"label"`
	} `json:"options"`
}

var (
	errStale       = errors.Join(launch.ErrStale, runs.ErrNotSent)
	errUnsupported = errors.Join(runs.ErrInvalid, runs.ErrNotSent)
)

// steady writes only while the request is verifiably the one waiting and has no
// result: a dialog that looks the same afterwards is another one. It repeats a write refused because the screen
// redrew, having written nothing, as long as the dialog itself reads the same.
type steady struct {
	launch.Terminal
	wait time.Duration
	over func() bool
	seen string
}

// reading is the part of a frame that belongs to what is recognized in it.
func reading(frame string) string {
	s := parseScreen(frame)
	return fmt.Sprint(s.kind, s.text, s.rows)
}

func (t *steady) Frame(ctx context.Context) (string, error) {
	frame, err := t.Terminal.Frame(ctx)
	if err == nil {
		t.seen = reading(frame)
	}
	return frame, err
}

func (t *steady) retry(ctx context.Context, write func() error) error {
	before := t.seen
	for deadline := time.Now().Add(t.wait); ; time.Sleep(30 * time.Millisecond) {
		if t.over() {
			return errStale
		}
		err := write()
		if !errors.Is(err, runs.ErrNotSent) || time.Now().After(deadline) {
			return err
		}
		if _, readErr := t.Frame(ctx); readErr != nil || t.seen != before {
			return err
		}
	}
}

func (t *steady) Keys(ctx context.Context, keys ...string) error {
	return t.retry(ctx, func() error { return t.Terminal.Keys(ctx, keys...) })
}

func (t *steady) Paste(ctx context.Context, text string) error {
	return t.retry(ctx, func() error { return t.Terminal.Paste(ctx, text) })
}

// Respond implements launch.Adapter.
func (a *Adapter) Respond(ctx context.Context, run runs.Run, term launch.Terminal, request json.RawMessage, answer launch.Answer) error {
	var req asked
	if err := json.Unmarshal(request, &req); err != nil {
		return errors.Join(err, errUnsupported)
	}
	term = &steady{Terminal: term, wait: a.opts.Wait, over: func() bool {
		id, sole := a.canonical(run, req.ID)
		return !sole || id != "" && a.resulted(run, id)
	}}
	switch req.Type {
	case "question":
		return a.answerQuestions(ctx, run, term, req, answer.Answers)
	case "permission":
		return a.decide(ctx, run, term, req, answer.Outcome)
	case "plan":
		return a.decidePlan(ctx, run, term, req, answer.Outcome)
	}
	return errUnsupported
}

// dialog reads the screen a decision is for. Claude Code records a request a
// moment before it draws the dialog, which is waited for, and then drops keys
// pressed as it appears, so the dialog is left to settle and read again.
func (a *Adapter) dialog(ctx context.Context, term launch.Terminal) (screen, error) {
	drawn := func(s screen) bool {
		return s.kind == questionScreen || s.kind == reviewScreen || s.kind == choiceScreen
	}
	s, err := a.await(ctx, term, drawn)
	if err == nil {
		time.Sleep(a.opts.Settle)
		s, err = a.await(ctx, term, drawn)
	}
	if errors.Is(err, launch.ErrUnconfirmed) {
		return s, errStale
	}
	return s, err
}

// expected returns the replies last sent for a question request.
func (a *Adapter) expected(run runs.Run, id string) (out []launch.Reply) {
	all, _ := a.notes(run, "answers")
	for _, raw := range all {
		var v struct {
			ID      string         `json:"id"`
			Answers []launch.Reply `json:"answers"`
		}
		if json.Unmarshal(raw, &v) == nil && v.ID == id {
			out = v.Answers
		}
	}
	return out
}

// ending is the runtime's record of how a call ended.
type ending struct {
	result json.RawMessage
	failed bool
	output string
}

// ended returns the record of the call itself, if there is one: a tool_result
// block of the transcript, or a hook that follows the tool.
func (a *Adapter) ended(run runs.Run, id string) *ending {
	if path := a.transcriptPath(run, nil); path != "" {
		b, _ := os.ReadFile(path)
		for line := range bytes.Lines(b) {
			var e entry
			var blocks []block
			if !bytes.Contains(line, []byte(id)) || json.Unmarshal(line, &e) != nil || e.Type != "user" ||
				json.Unmarshal(e.Message.Content, &blocks) != nil {
				continue
			}
			for _, b := range blocks {
				if b.Type == "tool_result" && b.ToolUseID == id {
					return &ending{e.Result, b.IsError, b.output()}
				}
			}
		}
	}
	hooks, _ := a.readHooks(run)
	for _, h := range hooks {
		if h.ToolUseID == id && strings.HasPrefix(h.Event, "PostToolUse") {
			return &ending{h.Response, h.Error != "", h.Error}
		}
	}
	return nil
}

func (a *Adapter) resulted(run runs.Run, id string) bool { return a.ended(run, id) != nil }

// confirm waits for the runtime's own record of how a call ended. Keys alone
// never show that an answer arrived: the record has to agree with the decision,
// and for questions hold the answers, by the same reading the transcript shows.
// decision is the plan outcome or the permission row chosen.
func (a *Adapter) confirm(run runs.Run, req asked, decision string) error {
	for deadline := time.Now().Add(a.opts.Wait); ; time.Sleep(50 * time.Millisecond) {
		if real, _ := a.canonical(run, req.ID); real != "" {
			if end := a.ended(run, real); end != nil {
				switch req.Type {
				case "question":
					return a.accepted(run, req, end)
				case "plan":
					return decided(decision, end)
				}
				return permitted(decision, end)
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no result was recorded: %w", launch.ErrUnconfirmed)
		}
	}
}

// decided checks a plan's result against the decision sent.
func decided(decision string, end *ending) error {
	outcome, problem := planResult(end.result, end.failed, end.output)
	switch {
	case problem != "":
		return fmt.Errorf("%s: %w", problem, launch.ErrUnconfirmed)
	case outcome != decision:
		return fmt.Errorf("the plan was %s: %w", outcome, launch.ErrUnconfirmed)
	}
	return nil
}

// permitted checks a permission's result against the row chosen. A tool that was
// allowed may fail on its own, so only a refusal tells the two apart.
func permitted(label string, end *ending) error {
	var reason string
	_ = json.Unmarshal(end.result, &reason)
	refused := reason == rejection
	if refused && strings.HasPrefix(label, "Yes") || !refused && strings.HasPrefix(label, "No") {
		return fmt.Errorf("the recorded result does not match %q: %w", label, launch.ErrUnconfirmed)
	}
	return nil
}

// accepted checks a question's result against the answers sent.
func (a *Adapter) accepted(run runs.Run, req asked, end *ending) error {
	input, err := json.Marshal(map[string]any{"questions": req.Questions})
	if err != nil {
		return errors.Join(err, launch.ErrUnconfirmed)
	}
	var reason string
	_ = json.Unmarshal(end.result, &reason)
	payload := map[string]any{}
	a.answered(run, &call{ID: req.ID, Input: input}, payload, end.result, reason == rejection, end.failed, end.output)
	if payload["answers"] != nil {
		return nil
	}
	why, ok := payload["error"]
	if !ok {
		why = "the questions were declined"
	}
	return fmt.Errorf("%v: %w", why, launch.ErrUnconfirmed)
}

// sameAs reports whether a frame still shows the dialog first, wherever its
// cursor is. options is how many leading rows name a question page.
func sameAs(first screen, options int) func(screen) bool {
	identity := func(s screen) string {
		switch s.kind {
		case questionScreen:
			return fmt.Sprintf("%q %q", squash(s.head), labels(s)[:min(options, len(s.rows))])
		case choiceScreen:
			// The footer may change with the cursor.
			return fmt.Sprintf("%q %q", s.head, labels(s))
		}
		return squash(strings.ReplaceAll(s.text, cursorMark, ""))
	}
	want := identity(first)
	return func(s screen) bool { return s.kind == first.kind && identity(s) == want }
}

// follow judges the frame awaited after a key: another dialog there is stale,
// whatever its cursor is on.
func follow(same func(screen) bool, s screen, err error) error {
	if (err == nil || errors.Is(err, launch.ErrUnconfirmed)) && !same(s) {
		return errStale
	}
	return err
}

// moveTo brings the cursor to row target of the dialog, one step at a time.
func (a *Adapter) moveTo(ctx context.Context, term launch.Terminal, s screen, target int, same func(screen) bool) (screen, error) {
	for range 2 * len(s.rows) {
		at := s.marked()
		if at == target {
			return s, nil
		}
		if at < 0 {
			break
		}
		key := "Down"
		if at > target {
			key = "Up"
		}
		if err := term.Keys(ctx, key); err != nil {
			return s, err
		}
		next, err := a.await(ctx, term, func(n screen) bool { return !same(n) || n.marked() != at })
		// A key dropped as the dialog appeared leaves it as it was: the next
		// round presses again from wherever the cursor then is.
		if err = follow(same, next, err); err != nil && (!errors.Is(err, launch.ErrUnconfirmed) || errors.Is(err, launch.ErrStale)) {
			return next, err
		}
		s = next
	}
	return s, launch.ErrUnconfirmed
}

// matches reports whether a dialog offers exactly the request's choices.
func matches(s screen, req asked) bool {
	var want []string
	for _, o := range req.Options {
		want = append(want, o.Label)
	}
	return s.kind == choiceScreen && slices.Equal(labels(s), want)
}

// owns reports whether the dialog shows the call of request id and nothing else
// recorded could be drawn the same.
func (a *Adapter) owns(run runs.Run, id string, s screen) bool {
	var now waiting
	if json.Unmarshal([]byte(a.lastNote(run, "waiting")), &now) != nil {
		return false
	}
	real, sole := a.canonical(run, id)
	self := func(other string) bool { return other == id || real != "" && other == real }
	cwd := run.Spec.Cwd
	owner := slices.IndexFunc(now.Calls, func(c *call) bool { return self(c.ID) && c.Asked && shows(s, c, cwd) })
	if !sole || owner < 0 {
		return false
	}
	for i, c := range now.Calls {
		if !self(c.ID) && competes(now.Calls, i, owner) && mayShow(s, c, cwd) && !a.resulted(run, c.ID) {
			return false
		}
	}
	// The transcript and hooks not observed yet may tell of the call now on
	// screen.
	hooks, err := a.readHooks(run)
	if err != nil {
		return false
	}
	if path := a.transcriptPath(run, hooks); path != "" {
		b, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) || int64(len(b)) < now.Offset {
			return false
		}
		if slices.ContainsFunc(toolUses(b[now.Offset:]), func(u block) bool {
			return !self(u.ID) && mayShow(s, &call{Name: u.Name, Input: u.Input}, cwd) && !a.resulted(run, u.ID)
		}) {
			return false
		}
	}
	return !slices.ContainsFunc(hooks, func(h hookFile) bool {
		return (h.Event == "PreToolUse" || h.Event == "PermissionRequest") && !slices.Contains(now.Hooks, h.file) &&
			!self(h.ToolUseID) && mayShow(s, &call{Name: h.Tool, Input: h.Input}, cwd)
	})
}

// choose picks row target of the dialog s and waits for it to go.
func (a *Adapter) choose(ctx context.Context, run runs.Run, term launch.Terminal, s screen, target int, req asked, decision string) error {
	label := s.rows[target].label
	if decision == "" {
		decision = label
	}
	s, err := a.moveTo(ctx, term, s, target, sameAs(s, 0))
	if err != nil {
		return errors.Join(err, runs.ErrNotSent)
	}
	// What was known before the key, to tell what came after it.
	self := a.waitingCall(run, req.ID)
	before, err := a.readHooks(run)
	if err != nil {
		return errors.Join(err, runs.ErrNotSent)
	}
	if err := term.Keys(ctx, "Enter"); err != nil {
		return err
	}
	// An allowed tool has no result until it has run, however long that takes.
	if req.Type == "permission" && strings.HasPrefix(label, "Yes") {
		return a.allowed(ctx, run, term, req, label, self, before)
	}
	return a.confirm(run, req, decision)
}

// allowed waits for Claude Code to show that it took a permission: the call's
// result, or its dialog giving way to a running turn or another request. A call
// taken without a result yet is noted, for Observe to close its request. A
// refusal is recorded at once, so it is confirmed by its result alone.
func (a *Adapter) allowed(ctx context.Context, run runs.Run, term launch.Terminal, req asked, label string, self *call, before []hookFile) error {
	for deadline := time.Now().Add(a.opts.Wait); ; time.Sleep(50 * time.Millisecond) {
		// The screen is read first, so that what was recorded by the time it
		// changed is seen.
		frame, err := term.Frame(ctx)
		taken := err == nil && a.movedOn(run, req.ID, self, before, parseScreen(frame))
		if real, _ := a.canonical(run, req.ID); real != "" {
			if end := a.ended(run, real); end != nil {
				return permitted(label, end)
			}
		}
		if taken {
			if err := a.note(run, "allowed", req.ID); err != nil {
				return errors.Join(err, launch.ErrUnconfirmed)
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the permission dialog did not give way: %w", launch.ErrUnconfirmed)
		}
	}
}

// waitingCall is the call of request id as last observed, or nil.
func (a *Adapter) waitingCall(run runs.Run, id string) *call {
	var now waiting
	_ = json.Unmarshal([]byte(a.lastNote(run, "waiting")), &now)
	real, _ := a.canonical(run, id)
	for _, c := range now.Calls {
		if c.ID == id || real != "" && c.ID == real {
			return c
		}
	}
	return nil
}

// recorded lists every tool call the last observation, the transcript and the
// hooks tell of. A call may be listed more than once, and a permission hook
// names no ID.
func (a *Adapter) recorded(run runs.Run, hooks []hookFile) []*call {
	var now waiting
	_ = json.Unmarshal([]byte(a.lastNote(run, "waiting")), &now)
	out := now.Calls
	if path := a.transcriptPath(run, hooks); path != "" {
		b, _ := os.ReadFile(path)
		for _, u := range toolUses(b) {
			out = append(out, &call{ID: u.ID, Name: u.Name, Input: u.Input})
		}
	}
	for _, h := range hooks {
		if h.Tool != "" {
			out = append(out, &call{ID: h.ToolUseID, Agent: h.Agent, Name: h.Tool, Input: h.Input})
		}
	}
	return out
}

// movedOn reports whether the screen now shows that the permission of self was
// answered. A dialog that looks different may be the same one laid out anew, so
// it counts only when it shows another recorded call and cannot show self. One
// that can show self is another request only if, since the key, the same agent
// asked about the same input again and a second call of it is recorded.
func (a *Adapter) movedOn(run runs.Run, id string, self *call, before []hookFile, now screen) bool {
	switch now.kind {
	case composerScreen:
		return now.working
	case questionScreen, reviewScreen:
		return true
	case choiceScreen:
	default:
		return false
	}
	if isPlanDialog(now) {
		return true
	}
	hooks, err := a.readHooks(run)
	if err != nil || self == nil {
		return false
	}
	cwd := run.Spec.Cwd
	if !mayShow(now, self, cwd) {
		return slices.ContainsFunc(a.recorded(run, hooks), func(c *call) bool {
			return mayShow(now, c, cwd) && (c.ID == "" || !a.resulted(run, c.ID))
		})
	}
	real, _ := a.canonical(run, id)
	askedAgain := slices.ContainsFunc(hooks, func(h hookFile) bool {
		return h.Event == "PermissionRequest" && self.is(h.Agent, h.Tool, h.Input) &&
			!slices.ContainsFunc(before, func(old hookFile) bool { return old.file == h.file })
	})
	return real != "" && askedAgain && slices.ContainsFunc(a.recorded(run, hooks), func(c *call) bool {
		return c.ID != "" && c.ID != id && c.ID != real && !strings.HasPrefix(c.ID, temporary) &&
			self.is(c.Agent, c.Name, c.Input) && !a.resulted(run, c.ID)
	})
}

func (a *Adapter) decide(ctx context.Context, run runs.Run, term launch.Terminal, req asked, outcome string) error {
	s, err := a.dialog(ctx, term)
	if err != nil {
		return err
	}
	if !matches(s, req) || isPlanDialog(s) || !a.owns(run, req.ID, s) {
		return errStale
	}
	// Asked again before every key.
	if t, ok := term.(*steady); ok {
		t.over = func() bool {
			id, _ := a.canonical(run, req.ID)
			return id != "" && a.resulted(run, id) || !a.owns(run, req.ID, s)
		}
	}
	target := slices.Index(labels(s), outcome)
	if target < 0 {
		return errUnsupported
	}
	return a.choose(ctx, run, term, s, target, req, "")
}

// planChoice picks the row that approves a plan while granting the least.
func planChoice(options []string) int {
	for _, want := range []string{"manually approve", "default"} {
		if i := slices.IndexFunc(options, func(o string) bool { return strings.HasPrefix(o, "Yes") && strings.Contains(o, want) }); i >= 0 {
			return i
		}
	}
	return slices.IndexFunc(options, func(o string) bool { return o == "Yes" })
}

func (a *Adapter) decidePlan(ctx context.Context, run runs.Run, term launch.Terminal, req asked, outcome string) error {
	s, err := a.dialog(ctx, term)
	if err != nil {
		return err
	}
	if s.kind != choiceScreen || !isPlanDialog(s) {
		return errStale
	}
	switch outcome {
	case "approved":
		target := planChoice(labels(s))
		if target < 0 {
			return errUnsupported
		}
		return a.choose(ctx, run, term, s, target, req, outcome)
	case "declined":
		// Escape rejects the plan whatever the dialog offers.
		if err := term.Keys(ctx, "Escape"); err != nil {
			return err
		}
		return a.confirm(run, req, outcome)
	}
	return errUnsupported
}

// check refuses, before any key, an answer the form cannot take.
func check(all []question, replies []launch.Reply) error {
	if len(replies) != len(all) || len(all) == 0 {
		return fmt.Errorf("%d answers for %d questions: %w", len(replies), len(all), errUnsupported)
	}
	for i, q := range all {
		for _, label := range replies[i].Selected {
			if !slices.ContainsFunc(q.Options, func(o option) bool { return o.Label == label }) {
				return fmt.Errorf("%q is not offered: %w", label, errUnsupported)
			}
		}
		selected, text := values(q, replies[i])
		if !q.MultiSelect && text == "" && len(selected) != 1 {
			return fmt.Errorf("question %d needs one choice: %w", i+1, errUnsupported)
		}
		if q.MultiSelect && text == "" && len(selected) == 0 {
			return fmt.Errorf("question %d needs a choice: %w", i+1, errUnsupported)
		}
		if strings.ContainsFunc(text, func(r rune) bool { return r < ' ' || r == 0x7f }) {
			return fmt.Errorf("a custom answer is a single line: %w", errUnsupported)
		}
		// The side-by-side preview layout has no row to type in.
		if text != "" && !q.MultiSelect && slices.ContainsFunc(q.Options, func(o option) bool { return o.Preview != "" }) {
			return fmt.Errorf("Claude Code offers no custom answer beside previews: %w", errUnsupported)
		}
	}
	return nil
}

func (a *Adapter) answerQuestions(ctx context.Context, run runs.Run, term launch.Terminal, req asked, replies []launch.Reply) error {
	if err := check(req.Questions, replies); err != nil {
		return err
	}
	s, err := a.dialog(ctx, term)
	if err != nil {
		if errors.Is(err, launch.ErrStale) {
			if frame, readErr := term.Frame(ctx); readErr == nil && looksLikeQuestionForm(lines(frame)) {
				return fmt.Errorf("Claude Code question layout is unsupported; answer in the terminal: %w", errUnsupported)
			}
		}
		return err
	}
	if s.kind == questionScreen && activeQuestion(s, req.Questions) < 0 || s.kind != questionScreen && s.kind != reviewScreen {
		if s.kind != questionScreen && s.kind != reviewScreen {
			if frame, readErr := term.Frame(ctx); readErr == nil && looksLikeQuestionForm(lines(frame)) {
				return fmt.Errorf("Claude Code question layout is unsupported; answer in the terminal: %w", errUnsupported)
			}
		}
		return errStale
	}
	if err := a.note(run, "answers", map[string]any{"id": req.ID, "answers": replies}); err != nil {
		return errors.Join(err, runs.ErrNotSent)
	}
	// Until the form is submitted, nothing has reached Claude.
	unsent := func(err error) error { return errors.Join(err, runs.ErrNotSent) }
	done := map[int]bool{}
	for range len(req.Questions) + 1 {
		switch s.kind {
		case reviewScreen:
			if !reviewed(s, req.Questions, replies) {
				return unsent(fmt.Errorf("the review does not show these answers: %w", launch.ErrUnconfirmed))
			}
			return a.submit(ctx, run, term, s, req)
		case questionScreen:
		default:
			// A form of one question goes when it is answered.
			return a.confirm(run, req, "")
		}
		i := activeQuestion(s, req.Questions)
		if i < 0 || done[i] {
			return unsent(errStale)
		}
		done[i] = true
		sent, err := a.page(ctx, term, s, req.Questions[i], replies[i])
		if err != nil {
			if len(req.Questions) == 1 && sent {
				return err
			}
			return unsent(err)
		}
		// The page changes, to the next question, the review or nothing.
		s, err = a.await(ctx, term, func(n screen) bool {
			return n.kind != questionScreen || activeQuestion(n, req.Questions) != i
		})
		if err != nil {
			if len(req.Questions) == 1 {
				return err
			}
			return unsent(err)
		}
	}
	return unsent(launch.ErrUnconfirmed)
}

// reviewed reports whether the review lists each question with its answer.
func reviewed(s screen, all []question, replies []launch.Reply) bool {
	if !strings.Contains(s.text, "Review your answers") {
		return reviewedByHeader(s, all, replies)
	}
	text := squash(s.text)
	for i, q := range all {
		_, after, ok := strings.Cut(text, "●"+squash(q.Question)+"→")
		if !ok {
			return false
		}
		got, _, _ := strings.Cut(after, "●")
		got, _, _ = strings.Cut(got, "❯")
		got, _, _ = strings.Cut(got, "1.Submitanswers")
		selected, custom := values(q, replies[i])
		want := []string{}
		for _, v := range selected {
			want = append(want, squash(v))
		}
		if custom != "" {
			want = append(want, squash(custom))
		}
		// Squashed, the separator is a bare comma.
		if !joined(strings.ReplaceAll(got, ",", ", "), spaced(want)) {
			return false
		}
	}
	return true
}

// Newer Claude Code reviews use each question's short header as the summary
// key. The value can wrap onto following screen rows.
func reviewedByHeader(s screen, all []question, replies []launch.Reply) bool {
	if len(all) != len(replies) {
		return false
	}
	lines := strings.Split(s.text, "\n")
	from := 0
	for i, q := range all {
		if q.Header == "" {
			return false
		}
		prefix := q.Header + ":"
		at := -1
		for j := from; j < len(lines); j++ {
			if strings.HasPrefix(strings.TrimSpace(lines[j]), prefix) {
				at = j
				break
			}
		}
		if at < 0 {
			return false
		}
		from = at + 1
		got := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[at]), prefix))
		for j := at + 1; j < len(lines); j++ {
			line := strings.TrimSpace(lines[j])
			if line == "" || strings.Contains(line, "Submit answers") || strings.Contains(line, "2. Cancel") {
				break
			}
			if slices.ContainsFunc(all, func(other question) bool { return strings.HasPrefix(line, other.Header+":") }) {
				break
			}
			got += line
		}
		selected, custom := values(q, replies[i])
		want := append([]string{}, selected...)
		if custom != "" {
			want = append(want, custom)
		}
		for j := range want {
			want[j] = strings.ReplaceAll(squash(want[j]), ",", ", ")
		}
		if !joined(strings.ReplaceAll(squash(got), ",", ", "), want) {
			return false
		}
	}
	return true
}

// spaced treats values as the review text was treated.
func spaced(values []string) []string {
	for i, v := range values {
		values[i] = strings.ReplaceAll(v, ",", ", ")
	}
	return values
}

// submit sends the reviewed form. A confirmation that had no effect is pressed
// once more, on the very same screen.
func (a *Adapter) submit(ctx context.Context, run runs.Run, term launch.Terminal, s screen, req asked) error {
	target := slices.IndexFunc(s.rows, func(r row) bool { return r.label == "Submit answers" })
	same := sameAs(s, 0)
	s, err := a.moveTo(ctx, term, s, target, same)
	if err != nil {
		return errors.Join(err, runs.ErrNotSent)
	}
	for range 2 {
		if err := term.Keys(ctx, "Enter"); err != nil {
			return err
		}
		next, err := a.await(ctx, term, func(n screen) bool { return n.kind != reviewScreen })
		if err == nil {
			return a.confirm(run, req, "")
		}
		if a.resulted(run, req.ID) {
			return a.confirm(run, req, "")
		}
		if !same(next) || next.text != s.text {
			return err
		}
	}
	return fmt.Errorf("the review did not submit: %w", errors.Join(launch.ErrUnconfirmed, runs.ErrNotSent))
}

// page answers the question on screen. sent reports that a key that can submit
// the answer was pressed.
func (a *Adapter) page(ctx context.Context, term launch.Terminal, s screen, q question, r launch.Reply) (sent bool, err error) {
	selected, text := values(q, r)
	n := len(q.Options)
	if len(s.rows) < n {
		return false, errUnsupported
	}
	for i, option := range q.Options {
		// Labels are cut where a column or the screen ends.
		if shown := squash(s.rows[i].label); shown == "" || !strings.HasPrefix(squash(option.Label), shown) &&
			!strings.HasPrefix(shown, squash(option.Label)) {
			return false, errStale
		}
	}
	// The row to type in follows the options.
	custom := -1
	if len(s.rows) > n && s.rows[n].number == n+1 && s.rows[n].label != "Chat about this" {
		custom = n
	}
	if text != "" && custom < 0 {
		return false, errUnsupported
	}
	same := sameAs(s, n)
	press := func(key string, until func(screen) bool) error {
		if err := term.Keys(ctx, key); err != nil {
			return err
		}
		next, err := a.await(ctx, term, func(x screen) bool { return !same(x) || until(x) })
		s = next
		return follow(same, next, err)
	}
	move := func(target int) error {
		next, err := a.moveTo(ctx, term, s, target, same)
		s = next
		return err
	}
	if !q.MultiSelect {
		if text == "" {
			if err := move(slices.IndexFunc(q.Options, func(o option) bool { return o.Label == selected[0] })); err != nil {
				return false, err
			}
		} else if err := a.fill(ctx, term, &s, custom, text, same); err != nil {
			return false, err
		}
		return true, term.Keys(ctx, "Enter")
	}
	for i, option := range q.Options {
		want := slices.Contains(selected, option.Label)
		if !s.rows[i].box {
			return false, errUnsupported
		}
		if s.rows[i].checked == want {
			continue
		}
		if err := move(i); err != nil {
			return false, err
		}
		if err := press("Enter", func(next screen) bool {
			return next.kind == questionScreen && len(next.rows) > i && next.rows[i].checked == want
		}); err != nil {
			return false, err
		}
	}
	switch {
	case text != "":
		if err := a.fill(ctx, term, &s, custom, text, same); err != nil {
			return false, err
		}
		if !s.rows[custom].checked {
			if err := press("Enter", func(next screen) bool { return len(next.rows) > custom && next.rows[custom].checked }); err != nil {
				return false, err
			}
		}
	case custom >= 0 && s.rows[custom].checked:
		if err := move(custom); err != nil {
			return false, err
		}
		if err := press("Enter", func(next screen) bool { return len(next.rows) > custom && !next.rows[custom].checked }); err != nil {
			return false, err
		}
	}
	next := slices.IndexFunc(s.rows, func(r row) bool { return r.number == 0 && (r.label == "Next" || r.label == "Submit") })
	if next < 0 {
		return false, errUnsupported
	}
	if err := move(next); err != nil {
		return false, err
	}
	return true, term.Keys(ctx, "Enter")
}

func emptyField(label string) bool {
	return strings.TrimSuffix(label, ".") == "Type something" || label == "Type something else"
}

// fill puts text, and only text, in the row to type in.
func (a *Adapter) fill(ctx context.Context, term launch.Terminal, s *screen, custom int, text string, same func(screen) bool) error {
	next, err := a.moveTo(ctx, term, *s, custom, same)
	*s = next
	if err != nil {
		return err
	}
	has := func(n screen) bool {
		return n.kind == questionScreen && len(n.rows) > custom && strings.HasPrefix(squash(text), squash(n.rows[custom].label))
	}
	if !emptyField(s.rows[custom].label) {
		if has(*s) && squash(s.rows[custom].label) == squash(text) {
			return nil
		}
		// Something else was typed before: clear it.
		if err := term.Keys(ctx, "C-u"); err != nil {
			return err
		}
		next, err := a.await(ctx, term, func(n screen) bool {
			return !same(n) || len(n.rows) > custom && emptyField(n.rows[custom].label)
		})
		*s = next
		if err = follow(same, next, err); err != nil {
			return err
		}
	}
	if err := term.Paste(ctx, text); err != nil {
		return err
	}
	next, err = a.await(ctx, term, func(n screen) bool { return !same(n) || has(n) && !emptyField(n.rows[custom].label) })
	*s = next
	return follow(same, next, err)
}
