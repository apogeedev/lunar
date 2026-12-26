package claude

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

// The session's transcript holds what was said and how each tool call ended.
// Hooks tell sooner that a call is waiting for the user. Both name a call by its
// tool-use ID, except the permission hook, which is matched by agent, tool and
// input.

const (
	askTool  = "AskUserQuestion"
	planTool = "ExitPlanMode"
)

// call is a tool call that may still need the user.
type call struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input,omitempty"`
	// Agent is the subagent that made the call, empty for the session itself.
	Agent string `json:"agent,omitempty"`
	// Asked means a request was recorded, or, for a permission, is wanted.
	Asked bool `json:"asked,omitempty"`
	// Shown holds the options last recorded with a permission request.
	Shown []string `json:"shown,omitempty"`
	// Listed means the transcript holds the call.
	Listed bool `json:"listed,omitempty"`
	// Temporary means ID stands in until the tool-use ID is known.
	Temporary bool `json:"temporary,omitempty"`
	// Was is the temporary ID this call replaced.
	Was string `json:"was,omitempty"`
}

// state is the adapter's cursor.
type state struct {
	// Offset is how much of the transcript has been read.
	Offset int64 `json:"offset,omitempty"`
	// Read names the hook files whose records are stored once this cursor is.
	Read []string `json:"read,omitempty"`
	// Calls are those without a result yet, oldest first.
	Calls []*call `json:"calls,omitempty"`
	// Done are the latest calls that have a result, which a hook read late
	// must not bring back.
	Done []string `json:"done,omitempty"`
	// Interrupts counts the interrupts already reported.
	Interrupts int  `json:"interrupts,omitempty"`
	Bypass     bool `json:"bypass,omitempty"`
	// Stopped means a turn ended and no composer has been seen since.
	Stopped bool `json:"stopped,omitempty"`
	// Failed means a hook reported that the turn failed, and the transcript's
	// line for the error may still be to come.
	Failed bool `json:"failed,omitempty"`
}

// is reports whether the call is that agent's, of that tool with that input.
func (c *call) is(agent, name string, input json.RawMessage) bool {
	return c.Agent == agent && c.Name == name && sameJSON(c.Input, input)
}

func (st *state) find(id string) *call {
	for _, c := range st.Calls {
		if c.ID == id {
			return c
		}
	}
	return nil
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	p, _ := json.Marshal(x)
	q, _ := json.Marshal(y)
	return bytes.Equal(p, q)
}

// observation collects the records of one Observe.
type observation struct {
	a   *Adapter
	run runs.Run
	st  state
	out []launch.Record
	// hooks names the hook files this Observe found.
	hooks []string
}

func (o *observation) emit(key, kind string, payload any) *launch.Record {
	b, err := json.Marshal(payload)
	if err != nil {
		b = []byte("{}")
	}
	o.out = append(o.out, launch.Record{SourceKey: key, Kind: kind, Payload: b})
	return &o.out[len(o.out)-1]
}

func (o *observation) status(key, state, problem string) {
	payload := map[string]any{"state": state}
	if problem != "" {
		payload["error"] = problem
	}
	o.emit(key, runs.EventStatus, payload)
}

