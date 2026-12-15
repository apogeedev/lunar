package codex

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"lunar/internal/launch"
	"lunar/internal/runs"
)

// A rollout is the record Codex keeps of one session, a JSON object per line.

type line struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
	// Ordinal numbers the lines of a session's whole history, the history it
	// forked included, where the CLI records it.
	Ordinal *int64 `json:"ordinal"`
}

type payload struct {
	Type string `json:"type"`

	// session_meta
	ID           string    `json:"id"`
	Cwd          string    `json:"cwd"`
	Timestamp    time.Time `json:"timestamp"`
	ThreadSource string    `json:"thread_source"`
	ForkedFrom   string    `json:"forked_from_id"`
	// ForkedBefore is how many of the source's lines a fork that refers to the
	// source, instead of copying it, carries on from.
	ForkedBefore *int64 `json:"forked_from_ordinal_exclusive"`

	// response_item
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Input     string          `json:"input"`
	Output    json.RawMessage `json:"output"`

	// event_msg
	TurnID  string `json:"turn_id"`
	Message string `json:"message"`
	Item    *item  `json:"item"`
	// Reason is why a turn was aborted.
	Reason string `json:"reason"`
	// Error is why a turn failed. It is decoded apart, as a shape not known here
	// must not hide that the turn is over.
	Error json.RawMessage `json:"error"`

	// raw is the payload as recorded.
	raw json.RawMessage
}

// failure returns what a completed turn says went wrong, if anything.
func (p payload) failure() string {
	var e struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(p.Error, &e)
	return e.Message
}

type item struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Command  []string          `json:"command"`
	Output   string            `json:"aggregated_output"`
	ExitCode *int              `json:"exit_code"`
	Status   string            `json:"status"`
	Changes  map[string]change `json:"changes"`
	Stdout   string            `json:"stdout"`
	Stderr   string            `json:"stderr"`
	// asked is when a command or patch was asked for, before any approval, and
	// began when it was let through or refused, in Unix milliseconds. Both are 0
	// where the rollout does not tell. Of a patch it tells only when that was
	// over, so began is no more than the latest it can have been.
	asked, began int64
}

// timed sets when the item was asked for and began, from its event. That is
// decoded apart, as a shape not known here must not hide the item.
func (i *item) timed(event json.RawMessage) {
	var e struct {
		Started   int64 `json:"started_at_ms"`
		Completed int64 `json:"completed_at_ms"`
		Item      struct {
			// Duration is how long a command ran, the wait for approval not
			// included.
			Duration *struct {
				Secs  int64 `json:"secs"`
				Nanos int64 `json:"nanos"`
			} `json:"duration"`
		} `json:"item"`
	}
	if json.Unmarshal(event, &e) != nil || e.Started <= 0 || e.Completed < e.Started {
		return
	}
	began := e.Completed
	if d := e.Item.Duration; d != nil {
		began -= d.Secs*1000 + d.Nanos/1e6
	} else if i.Type == "CommandExecution" && i.Status != "declined" {
		return
	}
	i.asked, i.began = e.Started, began
}

type change struct {
	Type    string `json:"type"`
	Content string `json:"content"`
	Diff    string `json:"unified_diff"`
	// Moved is where an updated file went, if it was moved.
	Moved string `json:"move_path"`
}

func (i *item) text() string {
	var parts []string
	for _, c := range i.Content {
		if c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, "\n")
}

type question struct {
	ID       string   `json:"id,omitempty"`
	Header   string   `json:"header,omitempty"`
	Question string   `json:"question"`
	Options  []choice `json:"options,omitempty"`
	// Other is set only once the form showed a row that takes notes without
	// one of the options.
	Other bool `json:"other,omitempty"`
}

type choice struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// request is the payload of a request event.
type request struct {
	ID        string     `json:"id"`
	Type      string     `json:"type"`
	Title     string     `json:"title,omitempty"`
	Command   string     `json:"command,omitempty"`
	Questions []question `json:"questions,omitempty"`
	Options   []choice   `json:"options,omitempty"`
	// Dialog fingerprints all that an approval or selection says.
	Dialog string `json:"dialog,omitempty"`
	// Call is the tool call an approval is about, and Items the results
	// recorded when a dialog appeared.
	Call  string `json:"call,omitempty"`
	Items int    `json:"items,omitempty"`
}

// call is a tool call without an output yet, with what an approval can show of
// it: the command and reason, or the files a patch touches, as sorted full
// paths.
type call struct {
	ID      string   `json:"id"`
	Name    string   `json:"name,omitempty"`
	Command string   `json:"command,omitempty"`
	Reason  string   `json:"reason,omitempty"`
	Files   []string `json:"files,omitempty"`
}

// scriptTool is the tool that runs a script, whose input is not arguments. The
// commands and patches the script asks for are not calls of their own.
const scriptTool = "exec"

