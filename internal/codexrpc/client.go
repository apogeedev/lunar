// Package codexrpc speaks the Codex app-server JSON-RPC protocol over a private
// stdio child. It exposes only what onboarding and summaries need: initialization, a
// read-only account state, login start/cancel with completion matched by login
// ID, paged model listing and a few settings. Server messages are decoded into whitelisted
// fields; raw output, server error text and secrets are never surfaced.
package codexrpc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// Errors.
var (
	ErrClosed   = errors.New("codexrpc: server closed")
	ErrProtocol = errors.New("codexrpc: unexpected server message")
)

// RPCError is a JSON-RPC error response. The server's message text is dropped
// on purpose: it could echo request content.
type RPCError struct{ Code int }

func (e *RPCError) Error() string { return fmt.Sprintf("codexrpc: server error %d", e.Code) }

const (
	maxMessage   = 4 << 20
	maxLoginSlot = 32
	// writeTimeout bounds replies the client volunteers to the server.
	writeTimeout = 5 * time.Second
)

// AppServerArgs is the only argument vector ever used to start the server.
var AppServerArgs = []string{"app-server", "--listen", "stdio://"}

type reply struct {
	result json.RawMessage
	err    error
}

type loginSlot struct {
	done    chan struct{}
	success bool
	waited  bool
}

// Client is one app-server child. Methods are safe for concurrent use.
type Client struct {
	cmd    *exec.Cmd
	in     *os.File
	out    *os.File
	wmu    sync.Mutex
	exited chan struct{} // closed once the child is reaped
	once   sync.Once

	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan reply
	gone    bool
	logins  map[string]*loginSlot
	order   []string // slot IDs in arrival order
	// startIDs holds request IDs of in-flight account/login/start calls so the
	// reader can pin the accepted login ID as its response is read.
	// The value is the count of dropped early completions when it was sent.
	startIDs map[int64]int
	// dropped counts early completions evicted from the bounded cache.
	dropped int
	// starting counts in-flight login start requests.
	starting int
}

// Start launches the server in its own process group. env is the complete
// child environment.
func Start(path string, env []string) (*Client, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	cmd := exec.Command(path, AppServerArgs...)
	cmd.Env = env
	cmd.Dir = os.TempDir()
	cmd.Stdin, cmd.Stdout = inR, outW // stderr is discarded
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = cmd.Start()
	inR.Close()
	outW.Close()
	if err != nil {
		inW.Close()
		outR.Close()
		return nil, err
	}
	c := &Client{cmd: cmd, in: inW, out: outR, exited: make(chan struct{}),
		pending: map[int64]chan reply{}, logins: map[string]*loginSlot{}, startIDs: map[int64]int{}}
	go c.read()
	go func() {
		cmd.Wait()
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // descendants
		close(c.exited)
		c.fail()
	}()
	return c, nil
}

// Close kills the server and its descendants and waits until it is reaped.
func (c *Client) Close() {
	c.kill()
	<-c.exited
	c.out.Close()
}

// Done is closed when the server has exited.
func (c *Client) Done() <-chan struct{} { return c.exited }

func (c *Client) fail() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gone = true
	for id, ch := range c.pending {
		ch <- reply{err: ErrClosed}
		delete(c.pending, id)
	}
}