// Observe implements launch.Adapter. It changes nothing but to remove hook files
// that the cursor it is given shows as stored.
func (a *Adapter) Observe(_ context.Context, run runs.Run, frame, cursor string) (launch.Observation, error) {
	o := &observation{a: a, run: run}
	if cursor != "" {
		if err := json.Unmarshal([]byte(cursor), &o.st); err != nil {
			return launch.Observation{}, fmt.Errorf("claude cursor: %w", err)
		}
	}
	for _, name := range o.st.Read {
		_ = os.Remove(filepath.Join(a.hooks(run), name))
	}
	o.st.Read = nil
	// Hooks are listed before the transcript is read, so that what a hook
	// followed is already there.
	hooks, err := a.readHooks(run)
	if err != nil {
		return launch.Observation{}, err
	}
	// The transcript goes first, so that a request follows what led to it.
	if err := o.transcript(hooks); err != nil {
		return launch.Observation{}, err
	}
	for _, h := range hooks {
		o.hooks = append(o.hooks, h.file)
		if h.Event == "PreToolUse" {
			o.called(h.ToolUseID, h.Agent, h.Tool, h.Input)
		}
	}
	for _, h := range hooks {
		if err := o.hook(h); err != nil {
			return launch.Observation{}, err
		}
		o.st.Read = append(o.st.Read, h.file)
	}
	// After the results, which say more.
	if err := o.allowed(); err != nil {
		return launch.Observation{}, err
	}

	s := parseScreen(frame)
	seen := launch.Observation{Phase: launch.Booting, RuntimeSession: a.sessionID(run)}
	switch s.kind {
	case composerScreen:
		seen.Phase = launch.Composer
		// A subagent's refused call has no result: with the turn over and
		// no dialog up, nothing is waiting any more.
		if o.st.Stopped {
			o.st.Stopped = false
			o.closeCalls("closed")
		}
		if err := o.interrupted(s); err != nil {
			return seen, err
		}
	case trustScreen:
		if settled, err := a.settled(run); err != nil {
			return seen, err
		} else if settled {
			seen.Phase = launch.Trust
			seen.Trust = trustPrompt(s)
		}
	case bypassScreen:
		// Older Claude Code versions may still show this despite the launch setting.
		seen.Blocked = bypassWarning
		if !o.st.Bypass {
			o.st.Bypass = true
			o.emit("bypass", "notice", map[string]string{"text": bypassWarning})
		}
	case fullscreenOfferScreen:
		seen.Blocked = fmt.Sprintf("Claude Code is offering its fullscreen renderer. Lunar has not sent the kickoff yet. "+
			"Run %s in a terminal and choose \"Not now\". Lunar will send the kickoff automatically.", run.Attach())
	case questionScreen, reviewScreen, choiceScreen:
		seen.Phase = launch.Selector
		seen.SelectorRequestID = o.owner(s)
	case pendingScreen:
		// Takes a decision, which Respond waits to see, and never free input.
		seen.Phase = launch.Selector
	}
	o.st.Calls = o.st.Calls[max(0, len(o.st.Calls)-200):]
	// Noted before a request can be answered, for Respond.
	if err := o.noteWaiting(); err != nil {
		return seen, err
	}
	next, err := json.Marshal(o.st)
	if err != nil {
		return seen, err
	}
	seen.Records, seen.Cursor = o.out, string(next)
	return seen, nil
}

const bypassWarning = "Claude Code still shows its Bypass Permissions warning despite Lunar's launch setting. " +
	"End this run, then update Claude Code or accept the warning once by running \"claude --dangerously-skip-permissions\" in a terminal on the machine where the run is. Start the run again."

// settled reports whether the run's trust dialog has been up long enough.
func (a *Adapter) settled(run runs.Run) (bool, error) {
	first, err := time.Parse(time.RFC3339Nano, a.lastNote(run, "trust"))
	if err != nil {
		first = time.Now()
		if err := a.note(run, "trust", first.Format(time.RFC3339Nano)); err != nil {
			return false, err
		}
	}
	return time.Since(first) >= a.opts.Settle, nil
}

func trustPrompt(s screen) *launch.TrustPrompt {
	yes := slices.IndexFunc(s.rows, func(r row) bool { return r.label == "Yes, I trust this folder" })
	move := "Down"
	if s.marked() > yes {
		move = "Up"
	}
	return &launch.TrustPrompt{Dir: s.dir, Text: s.body, Highlighted: s.highlighted,
		Selected: s.marked() == yes, Move: []string{move}, Confirm: []string{"Enter"}}
}

// interrupted reports the end of a turn Lunar interrupted, once the composer no
// longer shows it running.
func (o *observation) interrupted(s screen) error {
	all, err := o.a.notes(o.run, "interrupt")
	if err != nil || len(all) <= o.st.Interrupts || s.working {
		return err
	}
	o.st.Interrupts = len(all)
	o.closeCalls("interrupted")
	o.status(fmt.Sprintf("interrupt:%d", len(all)), "idle", "")
	return nil
}

// called learns of a tool call, from a hook or the transcript.
func (o *observation) called(id, agent, name string, input json.RawMessage) {
	if id == "" || o.st.find(id) != nil || slices.Contains(o.st.Done, id) {
		return
	}
	c := &call{ID: id, Agent: agent, Name: name, Input: input}
	// A request recorded under a temporary ID now gets the real one.
	i := slices.IndexFunc(o.st.Calls, func(t *call) bool { return t.Temporary && t.is(agent, name, input) })
	if i >= 0 {
		old := o.st.Calls[i]
		c.Asked, c.Shown, c.Was = old.Asked, old.Shown, old.ID
		o.st.Calls = slices.Delete(o.st.Calls, i, i+1)
		if old.Shown != nil {
			payload := permission(c, c.Shown)
			payload["replaces"] = old.ID
			o.emit("request:"+c.ID, runs.EventRequest, payload)
		}
	}
	o.st.Calls = append(o.st.Calls, c)
	// These two always wait for the user.
	if name == askTool || name == planTool {
		o.ask(c)
	}
}

