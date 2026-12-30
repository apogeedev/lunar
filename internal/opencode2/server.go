// Package opencode2 inspects and runs OpenCode 2 via private servers.
package opencode2

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Env describes how to run the CLI.
type Env struct {
	Path string   // resolved executable
	Env  []string // child environment base; nil means os.Environ()
}

func (e Env) serverEnv(password string) []string {
	base := e.Env
	if base == nil {
		base = os.Environ()
	}
	env := make([]string, 0, len(base)+1)
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		if name != "OPENCODE_PASSWORD" && !strings.HasPrefix(name, "OPENCODE_SERVER_") {
			env = append(env, kv)
		}
	}
	return append(env, "OPENCODE_PASSWORD="+password)
}

// Server owns a private, authenticated OpenCode process and its client.
type Server struct {
	base, password string
	cmd            *exec.Cmd
	dir            string
	done           chan struct{}
	output         *os.File
	drained        chan struct{}
	once           sync.Once
	client         *http.Client
}

var listening = regexp.MustCompile(`^server listening on (http://127\.0\.0\.1:[1-9][0-9]{0,4})$`)

func serverClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{}, // direct loopback, including with proxy variables set
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func dataCall[T any](ctx context.Context, s *Server, method, path string, in any, out *T) error {
	var result struct {
		Data *T `json:"data"`
	}
	if err := s.call(ctx, method, path, in, &result); err != nil {
		return err
	}
	if result.Data == nil {
		return errors.New("opencode2: missing API response data")
	}
	*out = *result.Data
	return nil
}

func statusCode(err error) int {
	var api *APIError
	if errors.As(err, &api) {
		return api.Status
	}
	return 0
}

// StartServer runs OpenCode in a neutral directory on an OS-assigned loopback
// port and waits for its profile migration. The caller must Close the server.
func StartServer(ctx context.Context, e Env) (*Server, error) {
	env, lock, err := profileEnv(e, "")
	if err != nil {
		return nil, err
	}
	return startProfileServer(ctx, env, lock)
}

func startPrivateServer(ctx context.Context, e Env) (*Server, error) {
	dir, err := os.MkdirTemp("", "lunar-opencode2-")
	if err != nil {
		return nil, errors.New("opencode2: could not create server directory")
	}
	var token [24]byte
	rand.Read(token[:])
	s := &Server{
		password: hex.EncodeToString(token[:]),
		dir:      dir,
		done:     make(chan struct{}),
		client:   serverClient(),
	}

	cmd := exec.CommandContext(ctx, e.Path, "serve", "--hostname", "127.0.0.1", "--port", "0")
	cmd.Env = e.serverEnv(s.password)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	kill := func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Cancel = kill
	reader, writer, err := os.Pipe()
	if err != nil {
		s.Close()
		return nil, errors.New("opencode2: could not open server output")
	}
	cmd.Stdout = writer
	err = cmd.Start()
	writer.Close()
	if err != nil {
		reader.Close()
		s.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("opencode2: could not start server")
	}
	s.cmd = cmd
	go func() {
		cmd.Wait()
		kill() // reap the leader and stop any remaining group members
		close(s.done)
	}()

	address := make(chan string, 1)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		defer reader.Close()
		scanner := bufio.NewScanner(reader)
		for scanner.Scan() {
			if m := listening.FindStringSubmatch(scanner.Text()); m != nil {
				address <- m[1]
				break
			}
		}
		io.Copy(io.Discard, reader)
	}()

	s.output, s.drained = reader, drained
	wait, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	select {
	case s.base = <-address:
		select {
		case <-s.done:
			err = errors.New("opencode2: server exited before listening")
		default:
		}
	case <-s.done:
		err = errors.New("opencode2: server exited before listening")
	case <-wait.Done():
	}
	if wait.Err() != nil {
		err = fmt.Errorf("opencode2: server did not start: %w", wait.Err())
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// Close stops the process group, waits for the server to be reaped, and removes
// the temporary directory. It is safe to call more than once.
func (s *Server) Close() {
	s.once.Do(func() {
		if s.cmd != nil {
			select {
			case <-s.done:
			default:
				syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
				<-s.done
			}
		}
		if s.output != nil {
			s.output.Close()
			<-s.drained
		}
		s.client.CloseIdleConnections()
		os.RemoveAll(s.dir)
	})
}

// APIError reports a non-success HTTP status without retaining the body.
type APIError struct{ Status int }

func (e *APIError) Error() string { return fmt.Sprintf("opencode2: server returned %d", e.Status) }

// call handles the JSON exchange. Paths are relative to the server's /api
// prefix. Errors omit URLs, payloads and server output, which can hold secrets.
func (s *Server) call(ctx context.Context, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return errors.New("opencode2: could not encode request")
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base+"/api"+path, body)
	if err != nil {
		return errors.New("opencode2: could not build request")
	}
	req.SetBasicAuth("opencode", s.password)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("opencode2: request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return &APIError{Status: resp.StatusCode}
	}
	if out == nil {
		return nil
	}
	limited := &io.LimitedReader{R: resp.Body, N: (32 << 20) + 1}
	dec := json.NewDecoder(limited)
	if err := dec.Decode(out); err == nil && dec.Decode(new(struct{})) == io.EOF && limited.N > 0 {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return errors.New("opencode2: invalid JSON response")
}
