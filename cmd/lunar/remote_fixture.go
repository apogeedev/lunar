//go:build fixture

// The entry point for checking remote runs before the product offers them. Only
// fixture builds have it, and only with LUNAR_FIXTURE_REMOTE set. See
// docs/SSH_REMOTE_RUNS.md, "Fixture entry point".
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/relayassets"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/connmgr"
	"github.com/apogeedev/lunar/internal/remote/deploy"
	"github.com/apogeedev/lunar/internal/remote/openssh"
	"github.com/apogeedev/lunar/internal/runs"
)

const (
	// fixtureRemoteEnv is "ssh", to reach machines over SSH and install the
	// relays of LUNAR_RELAY_ASSETS there, or "exec:" and the absolute path of a
	// fixture lunar-relay, to run that here in place of an installed one. The
	// setup that asks for the user's consent uses the ssh on PATH either way.
	fixtureRemoteEnv = "LUNAR_FIXTURE_REMOTE"
	// fixtureSSHEnv is the ssh configuration file, required for "ssh" so that no
	// machine of the developer's own is ever reached.
	fixtureSSHEnv = "LUNAR_FIXTURE_SSH_CONFIG"
	// fixtureRetryEnv shortens the minute before a lost connection is retried.
	fixtureRetryEnv = "LUNAR_FIXTURE_REMOTE_RETRY"
)

// fixtureSSH sets how machines are reached, unless a test did.
func fixtureSSH(opts *sshOptions) error {
	if v := os.Getenv(fixtureRetryEnv); v != "" && opts.Retry == 0 {
		var err error
		if opts.Retry, err = time.ParseDuration(v); err != nil {
			return fmt.Errorf("%s: %w", fixtureRetryEnv, err)
		}
	}
	mode := os.Getenv(fixtureRemoteEnv)
	opts.allowFixtureRuntime = opts.allowFixtureRuntime || mode != ""
	program, local := strings.CutPrefix(mode, "exec:")
	switch {
	case mode == "" || opts.Client != nil || opts.Connector != nil:
	case local && filepath.IsAbs(program):
		opts.Assets = execAssets(program)
		opts.Connector = func(d *deploy.Deployer) connmgr.Connector { return execConnector(d, program) }
	case mode == "ssh":
		config := os.Getenv(fixtureSSHEnv)
		if !filepath.IsAbs(config) {
			return fmt.Errorf("%s=ssh needs the absolute path of a configuration in %s", fixtureRemoteEnv, fixtureSSHEnv)
		}
		opts.Client = &openssh.Client{ConfigFile: config}
	default:
		return fmt.Errorf("%s must be ssh or exec:<absolute path>", fixtureRemoteEnv)
	}
	return nil
}

// execAssets describes a program that is not installed anywhere, for a setup to
// ask about.
type execAssets string

func (p execAssets) Artifact(arch string) (relayassets.Artifact, error) {
	b, err := os.ReadFile(string(p))
	if err != nil {
		return relayassets.Artifact{}, err
	}
	sum := sha256.Sum256(b)
	return relayassets.Artifact{Target: "linux/" + arch, Size: int64(len(b)), SHA256: hex.EncodeToString(sum[:])}, nil
}
func (p execAssets) Binary(string) ([]byte, error)     { return os.ReadFile(string(p)) }
func (p execAssets) Compressed(string) ([]byte, error) { return nil, errors.New("not installed") }

// execLink is a connection through an attach process on this computer.
type execLink struct{ *remote.Conn }

func (l execLink) Relay() *remote.Conn { return l.Conn }

type attachProcess struct {
	io.ReadCloser
	stdin io.WriteCloser
	cmd   *exec.Cmd
}

func (p attachProcess) Write(b []byte) (int, error) { return p.stdin.Write(b) }
func (p attachProcess) Close() error {
	p.stdin.Close()
	time.AfterFunc(time.Second, func() { p.cmd.Process.Kill() })
	return p.ReadCloser.Close()
}

func execConnector(d *deploy.Deployer, program string) connmgr.Connector {
	return connmgr.ConnectorFunc(func(ctx context.Context, t deploy.Target, g deploy.Grant, _ func(deploy.Stage)) (connmgr.Link, error) {
		cmd := exec.Command(program, "attach", "--installation", t.Identity.Installation, "--machine", t.Identity.Machine)
		cmd.Stderr = os.Stderr
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		go cmd.Process.Wait()
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		// As the deployer would connect, the board included.
		cfg := d.Config
		cfg.Identity, cfg.Handler = t.Identity, d.Serve(t, g.Remote)
		conn, err := remote.Dial(ctx, attachProcess{stdout, stdin, cmd}, cfg)
		if err != nil {
			return nil, err
		}
		return execLink{conn}, nil
	})
}

// fixtureRemote adds the entry point's routes. They change nothing about the
// others, by which a remote run is read and ended like any run.
func fixtureRemote(a *application, next http.Handler) http.Handler {
	if os.Getenv(fixtureRemoteEnv) == "" {
		return next
	}
	mux := http.NewServeMux()
	mux.Handle("/", next)
	handle := func(pattern string, fn func(r *http.Request) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if !loopbackHost(r.Host) {
				http.Error(w, "forbidden host", http.StatusForbidden)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxCardBytes)
			v, err := fn(r)
			if err == nil {
				writeJSON(w, http.StatusOK, v)
				return
			}
			// Like the route for a local launch, with the run if there is one.
			if run, ok := v.(runs.Run); ok && run.ID != "" {
				code := "launch_failed"
				switch {
				case errors.Is(err, runs.ErrCardBusy):
					code = "card_busy"
				case errors.Is(err, runs.ErrConflict):
					code = "conflict"
				}
				writeJSON(w, http.StatusConflict, map[string]any{"error": code, "message": err.Error(), "run": run})
				return
			}
			fmt.Fprintln(a.log, "lunar: fixture:", err)
			writeError(w, err)
		})
	}
	// Takes a launch.RemoteRequest and answers with the run.
	handle("POST /api/fixture/remote/runs", func(r *http.Request) (any, error) {
		var in launch.RemoteRequest
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			return nil, board.ErrInvalid
		}
		return a.control.LaunchRemote(r.Context(), in)
	})
	return http.NewCrossOriginProtection().Handler(mux)
}