type option struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Preview     string `json:"preview,omitempty"`
}

type question struct {
	Question    string   `json:"question"`
	Header      string   `json:"header,omitempty"`
	Options     []option `json:"options"`
	MultiSelect bool     `json:"multiSelect,omitempty"`
}

func questions(input json.RawMessage) []question {
	var in struct {
		Questions []question `json:"questions"`
	}
	_ = json.Unmarshal(input, &in)
	return in.Questions
}

func planText(input json.RawMessage) string {
	var in struct {
		Plan string `json:"plan"`
	}
	_ = json.Unmarshal(input, &in)
	return in.Plan
}

func (o *observation) ask(c *call) {
	if c.Asked {
		return
	}
	c.Asked = true
	switch c.Name {
	case askTool:
		o.emit("request:"+c.ID, runs.EventRequest, map[string]any{"id": c.ID, "type": "question", "questions": questions(c.Input)})
	case planTool:
		o.emit("request:"+c.ID, runs.EventRequest, planRequest(c))
	}
}

func planRequest(c *call) map[string]any {
	payload := map[string]any{"id": c.ID, "type": "plan", "title": "Claude is ready to leave plan mode"}
	if plan := planText(c.Input); plan != "" {
		payload["plan"] = plan
	} else {
		payload["title"] = "Claude is ready to leave plan mode. The plan text is unavailable."
	}
	return payload
}

// offerPlan records which decisions the plan dialog on screen takes: none can
// be offered before it is seen.
func (o *observation) offerPlan(c *call, options []string) {
	// Escape declines whatever the dialog offers.
	actions := []string{"declined"}
	if planChoice(options) >= 0 {
		actions = []string{"approved", "declined"}
	}
	if slices.Equal(actions, c.Shown) {
		return
	}
	c.Shown = actions
	payload := planRequest(c)
	payload["actions"] = actions
	o.emit("request:"+c.ID+":"+strings.Join(actions, ","), runs.EventRequest, payload)
}

// subject is the part of a tool's input that its permission dialog shows.
func subject(c *call) string {
	var in struct {
		Command  string `json:"command"`
		FilePath string `json:"file_path"`
		Path     string `json:"path"`
		URL      string `json:"url"`
	}
	_ = json.Unmarshal(c.Input, &in)
	switch {
	case in.Command != "":
		return in.Command
	case in.FilePath != "":
		return filepath.Base(in.FilePath)
	case in.URL != "":
		return in.URL
	case in.Path != "":
		return filepath.Base(in.Path)
	}
	return ""
}

