package opencode

// The adapter that runs OpenCode on a card. Each run owns one `opencode serve`
// process in its pane, reached over an authenticated loopback port, and one
// session on it. Turns, decisions and interrupts go to that server's API, so
// nothing is ever typed into the pane. OpenCode has no folder trust dialog.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

const (
	serverUser = "lunar"
	// pollBound keeps a hung server from holding up a run's controller.
	pollBound = 5 * time.Second
	// servePass reads the password from a private file, which keeps it out of
	// every command line. Beside it, it notes where this server keeps its
	// sessions: the pane's environment is the tmux server's, which need not be
	// that of the Lunar that started the run, or of the one that reads its end.
	servePass = `lunar_data=${XDG_DATA_HOME:-${HOME:+$HOME/.local/share}}
case $lunar_data in
'' | /*) ;;
*) lunar_data=$PWD/$lunar_data ;;
esac
(umask 077 && printf '%s\0' "$lunar_data" "$OPENCODE_DB" "$OPENCODE_DISABLE_CHANNEL_DB" >"${1%/*}/storage")
OPENCODE_SERVER_PASSWORD=$(/bin/cat "$1") || exit 1
export OPENCODE_SERVER_PASSWORD
shift
exec "$@"`
)

// Adapter implements launch.Adapter for OpenCode.
type Adapter struct {
	// Path is the executable; looked up on PATH when empty.
	Path string

	dir  string
	port func() (int, error)
	// quiet is how long a turn that produced no reply must stay idle before it
	// counts as over: a prompt is accepted a moment before the session is busy.
	quiet time.Duration

	mu   sync.Mutex
	live map[string]*liveRun
}

var (
	_ launch.Adapter = (*Adapter)(nil)
	_ launch.Driver  = (*Adapter)(nil)
	_ launch.Briefer = (*Adapter)(nil)
	_ launch.Forker  = (*Adapter)(nil)
)

// NewAdapter keeps what it must remember of each run in a private directory
// under dir.
func NewAdapter(dir string) *Adapter {
	return &Adapter{dir: dir, port: freePort, quiet: 5 * time.Second, live: map[string]*liveRun{}}
}

// runState is what is kept of a run across a Lunar restart.
type runState struct {
	Port    int    `json:"port"`
	Session string `json:"session,omitempty"`
	System  string `json:"system"`
	// Auto is the YOLO mode captured at launch: whatever OpenCode's effective
	// rules ask about is approved once, as its own --auto does. What they deny
	// never asks, and so stays denied.
	Auto bool `json:"auto,omitempty"`
	// Sent are the decisions posted from Lunar, by request ID. They outlive a
	// restart and the server, which keeps no trace of some of them.
	Sent map[string]sentDecision `json:"sent,omitempty"`
	// Fork is the archived session this run's own session is a fork of. The
	// fork is made by the run's server once it listens, and never by guessing.
	Fork string `json:"fork,omitempty"`
	// Inherited are the IDs of the messages the fork copied from Fork. They are
	// not this run's: they are never recorded again, nor taken for its turns.
	// Snapped says Inherited is complete; until then the run is not ready.
	Inherited []string `json:"inherited,omitempty"`
	Snapped   bool     `json:"snapped,omitempty"`
}

type sentDecision struct {
	Outcome string `json:"outcome"`
	// Wire and Answers are a question's reply as posted and as given. OpenCode
	// keeps only flat strings, which cannot tell custom text from a choice.
	Wire    [][]string     `json:"wire,omitempty"`
	Answers []launch.Reply `json:"answers,omitempty"`
	// Confirmed means the server acknowledged the decision.
	Confirmed bool `json:"confirmed,omitempty"`
}

func (st *runState) keep(id string, d sentDecision) {
	if st.Sent == nil {
		st.Sent = map[string]sentDecision{}
	}
	st.Sent[id] = d
}

func (a *Adapter) runDir(id string) string { return filepath.Join(a.dir, id) }