// shown is the dialog of an approval asked for by the script Call, with what it
// showed: the rows of a command, or the files of an edit. An edit that names no
// file has neither, and nothing proves how it went.
type shown struct {
	ID    string   `json:"id"`
	Call  string   `json:"call"`
	Rows  []string `json:"rows,omitempty"`
	Files []string `json:"files,omitempty"`
	// First and Last are when it was first and last seen waiting on screen, in
	// Unix milliseconds. Pressed means that Lunar answered it, at Last.
	First   int64 `json:"first,omitempty"`
	Last    int64 `json:"last,omitempty"`
	Pressed bool  `json:"pressed,omitempty"`
	// Heads and Height are the heads and the number of rows of the screen that
	// last showed it, and Left that a later one no longer did.
	Heads  []string `json:"heads,omitempty"`
	Height int      `json:"height,omitempty"`
	Left   bool     `json:"left,omitempty"`
	// After is the last answer to an approval in Codex's log when the dialog was
	// first seen, if Logged, and Nth how many there were. After the next answer
	// it is another that shows.
	Logged bool   `json:"logged,omitempty"`
	After  string `json:"after,omitempty"`
	Nth    int    `json:"nth,omitempty"`
	// Alone is until when, in Unix milliseconds, surely no approval but this one
	// was answered since it was first seen. Crowded means that this grows no
	// more: another was answered, or nothing tells any longer.
	Alone   int64 `json:"alone,omitempty"`
	Crowded bool  `json:"crowded,omitempty"`
	// Own is when Codex took the answer to this dialog, in Unix milliseconds,
	// once its log tells. Nothing that began sooner is its result, even if Lunar
	// had pressed the key by then.
	Own int64 `json:"own,omitempty"`
	// Earlier are the answers before this dialog that may have let through a
	// command which had not begun when it was first seen.
	Earlier []int64 `json:"earlier,omitempty"`
	// Before is when the last answer before this dialog was given, or 0 if the
	// log does not tell. Nth says whether there was one.
	Before int64 `json:"before,omitempty"`
	// Unsure means that an answer was logged between reading the screen that
	// first showed it and reading the log, which may have been its own: After
	// may then be past it, and the next look takes it for another.
	Unsure bool `json:"unsure,omitempty"`
	// Decided is how it was answered, "allowed" or "denied", as Codex said on
	// screen or Lunar pressed, or undecidable.
	Decided string `json:"decided,omitempty"`
	// Found is how an item went that may be its result, and Asked and Began when
	// that was asked for and began. A later look tells: the screen and the log
	// were read before it.
	Found string `json:"found,omitempty"`
	Asked int64  `json:"asked,omitempty"`
	Began int64  `json:"began,omitempty"`
}

// undecidable is the decision on a dialog that was answered, nobody knows how.
const undecidable = "unknown"

// startup is ample time, in milliseconds, for a command to begin once its dialog
// was answered, which is when the next dialog can already show.
const startup = 1000

// rounding is more, in milliseconds, than the times of the log and the rollout
// lose to it. Codex logs an answer before it acts on it, so no command begins
// before the answer that let it through.
const rounding = 10

// awaited reports whether a finished item can have been held up by this dialog,
// and not only reads like it: it was asked for before the dialog was first seen,
// and began after it was last seen.
func (d shown) awaited(i *item) bool {
	return i.asked != 0 && d.First != 0 && i.asked <= d.First && i.began >= d.Last
}

// owns reports whether what was asked for and began at these times, and reads like
// the dialog, surely is what its answer let through, and if not, whether a later
// look may still tell.
func (d shown) owns(asked, began int64) (sure, later bool) {
	if len(d.Files) > 0 && !d.only(asked) {
		return false, false
	}
	switch {
	case d.Own != 0 && began < d.Own:
		return false, false
	case began > d.Alone:
		// It may be what a later answer let through.
		return false, !d.Crowded
	case d.Logged && d.Own == 0:
		// It began while no answer to this dialog was logged.
		return false, false
	case !d.Logged:
		// All earlier answers came before the dialog showed.
		return began >= d.First+startup, false
	}
	// The command of an earlier answer can begin after this one's was taken. It
	// is ruled out once it is known to have begun before.
	late := slices.ContainsFunc(d.Earlier, func(at int64) bool { return lets(at, asked, began) })
	return !late, late
}

// only reports whether no answer before the dialog can have let through a patch
// asked for at this time. A patch does not tell when it began, and can be over
// any time after the answer that let it through, also after this dialog's.
func (d shown) only(asked int64) bool {
	return d.Logged && (d.Nth == 0 || d.Before != 0 && d.Before < asked)
}

// lets reports whether an answer taken at this time can have let through what was
// asked for and began at these.
func lets(at, asked, began int64) bool { return asked <= at && at <= began && began < at+startup }

// rule notes something that reads like the dialog. If it began before the dialog
// was answered, an earlier answer let it through, which then let through no other.
func (d *shown) rule(asked, began int64) {
	if began >= d.Last && (d.Own == 0 || began >= d.Own) {
		return
	}
	if i := slices.IndexFunc(d.Earlier, func(at int64) bool { return lets(at, asked, began) }); i >= 0 {
		d.Earlier = slices.Delete(d.Earlier, i, i+1)
	}
}

// find keeps an item that may be the dialog's result until a later look.
func (d *shown) find(outcome string, asked, began int64) {
	d.Found, d.Asked, d.Began = outcome, asked, began
}

// receipts compares the screen sc with the one that last showed the dialog. It
// reports whether Codex has since said that an approval was answered, which the
// first time is this one, and how, or "" if nothing new is said. Only if sure
// does that mean that nothing was: otherwise it may have been said out of view.
//
// Rows that scrolled away can hide the first of several receipts. Denying ends
// the turn, so whatever was answered ahead of another was allowed, but a denial
// is this dialog's only if nothing was hidden.
func (d shown) receipts(sc screen) (decided string, sure bool) {
	added, whole, ok := d.added(sc)
	if !ok {
		return "", false
	}
	for _, h := range added {
		switch decided := receipt(h); {
		case decided == "":
		case decided == "denied" && !whole:
			return undecidable, true
		default:
			return decided, true
		}
	}
	return "", whole
}

// added returns the heads that the screen sc has gained since the one that last
// showed the dialog, if that can be told, and whether none can be missing.
func (d shown) added(sc screen) (added []string, whole, ok bool) {
	now := heads(sc)
	for gone := range d.Heads {
		kept := d.Heads[gone:]
		if len(kept) > len(now) || !slices.Equal(kept, now[:len(kept)]) {
			continue
		}
		// Receipts can read alike, so they alone do not show what scrolled. A
		// pane of another height can also bring back older ones.
		whole := anchored(kept)
		return now[len(kept):], whole, whole || len(sc.rows) == d.Height
	}
	return nil, false, false
}

// alone notes that until this moment no other approval was answered.
func (d *shown) alone(until int64) { d.Alone = max(d.Alone, until) }