// dialogContext splits what a permission dialog says above its options into its
// header, less the title, and the block it sets off between dashed rules. width
// is that of those rules.
func dialogContext(s screen) (header, body []string, width int) {
	all := strings.Split(s.head, "\n")
	first, last := -1, -1
	for i, line := range all {
		if isRule(line, '╌') {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	if first < 0 || first == last {
		return nil, nil, 0
	}
	for _, line := range all[:first] {
		if line != "" {
			header = append(header, strings.TrimPrefix(line, " "))
		}
	}
	if len(header) > 0 {
		header = header[1:]
	}
	return header, all[first+1 : last], utf8.RuneCountInString(strings.TrimSpace(all[first]))
}

// cells is an upper bound of the columns s takes.
func cells(s string) (n int) {
	for _, r := range s {
		n++
		if r >= 0x1100 {
			n++
		}
	}
	return n
}

// showsCommand reports whether the block is the command, space for space, one
// row a line. A command of several lines, or a wrapped one, is drawn behind a
// bar. Tabs, space ending a line and rows that may be a wrap cannot be told from
// other commands.
func showsCommand(body []string, width int, command string) bool {
	want := strings.Split(command, "\n")
	if len(body) != len(want) || strings.Contains(command, "\t") {
		return false
	}
	for i, line := range want {
		if line != strings.TrimRight(line, " \r") {
			return false
		}
		if len(want) == 1 {
			return body[0] == " "+line
		}
		bar := " │"
		if line != "" {
			bar += " " + line
		}
		if body[i] != bar {
			return false
		}
		// The next line's first word would not have fit after this one.
		if i+1 < len(want) {
			next, _, _ := strings.Cut(strings.TrimLeft(want[i+1], " "), " ")
			if cells(line)+1+cells(next) > width-8 {
				return false
			}
		}
	}
	return true
}

// shows reports whether a dialog is about the call: what it shows of the input
// is all of it, not merely something that holds it. A layout not known here
// shows nothing, which leaves the dialog to the terminal.
func shows(s screen, c *call, cwd string) bool {
	var in struct {
		Command  string `json:"command"`
		FilePath string `json:"file_path"`
		Path     string `json:"path"`
		URL      string `json:"url"`
	}
	_ = json.Unmarshal(c.Input, &in)
	header, body, width := dialogContext(s)
	switch {
	case in.Command != "":
		return showsCommand(body, width, in.Command)
	case in.FilePath != "":
		if len(body) == 1 && body[0] == " Read("+in.FilePath+")" {
			return true
		}
		// An edit names the file under its title, from the run's folder.
		if len(header) != 1 {
			return false
		}
		shown := header[0]
		if !filepath.IsAbs(shown) {
			shown = filepath.Join(cwd, shown)
		}
		return shown == in.FilePath
	case in.URL != "":
		return len(body) > 0 && body[0] == " url: "+in.URL && (len(body) == 1 || strings.HasPrefix(body[1], " prompt:"))
	case in.Path != "":
		return false
	}
	// Such as an MCP tool, which the dialog names.
	parts := strings.Split(c.Name, "__")
	name := regexp.QuoteMeta(parts[len(parts)-1])
	return regexp.MustCompile(`(^|[^\w-])` + name + `($|[^\w-])`).MatchString(s.head)
}

// mayShow reports whether a dialog could be drawn for the call once the pane has
// lost whitespace: space ending a line, tabs and wraps. It never gives a dialog
// to a call; it says which calls make one that shows another ambiguous.
func mayShow(s screen, c *call, cwd string) bool {
	if shows(s, c, cwd) {
		return true
	}
	var in struct {
		Command  string `json:"command"`
		FilePath string `json:"file_path"`
		URL      string `json:"url"`
	}
	_ = json.Unmarshal(c.Input, &in)
	header, body, _ := dialogContext(s)
	switch {
	case in.Command != "":
		var unbarred []string
		for _, line := range body {
			unbarred = append(unbarred, strings.TrimPrefix(line, " │"))
		}
		return squash(strings.Join(unbarred, "")) == squash(in.Command)
	case in.FilePath != "":
		if squash(strings.Join(body, "")) == squash("Read("+in.FilePath+")") {
			return true
		}
		shown := squash(strings.Join(header, ""))
		rel, err := filepath.Rel(cwd, in.FilePath)
		return shown == squash(in.FilePath) || err == nil && shown == squash(rel)
	case in.URL != "":
		if i := slices.IndexFunc(body, func(l string) bool { return strings.HasPrefix(l, " prompt:") }); i >= 0 {
			body = body[:i]
		}
		return squash(strings.Join(body, "")) == squash("url:"+in.URL)
	}
	return false
}

// isPlanDialog goes by what is next to the options: a long plan pushes the title
// off the screen.
func isPlanDialog(s screen) bool {
	return strings.Contains(s.text, "Exit plan mode?") ||
		strings.Contains(s.text, "Would you like to proceed?") && slices.Contains(labels(s), "Tell Claude what to change")
}

func labels(s screen) (out []string) {
	for _, r := range s.rows {
		out = append(out, r.label)
	}
	return out
}

func permission(c *call, options []string) map[string]any {
	list := []map[string]string{}
	for _, label := range options {
		list = append(list, map[string]string{"label": label})
	}
	payload := map[string]any{"id": c.ID, "type": "permission", "title": c.Name, "options": list}
	if s := subject(c); s != "" {
		payload["command"] = s
	}
	return payload
}

// activeQuestion is the one a question page shows, or -1.
func activeQuestion(s screen, all []question) int {
	head := squash(s.head)
	found := -1
	for i, q := range all {
		text := squash(q.Question)
		if strings.HasSuffix(head, text) && (found < 0 || len(text) > len(squash(all[found].Question))) {
			found = i
		}
	}
	return found
}

// owner names the recorded request a dialog on screen belongs to. A permission
// is recorded here, with the choices the dialog offers, once it is on screen.
func (o *observation) owner(s screen) string {
	if s.kind == choiceScreen && !isPlanDialog(s) {
		return o.permissionOwner(s)
	}
	for _, c := range o.st.Calls {
		switch {
		case s.kind == questionScreen && c.Name == askTool:
			if activeQuestion(s, questions(c.Input)) >= 0 {
				return c.ID
			}
		case s.kind == reviewScreen && c.Name == askTool:
			return c.ID
		case s.kind == choiceScreen && c.Name == planTool:
			if isPlanDialog(s) {
				o.offerPlan(c, labels(s))
				return c.ID
			}
		}
	}
	return ""
}

// competes reports whether the call at i may be the one on screen in place of
// the asked call at owner: it was asked about too, the transcript holds it, or it
// was recorded later and its own hook may still be on the way.
func competes(calls []*call, i, owner int) bool {
	c := calls[i]
	return c.Name != askTool && c.Name != planTool && (c.Asked || c.Listed || i > owner)
}

// permissionOwner is the one waiting call a permission dialog shows. When another
// could be drawn the same, nothing says which it asks about, and none is offered.
func (o *observation) permissionOwner(s screen) string {
	var found, possible []*call
	owner := 0
	for i, c := range o.st.Calls {
		if c.Asked && c.Name != askTool && c.Name != planTool && shows(s, c, o.run.Spec.Cwd) {
			found, owner = append(found, c), i
		}
	}
	for i, c := range o.st.Calls {
		if competes(o.st.Calls, i, owner) && mayShow(s, c, o.run.Spec.Cwd) {
			possible = append(possible, c)
		}
	}
	if len(found) == 0 {
		return ""
	}
	if len(possible) > 1 {
		o.emit("ambiguous:"+possible[len(possible)-1].ID, "notice", map[string]string{"text": "Claude Code's permission dialog could be " +
			"for more than one tool call. Answer it in the terminal."})
		return ""
	}
	c := found[0]
	if options := labels(s); !slices.Equal(options, c.Shown) {
		c.Shown = options
		sum := sha256.Sum256([]byte(strings.Join(options, "\x00")))
		o.emit(fmt.Sprintf("request:%s:%x", c.ID, sum[:6]), runs.EventRequest, permission(c, options))
	}
	return c.ID
}

// waiting is what Respond knows of permissions: the calls without a result,
// asked about or not, and how far the transcript and hooks had been read.
type waiting struct {
	Calls  []*call  `json:"calls"`
	Hooks  []string `json:"hooks"`
	Offset int64    `json:"offset"`
}

func (o *observation) noteWaiting() error {
	now := waiting{Hooks: o.hooks, Offset: o.st.Offset}
	for _, c := range o.st.Calls {
		if c.Name != askTool && c.Name != planTool {
			now.Calls = append(now.Calls, &call{ID: c.ID, Name: c.Name, Input: c.Input, Agent: c.Agent, Asked: c.Asked, Listed: c.Listed})
		}
	}
	b, err := json.Marshal(now)
	if err != nil || string(b) == o.a.lastNote(o.run, "waiting") {
		return err
	}
	return o.a.note(o.run, "waiting", string(b))
}

// hookFile is one hook's input.
type hookFile struct {
	file      string
	modified  int64
	Session   string          `json:"session_id"`
	Event     string          `json:"hook_event_name"`
	Tool      string          `json:"tool_name"`
	Input     json.RawMessage `json:"tool_input"`
	ToolUseID string          `json:"tool_use_id"`
	Response  json.RawMessage `json:"tool_response"`
	Error     string          `json:"error"`
	Message   string          `json:"last_assistant_message"`
	Path      string          `json:"transcript_path"`
	Agent     string          `json:"agent_id"`
}

func (a *Adapter) readHooks(run runs.Run) (out []hookFile, err error) {
	entries, err := os.ReadDir(a.hooks(run))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	session := a.sessionID(run)
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join(a.hooks(run), e.Name()))
		if err != nil {
			continue
		}
		h := hookFile{file: e.Name(), modified: info.ModTime().UnixNano()}
		if json.Unmarshal(b, &h) != nil || h.Session != session {
			h = hookFile{file: e.Name()}
		}
		out = append(out, h)
	}
	slices.SortFunc(out, func(x, y hookFile) int {
		return cmp.Or(cmp.Compare(x.modified, y.modified), cmp.Compare(x.file, y.file))
	})
	return out, err
}

