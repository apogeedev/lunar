package opencode2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

const (
	storageBound = 10 * time.Second
	storageTries = 3
)

var storageKeys = [...]string{"XDG_DATA_HOME", "OPENCODE_DB", "OPENCODE_DISABLE_CHANNEL_DB"}

// The pane records its storage at exec time. The record also matches the one
// written by OpenCode 1 runs. Older runs without it use Lunar's environment.
func (a *Adapter) storage(runID string) []string {
	noted, err := os.ReadFile(filepath.Join(a.runDir(runID), "storage"))
	values := strings.Split(string(noted), "\x00")
	if err != nil || len(values) != len(storageKeys)+1 || values[len(storageKeys)] != "" {
		return nil
	}
	var env []string
	for i, key := range storageKeys {
		env = append(env, key+"="+values[i])
	}
	return env
}

func (a *Adapter) readServer(ctx context.Context, run runs.Run) (*Server, func(), error) {
	path, err := a.executable()
	if err != nil {
		return nil, nil, err
	}
	values := make(map[string]string)
	for _, key := range storageKeys {
		values[key] = os.Getenv(key)
	}
	for _, kv := range a.storage(run.ID) {
		key, value, _ := strings.Cut(kv, "=")
		values[key] = value
	}
	if values["OPENCODE_DB"] == ":memory:" {
		return nil, nil, errors.New("opencode2: session storage was in memory")
	}
	data := values["XDG_DATA_HOME"]
	if data == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil, err
		}
		data = filepath.Join(home, ".local", "share")
	}
	if !filepath.IsAbs(data) {
		data, err = filepath.Abs(filepath.Join(run.Cwd, data))
		if err != nil {
			return nil, nil, err
		}
	}

	// Standalone serve has no managed-service restart continuity. Use a
	// disposable config and home as 2.5.1 has no OPENCODE_PURE switch.
	// Disable scheduled turns explicitly, including those in the stored DB.
	profile, err := os.MkdirTemp("", "lunar-opencode2-read-")
	if err != nil {
		return nil, nil, err
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + profile,
		"XDG_CONFIG_HOME=" + filepath.Join(profile, "config"),
		"XDG_STATE_HOME=" + filepath.Join(profile, "state"),
		"XDG_CACHE_HOME=" + filepath.Join(profile, "cache"),
		"XDG_DATA_HOME=" + data,
		"OPENCODE_CONFIG_PROJECT_DISABLE=1",
		"OPENCODE_DISABLE_CLAUDE_CODE=1",
		"OPENCODE_DISABLE_MODELS_FETCH=1",
		"OPENCODE_DISABLE_AUTOUPDATE=1",
		`OPENCODE_CONFIG_CONTENT={"automations":false}`,
	}
	for _, key := range storageKeys[1:] {
		if values[key] != "" {
			env = append(env, key+"="+values[key])
		}
	}
	srv, err := StartServer(ctx, Env{Path: path, Env: env})
	if err != nil {
		os.RemoveAll(profile)
		return nil, nil, err
	}
	return srv, func() {
		srv.Close()
		os.RemoveAll(profile)
	}, nil
}

func (s *Server) storedSession(ctx context.Context, id string) (sessionInfo, error) {
	var info sessionInfo
	err := dataCall(ctx, s, http.MethodGet, sessionPath(id), nil, &info)
	if err == nil && info.ID != id {
		err = errors.New("opencode2: server returned a different stored session")
	}
	return info, err
}

type sessionInfo struct {
	ID   string
	Time struct{ Updated int64 }
}

// final reads the durable message projection. The export endpoint filters out
// unsettled assistant messages, including output stored before a mid-turn kill.
func (a *Adapter) final(ctx context.Context, run runs.Run, st runState, seen launch.Observation) (launch.Observation, error) {
	at, err := readCursor(seen.Cursor)
	if err != nil {
		return seen, err
	}
	if ctx.Err() != nil {
		return seen, ctx.Err()
	}
	l := a.run(run.ID)
	if at.Seen == nil {
		at.Seen = make(map[string]bool)
	}
	b := &batch{seen: at.Seen}

	read, cancel := context.WithTimeout(ctx, storageBound)
	defer cancel()
	srv, closeServer, err := a.readServer(read, run)
	var messages []message
	if err == nil {
		defer closeServer()
		var info sessionInfo
		info, err = srv.storedSession(read, st.Session)
		if err == nil {
			messages, err = srv.messages(read, st.Session, at.After)
		}
		if err == nil {
			at.Archive = &archivePoint{Message: at.After, Updated: info.Time.Updated}
			if len(messages) > 0 {
				at.Archive.Message = messages[len(messages)-1].ID
			}
		}
	}
	if ctx.Err() != nil {
		return seen, ctx.Err()
	}
	if err != nil {
		if l.storageFailures++; l.storageFailures < storageTries {
			return seen, err
		}
		b.add("unread", "notice", map[string]string{"text": "Lunar could not read the end of this session from OpenCode, " +
			"so its last messages may be missing here. OpenCode may still have them, as session " + st.Session + "."}, "")
		srv = nil
	}
	messages = st.own(messages)
	for _, m := range messages {
		b.message(m, nil)
		switch m.Type {
		case "idle":
			b.idle(m)
		case "assistant":
			b.retry(m, nil, at.Retries[m.ID])
		}
	}
	if len(messages) > 0 {
		last := messages[len(messages)-1]
		if last.Type == "assistant" && last.terminal() {
			b.idle(last)
		}
	}
	for _, reqs := range [][]openRequest{at.Open, at.Closing} {
		for _, req := range reqs {
			if result, known := settle(read, st, srv, l, req, true); known {
				b.add("resolved:"+req.ID, runs.EventResolved, result, "")
			}
		}
	}
	if ctx.Err() != nil {
		return seen, ctx.Err()
	}
	if b.err != nil {
		return seen, b.err
	}
	if at.Archive != nil {
		raw, err := json.Marshal(at)
		if err != nil {
			return seen, err
		}
		seen.Cursor = string(raw)
	}
	seen.Records = b.records
	return seen, nil
}