// anchored reports whether something other than a receipt is among the heads,
// which tells where the others belong.
func anchored(heads []string) bool {
	return slices.ContainsFunc(heads, func(h string) bool { return receipt(h) == "" })
}

// traceable reports whether it can be told that the dialog on screen is still
// this one, and not another just like it.
func (d shown) traceable() bool { return !d.Unsure && (d.Logged || anchored(d.Heads)) }

// ran reports whether a finished item surely reads as what the dialog showed.
func (d shown) ran(i *item, cwd string) bool {
	switch i.Type {
	case "CommandExecution":
		return proves(d.Rows, strings.Join(shellless(i.Command), " "))
	case "FileChange":
		c := call{}
		for file, change := range i.Changes {
			for _, f := range []string{file, change.Moved} {
				if f == "" {
					continue
				}
				if !filepath.IsAbs(f) {
					f = filepath.Join(cwd, f)
				}
				c.Files = append(c.Files, filepath.Clean(f))
			}
		}
		slices.Sort(c.Files)
		c.Files = slices.Compact(c.Files)
		return len(d.Files) > 0 && edits(c, d.Files)
	}
	return false
}

// state is the adapter's cursor.
type state struct {
	// Home is the Codex directory the rollout is looked for in.
	Home string `json:"home,omitempty"`
	// Path and Offset are where the run's rollout is read from, once found.
	Path    string `json:"path,omitempty"`
	Offset  int64  `json:"offset,omitempty"`
	Session string `json:"session,omitempty"`
	// Cwd is the working directory of the turn, which a patch's relative paths
	// start from.
	Cwd string `json:"cwd,omitempty"`
	// Calls are the tool calls without an output yet, and Items counts the
	// results recorded.
	Calls []call `json:"calls,omitempty"`
	Items int    `json:"items,omitempty"`
	// Shown are the open calls whose result an item already gave.
	Shown []string `json:"shown,omitempty"`
	// Asking is the open request_user_input, and Asked that it was published.
	Asking *request `json:"asking,omitempty"`
	Asked  bool     `json:"asked,omitempty"`
	// Dialog is the request of the approval or selection on screen, and
	// Answered the one that left it, until its result says how it went. Bound
	// and AnsweredCall are the calls they are about, and Fingerprint what the
	// bound dialog said.
	Dialog       string `json:"dialog,omitempty"`
	Bound        string `json:"bound,omitempty"`
	Fingerprint  string `json:"fingerprint,omitempty"`
	Answered     string `json:"answered,omitempty"`
	AnsweredCall string `json:"answeredCall,omitempty"`
	// Script means that the dialog on screen was asked for by a script, and
	// Scripted are such dialogs, oldest first and the one on screen included,
	// until their result says how they went or their script ends.
	Script   bool    `json:"script,omitempty"`
	Scripted []shown `json:"scripted,omitempty"`
	// Log is what Codex's log says of answers.
	Log answers `json:"log,omitzero"`
	// Looked is when the last screen was observed, in Unix milliseconds.
	Looked int64 `json:"looked,omitempty"`
	// Closed counts the dialogs that have left, so that one coming back is a
	// new request.
	Closed int `json:"closed,omitempty"`
	// Noticed is the last error event of the turn, which its end can repeat.
	Noticed string `json:"noticed,omitempty"`
}

func (s *state) open(id string) bool {
	return slices.ContainsFunc(s.Calls, func(c call) bool { return c.ID == id })
}

type recorder struct {
	// run is the ID of the run being read, which marks its first turn.
	run string
	// handoff means the first turn's context holds an earlier conversation.
	handoff bool
	state   *state
	records []launch.Record
	// waiting means that the dialog on screen still was when the frame was read,
	// for all that is known, and replaced that one just like it took its place.
	waiting, replaced bool
	// known is the last answer that was logged by the look before, and so
	// before the frame was read, and counted how many there were then. prior
	// means that the dialog on screen at that look was a script's, not
	// answered by then: its answer may come before the frame.
	known   string
	counted int
	prior   bool
	key     string
	n       int
}

func (r *recorder) add(kind string, v any) {
	r.addAs(fmt.Sprintf("codex:%s:%s:%d", r.state.Session, r.key, r.n), kind, v)
	r.n++
}

func (r *recorder) addAs(source, kind string, v any) {
	// Every value here is made of strings and decoded JSON.
	raw, _ := json.Marshal(v)
	r.records = append(r.records, launch.Record{SourceKey: source, Kind: kind, Payload: raw})
}

type object = map[string]any

// read records what the rollout gained since the cursor. A line still being
// written is left for later.
func (r *recorder) read() error {
	f, err := os.Open(r.state.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read rollout: %w", err)
	}
	defer f.Close()
	if _, err := f.Seek(r.state.Offset, io.SeekStart); err != nil {
		return fmt.Errorf("read rollout: %w", err)
	}
	in := bufio.NewReader(f)
	for {
		raw, err := in.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read rollout: %w", err)
		}
		r.key, r.n = fmt.Sprint(r.state.Offset), 0
		r.state.Offset += int64(len(raw))
		var l line
		var p payload
		// A line of a shape not known here is passed over.
		if json.Unmarshal(raw, &l) != nil || json.Unmarshal(l.Payload, &p) != nil {
			continue
		}
		p.raw = l.Payload
		switch l.Type {
		case "session_meta", "turn_context":
			if p.Cwd != "" {
				r.state.Cwd = p.Cwd
			}
		case "response_item":
			r.response(p)
		case "event_msg":
			r.event(p)
		}
	}
}

