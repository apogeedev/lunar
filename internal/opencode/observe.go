package opencode

// Reading a run: the session's messages are polled and are the record of truth;
// the server's event stream adds the text of a reply while it is written, and
// how a request was answered. Both are matched by message and part ID.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

type option struct {
	ID          string `json:"id,omitempty"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type question struct {
	Question string   `json:"question"`
	Header   string   `json:"header"`
	Options  []option `json:"options"`
	Multiple bool     `json:"multiple"`
	Custom   bool     `json:"custom"`
}

// requestPayload is the request event of a permission or question.
type requestPayload struct {
	ID      string `json:"id"`
	Session string `json:"session"`
	Type    string `json:"type"`
	Title   string `json:"title,omitempty"`
	Command string `json:"command,omitempty"`
	// Options are a permission's offered actions; ID is the outcome to send.
	Options   []option   `json:"options,omitempty"`
	Always    []string   `json:"always,omitempty"`
	Questions []question `json:"questions,omitempty"`
}

type resolvedPayload struct {
	ID      string         `json:"id"`
	Outcome string         `json:"outcome,omitempty"`
	Answers []launch.Reply `json:"answers,omitempty"`
	// Error says why what the runtime was told cannot be confirmed.
	Error string `json:"error,omitempty"`
}

type pendingRequest struct {
	payload requestPayload
	call    string
}

type apiError struct {
	Name string `json:"name"`
	Data struct {
		Message string `json:"message"`
	} `json:"data"`
}

// text describes an error without the response it may carry.
func (e apiError) text() string {
	if e.Name == "MessageAbortedError" {
		return "Interrupted."
	}
	if e.Data.Message == "" {
		return "OpenCode reported " + e.Name + "."
	}
	return e.Name + ": " + e.Data.Message
}

type message struct {
	Info struct {
		ID   string `json:"id"`
		Role string `json:"role"`
		Time struct {
			Created   int64 `json:"created"`
			Completed int64 `json:"completed"`
		} `json:"time"`
		Error *apiError `json:"error"`
	} `json:"info"`
	Parts []part `json:"parts"`
}

type part struct {
	ID        string `json:"id"`
	MessageID string `json:"messageID"`
	SessionID string `json:"sessionID"`
	Type      string `json:"type"`
	Text      string `json:"text"`
	Synthetic bool   `json:"synthetic"`
	Time      *struct {
		End int64 `json:"end"`
	} `json:"time"`
	CallID string `json:"callID"`
	Tool   string `json:"tool"`
	State  struct {
		Status   string          `json:"status"`
		Input    json.RawMessage `json:"input"`
		Output   string          `json:"output"`
		Error    string          `json:"error"`
		Metadata struct {
			Answers [][]string `json:"answers"`
		} `json:"metadata"`
	} `json:"state"`
}

// liveRun is what is held in memory of a run being watched.
type liveRun struct {
	mu sync.Mutex
	// cancel ends the event stream; nil while there is none.
	cancel context.CancelFunc
	// text is the reply parts seen from their start on this stream.
	text     map[string]string
	outcomes map[string]resolvedPayload
	failure  string

	// The rest is only touched by calls for the run, which never overlap.

	// stored are the source keys known to be in the run's record; sent are
	// those returned with the cursor mark, stored once it comes back.
	stored, sent map[string]bool
	mark         string
	owned        map[string]bool
	// refused are the permissions YOLO could not approve.
	refused map[string]bool
	// retries counts the provider retries, so that work resuming after one is
	// recorded again.
	retries int
	// exports counts the failed readings of the ended run's session.
	exports int
}

func newLiveRun() *liveRun {
	return &liveRun{text: map[string]string{}, outcomes: map[string]resolvedPayload{},
		stored: map[string]bool{}, owned: map[string]bool{}, refused: map[string]bool{}}
}

func (l *liveRun) stop() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cancel != nil {
		l.cancel()
	}
}

func (l *liveRun) setOutcome(r resolvedPayload) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.outcomes[r.ID] = r
}

// listen follows the server's events until the stream or the run ends. It
// returns once subscribed, so that nothing sent afterwards is missed.
func (l *liveRun) listen(srv *Server, session string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, "GET", srv.base+"/event", nil)
	if err != nil {
		cancel()
		return
	}
	req.SetBasicAuth(srv.user, srv.pass)
	// Only the wait for the response is bounded; the stream itself is not.
	timer := time.AfterFunc(pollBound, cancel)
	resp, err := srv.client.Do(req)
	if !timer.Stop() || err != nil || resp.StatusCode != http.StatusOK {
		if err == nil {
			resp.Body.Close()
		}
		cancel()
		return
	}
	l.cancel = cancel
	go func() {
		defer resp.Body.Close()
		lines := bufio.NewReader(resp.Body)
		for {
			line, err := lines.ReadString('\n')
			if data, ok := strings.CutPrefix(line, "data:"); ok {
				l.event(session, []byte(data))
			}
			if err != nil {
				break
			}
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		cancel()
		// Deltas missed from here on would leave holes.
		l.cancel, l.text = nil, map[string]string{}
	}()
}

func (l *liveRun) event(session string, data []byte) {
	var ev struct {
		Type       string `json:"type"`
		Properties struct {
			SessionID string     `json:"sessionID"`
			RequestID string     `json:"requestID"`
			PartID    string     `json:"partID"`
			Field     string     `json:"field"`
			Delta     string     `json:"delta"`
			Reply     string     `json:"reply"`
			Part      *part      `json:"part"`
			Error     *apiError  `json:"error"`
			Answers   [][]string `json:"answers"`
		} `json:"properties"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return
	}
	p := ev.Properties
	l.mu.Lock()
	defer l.mu.Unlock()
	switch ev.Type {
	case "permission.replied":
		l.outcomes[p.RequestID] = resolvedPayload{ID: p.RequestID, Outcome: p.Reply}
	case "question.rejected":
		l.outcomes[p.RequestID] = resolvedPayload{ID: p.RequestID, Outcome: "rejected"}
	case "message.part.updated":
		if p.Part != nil && p.Part.SessionID == session && p.Part.Type == "text" {
			if p.Part.Text == "" {
				l.text[p.Part.ID] = ""
			} else if p.Part.Time != nil && p.Part.Time.End != 0 {
				delete(l.text, p.Part.ID)
			}
		}
	case "message.part.delta":
		if text, ok := l.text[p.PartID]; ok && p.SessionID == session && p.Field == "text" {
			l.text[p.PartID] = text + p.Delta
		}
	case "session.error":
		if p.SessionID == session && p.Error != nil {
			l.failure = p.Error.text()
		}
	}
}

