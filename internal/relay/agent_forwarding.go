package relay

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
)

const agentSocketName = "lunar-auth"

func validAgentPath(path string) bool {
	return len(path) <= MaxSocketPath && filepath.IsAbs(path) &&
		strings.IndexByte(path, 0) < 0 && filepath.Base(path) != agentSocketName
}

type agentStream struct {
	client, upstream *net.UnixConn
}

// forwardedAgent owns the socket and streams of exactly one validated attach.
// All access to streams and Supervisor.agent is under Supervisor.mu.
type forwardedAgent struct {
	owner    *remote.Conn
	listener *net.UnixListener
	inode    uint64
	streams  map[*agentStream]struct{}
}

// forwardAgent runs with s.mu held. endpoint comes from the local attach
// prelude on the same UID-checked connection as owner, after its handshake.
func (s *Supervisor) forwardAgent(owner *remote.Conn, endpoint string) *forwardedAgent {
	if !validAgentPath(endpoint) {
		return nil
	}
	info, err := os.Lstat(endpoint)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return nil
	}
	ln, ino, err := bind(s.opts.Layout.AgentSocket, s.opts.Logf)
	if err != nil {
		s.opts.Logf("could not listen for the forwarded SSH agent: %v", err)
		return nil
	}
	a := &forwardedAgent{owner: owner, listener: ln, inode: ino, streams: map[*agentStream]struct{}{}}
	go func() {
		for {
			c, err := ln.AcceptUnix()
			if err != nil {
				return
			}
			go s.copyAgent(a, c, endpoint, info)
		}
	}()
	return a
}

func (s *Supervisor) copyAgent(a *forwardedAgent, client *net.UnixConn, endpoint string, info os.FileInfo) {
	defer client.Close()
	stream := &agentStream{client: client}
	s.mu.Lock()
	if s.agent != a || a.owner.Err() != nil {
		s.mu.Unlock()
		return
	}
	a.streams[stream] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(a.streams, stream)
		s.mu.Unlock()
	}()

	sameSocket := func() bool {
		current, err := os.Lstat(endpoint)
		return err == nil && os.SameFile(info, current)
	}
	if !sameSocket() {
		return
	}
	d := net.Dialer{Timeout: time.Second}
	conn, err := d.DialContext(context.Background(), "unix", endpoint)
	if err != nil {
		return
	}
	up := conn.(*net.UnixConn)
	defer up.Close()
	if !sameSocket() {
		return
	}
	s.mu.Lock()
	if s.agent != a || a.owner.Err() != nil {
		s.mu.Unlock()
		return
	}
	stream.upstream = up
	s.mu.Unlock()
	done := make(chan struct{})
	go func() {
		io.Copy(up, client)
		up.CloseWrite()
		close(done)
	}()
	io.Copy(client, up)
	client.Close()
	up.Close()
	<-done
}

// clearAgent revokes existing as well as future streams, with s.mu held.
func (s *Supervisor) clearAgent() {
	a := s.agent
	if a == nil {
		return
	}
	s.agent = nil
	a.listener.Close()
	unlinkSocket(s.opts.Layout.AgentSocket, a.inode)
	for stream := range a.streams {
		stream.client.Close()
		if stream.upstream != nil {
			stream.upstream.Close()
		}
	}
}

// agentEnv gives new tools the relay's stable path when an attach has an
// agent. Existing processes keep the path they were started with.
func (s *Supervisor) agentEnv(env []string) []string {
	env = slices.DeleteFunc(env, func(v string) bool { return strings.HasPrefix(v, "SSH_AUTH_SOCK=") })
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.agent != nil && s.agent.owner.Err() == nil {
		env = append(env, "SSH_AUTH_SOCK="+s.opts.Layout.AgentSocket)
	}
	return env
}