func (r *recorder) response(p payload) {
	s := r.state
	switch p.Type {
	case "function_call", "custom_tool_call":
		s.Calls = append(s.Calls, opened(p, s.Cwd))
		if p.Name == "request_user_input" {
			var args struct {
				Questions []question `json:"questions"`
			}
			if json.Unmarshal([]byte(p.Arguments), &args) == nil && len(args.Questions) > 0 {
				for i := range args.Questions {
					args.Questions[i].Other = false // only the screen says so
				}
				// The form is published when the screen shows it.
				s.Asking, s.Asked = &request{ID: p.CallID, Type: "question", Questions: args.Questions}, false
				return
			}
		}
		var input any = p.Input
		if p.Type == "function_call" {
			if json.Unmarshal([]byte(p.Arguments), &input) != nil {
				input = p.Arguments
			}
		}
		r.add("tool_call", object{"id": p.CallID, "name": p.Name, "input": input})
	case "function_call_output", "custom_tool_call_output":
		s.Calls = slices.DeleteFunc(s.Calls, func(c call) bool { return c.ID == p.CallID })
		// The same command run later, by another call, says nothing of these.
		s.Scripted = slices.DeleteFunc(s.Scripted, func(d shown) bool { return d.Call == p.CallID && d.Found == "" })
		var output any
		_ = json.Unmarshal(p.Output, &output)
		if s.Asking != nil && s.Asking.ID == p.CallID {
			r.answered(output)
			return
		}
		if i := slices.Index(s.Shown, p.CallID); i >= 0 {
			s.Shown = slices.Delete(s.Shown, i, i+1)
			return
		}
		s.Items++
		r.add("tool_result", object{"id": p.CallID, "output": output})
	}
}

// opened reads what a call asks to do.
func opened(p payload, cwd string) call {
	c := call{ID: p.CallID, Name: p.Name}
	var args struct {
		Cmd           string          `json:"cmd"`
		Command       json.RawMessage `json:"command"`
		Justification string          `json:"justification"`
	}
	if json.Unmarshal([]byte(p.Arguments), &args) == nil {
		c.Command, c.Reason = args.Cmd, args.Justification
		var argv []string
		if json.Unmarshal(args.Command, &argv) == nil && len(argv) > 0 {
			c.Command = strings.Join(shellless(argv), " ")
		} else if c.Command == "" {
			_ = json.Unmarshal(args.Command, &c.Command)
		}
	}
	if p.Name == "apply_patch" {
		for _, l := range strings.Split(p.Input, "\n") {
			_, file, ok := strings.Cut(l, " File: ")
			if !ok {
				// A move is shown as both where it was and where it goes.
				file, ok = strings.CutPrefix(l, "*** Move to: ")
			} else {
				ok = strings.HasPrefix(l, "*** ")
			}
			if !ok {
				continue
			}
			if file = strings.TrimSpace(file); !filepath.IsAbs(file) {
				file = filepath.Join(cwd, file)
			}
			c.Files = append(c.Files, filepath.Clean(file))
		}
		slices.Sort(c.Files)
		c.Files = slices.Compact(c.Files)
	}
	return c
}

// shellless drops the shell that a command is run through.
func shellless(argv []string) []string {
	if len(argv) == 3 && argv[1] == "-lc" {
		return argv[2:]
	}
	return argv
}

// ask publishes the open question once.
func (r *recorder) ask() {
	if r.state.Asked {
		return
	}
	r.state.Asked = true
	r.addAs("codex:"+r.state.Session+":ask:"+r.state.Asking.ID, runs.EventRequest, r.state.Asking)
}

// answered records how Codex says the open question went.
func (r *recorder) answered(output any) {
	// One answered without Lunar seeing the form is still part of the recap.
	r.ask()
	asked := r.state.Asking
	r.state.Asking, r.state.Asked = nil, false
	text, _ := output.(string)
	var got struct {
		Answers map[string]struct {
			Answers []string `json:"answers"`
		} `json:"answers"`
	}
	if json.Unmarshal([]byte(text), &got) != nil || got.Answers == nil {
		r.add(runs.EventResolved, object{"id": asked.ID, "error": "The question was closed without an answer."})
		return
	}
	// An answer map for other questions than those asked confirms none of them.
	if len(got.Answers) != len(asked.Questions) || slices.ContainsFunc(asked.Questions, func(q question) bool {
		_, ok := got.Answers[q.ID]
		return !ok
	}) {
		r.add(runs.EventResolved, object{"id": asked.ID, "error": "The recorded answers are not for the questions asked."})
		return
	}
	var answers []launch.Reply
	for _, q := range asked.Questions {
		reply := launch.Reply{Selected: []string{}}
		for _, a := range got.Answers[q.ID].Answers {
			if note, ok := strings.CutPrefix(a, "user_note: "); ok {
				reply.Text = note
			} else {
				reply.Selected = append(reply.Selected, a)
			}
		}
		// The row that carries notes alone is not an option of the question.
		if reply.Text != "" && slices.Equal(reply.Selected, []string{noneOfTheAbove}) &&
			!slices.ContainsFunc(q.Options, func(o choice) bool { return o.Label == noneOfTheAbove }) {
			reply.Selected = []string{}
		}
		answers = append(answers, reply)
	}
	r.add(runs.EventResolved, object{"id": asked.ID, "outcome": "answered", "answers": answers})
}

// Check implements launch.Checker: answers other than those sent confirm
// nothing, however valid they are.
func (a *Adapter) Check(sent launch.Answer, resolved json.RawMessage) json.RawMessage {
	var got struct {
		ID      string         `json:"id"`
		Answers []launch.Reply `json:"answers"`
	}
	if json.Unmarshal(resolved, &got) != nil || got.Answers == nil {
		return resolved
	}
	same := func(want, got launch.Reply) bool {
		return slices.Equal(want.Selected, got.Selected) && strings.TrimSpace(want.Text) == strings.TrimSpace(got.Text)
	}
	if slices.EqualFunc(sent.Answers, got.Answers, same) {
		return resolved
	}
	// Every value here is a string.
	raw, _ := json.Marshal(object{"id": got.ID, "error": "The recorded answers differ from those sent."})
	return raw
}