// owns reports whether a session is the run's own or one of its subagents'.
func (s *Server) owns(ctx context.Context, root, session string, l *liveRun) (bool, error) {
	chain := []string{}
	for id := session; id != ""; {
		if id == root {
			for _, c := range chain {
				l.owned[c] = true
			}
			return true, nil
		}
		if owned, known := l.owned[id]; known {
			return owned, nil
		}
		if len(chain) > 16 {
			break
		}
		chain = append(chain, id)
		var info struct {
			ParentID string `json:"parentID"`
		}
		if err := s.callFor(ctx, pollBound, "GET", "/session/"+id, nil, &info); err != nil {
			return false, err
		}
		id = info.ParentID
	}
	for _, c := range chain {
		l.owned[c] = false
	}
	return false, nil
}

// pending lists the permissions and questions waiting in the run's sessions.
func (s *Server) pending(ctx context.Context, root string, l *liveRun) ([]pendingRequest, error) {
	type tool struct {
		CallID string `json:"callID"`
	}
	var permissions []struct {
		ID         string   `json:"id"`
		SessionID  string   `json:"sessionID"`
		Permission string   `json:"permission"`
		Patterns   []string `json:"patterns"`
		Metadata   struct {
			Command string `json:"command"`
			Path    string `json:"filepath"`
		} `json:"metadata"`
		Always []string `json:"always"`
		Tool   tool     `json:"tool"`
	}
	var questions []struct {
		ID        string `json:"id"`
		SessionID string `json:"sessionID"`
		Questions []struct {
			question
			Custom *bool `json:"custom"`
		} `json:"questions"`
		Tool tool `json:"tool"`
	}
	if err := s.callFor(ctx, pollBound, "GET", "/permission", nil, &permissions); err != nil {
		return nil, err
	}
	if err := s.callFor(ctx, pollBound, "GET", "/question", nil, &questions); err != nil {
		return nil, err
	}
	var out []pendingRequest
	for _, p := range permissions {
		if ok, err := s.owns(ctx, root, p.SessionID, l); err != nil {
			return nil, err
		} else if !ok {
			continue
		}
		command := p.Metadata.Command
		if command == "" {
			command = p.Metadata.Path
		}
		if command == "" {
			command = strings.Join(p.Patterns, "\n")
		}
		options := []option{{ID: "once", Label: "Allow once"}}
		if len(p.Always) > 0 {
			options = append(options, option{ID: "always", Label: "Always allow",
				Description: strings.Join(p.Always, ", ")})
		}
		options = append(options, option{ID: "reject", Label: "Reject"})
		out = append(out, pendingRequest{call: p.Tool.CallID, payload: requestPayload{ID: p.ID, Session: p.SessionID,
			Type: "permission", Title: p.Permission, Command: command, Options: options, Always: p.Always}})
	}
	for _, q := range questions {
		if ok, err := s.owns(ctx, root, q.SessionID, l); err != nil {
			return nil, err
		} else if !ok {
			continue
		}
		req := requestPayload{ID: q.ID, Session: q.SessionID, Type: "question"}
		for _, asked := range q.Questions {
			// OpenCode offers a custom answer unless told not to.
			asked.question.Custom = asked.Custom == nil || *asked.Custom
			req.Questions = append(req.Questions, asked.question)
		}
		out = append(out, pendingRequest{call: q.Tool.CallID, payload: req})
	}
	return out, nil
}

