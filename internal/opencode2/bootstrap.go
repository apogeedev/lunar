package opencode2

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// initializeProfile completes shared database startup before the pane starts.
// The warmup server never creates a session or runs a turn.
func initializeProfile(ctx context.Context, env Env, cwd string) error {
	env, lockPath, err := profileEnv(env, cwd)
	if err != nil || lockPath == "" {
		return err
	}
	srv, err := startProfileServer(ctx, env, lockPath)
	if err != nil {
		return err
	}
	srv.Close()
	return nil
}

func profileEnv(env Env, cwd string) (Env, string, error) {
	if env.Env == nil {
		env.Env = os.Environ()
	}
	values := make(map[string]string)
	for _, kv := range env.Env {
		key, value, _ := strings.Cut(kv, "=")
		values[key] = value
	}
	if values["OPENCODE_DB"] == ":memory:" {
		return env, "", nil
	}
	// A neutral server has a different cwd. Resolve the paths that would
	// otherwise refer to a different profile from the pane.
	env.Env = slices.Clone(env.Env)
	for _, key := range []string{"HOME", "XDG_DATA_HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "OPENCODE_CONFIG_DIR"} {
		if value := values[key]; value != "" && !filepath.IsAbs(value) {
			absolute, err := filepath.Abs(filepath.Join(cwd, value))
			if err != nil {
				return env, "", err
			}
			env.Env = append(env.Env, key+"="+absolute)
			values[key] = absolute
		}
	}
	data := values["XDG_DATA_HOME"]
	if data == "" {
		home := values["HOME"]
		if home == "" {
			var err error
			home, err = os.UserHomeDir()
			if err != nil {
				return env, "", err
			}
		}
		data = filepath.Join(home, ".local", "share")
	}
	dir := filepath.Join(data, "opencode")
	if db := values["OPENCODE_DB"]; db != "" {
		if !filepath.IsAbs(db) {
			db = filepath.Join(dir, db)
		}
		dir = filepath.Dir(db)
	}
	return env, filepath.Join(dir, ".lunar-opencode2-start.lock"), nil
}

// OpenCode 2.5.1 races on schema creation and legacy import. Inspection and
// run warmup share this lock until the server finishes both.
func startProfileServer(ctx context.Context, env Env, lockPath string) (*Server, error) {
	if lockPath == "" {
		return startPrivateServer(ctx, env)
	}
	wait, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return nil, err
		}
		select {
		case <-wait.Done():
			return nil, wait.Err()
		case <-tick.C:
		}
	}

	// Keep the server tied to the caller's context after releasing the lock.
	srv, err := startPrivateServer(ctx, env)
	if err != nil {
		return nil, err
	}
	for {
		var migration struct{ Status string }
		err := srv.call(wait, http.MethodGet, "/experimental/migration/v1", nil, &migration)
		if err != nil {
			srv.Close()
			return nil, err
		}
		switch migration.Status {
		case "completed":
			return srv, nil
		case "required", "running":
		default:
			srv.Close()
			return nil, errors.New("opencode2: profile migration failed")
		}
		select {
		case <-wait.Done():
			srv.Close()
			return nil, wait.Err()
		case <-tick.C:
		}
	}
}