func (r *recorder) event(p payload) {
	switch p.Type {
	case "task_started":
		r.add(runs.EventStatus, object{"state": "working"})
	case "task_complete", "turn_aborted":
		// No call or dialog outlives its turn.
		if r.state.Asking != nil {
			r.answered(nil)
		}
		r.close("closed")
		r.state.Calls, r.state.Shown, r.state.Answered, r.state.AnsweredCall = nil, nil, "", ""
		r.state.Scripted = slices.DeleteFunc(r.state.Scripted, func(d shown) bool { return d.Found == "" })
		status := object{"state": "idle"}
		if failure := p.failure(); failure != "" && failure != r.state.Noticed {
			status["error"] = failure
		}
		r.state.Noticed = ""
		if p.Type == "turn_aborted" && p.Reason == "interrupted" {
			// Its own key leaves the status the one it had before there was a
			// notice, so that reading the line again does not repeat the status.
			r.addAs(fmt.Sprintf("codex:%s:%s:interrupted", r.state.Session, r.key), "notice", object{"text": "Interrupted"})
		}
		r.add(runs.EventStatus, status)
	case "error", "stream_error":
		if p.Message != "" {
			r.state.Noticed = p.Message
			r.add("notice", object{"text": p.Message})
		}
	case "item_completed":
		if p.Item != nil {
			p.Item.timed(p.raw)
			r.item(p.Item)
		}
	}
}

func (r *recorder) item(i *item) {
	switch i.Type {
	case "UserMessage":
		r.user(i)
	case "AgentMessage":
		r.add("message", object{"id": i.ID, "role": "assistant", "text": i.text()})
	case "CommandExecution":
		command := shellless(i.Command)
		r.add("tool_call", object{"id": i.ID, "name": "shell", "input": object{"command": strings.Join(command, " ")}})
		failed := i.Status != "completed" || i.ExitCode != nil && *i.ExitCode != 0
		output := i.Output
		if i.Status == "declined" {
			output = "Declined."
		}
		r.result(i, output, failed)
	case "FileChange":
		r.add("tool_call", object{"id": i.ID, "name": "apply_patch", "input": object{"patch": patch(i.Changes)}})
		r.result(i, strings.TrimSpace(i.Stdout+i.Stderr), i.Status != "completed")
	}
}

func (r *recorder) result(i *item, output string, failed bool) {
	s := r.state
	r.add("tool_result", object{"id": i.ID, "output": output, "error": failed})
	s.Items++
	open := s.open(i.ID)
	if open {
		s.Shown = append(s.Shown, i.ID)
	}
	outcome := "allowed"
	if i.Status == "declined" {
		outcome = "denied"
	}
	if !open && r.settle(i, outcome) {
		return
	}
	// The result of another call says nothing about a dialog. An item that is
	// no open call of its own was run from within the bound one.
	about := func(bound string) bool { return bound == "" || bound == i.ID || !open }
	if s.Dialog != "" {
		if !s.Script && about(s.Bound) {
			r.close(outcome)
			s.Answered, s.AnsweredCall = "", ""
		}
	} else if s.Answered != "" && about(s.AnsweredCall) {
		r.add(runs.EventResolved, object{"id": s.Answered, "outcome": outcome})
		s.Answered, s.AnsweredCall = "", ""
	}
}

// settle resolves the script's dialog that a finished item is the result of, and
// reports whether there is one. That the item reads like the dialog is not
// enough: a script can run the same command more than once, and Lunar can have
// missed the dialog of one. Nothing is said of a dialog without proof.
func (r *recorder) settle(i *item, outcome string) bool {
	s := r.state
	// What began after a later dialog was answered is not an earlier one's.
	for at := len(s.Scripted) - 1; at >= 0; at-- {
		d := &s.Scripted[at]
		if outcome == "allowed" && !d.Unsure && i.asked != 0 && d.ran(i, s.Cwd) {
			d.rule(i.asked, i.began)
		}
		// Of two that may be its result, only the one that began first can be.
		if d.Unsure || d.Found != "" && d.Began <= i.began || !d.ran(i, s.Cwd) || !d.awaited(i) {
			continue
		}
		// Only a decision is put down to a patch, as it does not tell when it
		// began and may be an earlier one.
		if d.Decided != outcome && (d.Decided != "" || i.Type != "CommandExecution") {
			continue
		}
		if outcome == "denied" {
			if d.Decided == outcome {
				r.resolve(at, outcome)
				return true
			}
			// Which one was denied is not told by its leaving.
			if r.waiting && d.ID == s.Dialog {
				d.find(outcome, i.asked, i.began)
				return true
			}
			continue
		}
		// A command may be one whose own dialog Lunar missed: that begins soon
		// after this one appeared, if not before.
		if !d.Pressed && i.began < d.First+startup {
			continue
		}
		switch sure, later := d.owns(i.asked, i.began); {
		case !sure && !later:
			continue
		case !sure, d.Decided == "" && r.waiting && d.ID == s.Dialog:
			d.find(outcome, i.asked, i.began)
		default:
			// A dialog that left without a word was let through, or its turn
			// would be over.
			r.resolve(at, outcome)
		}
		return true
	}
	return false
}

// resolve says how the script's dialog at this index went.
func (r *recorder) resolve(at int, outcome string) {
	id := r.state.Scripted[at].ID
	r.state.Scripted = slices.Delete(r.state.Scripted, at, at+1)
	if id == r.state.Dialog {
		r.close(outcome)
	} else {
		r.add(runs.EventResolved, object{"id": id, "outcome": outcome})
	}
}