func (a *Adapter) save(id string, st runState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	path := filepath.Join(a.runDir(id), "state.json")
	if err := os.WriteFile(path+".new", b, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}

// open reads a run's state and returns a client of its server.
func (a *Adapter) open(id string) (runState, *Server, error) {
	var st runState
	b, err := os.ReadFile(filepath.Join(a.runDir(id), "state.json"))
	if err != nil {
		return st, nil, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, nil, err
	}
	pass, err := os.ReadFile(filepath.Join(a.runDir(id), "password"))
	if err != nil {
		return st, nil, err
	}
	return st, &Server{base: fmt.Sprintf("http://127.0.0.1:%d", st.Port), user: serverUser,
		pass: string(pass), client: &http.Client{}}, nil
}

func (a *Adapter) executable() (string, error) {
	path := a.Path
	if path == "" {
		found, err := exec.LookPath("opencode")
		if err != nil {
			return "", fmt.Errorf("%w: %w", runs.ErrNoRuntime, err)
		}
		path = found
	}
	return filepath.Abs(path)
}

// Command starts a server for the run in the run's directory, with the user's
// own configuration. Nothing of it is changed.
func (a *Adapter) Command(ctx context.Context, s launch.Start) (runs.Command, error) {
	path, err := a.executable()
	if err != nil {
		return runs.Command{}, err
	}
	if s.Run.Model != "" {
		if _, _, ok := strings.Cut(s.Run.Model, "/"); !ok {
			return runs.Command{}, fmt.Errorf("model %q is not provider/model: %w", s.Run.Model, runs.ErrInvalid)
		}
	}
	migrate(ctx, path)
	port, err := a.port()
	if err != nil {
		return runs.Command{}, err
	}
	dir := a.runDir(s.Run.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return runs.Command{}, err
	}
	pass := filepath.Join(dir, "password")
	if err := os.WriteFile(pass, []byte(token()), 0o600); err != nil {
		return runs.Command{}, err
	}
	st := runState{Port: port, System: s.Standing, Auto: s.Run.Mode == string(board.ModeYOLO)}
	if s.Mode == runs.StartNative {
		if s.Source == nil || s.Source.RuntimeSession == "" {
			return runs.Command{}, fmt.Errorf("opencode fork needs its source session: %w", runs.ErrInvalid)
		}
		st.Fork = s.Source.RuntimeSession
	}
	if err := a.save(s.Run.ID, st); err != nil {
		return runs.Command{}, err
	}
	return runs.Command{
		Argv: []string{"/bin/sh", "-c", servePass, "lunar", pass,
			path, "serve", "--hostname", "127.0.0.1", "--port", fmt.Sprint(port)},
		Env: []string{"OPENCODE_SERVER_USERNAME=" + serverUser},
	}, nil
}

// forkSlack is how long after a run ended a message of its session may still
// be dated, before the session counts as used since.
const forkSlack = 5 * time.Second

// CheckFork reads the source's session from OpenCode's storage, which needs no
// server. A session that cannot be read, or has messages from after the source
// ended, is not the one Lunar archived. Nothing is started or changed.
func (a *Adapter) CheckFork(ctx context.Context, source runs.Run, _ string) error {
	if source.RuntimeSession == "" {
		return launch.ErrNativeUnavailable
	}
	dir, err := os.MkdirTemp(a.dir, "check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	messages, err := exportTo(ctx, a, dir, a.storage(source.ID), source.RuntimeSession)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.Join(launch.ErrNativeUnavailable, err)
	}
	if source.EndedAt != nil {
		limit := source.EndedAt.Add(forkSlack).UnixMilli()
		for _, m := range messages {
			if m.Info.Time.Created > limit {
				return fmt.Errorf("the session changed after the run ended: %w", launch.ErrNativeUnavailable)
			}
		}
	}
	return nil
}

// fork makes the run's session as a copy of the archived one, once its own
// server listens. The server's reply is the only source of the child's ID.
func (a *Adapter) fork(ctx context.Context, run runs.Run, st runState, srv *Server) (runState, error) {
	var child struct {
		ID string `json:"id"`
	}
	if err := srv.callFor(ctx, pollBound, "POST", "/session/"+st.Fork+"/fork", struct{}{}, &child); err != nil || child.ID == "" || child.ID == st.Fork {
		return st, nil
	}
	st.Session = child.ID
	return st, a.save(run.ID, st)
}

// snapshot notes the messages a fork came with.
func (a *Adapter) snapshot(ctx context.Context, run runs.Run, st runState, srv *Server) (runState, bool, error) {
	var messages []message
	if err := srv.callFor(ctx, pollBound, "GET", "/session/"+st.Session+"/message", nil, &messages); err != nil {
		return st, false, nil
	}
	st.Inherited = st.Inherited[:0]
	for _, m := range messages {
		st.Inherited = append(st.Inherited, m.Info.ID)
	}
	st.Snapped = true
	if err := a.save(run.ID, st); err != nil {
		return st, false, err
	}
	return st, true, nil
}

// own drops the messages a fork inherited. A fork whose copy was never noted
// reports none, since it was never ready to be sent a turn.
func (st runState) own(messages []message) []message {
	if st.Fork == "" {
		return messages
	}
	var mine []message
	for _, m := range messages {
		if st.Snapped && !slices.Contains(st.Inherited, m.Info.ID) {
			mine = append(mine, m)
		}
	}
	return mine
}

// migrate has OpenCode bring its database up to date before a server starts.
// Servers starting together on an old or new database race to migrate it, and
// all but one exit; Command is never concurrent. A failure here is left for the
// server to report.
func migrate(ctx context.Context, path string) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "db", "SELECT 1")
	cmd.WaitDelay = 500 * time.Millisecond
	_ = cmd.Run()
}