// cursor is what Observe needs again after a restart.
type cursor struct {
	N int `json:"n"`
	// Open are the requests recorded and not yet resolved, oldest first.
	Open []openRequest `json:"open,omitempty"`
	// Closing are the questions no longer pending whose tool call has yet to
	// finish.
	Closing []openRequest `json:"closing,omitempty"`
}

type openRequest struct {
	ID        string     `json:"id"`
	Session   string     `json:"session,omitempty"`
	Call      string     `json:"call,omitempty"`
	Questions []question `json:"questions,omitempty"`
	// Told means the server's acknowledged answer is recorded, and only a
	// result contradicting it is still to be.
	Told bool `json:"told,omitempty"`
}

// batch collects the records not yet in a run's record.
type batch struct {
	l       *liveRun
	records []launch.Record
	err     error
}

func (b *batch) add(key, kind string, payload any, accepts string) {
	if b.l.stored[key] {
		return
	}
	raw, err := json.Marshal(payload)
	b.err = errors.Join(b.err, err)
	b.records = append(b.records, launch.Record{SourceKey: key, Kind: kind, Payload: raw, Accepts: accepts})
}

// decided is how a request ended, as far as is known without the server: by
// Lunar's acknowledged decision, or else by what the event stream said.
func (l *liveRun) decided(st runState, id string) (resolvedPayload, bool) {
	if sent := st.Sent[id]; sent.Confirmed {
		return resolvedPayload{ID: id, Outcome: sent.Outcome, Answers: sent.Answers}, true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	result := l.outcomes[id]
	return result, result.Outcome != ""
}

const (
	exportBound = 10 * time.Second
	exportTries = 3
)

// storage is the environment by which OpenCode finds the sessions of a run's
// server, as servePass noted it. A run from before that was noted has none, and
// is looked for where Lunar's own environment says.
func (a *Adapter) storage(runID string) []string {
	noted, err := os.ReadFile(filepath.Join(a.runDir(runID), "storage"))
	values := strings.Split(string(noted), "\x00")
	if err != nil || len(values) != 4 {
		return nil
	}
	// To OpenCode an empty value is an unset one.
	env := []string{"OPENCODE_DB=" + values[1], "OPENCODE_DISABLE_CHANNEL_DB=" + values[2]}
	if values[0] != "" {
		env = append(env, "XDG_DATA_HOME="+values[0])
	}
	return env
}

// export reads a session's messages from OpenCode's own storage, which needs no
// server. It runs outside the project and without the user's plugins.
func (a *Adapter) export(ctx context.Context, runID, session string) ([]message, error) {
	return exportTo(ctx, a, a.runDir(runID), a.storage(runID), session)
}

// exportTo is export with the scratch directory and storage given.
func exportTo(ctx context.Context, a *Adapter, dir string, storage []string, session string) ([]message, error) {
	path, err := a.executable()
	if err != nil {
		return nil, err
	}
	// A file, since OpenCode can exit before a pipe has taken all of it.
	out, err := os.CreateTemp(dir, "export-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	ctx, cancel := context.WithTimeout(ctx, exportBound)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "export", session)
	cmd.Env = append(append(Env{}.base(), "OPENCODE_PURE=1"), storage...)
	cmd.Dir = os.TempDir()
	cmd.Stdout = out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 500 * time.Millisecond
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("opencode export: %w", err)
	}
	if _, err := out.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	var stored struct {
		Messages []message `json:"messages"`
	}
	if err := json.NewDecoder(out).Decode(&stored); err != nil {
		return nil, fmt.Errorf("opencode export: %w", err)
	}
	return stored.Messages, nil
}

// final records what an ended run's server was not polled for: the rest of its
// session, and how its requests were decided. Failing to read the session is an
// error, to be tried again, until the transcript has to say so instead.
func (a *Adapter) final(ctx context.Context, seen launch.Observation, runID string, st runState, mark string) (launch.Observation, error) {
	var at cursor
	if mark != "" {
		if err := json.Unmarshal([]byte(mark), &at); err != nil {
			return seen, fmt.Errorf("opencode cursor: %w", err)
		}
	}
	if st.Session == "" {
		return seen, nil
	}
	l := a.run(runID)
	b := &batch{l: l}
	messages, err := a.export(ctx, runID, st.Session)
	if err != nil {
		// Lunar stopping says nothing about the session.
		if ctx.Err() != nil {
			return seen, err
		}
		if l.exports++; l.exports < exportTries {
			return seen, err
		}
		b.add("unread", "notice", map[string]string{"text": "Lunar could not read the end of this session from OpenCode, " +
			"so its last messages may be missing here. OpenCode may still have them, as session " + st.Session + "."}, "")
	}
	messages = st.own(messages)
	l.mu.Lock()
	for _, m := range messages {
		b.message(m)
	}
	l.mu.Unlock()
	requests(b, st, at, nil, messages, true, func(session string) ([]message, error) {
		return a.export(ctx, runID, session)
	})
	seen.Records = b.records
	return seen, b.err
}

// Observe reports a run as its server has it. The frame only matters before the
// session exists: it must show this run's server listening, which ties the port
// to the pane. An unreachable server reports nothing, and is not an error.
func (a *Adapter) Observe(ctx context.Context, run runs.Run, frame, mark string) (launch.Observation, error) {
	seen := launch.Observation{Phase: launch.Booting, Cursor: mark, RuntimeSession: run.RuntimeSession}
	st, srv, err := a.open(run.ID)
	if err != nil {
		return seen, nil
	}
	if !run.Live() {
		return a.final(ctx, seen, run.ID, st, mark)
	}
	l := a.run(run.ID)
	if st.Session == "" && st.Fork != "" {
		if !strings.Contains(frame, "listening on "+srv.base) {
			return seen, nil
		}
		if st, err = a.fork(ctx, run, st, srv); err != nil || st.Session == "" {
			return seen, err
		}
	}
	if st.Session != "" && st.Fork != "" && !st.Snapped {
		// Not ready until what was copied is known, so that none of it is
		// taken for the run's own.
		seen.RuntimeSession = st.Session
		var ok bool
		if st, ok, err = a.snapshot(ctx, run, st, srv); err != nil || !ok {
			return seen, err
		}
	}
	if st.Session == "" {
		if !strings.Contains(frame, "listening on "+srv.base) {
			return seen, nil
		}
		var created struct {
			ID string `json:"id"`
		}
		if err := srv.callFor(ctx, pollBound, "POST", "/session", struct{}{}, &created); err != nil || created.ID == "" {
			return seen, nil
		}
		st.Session = created.ID
		if err := a.save(run.ID, st); err != nil {
			return seen, err
		}
	}
	seen.RuntimeSession = st.Session
	l.listen(srv, st.Session)

	// Status comes first: once idle, the messages read after it are final.
	var statuses map[string]struct {
		Type    string `json:"type"`
		Attempt int    `json:"attempt"`
		Message string `json:"message"`
	}
	var messages []message
	if srv.callFor(ctx, pollBound, "GET", "/session/status", nil, &statuses) != nil ||
		srv.callFor(ctx, pollBound, "GET", "/session/"+st.Session+"/message", nil, &messages) != nil {
		return seen, nil
	}
	messages = st.own(messages)
	pending, err := srv.pending(ctx, st.Session, l)
	if err != nil {
		return seen, nil
	}

	var at cursor
	if mark != "" {
		if err := json.Unmarshal([]byte(mark), &at); err != nil {
			return seen, fmt.Errorf("opencode cursor: %w", err)
		}
	}
	if mark != "" && mark == l.mark {
		for key := range l.sent {
			l.stored[key] = true
		}
	}
	l.sent, l.mark = nil, ""
	b := &batch{l: l}

	l.mu.Lock()
	for _, m := range messages {
		b.message(m)
	}
	failure := l.failure
	l.mu.Unlock()

	open, closing := requests(b, st, at, pending, messages, false, func(session string) (list []message, err error) {
		err = srv.callFor(ctx, pollBound, "GET", "/session/"+session+"/message", nil, &list)
		return list, err
	})

	status := statuses[st.Session]
	var user string
	for _, m := range messages {
		if m.Info.Role == "user" {
			user = m.Info.ID
		}
	}
	switch {
	case len(messages) == 0:
	case status.Type == "retry":
		l.retries = max(l.retries, status.Attempt)
		b.add(fmt.Sprintf("retry:%s:%d", user, status.Attempt), runs.EventStatus,
			map[string]any{"state": "working", "stalled": true, "error": status.Message}, "")
	case status.Type == "busy":
		b.add(fmt.Sprintf("working:%s:%d", user, l.retries), runs.EventStatus, map[string]string{"state": "working"}, "")
	default:
		last := messages[len(messages)-1].Info
		switch {
		case last.Role == "assistant" && (last.Time.Completed != 0 || last.Error != nil):
			b.add("idle:"+last.ID, runs.EventStatus, map[string]string{"state": "idle"}, "")
		case time.Since(time.UnixMilli(last.Time.Created)) > a.quiet:
			// The turn ended without a reply, as an early abort or failure does.
			payload := map[string]string{"state": "idle"}
			if failure != "" {
				payload["error"] = failure
			}
			b.add("idle:"+last.ID, runs.EventStatus, payload, "")
		}
	}
	if b.err != nil {
		return seen, b.err
	}

	next := cursor{N: at.N, Open: open, Closing: closing}
	if len(b.records) > 0 {
		next.N++
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return seen, err
	}
	seen.Cursor, seen.Records = string(raw), b.records
	l.mark = seen.Cursor
	l.sent = map[string]bool{}
	for _, r := range b.records {
		l.sent[r.SourceKey] = true
	}

	// Posting a turn needs no particular screen; a pending request takes only
	// a decision or an interrupt.
	seen.Phase = launch.Composer
	if len(open) > 0 {
		seen.Phase, seen.SelectorRequestID = launch.Selector, open[len(open)-1].ID
	}
	return seen, nil
}

// message adds the records of one message. The caller holds l.mu.
func (b *batch) message(m message) {
	if m.Info.Role == "user" {
		var texts []string
		for _, p := range m.Parts {
			if p.Type == "text" && !p.Synthetic {
				texts = append(texts, p.Text)
			}
		}
		if len(texts) > 0 {
			text := strings.Join(texts, "\n")
			b.add("user:"+m.Info.ID, "message", map[string]string{"id": m.Info.ID, "role": "user", "text": text}, text)
		}
		return
	}
	over := m.Info.Time.Completed != 0 || m.Info.Error != nil
	for _, p := range m.Parts {
		switch p.Type {
		case "text":
			text, partial := p.Text, !over && (p.Time == nil || p.Time.End == 0)
			if partial && len(b.l.text[p.ID]) > len(text) {
				text = b.l.text[p.ID]
			}
			if text == "" {
				continue
			}
			key := "text:" + p.ID
			if partial {
				key = fmt.Sprintf("partial:%s:%d", p.ID, len(text))
			}
			b.add(key, "message", map[string]any{"id": p.ID, "role": "assistant", "text": text, "partial": partial}, "")
		case "tool":
			status := p.State.Status
			if status == "pending" {
				continue
			}
			b.add("call:"+p.ID, "tool_call", map[string]any{"id": p.ID, "name": p.Tool, "input": p.State.Input}, "")
			switch status {
			case "completed":
				b.add("result:"+p.ID, "tool_result", map[string]any{"id": p.ID, "output": p.State.Output}, "")
			case "error":
				b.add("result:"+p.ID, "tool_result",
					map[string]any{"id": p.ID, "output": p.State.Error, "error": true}, "")
			}
		}
	}
	if m.Info.Error != nil {
		b.add("error:"+m.Info.ID, "notice", map[string]string{"text": m.Info.Error.text()}, "")
	}
}

// requests records new requests and the resolution of those that are gone. It
// returns the ones still open, and the questions whose outcome is still to come.
// It only reads: YOLO's approvals are Drive's. fetch reads another session. Of an
// ended run only the outcomes that are known are recorded.
func requests(b *batch, st runState, at cursor, pending []pendingRequest, messages []message, ended bool,
	fetch func(session string) ([]message, error)) (open, closing []openRequest) {
	// A subagent's tool calls are in its own session.
	read := map[string][]message{st.Session: messages}
	callOf := func(o openRequest) (status string, answers [][]string) {
		session := o.Session
		if session == "" {
			session = st.Session
		}
		list, ok := read[session]
		if !ok {
			// Unread, the call counts as unsettled and is read again.
			var err error
			if list, err = fetch(session); err != nil {
				return "", nil
			}
			read[session] = list
		}
		for _, m := range list {
			for _, p := range m.Parts {
				if p.Type == "tool" && p.CallID == o.Call {
					return p.State.Status, p.State.Metadata.Answers
				}
			}
		}
		return "", nil
	}
	answered := func(o openRequest, wire [][]string) resolvedPayload {
		unconfirmed := func(why string) resolvedPayload { return resolvedPayload{ID: o.ID, Error: why} }
		sent, ours := st.Sent[o.ID]
		// What was sent was validated then, and alone tells custom text from a
		// choice of the same name.
		if ours && sameAnswers(sent.Wire, wire) {
			return resolvedPayload{ID: o.ID, Outcome: "answered", Answers: sent.Answers}
		}
		given := replies(o.Questions, wire)
		// A reply that could not have been sent confirms nothing.
		if valid, _, why := questionAnswers(o.Questions, given); why != "" || !sameAnswers(valid, wire) {
			return unconfirmed("OpenCode recorded no usable answer to every question.")
		}
		if ours {
			return unconfirmed("OpenCode recorded answers that differ from those sent.")
		}
		return resolvedPayload{ID: o.ID, Outcome: "answered", Answers: given}
	}
	// settle records how a request that is gone ended, as far as can be told, and
	// reports whether there is nothing more to learn of it.
	settle := func(o *openRequest) bool {
		var status string
		var wire [][]string
		if len(o.Questions) > 0 {
			status, wire = callOf(*o)
		}
		// The end of the process fails a call too, which says nothing of the answer.
		if ended && status == "error" {
			status = ""
		}
		result, known := b.l.decided(st, o.ID)
		switch {
		case status == "completed":
			result = answered(*o, wire)
		case status == "error" && result.Outcome != "rejected":
			result = resolvedPayload{ID: o.ID, Error: "OpenCode reported an error for this question."}
		case !known && ended:
			return true
		case !known:
			// A permission has nothing more to say, unless the acknowledgment
			// of one sent from Lunar may yet come.
			if _, sent := st.Sent[o.ID]; sent || len(o.Questions) > 0 {
				return false
			}
			result = resolvedPayload{ID: o.ID, Outcome: "closed"}
		}
		finished := status == "completed" || status == "error"
		if o.Told {
			if finished && result.Error != "" {
				b.add("contradicted:"+o.ID, runs.EventResolved, result, "")
			}
			return finished
		}
		b.add("resolved:"+o.ID, runs.EventResolved, result, "")
		// An acknowledged answer can still be contradicted by its tool call.
		o.Told = o.Call != "" && len(o.Questions) > 0 && result.Outcome == "answered" && !finished
		return !o.Told
	}
	for _, o := range at.Closing {
		if !settle(&o) {
			closing = append(closing, o)
		}
	}
	for _, o := range at.Open {
		if slices.ContainsFunc(pending, func(p pendingRequest) bool { return p.payload.ID == o.ID }) {
			open = append(open, o)
			continue
		}
		if !settle(&o) {
			// Taken from the user at once; a later event completes it.
			if !o.Told {
				gone := resolvedPayload{ID: o.ID, Outcome: "closed"}
				// A reply whose acknowledgment was lost may have arrived.
				if _, sent := st.Sent[o.ID]; sent {
					gone = resolvedPayload{ID: o.ID, Error: "Lunar sent a reply, but OpenCode has not confirmed it."}
				}
				b.add("closed:"+o.ID, runs.EventResolved, gone, "")
			}
			closing = append(closing, o)
		}
	}
	for _, p := range pending {
		req := p.payload
		if slices.ContainsFunc(open, func(o openRequest) bool { return o.ID == req.ID }) {
			continue
		}
		if st.Auto && req.Type == "permission" && !b.l.refused[req.ID] {
			continue
		}
		b.add("request:"+req.ID, runs.EventRequest, req, "")
		open = append(open, openRequest{ID: req.ID, Session: req.Session, Call: p.call, Questions: req.Questions})
	}
	return open, closing
}