type wire struct {
	JSONRPC json.RawMessage `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

// errCode decodes a JSON-RPC error object's code; ok is false when the error
// field is absent, null or not an object.
func (m wire) errCode() (code int, ok bool) {
	var e struct {
		Code int `json:"code"`
	}
	if len(m.Error) == 0 || string(m.Error) == "null" || json.Unmarshal(m.Error, &e) != nil {
		return 0, false
	}
	return e.Code, true
}

func (c *Client) read() {
	sc := bufio.NewScanner(c.out)
	sc.Buffer(make([]byte, 0, 64<<10), maxMessage)
	for sc.Scan() {
		var m wire
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue // malformed lines are ignored
		}
		// App-server messages may omit the version; an explicit one must be "2.0".
		if len(m.JSONRPC) > 0 && string(m.JSONRPC) != `"2.0"` {
			continue
		}
		switch {
		case m.Method != "" && len(m.ID) > 0:
			// The server asks the client for something (approvals, tokens);
			// onboarding supports none of it.
			wctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
			c.write(wctx, map[string]any{"id": m.ID, "error": map[string]any{"code": -32601, "message": "unsupported"}})
			cancel()
		case m.Method != "":
			// A notification carries neither a result nor an error; anything
			// with those fields is a malformed envelope, not a completion.
			if m.Method == "account/login/completed" && len(m.Result) == 0 && len(m.Error) == 0 {
				c.loginCompleted(m.Params)
			}
		case len(m.ID) > 0:
			var id int64
			if json.Unmarshal(m.ID, &id) != nil {
				continue
			}
			r := reply{result: m.Result}
			if code, ok := m.errCode(); ok {
				r.err = &RPCError{Code: code}
			}
			c.mu.Lock()
			ch := c.pending[id]
			delete(c.pending, id)
			if snap, ok := c.startIDs[id]; ok {
				delete(c.startIDs, id)
				// Pin the accepted login ID before any later notification
				// can evict its early completion; it stays protected until
				// its waiter consumes it or the client closes.
				var st struct {
					LoginID string `json:"loginId"`
				}
				if r.err == nil && json.Unmarshal(m.Result, &st) == nil && st.LoginID != "" {
					if c.logins[st.LoginID] == nil && c.dropped > snap {
						// The matching completion may have been evicted
						// while the cache overflowed: fail the start so the
						// caller retries or switches method instead of
						// waiting for a completion that will never come.
						r.err = ErrProtocol
					} else {
						c.slot(st.LoginID, true)
					}
				}
			}
			c.mu.Unlock()
			if ch != nil {
				ch <- r
			}
		}
	}
	// EOF or an oversized line: the stream is unusable, so end the child.
	c.kill()
}

// kill ends the child and its descendants and unblocks any pending write.
func (c *Client) kill() {
	c.once.Do(func() {
		syscall.Kill(-c.cmd.Process.Pid, syscall.SIGKILL)
		c.in.Close()
	})
}

// write sends one message. It gives up when ctx ends; a write that cannot
// complete leaves the stream in an unknown state, so the child is killed
// (which also releases the writer) rather than left holding the write lock.
func (c *Client) write(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		c.wmu.Lock()
		defer c.wmu.Unlock()
		_, err := c.in.Write(append(b, '\n'))
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		c.kill()
		return ctx.Err()
	}
}

// Call sends a request and decodes the result into out (nil to discard).
func (c *Client) Call(ctx context.Context, method string, params, out any) error {
	ch := make(chan reply, 1)
	c.mu.Lock()
	if c.gone {
		c.mu.Unlock()
		return ErrClosed
	}
	c.nextID++
	id := c.nextID
	c.pending[id] = ch
	if method == "account/login/start" {
		c.startIDs[id] = c.dropped
	}
	c.mu.Unlock()
	forget := func() {
		c.mu.Lock()
		delete(c.pending, id)
		delete(c.startIDs, id)
		c.mu.Unlock()
	}
	if params == nil {
		params = map[string]any{}
	}
	if err := c.write(ctx, map[string]any{"id": id, "method": method, "params": params}); err != nil {
		forget()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrClosed
	}
	select {
	case r := <-ch:
		if r.err != nil {
			return r.err
		}
		if out != nil {
			if json.Unmarshal(r.result, out) != nil {
				return ErrProtocol
			}
		}
		return nil
	case <-ctx.Done():
		forget()
		return ctx.Err()
	}
}

// Initialize performs the initialize/initialized handshake.
func (c *Client) Initialize(ctx context.Context) error {
	var res struct {
		CodexHome string `json:"codexHome"`
	}
	err := c.Call(ctx, "initialize", map[string]any{
		"clientInfo": map[string]any{"name": "lunar", "version": "0"},
	}, &res)
	if err != nil {
		return err
	}
	return c.write(ctx, map[string]any{"method": "initialized"})
}

// Account is the whitelisted sign-in state; nothing else is kept.
type Account struct {
	SignedIn bool
	// Method is "chatgpt", "apikey" or "" when signed out or unrecognized.
	Method string
}

// Account reads the account state (read-only).
func (c *Client) Account(ctx context.Context) (Account, error) {
	var res struct {
		Account *struct {
			Type string `json:"type"`
		} `json:"account"`
	}
	if err := c.Call(ctx, "account/read", map[string]any{}, &res); err != nil {
		return Account{}, err
	}
	if res.Account == nil {
		return Account{}, nil
	}
	switch res.Account.Type {
	case "chatgpt":
		return Account{SignedIn: true, Method: "chatgpt"}, nil
	case "apiKey":
		return Account{SignedIn: true, Method: "apikey"}, nil
	}
	return Account{SignedIn: true}, nil // another managed account type
}

// Config is the part of the effective configuration that says which account and
// endpoint Codex uses. A setting left at its default is empty.
type Config struct {
	Provider       string `json:"model_provider"`
	AuthStore      string `json:"cli_auth_credentials_store"`
	OpenAIBaseURL  string `json:"openai_base_url"`
	ChatGPTBaseURL string `json:"chatgpt_base_url"`
}

// Config reads the effective configuration outside any project (read-only).
func (c *Client) Config(ctx context.Context) (Config, error) {
	var res struct {
		Config *Config `json:"config"`
	}
	if err := c.Call(ctx, "config/read", map[string]any{}, &res); err != nil {
		return Config{}, err
	}
	if res.Config == nil {
		return Config{}, ErrProtocol
	}
	return *res.Config, nil
}
