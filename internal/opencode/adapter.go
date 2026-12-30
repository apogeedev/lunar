package opencode

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/runtimes"
)

const (
	pollBound   = 5 * time.Second
	standingKey = "lunar.standing"
	// Record the pane's storage, which can differ from Lunar's environment.
	servePassword = `unset OPENCODE_PASSWORD OPENCODE_SERVER_PASSWORD
lunar_data=${XDG_DATA_HOME:-${HOME:+$HOME/.local/share}}
case $lunar_data in
'' | /*) ;;
*) lunar_data=$PWD/$lunar_data ;;
esac
(umask 077 && printf '%s\0' "$lunar_data" "$OPENCODE_DB" "$OPENCODE_DISABLE_CHANNEL_DB" > "${1%/*}/storage") || exit 1
[ -n "$OPENCODE_DB" ] || unset OPENCODE_DB
OPENCODE_PASSWORD=$(/bin/cat "$1") || exit 1
export OPENCODE_PASSWORD
shift
exec "$@"`
)

// Adapter runs one authenticated OpenCode 2 server in each run's pane.
type Adapter struct {
	Path string // executable, looked up on PATH when empty

	dir  string
	mu   sync.Mutex
	live map[string]*liveRun
}

var (
	_ launch.Adapter = (*Adapter)(nil)
	_ launch.Driver  = (*Adapter)(nil)
	_ launch.Briefer = (*Adapter)(nil)
	_ launch.Forker  = (*Adapter)(nil)
)

func NewAdapter(dir string) *Adapter {
	return &Adapter{dir: dir, live: make(map[string]*liveRun)}
}

type runState struct {
	API           int                     `json:"api"`
	Port          int                     `json:"port,omitempty"`
	Session       string                  `json:"session"`
	Fork          string                  `json:"fork,omitempty"`
	ForkEndedAt   *time.Time              `json:"forkEndedAt,omitempty"`
	ForkAttempted bool                    `json:"forkAttempted,omitempty"`
	Inherited     []string                `json:"inherited,omitempty"`
	Created       bool                    `json:"created,omitempty"`
	Standing      string                  `json:"standing,omitempty"`
	Auto          bool                    `json:"auto,omitempty"`
	Prompt        *submittedPrompt        `json:"prompt,omitempty"`
	Sent          map[string]sentDecision `json:"sent,omitempty"`
}

type submittedPrompt struct {
	ID        string `json:"id"`
	Text      string `json:"text"`
	System    string `json:"system"`
	Attempted bool   `json:"attempted,omitempty"`
}

type modelRef struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerID"`
	Variant    string `json:"variant,omitempty"`
}