func (o *observation) hook(h hookFile) error {
	switch h.Event {
	case "UserPromptSubmit":
		o.st.Failed = false
		o.status("hook:"+h.file, "working", "")
	case "PermissionRequest":
		if h.Tool == askTool || h.Tool == planTool {
			return nil
		}
		// Several identical calls not yet asked about are all marked: nothing
		// says which this is, so none of them is offered.
		claimed := false
		for _, c := range o.st.Calls {
			if !c.Asked && c.is(h.Agent, h.Tool, h.Input) {
				c.Asked, claimed = true, true
			}
		}
		if claimed {
			return nil
		}
		// A request of its own, even beside an identical one already asked
		// about. Named for this hook, not for what it asks.
		sum := sha256.Sum256(fmt.Appendf(nil, "%s\x00%d", h.file, h.modified))
		id := fmt.Sprintf("%s%x", temporary, sum[:8])
		o.st.Calls = append(o.st.Calls, &call{ID: id, Agent: h.Agent, Name: h.Tool, Input: h.Input, Asked: true, Temporary: true})
		// Noted before the request can be answered, for Respond.
		return o.a.note(o.run, "pending", occurrence{ID: id, Agent: h.Agent, Tool: h.Tool, Input: h.Input, Offset: o.st.Offset, Hooks: o.hooks})
	case "PostToolUse", "PostToolUseFailure":
		// The transcript says more, but has nothing of a subagent's calls.
		if h.Agent != "" {
			o.finished(h.ToolUseID, h.Response, h.Error != "", h.Error)
		}
	case "Stop":
		o.st.Stopped, o.st.Failed = true, false
		o.status("hook:"+h.file, "idle", "")
	case "StopFailure":
		o.st.Failed = true
		o.status("hook:"+h.file, "idle", cmp.Or(h.Message, h.Error, "The turn failed."))
	}
	return nil
}