// FirstTurn is the user's prompt alone: the card context goes in the system
// field of each prompt.
func (a *Adapter) FirstTurn(_, prompt string) string { return prompt }

// End stops listening to an ended run and forgets its password.
func (a *Adapter) End(_ context.Context, run runs.Run) error {
	a.mu.Lock()
	l := a.live[run.ID]
	delete(a.live, run.ID)
	a.mu.Unlock()
	if l != nil {
		l.stop()
	}
	return os.RemoveAll(a.runDir(run.ID))
}

func (a *Adapter) run(id string) *liveRun {
	a.mu.Lock()
	defer a.mu.Unlock()
	l := a.live[id]
	if l == nil {
		l = newLiveRun()
		a.live[id] = l
	}
	return l
}

// reachable returns the session and server of a run, or ErrNotSent if nothing
// can be sent to it.
func (a *Adapter) reachable(ctx context.Context, run runs.Run) (runState, *Server, error) {
	st, srv, err := a.open(run.ID)
	if err != nil || st.Session == "" {
		return st, nil, fmt.Errorf("opencode run has no session: %w", runs.ErrNotSent)
	}
	if err := srv.callFor(ctx, pollBound, "GET", "/session/"+st.Session, nil, nil); err != nil {
		return st, nil, errors.Join(err, runs.ErrNotSent)
	}
	return st, srv, nil
}

// refused marks a request the server rejected without acting on it.
func refused(err error) error {
	var api *APIError
	if errors.As(err, &api) && api.Status >= 400 && api.Status < 500 {
		if api.Status == http.StatusNotFound {
			return errors.Join(launch.ErrStale, err, runs.ErrNotSent)
		}
		return errors.Join(err, runs.ErrNotSent)
	}
	return err
}

type promptModel struct {
	ProviderID string `json:"providerID"`
	ModelID    string `json:"modelID"`
}

type textInput struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// Submit posts one turn to the run's session. The term is not used.
func (a *Adapter) Submit(ctx context.Context, run runs.Run, _ launch.Terminal, text string) error {
	return a.submit(ctx, run, "", text)
}

// SubmitBriefing is Submit with system in place of the run's own.
func (a *Adapter) SubmitBriefing(ctx context.Context, run runs.Run, _ launch.Terminal, system, text string) error {
	return a.submit(ctx, run, system, text)
}

func (a *Adapter) submit(ctx context.Context, run runs.Run, system, text string) error {
	st, srv, err := a.reachable(ctx, run)
	if err != nil {
		return err
	}
	if system == "" {
		system = st.System
	}
	in := struct {
		Model   *promptModel `json:"model,omitempty"`
		Variant string       `json:"variant,omitempty"`
		System  string       `json:"system,omitempty"`
		Parts   []textInput  `json:"parts"`
	}{System: system, Parts: []textInput{{"text", text}}}
	if provider, model, ok := strings.Cut(run.Model, "/"); ok {
		in.Model = &promptModel{provider, model}
		if run.Effort != "" {
			offered, err := srv.hasVariant(ctx, provider, model, run.Effort)
			if err != nil {
				return errors.Join(err, runs.ErrNotSent)
			}
			// A variant the model does not offer is left to the model's default.
			if offered {
				in.Variant = run.Effort
			}
		}
	}
	return srv.callFor(ctx, pollBound, "POST", "/session/"+st.Session+"/prompt_async", in, nil)
}