// trace notes, at now, what the log says of the answers since the script's dialogs
// were first seen: the first is to the dialog itself, and any other lets through
// what may read just like it. The log was read after now.
func (s *state) trace(now int64) {
	for at := range s.Scripted {
		d := &s.Scripted[at]
		if !d.Logged || d.Crowded {
			continue
		}
		// taken is when the nth answer was, if the last read found it.
		taken := func(nth int) int64 {
			if i := nth - 1 - (s.Log.Count - len(s.Log.times)); i >= 0 && i < len(s.Log.times) {
				return s.Log.times[i]
			}
			return 0
		}
		if own := taken(d.Nth + 1); own != 0 && s.Log.Works {
			if own < d.Last {
				// The dialog still waited then, so this was the answer to the one
				// before, logged late, or someone was ahead of Lunar's key.
				d.Crowded = true
				continue
			}
			d.Own = own
		}
		switch second := d.Nth + 2; {
		case !s.Log.Works:
			d.Crowded = true
		case s.Log.Count >= second:
			if at := taken(second); at != 0 {
				d.alone(at - rounding)
			}
			d.Crowded = true
		default:
			// What was answered just now may not be logged yet.
			d.alone(now - logged.Milliseconds())
		}
	}
}

// look notes what the screen says of the script's dialogs seen before. It comes
// before the rollout is read, which was written to since.
func (r *recorder) look(sc screen, now int64) {
	s := r.state
	// The screen was read some time after the look before.
	before := s.Looked
	s.Looked = now
	r.waiting = s.Dialog != "" && sc.kind == approvalScreen && fingerprint(sc) == s.Fingerprint
	for at := 0; at < len(s.Scripted); at++ {
		d := &s.Scripted[at]
		here := r.waiting && d.ID == s.Dialog
		decided, _ := d.receipts(sc)
		// The log is the surer of the two. It can be a moment behind the screen,
		// and was read after it, so the look after the next answer tells.
		another := decided != ""
		if d.Logged && s.Log.Works {
			another = d.After < r.known || d.Unsure
		}
		if another && here {
			here, r.waiting, r.replaced = false, false, true
		}
		if d.Unsure && !here {
			// Nothing tells its command from that of another, whatever shows
			// now: its request closes, and no result is put down to it.
			s.Scripted = slices.Delete(s.Scripted, at, at+1)
			at--
			continue
		}
		if !d.Left {
			if decided != "" && (decided != undecidable || d.Decided == "") {
				d.Decided = decided
			}
			if d.Left = !here; here && d.Heads != nil {
				d.Heads, d.Height = heads(sc), len(sc.rows)
			}
		}
		if !d.Logged && !d.Crowded {
			// Without the log, the receipts in view tell of other answers.
			added, whole, _ := d.added(sc)
			answers := 0
			for _, h := range added {
				if receipt(h) != "" {
					answers++
				}
			}
			if d.Crowded = !whole || answers > 1; !d.Crowded {
				d.alone(before)
			}
		}
		if d.Found == "" {
			continue
		}
		found, possible := d.Found, d.Decided == d.Found || d.Decided == "" && d.Found == "allowed" && !here
		if found == "allowed" {
			d.rule(d.Asked, d.Began)
		}
		if possible && found == "allowed" {
			sure, later := d.owns(d.Asked, d.Began)
			// Nothing more comes of a script that is over, but the log may.
			if !sure && later && (s.open(d.Call) || d.Began > d.Alone) {
				continue // not told yet
			}
			possible = sure
		}
		d.find("", 0, 0)
		switch {
		case possible:
			r.key, r.n = "settled:"+d.ID, 0
			r.resolve(at, found)
			at--
		case !s.open(d.Call):
			s.Scripted = slices.Delete(s.Scripted, at, at+1)
			at--
		}
	}
}

// asked returns the script's dialog with this ID, or nil.
func (s *state) asked(id string) *shown {
	if i := slices.IndexFunc(s.Scripted, func(d shown) bool { return d.ID == id }); i >= 0 {
		return &s.Scripted[i]
	}
	return nil
}

// seen notes that the script's dialog on screen still waits at now.
func (s *state) seen(now int64) {
	for i := range s.Scripted {
		if d := &s.Scripted[i]; d.ID == s.Dialog && !d.Pressed && (!d.Logged || d.After == s.Log.Last) {
			d.Last = now
		}
	}
}

// pressed notes that Lunar answered a script's dialog, and how. One that still
// reads the same after that may be another, so it is seen no more.
func (s *state) pressed(p press) {
	for i := range s.Scripted {
		if d := &s.Scripted[i]; d.ID == p.id && !d.Pressed {
			d.Last, d.Pressed, d.Decided = p.at, true, p.outcome
		}
	}
}

// close resolves the request of the dialog that was on screen.
func (r *recorder) close(outcome string) {
	s := r.state
	if s.Dialog == "" {
		return
	}
	r.add(runs.EventResolved, object{"id": s.Dialog, "outcome": outcome})
	s.Answered, s.AnsweredCall = s.Dialog, s.Bound
	if s.Script {
		// Scripted has it, if its result is still to come.
		s.Answered, s.AnsweredCall = "", ""
	}
	s.Dialog, s.Bound, s.Fingerprint, s.Script = "", "", "", false
	s.Closed++
}

// cutTurn splits the first turn of the run into Lunar's context and the user's
// message. The context may quote anything of earlier conversations, the
// separator included, but not the mark of a run that did not exist yet.
func cutTurn(text, run string) (context, prompt string, ok bool) {
	mark := "\n" + launch.RunMark(run)
	context, prompt, ok = strings.Cut(text, mark+separator)
	if !ok || !strings.HasPrefix(context, opening) {
		return "", "", false
	}
	return context + mark, prompt, true
}

// handoffReceipt records that a handoff's context went with a message.
const handoffReceipt = "The earlier conversation was sent along with this message."

// user records a message Codex received, which is what acknowledges a send.
func (r *recorder) user(i *item) {
	text := i.text()
	shown := text
	// The first turn also carries Lunar's context, which is not the user's.
	// It is left out of the record; a handoff leaves a receipt in its place.
	if _, prompt, ok := cutTurn(text, r.run); ok {
		if r.handoff {
			r.add("notice", object{"text": handoffReceipt})
		}
		shown = prompt
	}
	raw, _ := json.Marshal(object{"id": i.ID, "role": "user", "text": shown})
	r.records = append(r.records, launch.Record{
		SourceKey: fmt.Sprintf("codex:%s:%s:user", r.state.Session, r.key), Kind: "message", Payload: raw,
		Accepts: text, Trimmed: true})
}