// temporary starts the ID of a request whose tool-use ID is not known yet.
const temporary = "pending-"

// occurrence is where a temporary request began: what was recorded by then is
// of earlier calls.
type occurrence struct {
	ID     string          `json:"id"`
	Agent  string          `json:"agent,omitempty"`
	Tool   string          `json:"tool"`
	Input  json.RawMessage `json:"input"`
	Offset int64           `json:"offset"`
	Hooks  []string        `json:"hooks"`
}

// canonical follows a request to its tool-use ID, which is empty while none is
// recorded. sole reports that nothing recorded could be another occurrence of
// the same call. Any other ID is its own.
func (a *Adapter) canonical(run runs.Run, id string) (real string, sole bool) {
	if !strings.HasPrefix(id, temporary) {
		return id, true
	}
	all, _ := a.notes(run, "pending")
	var from occurrence
	if !slices.ContainsFunc(all, func(raw json.RawMessage) bool {
		return json.Unmarshal(raw, &from) == nil && from.ID == id
	}) {
		return "", false
	}
	sole = true
	found := func(other string) {
		if real == "" {
			real = other
		}
		sole = sole && other == real
	}
	same := func(tool string, input json.RawMessage) bool { return tool == from.Tool && sameJSON(input, from.Input) }
	hooks, err := a.readHooks(run)
	if err != nil {
		return "", false
	}
	// The transcript holds only the session's own calls.
	if path := a.transcriptPath(run, hooks); path != "" && from.Agent == "" {
		b, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) || int64(len(b)) < from.Offset {
			return "", false
		}
		for _, b := range toolUses(b[from.Offset:]) {
			if same(b.Name, b.Input) {
				found(b.ID)
			}
		}
	}
	asked := false
	for _, h := range hooks {
		switch {
		case slices.Contains(from.Hooks, h.file) || h.Agent != from.Agent || !same(h.Tool, h.Input):
		case h.ToolUseID != "":
			found(h.ToolUseID)
		case h.Event == "PermissionRequest":
			asked = true
		}
	}
	return real, sole && !asked
}

// toolUses returns the session's tool calls in lines of its transcript.
func toolUses(b []byte) (out []block) {
	for line := range bytes.Lines(b) {
		var e entry
		var blocks []block
		if json.Unmarshal(line, &e) != nil || e.Sidechain || e.Type != "assistant" ||
			json.Unmarshal(e.Message.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			if b.Type == "tool_use" {
				out = append(out, b)
			}
		}
	}
	return out
}

// transcriptPath finds the session's transcript, as hooks name it or by ID.
func (a *Adapter) transcriptPath(run runs.Run, hooks []hookFile) string {
	name := a.sessionID(run) + ".jsonl"
	for _, h := range hooks {
		if h.Path != "" && filepath.Base(h.Path) == name {
			return h.Path
		}
	}
	found, _ := filepath.Glob(filepath.Join(a.opts.Config, "projects", "*", name))
	if len(found) > 0 {
		return found[0]
	}
	return a.lastNote(run, "transcript")
}

// maxRead bounds one look at the transcript.
const maxRead = 8 << 20