func newID(prefix string) string {
	var token [24]byte
	rand.Read(token[:])
	return prefix + hex.EncodeToString(token[:])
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

var errLegacyRun = errors.New("OpenCode 1 run")

func (a *Adapter) state(id string) (runState, error) {
	var st runState
	b, err := os.ReadFile(filepath.Join(a.runDir(id), "state.json"))
	if err != nil {
		return st, err
	}
	var marker struct {
		API int `json:"api"`
	}
	if err := json.Unmarshal(b, &marker); err != nil {
		return st, err
	}
	if marker.API != 2 {
		return st, errLegacyRun
	}
	err = json.Unmarshal(b, &st)
	return st, err
}

func (a *Adapter) open(id string) (runState, *Server, error) {
	st, err := a.state(id)
	if err != nil {
		return st, nil, err
	}
	pass, err := os.ReadFile(filepath.Join(a.runDir(id), "password"))
	if err != nil {
		return st, nil, err
	}
	return st, &Server{
		base:     fmt.Sprintf("http://127.0.0.1:%d", st.Port),
		password: string(pass), client: a.run(id).client,
	}, nil
}

func (a *Adapter) Command(ctx context.Context, start launch.Start) (runs.Command, error) {
	run := start.Run
	st := runState{API: 2, Standing: start.Standing, Auto: run.Mode == string(board.ModeYOLO)}
	var storage []string
	if start.Mode == runs.StartNative {
		if start.Source == nil || start.Source.RuntimeSession == "" {
			return runs.Command{}, launch.ErrNativeUnavailable
		}
		if _, err := a.state(start.Source.ID); err != nil {
			return runs.Command{}, errors.Join(launch.ErrNativeUnavailable, err)
		}
		st.Fork = start.Source.RuntimeSession
		st.ForkEndedAt = start.Source.EndedAt
		storage = a.storage(start.Source.ID)
	} else {
		st.Session = newID("ses_")
	}
	if run.Model != "" {
		provider, model, ok := strings.Cut(run.Model, "/")
		if !ok || provider == "" || model == "" {
			return runs.Command{}, fmt.Errorf("model %q is not provider/model: %w", run.Model, runs.ErrInvalid)
		}
	}
	path, err := a.executable()
	if err != nil {
		return runs.Command{}, err
	}
	env := os.Environ()
	if run.Socket != "" {
		env, err = runs.PaneEnv(ctx, run.Socket)
		if err != nil {
			return runs.Command{}, err
		}
	}
	if state, _ := runtimes.ProbeOpenCodeVersion(ctx, path, env); state != runtimes.VersionSupported {
		return runs.Command{}, errors.New("check the OpenCode version in Settings before starting a run")
	}
	if st.Fork == "" {
		// CheckFork already opened and migrated the archived profile.
		if err := initializeProfile(ctx, Env{Path: path, Env: env}, run.Cwd); err != nil {
			return runs.Command{}, err
		}
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return runs.Command{}, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	dir, err := filepath.Abs(a.runDir(run.ID))
	if err != nil {
		return runs.Command{}, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return runs.Command{}, err
	}
	pass := filepath.Join(dir, "password")
	if err := os.WriteFile(pass, []byte(newID("")), 0o600); err != nil {
		return runs.Command{}, err
	}
	st.Port = port
	if err := a.save(run.ID, st); err != nil {
		return runs.Command{}, err
	}
	return runs.Command{
		Argv: []string{"/bin/sh", "-c", servePassword, "lunar", pass,
			path, "serve", "--hostname", "127.0.0.1", "--port", fmt.Sprint(port)},
		Env: storage,
	}, nil
}

func (a *Adapter) executable() (string, error) {
	path := a.Path
	if path == "" {
		found, err := exec.LookPath("opencode")
		if err != nil {
			return "", errors.Join(runs.ErrNoRuntime, err)
		}
		path = found
	}
	return filepath.Abs(path)
}

func (a *Adapter) FirstTurn(_, prompt string) string { return prompt }

func (a *Adapter) End(_ context.Context, run runs.Run) error {
	a.mu.Lock()
	l := a.live[run.ID]
	delete(a.live, run.ID)
	a.mu.Unlock()
	if l != nil {
		l.stop()
		l.client.CloseIdleConnections()
	}
	st, err := a.state(run.ID)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	legacy := errors.Is(err, errLegacyRun)
	if err != nil && !legacy {
		return err
	}
	err = os.Remove(filepath.Join(a.runDir(run.ID), "password"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Keep a version marker for cutover, without retaining prompts or replies.
	if legacy || st.Port == 0 {
		return nil
	}
	if !st.Created {
		st.Session = ""
	}
	return a.save(run.ID, runState{API: 2, Session: st.Session})
}

func (a *Adapter) run(id string) *liveRun {
	a.mu.Lock()
	defer a.mu.Unlock()
	l := a.live[id]
	if l == nil {
		l = &liveRun{client: serverClient()}
		a.live[id] = l
	}
	return l
}

func (a *Adapter) Submit(ctx context.Context, run runs.Run, _ launch.Terminal, text string) error {
	return a.submit(ctx, run, nil, text)
}

func (a *Adapter) SubmitBriefing(ctx context.Context, run runs.Run, _ launch.Terminal, system, text string) error {
	return a.submit(ctx, run, &system, text)
}

func (a *Adapter) submit(ctx context.Context, run runs.Run, briefing *string, text string) error {
	st, srv, err := a.open(run.ID)
	if err != nil || !st.Created {
		return errors.Join(err, runs.ErrNotSent)
	}
	ctx, cancel := context.WithTimeout(ctx, 3*pollBound)
	defer cancel()
	system := st.Standing
	if briefing != nil {
		system = *briefing
	}
	path := sessionPath(st.Session)
	if st.Prompt != nil && (st.Prompt.Text != text || st.Prompt.System != system) {
		// A different turn can proceed once the previous one is in history.
		if st.Prompt.Attempted && !promptRecorded(ctx, srv, st) {
			return errors.Join(errors.New("OpenCode has not confirmed the previous prompt"), runs.ErrNotSent)
		}
		st.Prompt = nil
	}
	if st.Prompt == nil {
		st.Prompt = &submittedPrompt{ID: newID("msg_"), Text: text, System: system}
	}
	a.run(run.ID).listen(srv, st.Session)
	previouslyAttempted := st.Prompt.Attempted
	if !previouslyAttempted {
		entry := "/experimental" + path + "/instructions/entries/" + standingKey
		if err := srv.call(ctx, http.MethodPut, entry, map[string]string{"value": system}, nil); err != nil {
			return errors.Join(err, runs.ErrNotSent)
		}
		st.Prompt.Attempted = true
		if err := a.save(run.ID, st); err != nil {
			return errors.Join(err, runs.ErrNotSent)
		}
	}
	// This POST is idempotent by message ID. A lost response can be retried
	// immediately and across a restart without adding an inbox item.
	in := map[string]string{"id": st.Prompt.ID, "text": text}
	for attempt := 0; attempt < 2; attempt++ {
		post, stop := context.WithTimeout(ctx, pollBound)
		err = srv.call(post, http.MethodPost, path+"/prompt", in, nil)
		stop()
		if err == nil {
			st.Prompt = nil
			// Even if this write fails, replaying the same ID is safe.
			_ = a.save(run.ID, st)
			return nil
		}
		if code := statusCode(err); code >= 400 && code < 500 {
			if attempt == 0 && !previouslyAttempted {
				st.Prompt = nil
				return errors.Join(err, a.save(run.ID, st), runs.ErrNotSent)
			}
			break
		}
	}
	return err
}

func promptRecorded(ctx context.Context, srv *Server, st runState) bool {
	return srv.call(ctx, http.MethodGet, sessionPath(st.Session)+"/message/"+st.Prompt.ID, nil, nil) == nil
}

func (a *Adapter) create(ctx context.Context, run runs.Run, st runState, srv *Server) error {
	input := struct {
		ID    string    `json:"id"`
		Model *modelRef `json:"model,omitempty"`
	}{ID: st.Session}
	if provider, name, ok := strings.Cut(run.Model, "/"); ok {
		input.Model = &modelRef{ID: name, ProviderID: provider}
		// A listening server can still be activating the configuration
		// plugin. Creating before it publishes the model drops the effort.
		models, err := list[model](ctx, srv, "/model")
		if err != nil {
			return err
		}
		found := false
		for _, model := range models {
			if model.ID != name || model.ProviderID != provider {
				continue
			}
			found = true
			for _, variant := range model.Variants {
				if variant.ID == run.Effort {
					input.Model.Variant = run.Effort
				}
			}
			break
		}
		if !found {
			return nil
		}
	}
	var created struct{ ID string }
	if err := dataCall(ctx, srv, http.MethodPost, "/session", input, &created); err != nil {
		return err
	}
	if created.ID != st.Session {
		return errors.New("opencode: server returned a different session ID")
	}
	st.Created = true
	return a.save(run.ID, st)
}