func patch(changes map[string]change) string {
	paths := make([]string, 0, len(changes))
	for path := range changes {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	var b strings.Builder
	for _, path := range paths {
		c := changes[path]
		switch c.Type {
		case "add", "delete":
			verb, sign := "Add", "+"
			if c.Type == "delete" {
				verb, sign = "Delete", "-"
			}
			fmt.Fprintf(&b, "*** %s File: %s\n", verb, path)
			if c.Content != "" {
				for _, l := range strings.Split(strings.TrimSuffix(c.Content, "\n"), "\n") {
					b.WriteString(sign + l + "\n")
				}
			}
		default:
			fmt.Fprintf(&b, "*** Update File: %s\n%s", path, c.Diff)
		}
	}
	return b.String()
}

// find returns the rollout of the session this run started: one of the user's,
// in the run's directory, begun after the run, whose first message is the
// run's own kickoff, naming the run.
func find(home string, run runs.Run) (path, session string, err error) {
	since := run.CreatedAt
	seen := map[string]bool{}
	// Codex files sessions by local date; allow for a change of zone.
	for day := since.Add(-24 * time.Hour); day.Before(time.Now().Add(48 * time.Hour)); day = day.Add(24 * time.Hour) {
		dir := filepath.Join(home, "sessions", day.Local().Format("2006/01/02"))
		if seen[dir] {
			continue
		}
		seen[dir] = true
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", "", fmt.Errorf("list rollouts: %w", err)
		}
		for _, e := range entries {
			info, err := e.Info()
			if err != nil || !strings.HasSuffix(e.Name(), ".jsonl") || info.ModTime().Before(since.Add(-time.Second)) {
				continue
			}
			file := filepath.Join(dir, e.Name())
			if id := started(file, run); id != "" {
				return file, id, nil
			}
		}
	}
	return "", "", nil
}

// started returns the session ID of a rollout if it is this run's.
func started(path string, run runs.Run) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	in := bufio.NewReader(f)
	session := ""
	for {
		raw, err := in.ReadBytes('\n')
		if err != nil {
			return ""
		}
		if session != "" && !bytes.Contains(raw, []byte(`"UserMessage"`)) {
			continue
		}
		var l line
		var p payload
		if json.Unmarshal(raw, &l) != nil || json.Unmarshal(l.Payload, &p) != nil {
			return ""
		}
		switch {
		case session == "":
			// Run times are stored to the millisecond.
			if l.Type != "session_meta" || p.ThreadSource != "user" || !sameDir(p.Cwd, run.Cwd) ||
				p.Timestamp.Before(run.CreatedAt.Truncate(time.Millisecond)) {
				return ""
			}
			session = p.ID
		case p.Item != nil && p.Item.Type == "UserMessage":
			// The user's message comes after the separator and is not looked at.
			context, _, ok := cutTurn(p.Item.text(), run.ID)
			if ok && strings.HasPrefix(context, opening+run.CardID+",") {
				return session
			}
			return ""
		}
	}
}

func sameDir(a, b string) bool {
	if resolved, err := filepath.EvalSymlinks(a); err == nil {
		a = resolved
	}
	return a == b
}

// firstMeta reads a rollout's session_meta, its first line.
func firstMeta(path string) (payload, bool) {
	f, err := os.Open(path)
	if err != nil {
		return payload{}, false
	}
	defer f.Close()
	raw, err := bufio.NewReader(f).ReadBytes('\n')
	var l line
	var p payload
	if err != nil || json.Unmarshal(raw, &l) != nil || l.Type != "session_meta" || json.Unmarshal(l.Payload, &p) != nil {
		return payload{}, false
	}
	return p, true
}

// forked binds a native continuation to the rollout of its own session: one
// begun after the run, in the run's directory, that names the source session as
// the one it forked. It leaves the cursor unset until that rollout holds its
// copy of the source's history whole, and starts reading after it. A rollout
// that does not copy the source line for line is not bound. A rollout that
// refers to the source up to a boundary instead holds no copy to wait for.
func forked(s *state, run runs.Run, source string) error {
	since := run.CreatedAt.Truncate(time.Millisecond)
	var best string
	var meta payload
	for _, dir := range dayDirs(s.Home, run.CreatedAt) {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("list rollouts: %w", err)
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			file := filepath.Join(dir, e.Name())
			m, ok := firstMeta(file)
			if !ok || m.ID == source || m.ForkedFrom != source || m.Timestamp.Before(since) || !sameDir(m.Cwd, run.Cwd) ||
				run.RuntimeSession != "" && m.ID != run.RuntimeSession {
				continue
			}
			if best == "" || m.Timestamp.Before(meta.Timestamp) {
				best, meta = file, m
			}
		}
	}
	if best == "" {
		return nil
	}
	origin, err := sourceRollout(s.Home, source)
	if err != nil {
		return err
	}
	var end int64
	var done bool
	if meta.ForkedBefore != nil {
		end, done, err = referenced(s.Home, best, origin, *meta.ForkedBefore)
	} else {
		end, done, err = copied(best, origin)
	}
	if err != nil || !done {
		return err
	}
	s.Path, s.Session, s.Offset, s.Cwd = best, meta.ID, end, meta.Cwd
	return nil
}

// dayDirs are the directories of the days that a session begun after since may
// be filed under; Codex files them by local date.
func dayDirs(home string, since time.Time) (out []string) {
	seen := map[string]bool{}
	for day := since.Add(-24 * time.Hour); day.Before(time.Now().Add(48 * time.Hour)); day = day.Add(24 * time.Hour) {
		dir := filepath.Join(home, "sessions", day.Local().Format("2006/01/02"))
		if !seen[dir] {
			seen[dir] = true
			out = append(out, dir)
		}
	}
	return out
}

