// Package opencode talks to the installed OpenCode CLI for onboarding: it
// detects provider credentials, drives method-based login through a private
// authenticated loopback server, and lists provider-scoped models. Secrets
// only travel in request bodies to that loopback server or on a child's stdin.
package opencode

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
	"net"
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

func (e Env) base() []string {
	b := e.Env
	if b == nil {
		b = os.Environ()
	}
	out := make([]string, 0, len(b)+4)
	for _, kv := range b {
		// Never inherit a server credential from the caller.
		if !strings.HasPrefix(kv, "OPENCODE_SERVER_") {
			out = append(out, kv)
		}
	}
	return out
}

// Server is a private, authenticated, loopback-only `opencode serve` child
// running in a neutral directory. Close kills and reaps it.
type Server struct {
	base, user, pass string
	cmd              *exec.Cmd
	dir              string
	done             chan struct{}
	once             sync.Once
	client           *http.Client
}

// serverClient keeps authenticated calls on the run's own loopback port.
func serverClient() *http.Client {
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

var listening = regexp.MustCompile(`listening on (http://127\.0\.0\.1:\d+)`)

func token() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// StartServer launches the child and waits until it reports its address. The
// caller must Close it on every path; cancelling ctx also kills it.
func StartServer(ctx context.Context, e Env) (*Server, error) {
	dir, err := os.MkdirTemp("", "lunar-opencode-")
	if err != nil {
		return nil, err
	}
	port, err := freePort()
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	s := &Server{user: "lunar", pass: token(), dir: dir, done: make(chan struct{}), client: serverClient()}
	cmd := exec.CommandContext(ctx, e.Path, "serve", "--hostname", "127.0.0.1", "--port", fmt.Sprint(port))
	cmd.Env = append(e.base(), "OPENCODE_SERVER_USERNAME="+s.user, "OPENCODE_SERVER_PASSWORD="+s.pass)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 500 * time.Millisecond
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		pw.Close()
		os.RemoveAll(dir)
		return nil, err
	}
	s.cmd = cmd
	go func() {
		cmd.Wait()
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		pw.Close()
		close(s.done)
	}()
	addr := make(chan string, 1)
	go func() { // output is never kept or logged; only the address is read
		sc := bufio.NewScanner(pr)
		sent := false
		for sc.Scan() {
			if m := listening.FindStringSubmatch(sc.Text()); m != nil && !sent {
				addr <- m[1]
				sent = true
			}
		}
		io.Copy(io.Discard, pr)
	}()
	select {
	case s.base = <-addr:
		return s, nil
	case <-s.done:
		s.Close()
		return nil, errors.New("opencode: server exited before listening")
	case <-time.After(20 * time.Second):
		s.Close()
		return nil, fmt.Errorf("opencode: server did not start: %w", context.DeadlineExceeded)
	case <-ctx.Done():
		s.Close()
		return nil, ctx.Err()
	}
}

// Close kills the server's process group and waits until it is reaped.
func (s *Server) Close() {
	s.once.Do(func() {
		if s.cmd != nil && s.cmd.Process != nil {
			syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
			<-s.done
		}
		os.RemoveAll(s.dir)
	})
}

// call performs one authenticated request. A non-2xx status is an *APIError
// that never includes the response body (it could echo a submitted secret).
func (s *Server) call(ctx context.Context, method, path string, in, out any) error {
	return s.callFor(ctx, 30*time.Second, method, path, in, out)
}

// callFor is call with an explicit bound; the OAuth callback legitimately
// waits for the user, so it is bounded by the flow instead.
func (s *Server) callFor(ctx context.Context, bound time.Duration, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, body)
	if err != nil {
		return err
	}
	req.SetBasicAuth(s.user, s.pass)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		// Transport errors are sanitized, but an expired deadline stays
		// recognizable so a slow check is not reported as a failed one.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("opencode: request failed: %w", context.DeadlineExceeded)
		}
		return errors.New("opencode: request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return &APIError{Status: resp.StatusCode}
	}
	if out == nil {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out)
}

// APIError is a non-success response from the loopback server.
type APIError struct{ Status int }

func (e *APIError) Error() string { return fmt.Sprintf("opencode: server returned %d", e.Status) }