type entry struct {
	Type      string          `json:"type"`
	Subtype   string          `json:"subtype"`
	UUID      string          `json:"uuid"`
	Meta      bool            `json:"isMeta"`
	Sidechain bool            `json:"isSidechain"`
	Compact   bool            `json:"isCompactSummary"`
	APIError  bool            `json:"isApiErrorMessage"`
	Result    json.RawMessage `json:"toolUseResult"`
	// Who wrote a user record, and how it was entered.
	Origin struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	Source string `json:"promptSource"`
	// Forked is set on an entry a fork copied from its source session.
	Forked  json.RawMessage `json:"forkedFrom"`
	Message struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// output is a tool result's content as text.
func (b block) output() (out string) {
	if json.Unmarshal(b.Content, &out) != nil {
		out = string(b.Content)
	}
	return out
}

func (o *observation) transcript(hooks []hookFile) error {
	path := o.a.transcriptPath(o.run, hooks)
	if path == "" {
		return nil
	}
	if o.a.lastNote(o.run, "transcript") != path {
		if err := o.a.note(o.run, "transcript", path); err != nil {
			return err
		}
	}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(o.st.Offset, io.SeekStart); err != nil {
		return err
	}
	b, err := io.ReadAll(io.LimitReader(f, maxRead))
	if err != nil {
		return err
	}
	// A line still being written is read next time.
	end := bytes.LastIndexByte(b, '\n')
	if end < 0 {
		if len(b) == maxRead {
			o.st.Offset += maxRead
		}
		return nil
	}
	sent, err := o.a.notes(o.run, "sent")
	if err != nil {
		return err
	}
	// A fork's transcript starts with its source's. That is already archived
	// under the source, and never to be read as this run's own.
	var inherited map[string]bool
	if from := o.a.forkedFrom(o.run); from != "" {
		if inherited, err = o.a.historic(from); err != nil {
			return err
		}
	}
	for line := range bytes.Lines(b[:end+1]) {
		var e entry
		if json.Unmarshal(line, &e) == nil && !inherited[e.UUID] && (len(e.Forked) == 0 || string(e.Forked) == "null") {
			o.entry(e, sent)
		}
		o.st.Offset += int64(len(line))
	}
	return nil
}

func (o *observation) entry(e entry, sent []json.RawMessage) {
	if e.Sidechain || e.UUID == "" {
		return
	}
	if e.Type == "system" && e.Subtype == "turn_duration" {
		o.status("turn:"+e.UUID, "idle", "")
		return
	}
	if e.Type != "user" && e.Type != "assistant" || e.Meta || e.Compact {
		return
	}
	var blocks []block
	var text string
	if json.Unmarshal(e.Message.Content, &text) == nil {
		blocks = []block{{Type: "text", Text: text}}
	} else if json.Unmarshal(e.Message.Content, &blocks) != nil {
		return
	}
	var said []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			said = append(said, b.Text)
		case "image":
			said = append(said, "[image]")
		case "tool_use":
			o.called(b.ID, "", b.Name, b.Input)
			if c := o.st.find(b.ID); c != nil {
				c.Listed = true
			}
			if b.Name != askTool && b.Name != planTool {
				o.emit("call:"+b.ID, "tool_call", map[string]any{"id": b.ID, "name": b.Name, "input": b.Input})
			}
		case "tool_result":
			output := b.output()
			c := o.st.find(b.ToolUseID)
			if c == nil || c.Name != askTool && c.Name != planTool {
				var content any = output
				if len(b.Content) > 0 && b.Content[0] == '[' {
					content = b.Content
				}
				o.emit("result:"+b.ToolUseID, "tool_result", map[string]any{"id": b.ToolUseID, "output": content, "error": b.IsError})
			}
			o.finished(b.ToolUseID, e.Result, b.IsError, output)
		}
	}
	if len(said) == 0 {
		return
	}
	all := strings.Join(said, "\n")
	if e.Type == "assistant" {
		if e.APIError {
			o.emit("message:"+e.UUID, "notice", map[string]string{"text": all})
			// The hooks can be read before the lines of their turn. A failed turn
			// writes no turn_duration, so report it over again here, after the
			// message it was given: the next one waits for that.
			if o.st.Failed {
				o.st.Failed = false
				o.status("failed:"+e.UUID, "idle", "")
			}
			return
		}
		if strings.TrimSpace(all) != "" {
			o.emit("message:"+e.UUID, "message", map[string]any{"id": e.UUID, "role": "assistant", "text": all})
		}
		return
	}
	if e.Origin.Kind == "task-notification" {
		return
	}
	// Typed text is the user's own, whatever it looks like.
	typedIn := e.Source == "typed"
	if !typedIn && strings.HasPrefix(all, "[Request interrupted by user") {
		o.emit("message:"+e.UUID, "notice", map[string]string{"text": "Interrupted"})
		o.closeCalls("interrupted")
		o.status("turn:"+e.UUID, "idle", "")
		return
	}
	shown, ok := userText(all, typedIn)
	if !ok {
		return
	}
	record := o.emit("message:"+e.UUID, "message", map[string]any{"id": e.UUID, "role": "user", "text": shown})
	// The latest send of exactly this text is the one the transcript shows.
	for i := len(sent) - 1; i >= 0; i-- {
		var wire string
		if json.Unmarshal(sent[i], &wire) == nil && wire == shown {
			record.Accepts = wire
			break
		}
	}
}