// sourceRollout finds the one rollout of a session.
func sourceRollout(home, session string) (string, error) {
	found, err := filepath.Glob(filepath.Join(home, "sessions", "*", "*", "*", "rollout-*"+session+".jsonl"))
	if err != nil {
		return "", err
	}
	if len(found) != 1 {
		return "", fmt.Errorf("the rollout of the forked session is not unique or gone: %w", launch.ErrNativeUnavailable)
	}
	return found[0], nil
}

// lineKey is a rollout line without its timestamp, which a copy may renew.
func lineKey(raw []byte) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return string(raw)
	}
	delete(m, "timestamp")
	out, _ := json.Marshal(m)
	return string(out)
}

// copied reports where the copy of origin's history ends in child, and whether
// the child holds all of it: after session_meta, the child's lines are the
// origin's, one for one. A child that has not yet caught up is not done; one that
// departs from the origin is an error.
func copied(child, origin string) (end int64, done bool, err error) {
	cf, err := os.Open(child)
	if err != nil {
		return 0, false, err
	}
	defer cf.Close()
	of, err := os.Open(origin)
	if err != nil {
		return 0, false, err
	}
	defer of.Close()
	in, src := bufio.NewReader(cf), bufio.NewReader(of)
	// Each begins with its own session_meta.
	raw, err := in.ReadBytes('\n')
	if err != nil {
		return 0, false, nil
	}
	end = int64(len(raw))
	if _, err := src.ReadBytes('\n'); err != nil {
		return 0, false, fmt.Errorf("the forked rollout has no session_meta: %w", launch.ErrNativeUnavailable)
	}
	for {
		want, err := src.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			// A partial last line of the origin is not part of its record.
			return end, true, nil
		}
		if err != nil {
			return 0, false, err
		}
		got, err := in.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return 0, false, nil
		}
		if err != nil {
			return 0, false, err
		}
		if lineKey(got) != lineKey(want) {
			return 0, false, fmt.Errorf("the forked rollout does not copy the history it forked: %w", launch.ErrNativeUnavailable)
		}
		end += int64(len(got))
	}
}

// referenced reports where the history that child inherits from origin ends in
// child, for a child that refers to the first n entries of its session's history
// rather than copying them: right after its session_meta, past any lines it
// numbers below n. The history must still be held up to n, by origin or, for an
// origin that itself refers to its source, by that chain. Copies are not
// compared, only passed over, and the child is not done while some are missing.
func referenced(home, child, origin string, n int64) (end int64, done bool, err error) {
	if n < 1 {
		return 0, false, fmt.Errorf("the forked rollout names no history it forked: %w", launch.ErrNativeUnavailable)
	}
	if err := inherits(home, origin, n); err != nil {
		return 0, false, err
	}
	cf, err := os.Open(child)
	if err != nil {
		return 0, false, err
	}
	defer cf.Close()
	in := bufio.NewReader(cf)
	raw, err := in.ReadBytes('\n')
	if err != nil {
		return 0, false, nil
	}
	end = int64(len(raw))
	last := int64(-1)
	for {
		raw, err := in.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			// Only the end of a copy, or none at all, leaves the rest to the child.
			return end, last < 0 || last == n-1, nil
		}
		if err != nil {
			return 0, false, err
		}
		var l line
		if json.Unmarshal(raw, &l) != nil || l.Ordinal == nil || *l.Ordinal >= n {
			return end, true, nil
		}
		last = *l.Ordinal
		end += int64(len(raw))
	}
}

// maxForkDepth bounds how many sources inherits follows back, so that a chain that
// loops is refused rather than followed forever.
const maxForkDepth = 64

// inherits checks that the first n entries of origin's session history are still
// on disk. Numbered lines count by their ordinal, so an origin that refers to
// its own source covers its history from its boundary on and leaves the entries
// below the boundary to that source, which is checked in turn. Unnumbered lines,
// as older rollouts write them, count by their place in the file.
func inherits(home, origin string, n int64) error {
	for depth := 0; ; depth++ {
		if depth > maxForkDepth {
			return fmt.Errorf("the forked rollout's sources do not end: %w", launch.ErrNativeUnavailable)
		}
		meta, upto, err := reach(origin)
		if err != nil {
			return err
		}
		if upto < n {
			return fmt.Errorf("the forked rollout refers to history its source does not hold: %w", launch.ErrNativeUnavailable)
		}
		if meta.ForkedBefore == nil || *meta.ForkedBefore < 1 {
			return nil
		}
		if meta.ForkedFrom == "" {
			return fmt.Errorf("the forked rollout's source names no source of its own: %w", launch.ErrNativeUnavailable)
		}
		n = min(n, *meta.ForkedBefore)
		if origin, err = sourceRollout(home, meta.ForkedFrom); err != nil {
			return err
		}
	}
}

// reach reads a rollout's session_meta and how far into its session's history
// its complete lines reach.
func reach(path string) (meta payload, upto int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return payload{}, 0, err
	}
	defer f.Close()
	in := bufio.NewReader(f)
	for i := int64(0); ; i++ {
		raw, err := in.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			// A partial last line is not part of the record.
			break
		}
		if err != nil {
			return payload{}, 0, err
		}
		var l line
		_ = json.Unmarshal(raw, &l)
		if i == 0 {
			if l.Type != "session_meta" || json.Unmarshal(l.Payload, &meta) != nil {
				return payload{}, 0, fmt.Errorf("the forked rollout's source has no session_meta: %w", launch.ErrNativeUnavailable)
			}
		}
		at := i + 1
		if l.Ordinal != nil {
			at = *l.Ordinal + 1
		}
		upto = max(upto, at)
	}
	if upto == 0 {
		return payload{}, 0, fmt.Errorf("the forked rollout's source has no session_meta: %w", launch.ErrNativeUnavailable)
	}
	return meta, upto, nil
}
