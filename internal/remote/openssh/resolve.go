package openssh

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"
)

const (
	// resolveTimeout bounds ssh -G, which contacts nothing but may run what the
	// user's configuration says, such as a Match exec.
	resolveTimeout = 15 * time.Second
	maxResolve     = 256 << 10
)

// Route is where a destination leads according to the user's configuration.
type Route struct {
	User string `json:"user"`
	Host string `json:"host"`
	Port int    `json:"port"`
	// HostKeyAlias is the name ssh looks the host key up under, if another.
	HostKeyAlias string `json:"hostKeyAlias,omitempty"`
}

// Resolve asks ssh where dest leads now, with ssh -G. It does not connect.
func (c *Client) Resolve(ctx context.Context, dest string) (Route, error) {
	if err := validDestination(dest); err != nil {
		return Route{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	args := c.args(dest, "")
	// Without a remote command, and before the options that end with "--".
	args = append([]string{"-G"}, args[:len(args)-1]...)
	p, err := c.run(dest, args)
	if err != nil {
		return Route{}, err
	}
	defer p.stop()
	_ = p.stdin.Close()
	var out []byte
	read := make(chan struct{})
	go func() {
		defer close(read)
		out, _ = io.ReadAll(io.LimitReader(p.stdout, maxResolve))
		_, _ = io.Copy(io.Discard, p.stdout)
	}()
	if err := p.await(ctx, read); err != nil {
		return Route{}, err
	}
	if err := p.await(ctx, p.done); err != nil {
		return Route{}, err
	}
	if p.exitCode() != 0 {
		kind, line := classify(p.stderr.Text())
		return Route{}, newError(dest, kind, line, p.waitErr)
	}
	r, err := parseRoute(string(out))
	if err != nil {
		return Route{}, newError(dest, ErrSSH, err.Error(), nil)
	}
	return r, nil
}

func parseRoute(out string) (Route, error) {
	var r Route
	for line := range strings.Lines(out) {
		key, value, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		switch key {
		case "user":
			r.User = value
		case "hostname":
			r.Host = value
		case "port":
			r.Port, _ = strconv.Atoi(value)
		case "hostkeyalias":
			if value != "none" {
				r.HostKeyAlias = value
			}
		}
	}
	if r.User == "" || r.Host == "" || r.Port < 1 || r.Port > 65535 {
		return Route{}, errors.New("ssh did not say where the destination leads")
	}
	return r, nil
}