func (s *Server) hasVariant(ctx context.Context, provider, model, variant string) (bool, error) {
	var out struct {
		Providers []struct {
			ID     string `json:"id"`
			Models map[string]struct {
				Variants map[string]json.RawMessage `json:"variants"`
			} `json:"models"`
		} `json:"providers"`
	}
	if err := s.callFor(ctx, pollBound, "GET", "/config/providers", nil, &out); err != nil {
		return false, err
	}
	for _, p := range out.Providers {
		if p.ID == provider {
			_, ok := p.Models[model].Variants[variant]
			return ok, nil
		}
	}
	return false, nil
}

// Interrupt aborts the session's turn, keeping the process. An abort can leave
// the turn's question listed, so what is still waiting is then rejected.
func (a *Adapter) Interrupt(ctx context.Context, run runs.Run, _ launch.Terminal) error {
	st, srv, err := a.reachable(ctx, run)
	if err != nil {
		return err
	}
	l := a.run(run.ID)
	// Listed before aborting, so that nothing of a later turn is rejected.
	pending, err := srv.pending(ctx, st.Session, l)
	if err != nil {
		return errors.Join(err, runs.ErrNotSent)
	}
	if err := srv.callFor(ctx, pollBound, "POST", "/session/"+st.Session+"/abort", nil, nil); err != nil {
		return refused(err)
	}
	var unsaved error
	for _, p := range pending {
		path, body, outcome := "/question/"+p.payload.ID+"/reject", any(nil), "rejected"
		if p.payload.Type == "permission" {
			path, body, outcome = "/permission/"+p.payload.ID+"/reply", map[string]string{"reply": "reject"}, "reject"
		}
		err := srv.callFor(ctx, pollBound, "POST", path, body, nil)
		var api *APIError
		switch {
		case err == nil:
			st.keep(p.payload.ID, sentDecision{Outcome: outcome, Confirmed: true})
			unsaved = errors.Join(unsaved, a.save(run.ID, st))
		// The abort already removed it.
		case !errors.As(err, &api) || api.Status != http.StatusNotFound:
			return errors.Join(err, unsaved)
		}
	}
	return unsaved
}

// Drive approves, in YOLO, the permissions the run is waiting on. One that
// cannot be approved is left for Observe to put to the user.
func (a *Adapter) Drive(ctx context.Context, run runs.Run) error {
	st, srv, err := a.open(run.ID)
	if err != nil || !st.Auto || st.Session == "" || !run.Live() {
		return nil
	}
	l := a.run(run.ID)
	pending, err := srv.pending(ctx, st.Session, l)
	if err != nil {
		return nil
	}
	for _, p := range pending {
		id := p.payload.ID
		if p.payload.Type != "permission" || l.refused[id] {
			continue
		}
		if srv.callFor(ctx, pollBound, "POST", "/permission/"+id+"/reply", map[string]string{"reply": "once"}, nil) != nil {
			l.refused[id] = true
		}
	}
	return nil
}