var (
	pasted = regexp.MustCompile(`(?s)<pasted_content id="[^"]*">\n(.*?)\n?</pasted_content id="[^"]*">`)
	ran    = regexp.MustCompile(`(?s)<command-name>(.*?)</command-name>.*?<command-args>(.*?)</command-args>`)
)

// userText is what the user typed, from how the transcript stores it. It reports
// false for what Claude Code wrote itself. Markup in text recorded as typed is
// left as it is.
func userText(s string, typedIn bool) (string, bool) {
	if !typedIn {
		if m := ran.FindStringSubmatch(s); m != nil {
			return strings.TrimSpace(m[1] + " " + m[2]), true
		}
		if strings.HasPrefix(s, "<local-command-") || strings.HasPrefix(s, "<task-notification>") {
			return "", false
		}
	}
	// A message that is one folded paste is kept to the letter.
	if m := pasted.FindStringSubmatchIndex(s); m != nil && strings.Trim(s[:m[0]]+s[m[1]:], "\n") == "" {
		s = s[m[2]:m[3]]
	} else if m != nil {
		s = strings.Trim(pasted.ReplaceAllString(s, "$1"), "\n")
	}
	return s, strings.TrimSpace(s) != ""
}

// closeCalls resolves every request still waiting when a turn is stopped.
func (o *observation) closeCalls(outcome string) {
	for _, c := range o.st.Calls {
		if c.Name == askTool || c.Name == planTool || c.Shown != nil {
			o.emit("resolved:"+c.ID, runs.EventResolved, map[string]any{"id": c.ID, "outcome": outcome})
		}
	}
	o.st.Calls = nil
}

// rejection is the result Claude Code records for a call the user refused.
const rejection = "User rejected tool use"

// planResult reads how a plan was decided. problem is set when it failed for
// another reason than the user declining it.
func planResult(result json.RawMessage, failed bool, output string) (outcome, problem string) {
	if !failed {
		return "approved", ""
	}
	var reason string
	_ = json.Unmarshal(result, &reason)
	if reason == rejection {
		return "declined", ""
	}
	return "declined", cmp.Or(reason, output, "The plan decision failed.")
}

// allowed resolves the requests Respond saw Claude Code take while their tools
// have no result. Such a call waits for nothing, so no dialog is its own. A note
// is of one occurrence: the call it names, or the one that took over its
// temporary ID. A later call with the same input is never it.
func (o *observation) allowed() error {
	all, err := o.a.notes(o.run, "allowed")
	if err != nil {
		return err
	}
	for _, raw := range all {
		var id string
		if json.Unmarshal(raw, &id) != nil || id == "" {
			continue
		}
		i := slices.IndexFunc(o.st.Calls, func(c *call) bool { return c.ID == id || c.Was == id })
		if i < 0 {
			continue
		}
		c := o.st.Calls[i]
		o.done(c)
		o.emit("resolved:"+c.ID, runs.EventResolved, map[string]any{"id": c.ID, "outcome": "allowed"})
	}
	return nil
}

// done forgets a call that waits for nothing more.
func (o *observation) done(c *call) {
	o.st.Done = append(o.st.Done, c.ID)
	o.st.Done = o.st.Done[max(0, len(o.st.Done)-200):]
	o.st.Calls = slices.DeleteFunc(o.st.Calls, func(x *call) bool { return x == c })
}

// finished resolves the request of a call that now has a result.
func (o *observation) finished(id string, result json.RawMessage, failed bool, output string) {
	c := o.st.find(id)
	if c == nil {
		return
	}
	o.done(c)
	var reason string
	_ = json.Unmarshal(result, &reason)
	rejected := reason == rejection
	payload := map[string]any{"id": id}
	switch {
	case c.Name == askTool:
		o.a.answered(o.run, c, payload, result, rejected, failed, output)
	case c.Name == planTool:
		outcome, problem := planResult(result, failed, output)
		payload["outcome"] = outcome
		if problem != "" {
			payload["error"] = problem
		}
	case c.Asked:
		payload["outcome"] = "allowed"
		if rejected {
			payload["outcome"] = "denied"
		}
		// A request never shown still resolves harmlessly.
	default:
		return
	}
	o.emit("resolved:"+id, runs.EventResolved, payload)
}
