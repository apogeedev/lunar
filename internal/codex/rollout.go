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

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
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
	Role      string          `json:"role"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Input     string          `json:"input"`
	Output    json.RawMessage `json:"output"`

	// event_msg
	TurnID    string `json:"turn_id"`
	Message   string `json:"message"`
	Item      *item  `json:"item"`
	WillRetry *bool  `json:"will_retry"`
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
	Type      string `json:"type"`
	ID        string `json:"id"`
	Delivery  string `json:"delivery"`
	Questions []struct {
		Title   string   `json:"title"`
		Options []string `json:"options"`
	} `json:"questions"`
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
	// asked is when a command was asked for, before any approval, and began when
	// it was let through or refused, in Unix milliseconds. Both are 0 where the
	// rollout does not tell, as for a patch that was made.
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
	} else if i.Status != "declined" {
		return
	}
	i.asked, i.began = e.Started, began
}

type change struct {
	Type    string `json:"type"`
	Content string `json:"content"`
	Diff    string `json:"unified_diff"`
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
	Async     bool       `json:"async,omitempty"`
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

// shown is the dialog of an approval asked for by the script Call, with the
// rows of the command it showed. The dialog of an edit has none, and nothing
// proves how it went: Codex does not say on screen that one was answered, nor in
// the rollout when a patch began.
type shown struct {
	ID   string   `json:"id"`
	Call string   `json:"call"`
	Rows []string `json:"rows,omitempty"`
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
	// Alone is until when, in Unix milliseconds, surely no approval but this one
	// was answered since it was first seen. Crowded means that this grows no
	// more: another was answered, or no screen can tell.
	Alone   int64 `json:"alone,omitempty"`
	Crowded bool  `json:"crowded,omitempty"`
	// Decided is how it was answered, "allowed" or "denied", as Codex said on
	// screen or Lunar pressed, or undecidable.
	Decided string `json:"decided,omitempty"`
	// Found is how an item went that may be its result, and Began when that
	// began. A later look tells: the screen was read before it.
	Found string `json:"found,omitempty"`
	Began int64  `json:"began,omitempty"`
	// Told means that how it went is recorded already, so that its result only
	// has to be kept from passing for another's.
	Told bool `json:"told,omitempty"`
}

// undecidable is the decision on a dialog that was answered, nobody knows how.
const undecidable = "unknown"

// startup is ample time, in milliseconds, for a command to begin once its dialog
// was answered, which is when the next dialog can already show.
const startup = 1000

// patience is how long after a command began, in milliseconds, its result is kept
// for a screen that tells whose it is, once its script is over.
const patience = 15_000

// awaited reports whether a finished item can have been held up by this dialog,
// and not only reads like it: it was asked for before the dialog was first seen,
// and began after it was last seen.
func (d shown) awaited(i *item) bool {
	return i.asked != 0 && d.First != 0 && i.asked <= d.First && i.began >= d.Last
}

// owns reports whether what began at this time, and reads like the dialog, surely
// is what its answer let through, and if not, whether a later look may still tell.
func (d shown) owns(began int64) (sure, later bool) {
	if began < d.First+startup {
		// It may be what an earlier answer let through, whose dialog Lunar missed.
		return false, false
	}
	// After that it may be what a later answer let through.
	return began <= d.Alone, !d.Crowded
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
	// Older rows come back where a dialog leaves room for them, below the prompt
	// that Codex can keep at the top. All of the rest is then still there, with a
	// prompt of the user. The first place it fits hides no answer.
	for _, kept := range [][]string{d.Heads, d.Heads[min(1, len(d.Heads)):]} {
		if !slices.ContainsFunc(kept, func(h string) bool { return strings.HasPrefix(h, cursorMark+" ") }) {
			continue
		}
		for from := 1; from+len(kept) <= len(now); from++ {
			if slices.Equal(kept, now[from:from+len(kept)]) {
				return now[from+len(kept):], true, true
			}
		}
	}
	return nil, false, false
}

// anchored reports whether something other than a receipt is among the heads,
// which tells where the others belong.
func anchored(heads []string) bool {
	return slices.ContainsFunc(heads, func(h string) bool { return receipt(h) == "" })
}

// press is an answer that Lunar gave to the dialog of an approval, kept until it
// is known how that went.
type press struct {
	// ID is the request, and Call the tool call it is about, until its turn ends.
	ID   string `json:"id"`
	Call string `json:"call,omitempty"`
	// At is when Enter was pressed, in Unix milliseconds, and Label the choice it
	// was pressed on. Outcome is what that choice means, "allowed" or "denied", or
	// "" once it turned out not to be what happened.
	At      int64  `json:"at"`
	Label   string `json:"label"`
	Outcome string `json:"outcome,omitempty"`
	// Dialog fingerprints the dialog, and Heads and Height are the heads and the
	// number of rows of the screen it was answered on.
	Dialog string   `json:"dialog"`
	Heads  []string `json:"heads,omitempty"`
	Height int      `json:"height,omitempty"`
	// Void means that the dialog was still there too long after: the press was not
	// taken, and says nothing of how the dialog went.
	Void bool `json:"void,omitempty"`
	// Left means that a later screen no longer showed the dialog, Over that the
	// call has its output, and Aborted that its turn was stopped.
	Left    bool `json:"left,omitempty"`
	Over    bool `json:"over,omitempty"`
	Aborted bool `json:"aborted,omitempty"`
}

// grace is how long after a press, in milliseconds, its dialog can still show.
const grace = 1000

// receipt is how Codex says on the screen sc that the dialog was answered, or ""
// if it does not say. What it says below a later prompt is of another turn.
func (p press) receipt(sc screen) string {
	d := shown{Heads: p.Heads, Height: p.Height}
	added, whole, _ := d.added(sc)
	prompt := slices.IndexFunc(added, func(h string) bool { return strings.HasPrefix(h, cursorMark+" ") })
	first := slices.IndexFunc(added, func(h string) bool { return receipt(h) != "" })
	if prompt >= 0 && (!whole || prompt < first) {
		return ""
	}
	if decided, _ := d.receipts(sc); decided != undecidable {
		return decided
	}
	return ""
}

// traceable reports whether it can be told that the dialog on screen is still
// this one, and not another just like it.
func (d shown) traceable() bool { return anchored(d.Heads) }

// ran reports whether a finished item surely reads as what the dialog showed.
func (d shown) ran(i *item) bool {
	return i.Type == "CommandExecution" && proves(d.Rows, strings.Join(shellless(i.Command), " "))
}

// state is the adapter's cursor.
const asyncTool = "request_user_input_async"

type asyncRequest struct {
	Request   request         `json:"request"`
	Answers   []*launch.Reply `json:"answers"`
	Submitted []bool          `json:"submitted,omitempty"`
	First     int64           `json:"first,omitempty"`
	Outcome   string          `json:"outcome,omitempty"`
}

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
	Asking           *request          `json:"asking,omitempty"`
	Asked            bool              `json:"asked,omitempty"`
	Async            []asyncRequest    `json:"async,omitempty"`
	AsyncCalls       map[string]string `json:"asyncCalls,omitempty"`
	MissingQuestions bool              `json:"missingQuestions,omitempty"`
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
	// Presses are Lunar's answers to approvals, direct or a script's, oldest first,
	// until it is known how they went or another turn starts.
	Presses []press `json:"presses,omitempty"`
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
	key               string
	n                 int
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
	case "message":
		if p.Role == "assistant" {
			r.goesOn()
		}
	case "function_call", "custom_tool_call":
		r.goesOn()
		if p.Name == asyncTool {
			if s.AsyncCalls == nil {
				s.AsyncCalls = make(map[string]string)
			}
			s.AsyncCalls[p.CallID] = p.Arguments
			return
		}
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
		for i := range s.Presses {
			if s.Presses[i].Call == p.CallID {
				s.Presses[i].Over = true
			}
		}
		// The same command run later, by another call, says nothing of these.
		s.Scripted = slices.DeleteFunc(s.Scripted, func(d shown) bool { return d.Call == p.CallID && d.Found == "" })
		var output any
		_ = json.Unmarshal(p.Output, &output)
		if args, ok := s.AsyncCalls[p.CallID]; ok {
			delete(s.AsyncCalls, p.CallID)
			if s.async(p.CallID) != nil {
				return
			}
			var input any = args
			_ = json.Unmarshal([]byte(args), &input)
			r.add("tool_call", object{"id": p.CallID, "name": asyncTool, "input": input})
			r.add("tool_result", object{"id": p.CallID, "output": output, "error": true})
			return
		}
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
		Async   bool
		Outcome string
		ID      string         `json:"id"`
		Answers []launch.Reply `json:"answers"`
	}
	// An answer that names no choice leaves open which one was pressed for it.
	if json.Unmarshal(resolved, &got) != nil || got.Async || got.Outcome == "withdrawn" || got.Answers == nil || sent.Answers == nil && sent.Outcome != "" {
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
		r.withdrawAsync()
		// The dialogs of the turn before are gone, whatever the last screen showed.
		for _, p := range slices.Clone(r.state.Presses) {
			if p.Aborted {
				r.prove(p.ID, p.Outcome)
			}
		}
		r.state.Presses = nil
		r.add(runs.EventStatus, object{"state": "working"})
	case "task_complete", "turn_aborted":
		r.withdrawAsync()
		r.state.AsyncCalls = nil
		// No call or dialog outlives its turn.
		if r.state.Asking != nil {
			r.answered(nil)
		}
		r.over(p.Type == "turn_aborted")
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
		if p.Type == "error" && (p.WillRetry == nil || !*p.WillRetry) {
			r.withdrawAsync()
		}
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
		r.goesOn()
		if i.Delivery == "async" && len(i.Questions) > 0 {
			r.askAsync(i)
			return
		}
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
		r.add(runs.EventResolved, r.resolution(s.Answered, outcome))
		s.Answered, s.AnsweredCall = "", ""
	}
}

// settle resolves the script's dialog that a finished item is the result of, and
// reports whether there is one. That the item reads like the dialog is not
// enough: a script can run the same command more than once, and Lunar can have
// missed the dialog of one. Nothing is said of a dialog without proof.
func (r *recorder) settle(i *item, outcome string) bool {
	s := r.state
	for at := len(s.Scripted) - 1; at >= 0; at-- {
		d := &s.Scripted[at]
		// Of two that may be its result, only the one that began first can be.
		if d.Found != "" && d.Began <= i.began || !d.ran(i) || !d.awaited(i) || d.Decided != "" && d.Decided != outcome {
			continue
		}
		if outcome == "denied" {
			if d.Decided == outcome {
				r.resolve(at, outcome)
				return true
			}
			// Which one was denied is not told by its leaving.
			if r.waiting && d.ID == s.Dialog {
				d.Found, d.Began = outcome, i.began
				return true
			}
			continue
		}
		switch sure, later := d.owns(i.began); {
		case !sure && !later:
			continue
		case !sure, d.Decided == "" && r.waiting && d.ID == s.Dialog:
			d.Found, d.Began = outcome, i.began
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
	id, told := r.state.Scripted[at].ID, r.state.Scripted[at].Told
	r.state.Scripted = slices.Delete(r.state.Scripted, at, at+1)
	switch {
	case told:
	case id == r.state.Dialog:
		r.close(outcome)
	default:
		r.add(runs.EventResolved, r.resolution(id, outcome))
	}
}

// resolution is the payload that says how a dialog went. "closed" is for one of
// which only that it left is known: if Lunar answered it, it says so, and proof
// can still follow. The choice is named only where it is the one Lunar pressed
// and what happened is what that choice means.
func (r *recorder) resolution(id, outcome string) object {
	s := r.state
	at := slices.IndexFunc(s.Presses, func(p press) bool { return p.ID == id })
	if at < 0 {
		return object{"id": id, "outcome": outcome}
	}
	p := s.Presses[at]
	if outcome == "closed" {
		if !p.Void {
			return object{"id": id, "outcome": "answered"}
		}
		return object{"id": id, "outcome": outcome}
	}
	s.Presses = slices.Delete(s.Presses, at, at+1)
	if p.Void || p.Outcome != outcome {
		return object{"id": id, "outcome": outcome}
	}
	return object{"id": id, "outcome": outcome, "answers": []launch.Reply{{Selected: []string{p.Label}}}}
}

// prove records how a dialog that Lunar answered went, once something other than
// its result shows it. The event has a key of its own, which leaves those of the
// line being read as they were.
func (r *recorder) prove(id, outcome string) {
	s := r.state
	r.addAs("codex:"+s.Session+":proved:"+id, runs.EventResolved, r.resolution(id, outcome))
	if id == s.Dialog {
		r.leave()
	}
	if id == s.Answered {
		s.Answered, s.AnsweredCall = "", ""
	}
	if d := s.asked(id); d != nil {
		d.Told, d.Decided = true, outcome
	}
}

// goesOn notes that the agent carried on with its turn. Denying an approval ends
// the turn, so any whose call had its output by then was allowed.
func (r *recorder) goesOn() {
	for _, p := range slices.Clone(r.state.Presses) {
		switch {
		case !p.Over || p.Void:
		case p.Outcome == "allowed":
			r.prove(p.ID, p.Outcome)
		default:
			// A later end of the turn is not this denial's.
			at := slices.IndexFunc(r.state.Presses, func(q press) bool { return q.ID == p.ID })
			r.state.Presses[at].Outcome = ""
		}
	}
}

// over notes that the turn ended, and whether it was stopped, as by a denial. The
// next screens can still tell how an answer went, but no later call or message.
func (r *recorder) over(aborted bool) {
	if !aborted {
		r.goesOn()
	}
	for _, p := range slices.Clone(r.state.Presses) {
		if aborted && p.Left && !p.Void && p.Outcome == "denied" {
			r.prove(p.ID, p.Outcome)
		}
	}
	for i := range r.state.Presses {
		p := &r.state.Presses[i]
		p.Call, p.Over = "", false
		p.Aborted = aborted && !p.Void && p.Outcome == "denied"
	}
}

// check notes what the screen says of the dialogs that Lunar answered. It comes
// after the script's dialogs were told apart.
func (r *recorder) check(sc screen, now int64) {
	s := r.state
	for _, id := range ids(s.Presses) {
		p := &s.Presses[slices.IndexFunc(s.Presses, func(p press) bool { return p.ID == id })]
		if p.Void {
			continue
		}
		if decided := p.receipt(sc); decided != "" {
			r.prove(id, decided)
			continue
		}
		here := sc.kind == approvalScreen && fingerprint(sc) == p.Dialog
		if id == s.Dialog {
			here = here && !r.replaced
		} else {
			// Once it was seen to leave, this is another just like it.
			here = here && !p.Left
		}
		switch {
		case here:
			p.Void = now > p.At+grace
			p.Aborted = p.Aborted && !p.Void
		case sc.kind != unknown:
			p.Left = true
			if p.Aborted {
				r.prove(id, p.Outcome)
			}
		}
	}
}

func ids(presses []press) (out []string) {
	for _, p := range presses {
		out = append(out, p.ID)
	}
	return out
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
		decided, sure := d.receipts(sc)
		// If what was above the dialog cannot be found again, as in a pane of
		// another size, this may be the next one just like it.
		if here && (decided != "" || !sure && d.traceable()) {
			here, r.waiting, r.replaced = false, false, true
		}
		if !d.Left {
			if decided != "" && (decided != undecidable || d.Decided == "") {
				d.Decided = decided
			}
			if d.Left = !here; here && d.Heads != nil {
				d.Heads, d.Height = heads(sc), len(sc.rows)
			}
		}
		if !d.Crowded {
			// The receipts in view tell of other answers. A screen that cannot
			// be compared says nothing, but the next one may.
			added, whole, _ := d.added(sc)
			answers := 0
			for _, h := range added {
				if receipt(h) != "" {
					answers++
				}
			}
			if d.Crowded = answers > 1 || !d.traceable(); !d.Crowded && whole {
				d.Alone = max(d.Alone, before)
			}
		}
		if d.Found == "" {
			continue
		}
		found, possible := d.Found, d.Decided == d.Found || d.Decided == "" && d.Found == "allowed" && !here
		if possible && found == "allowed" {
			sure, later := d.owns(d.Began)
			if !sure && later && (s.open(d.Call) || now < d.Began+patience) {
				continue // not told yet
			}
			possible = sure
		}
		d.Found, d.Began = "", 0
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
	r.check(sc, now)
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
		if d := &s.Scripted[i]; d.ID == s.Dialog && !d.Pressed {
			d.Last = now
		}
	}
}

// pressed notes that Lunar answered the dialog last seen on screen, and how. A
// script's that still reads the same after that may be another, so it is seen no
// more.
func (s *state) pressed(p press) {
	for i := range s.Scripted {
		if d := &s.Scripted[i]; d.ID == p.ID && !d.Pressed {
			d.Last, d.Pressed, d.Decided = p.At, true, p.Outcome
		}
	}
	if p.ID == "" || p.ID != s.Dialog || slices.ContainsFunc(s.Presses, func(q press) bool { return q.ID == p.ID && q.At == p.At }) {
		return
	}
	p.Call = s.Bound
	s.Presses = append(slices.DeleteFunc(s.Presses, func(q press) bool { return q.ID == p.ID }), p)
}

// close resolves the request of the dialog that was on screen.
func (r *recorder) close(outcome string) {
	s := r.state
	if s.Dialog == "" {
		return
	}
	r.add(runs.EventResolved, r.resolution(s.Dialog, outcome))
	r.leave()
}

// leave forgets the dialog that was on screen, its request being resolved.
func (r *recorder) leave() {
	s := r.state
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
	if readable, envelope := r.replyAsync(text); envelope {
		if readable != "" {
			r.add("message", object{"id": i.ID, "role": "user", "text": readable})
		}
		return
	}
	r.withdrawAsync()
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

func (s *state) async(id string) *asyncRequest {
	for i := range s.Async {
		if s.Async[i].Request.ID == id {
			return &s.Async[i]
		}
	}
	return nil
}

func (r *recorder) askAsync(i *item) {
	if i.ID == "" || r.state.async(i.ID) != nil {
		return
	}
	req := request{ID: i.ID, Type: "question", Async: true}
	for _, q := range i.Questions {
		question := question{Question: q.Title}
		// Match the choices Codex actually puts in its question queue.
		for _, label := range q.Options[:min(len(q.Options), 32)] {
			if len(label) <= 512 {
				question.Options = append(question.Options, choice{Label: label})
			}
		}
		req.Questions = append(req.Questions, question)
	}
	r.state.Async = append(r.state.Async, asyncRequest{
		Request: req, Answers: make([]*launch.Reply, len(req.Questions)),
		Submitted: make([]bool, len(req.Questions)),
	})
	r.add(runs.EventRequest, req)
}

func (r *recorder) resolveAsync(q *asyncRequest, outcome string) {
	q.Outcome = outcome
	r.addAs("codex:"+r.state.Session+":async:"+q.Request.ID+":"+outcome, runs.EventResolved,
		object{"id": q.Request.ID, "outcome": outcome, "answers": q.Answers, "async": true})
}

// lookAsync needs two consecutive composer frames once the rollout has had
// time to appear on screen. Answers visibly taken wait for the rollout.
func (r *recorder) lookAsync(sc screen, now int64) {
	s := r.state
	missing := sc.kind == composerScreen && sc.asyncCount == 0
	for i := range s.Async {
		q := &s.Async[i]
		if q.Outcome != "" {
			continue
		}
		if q.First == 0 {
			q.First = now
		}
		if missing && s.MissingQuestions && now-q.First >= 750 {
			for j, a := range q.Answers {
				if a == nil && !q.Submitted[j] {
					r.resolveAsync(q, "withdrawn")
					break
				}
			}
		}
	}
	s.MissingQuestions = missing
}

func (r *recorder) withdrawAsync() {
	for i := range r.state.Async {
		if q := &r.state.Async[i]; q.Outcome == "" {
			r.resolveAsync(q, "withdrawn")
		}
	}
	r.state.MissingQuestions = false
}

func (r *recorder) replyAsync(text string) (readable string, envelope bool) {
	body, ok := strings.CutPrefix(strings.TrimSpace(text), "<send_user_message_question_reply>")
	if !ok {
		return "", false
	}
	body, ok = strings.CutSuffix(body, "</send_user_message_question_reply>")
	var replies []struct {
		Answer   string
		Question string
		ItemID   string `json:"questionItemId"`
	}
	if !ok || json.Unmarshal([]byte(body), &replies) != nil || len(replies) == 0 {
		return text, true
	}
	var unknown []string
	for _, reply := range replies {
		id, index := asyncReplyID(reply.ItemID)
		q := r.state.async(id)
		if q == nil || index < 0 || index >= len(q.Answers) {
			unknown = append(unknown, "> "+reply.Question+"\n\n"+reply.Answer)
			continue
		}
		r.recordAsyncReply(q, index, reply.Answer)
	}
	return strings.Join(unknown, "\n\n"), true
}

func (r *recorder) recordAsyncReply(q *asyncRequest, index int, text string) {
	if q.Answers[index] != nil {
		return
	}
	answer := launch.Reply{Selected: []string{}, Text: text}
	if slices.ContainsFunc(q.Request.Questions[index].Options, func(o choice) bool { return o.Label == text }) {
		answer.Selected, answer.Text = []string{text}, ""
	}
	q.Answers[index] = &answer
	if !slices.Contains(q.Answers, nil) {
		r.resolveAsync(q, "answered")
	}
}

func asyncReplyID(text string) (string, int) {
	var parts []json.RawMessage
	var tool, id string
	var index *int
	if json.Unmarshal([]byte(text), &parts) != nil || len(parts) != 3 ||
		json.Unmarshal(parts[0], &tool) != nil || tool != asyncTool ||
		json.Unmarshal(parts[1], &id) != nil || json.Unmarshal(parts[2], &index) != nil || index == nil {
		return "", -1
	}
	return id, *index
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
func (a *Adapter) find(home string, run runs.Run) (path, session string, err error) {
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
			if id := a.started(file, run); id != "" {
				return file, id, nil
			}
		}
	}
	return "", "", nil
}

// started returns the session ID of a rollout if it is this run's.
func (a *Adapter) started(path string, run runs.Run) string {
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
			// Both stores require the unique run mark. Only the local store
			// also knows the board card named in the same kickoff.
			if ok && (a.opts.Relay || strings.HasPrefix(context, opening+run.CardID+",")) {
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