// Respond answers a permission or question through its reply endpoint, only
// while the server still lists it under the same session and request ID.
func (a *Adapter) Respond(ctx context.Context, run runs.Run, _ launch.Terminal, payload json.RawMessage, ans launch.Answer) error {
	var req requestPayload
	if err := json.Unmarshal(payload, &req); err != nil {
		return errors.Join(err, runs.ErrNotSent)
	}
	st, srv, err := a.reachable(ctx, run)
	if err != nil {
		return err
	}
	pending, err := srv.pending(ctx, st.Session, a.run(run.ID))
	if err != nil {
		return errors.Join(err, runs.ErrNotSent)
	}
	if !slices.ContainsFunc(pending, func(p pendingRequest) bool {
		return p.payload.ID == req.ID && p.payload.Session == req.Session && p.payload.Type == req.Type
	}) {
		return errors.Join(launch.ErrStale, runs.ErrNotSent)
	}
	invalid := func(why string) error {
		return fmt.Errorf("%s: %w", why, errors.Join(runs.ErrInvalid, runs.ErrNotSent))
	}
	path := "/" + req.Type + "/" + req.ID
	var body any
	var sent sentDecision
	switch {
	case req.Type == "permission":
		if !slices.ContainsFunc(req.Options, func(o option) bool { return o.ID == ans.Outcome }) {
			return invalid("not an offered action")
		}
		path, body, sent.Outcome = path+"/reply", map[string]string{"reply": ans.Outcome}, ans.Outcome
	case req.Type == "question" && ans.Outcome == "reject":
		path, sent.Outcome = path+"/reject", "rejected"
	case req.Type == "question":
		wire, given, why := questionAnswers(req.Questions, ans.Answers)
		if why != "" {
			return invalid(why)
		}
		path, body = path+"/reply", map[string]any{"answers": wire}
		sent = sentDecision{Outcome: "answered", Wire: wire, Answers: given}
	default:
		return invalid("unknown request type")
	}
	// Kept before posting, so that a restart cannot lose what was sent.
	st.keep(req.ID, sent)
	if err := a.save(run.ID, st); err != nil {
		return errors.Join(err, runs.ErrNotSent)
	}
	if err := srv.callFor(ctx, pollBound, "POST", path, body, nil); err != nil {
		err = refused(err)
		if errors.Is(err, runs.ErrNotSent) {
			delete(st.Sent, req.ID)
			err = errors.Join(err, a.save(run.ID, st))
		}
		return err
	}
	sent.Confirmed = true
	st.keep(req.ID, sent)
	// The decision was delivered, so a failure to note that is not one to send it.
	// Until Lunar restarts it is still known from memory.
	a.run(run.ID).setOutcome(resolvedPayload{ID: req.ID, Outcome: sent.Outcome, Answers: sent.Answers})
	_ = a.save(run.ID, st)
	return nil
}

// questionAnswers turns the user's replies into OpenCode's array of chosen
// strings per question and the same replies as accepted, or says why they cannot
// be sent.
func questionAnswers(questions []question, given []launch.Reply) ([][]string, []launch.Reply, string) {
	if len(given) != len(questions) {
		return nil, nil, "every question needs one reply"
	}
	out := make([][]string, len(questions))
	accepted := make([]launch.Reply, len(questions))
	for i, q := range questions {
		chosen := []string{}
		for _, label := range given[i].Selected {
			if !slices.ContainsFunc(q.Options, func(o option) bool { return o.Label == label }) {
				return nil, nil, "not an offered choice"
			}
			if !slices.Contains(chosen, label) {
				chosen = append(chosen, label)
			}
		}
		if text := given[i].Text; strings.TrimSpace(text) != "" {
			if !q.Custom {
				return nil, nil, "the question takes no custom answer"
			}
			// Custom text replaces the choice of a single-choice question.
			if !q.Multiple {
				chosen = chosen[:0]
			}
			accepted[i].Text = text
		}
		accepted[i].Selected = slices.Clone(chosen)
		if accepted[i].Text != "" {
			chosen = append(chosen, accepted[i].Text)
		}
		if len(chosen) == 0 || !q.Multiple && len(chosen) > 1 {
			return nil, nil, "wrong number of choices"
		}
		out[i] = chosen
	}
	return out, accepted, ""
}

// sameAnswers reports whether two wire replies choose the same set for every
// question, in whatever order.
func sameAnswers(a, b [][]string) bool {
	return slices.EqualFunc(a, b, func(x, y []string) bool {
		return slices.Equal(slices.Sorted(slices.Values(x)), slices.Sorted(slices.Values(y)))
	})
}

// replies splits OpenCode's answers into listed choices and custom text, for a
// reply that Lunar did not send.
func replies(questions []question, answers [][]string) []launch.Reply {
	out := make([]launch.Reply, len(answers))
	for i, answer := range answers {
		out[i].Selected = []string{}
		var custom []string
		for _, v := range answer {
			if i < len(questions) && slices.ContainsFunc(questions[i].Options, func(o option) bool { return o.Label == v }) {
				out[i].Selected = append(out[i].Selected, v)
			} else {
				custom = append(custom, v)
			}
		}
		out[i].Text = strings.Join(custom, "\n")
	}
	return out
}
