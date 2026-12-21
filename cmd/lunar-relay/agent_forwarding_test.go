package main

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/relayfixture"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

type recordAgentEnv struct {
	launch.Adapter
	dir string
}

func forwardingTestAdapters(dir string) map[string]launch.Adapter {
	a := relayfixture.Adapters(dir)
	a["fixture"] = recordAgentEnv{a["fixture"], dir}
	return a
}

func (a recordAgentEnv) Command(ctx context.Context, start launch.Start) (runs.Command, error) {
	cmd, err := a.Adapter.Command(ctx, start)
	if err != nil {
		return cmd, err
	}
	file := filepath.Join(a.dir, start.Run.ID+".agent-env")
	cmd.Argv = append([]string{"/bin/sh", "-c", `printf '%s' "${SSH_AUTH_SOCK-}" >"$1.tmp"; mv "$1.tmp" "$1"; shift; exec "$@"`, "record-agent-env", file}, cmd.Argv...)
	return cmd, nil
}

func TestAgentForwardingReconnect(t *testing.T) {
	m := newMachine(t)
	endpoint := func(name string) *net.UnixListener {
		t.Helper()
		path := filepath.Join(m.home, name)
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		return ln
	}
	a, b := endpoint("a"), endpoint("b")
	connect := func(m *machine, path string) *link {
		m.env = []string{"LUNAR_RELAY_TEST_AGENTS=forwarding", "SSH_AUTH_SOCK=" + path}
		l := m.connect()
		status(t, l.Conn) // wait for the supervisor to register the handshake
		return l
	}
	paneSocket := func(l *link, card string) string {
		t.Helper()
		run := l.m.reserve(card)
		reply, err := l.launch(run, argsOf(run, "fixture:stay"))
		decode(t, reply, err)
		var val []byte
		waitFor(t, "pane environment", 10*time.Second, func() bool {
			var err error
			val, err = os.ReadFile(filepath.Join(l.m.l.Runs, run.ID+".agent-env"))
			return err == nil
		})
		return string(val)
	}
	open := func(path string, want *net.UnixListener) (net.Conn, *net.UnixConn) {
		t.Helper()
		c, err := net.DialTimeout("unix", path, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		want.SetDeadline(time.Now().Add(time.Second))
		p, err := want.AcceptUnix()
		if err != nil {
			t.Fatalf("pane socket did not reach %s: %v", filepath.Base(want.Addr().String()), err)
		}
		t.Cleanup(func() { p.Close() })
		for _, pair := range [][2]net.Conn{{c, p}, {p, c}} {
			pair[0].SetWriteDeadline(time.Now().Add(time.Second))
			pair[1].SetReadDeadline(time.Now().Add(time.Second))
			if _, err := pair[0].Write([]byte("dummy")); err != nil {
				t.Fatal(err)
			}
			var buf [5]byte
			if _, err := io.ReadFull(pair[1], buf[:]); err != nil || string(buf[:]) != "dummy" {
				t.Fatalf("got %q, %v", buf, err)
			}
		}
		return c, p
	}
	check := func(path string, want *net.UnixListener) {
		t.Helper()
		c, p := open(path, want)
		c.Close()
		p.Close()
	}
	closed := func(c net.Conn) {
		t.Helper()
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var buf [1]byte
		if _, err := c.Read(buf[:]); !errors.Is(err, io.EOF) {
			t.Fatalf("expected a revoked agent stream, got %v", err)
		}
	}
	unavailable := func(path string) {
		t.Helper()
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			c.Close()
			t.Fatal("revoked agent socket still accepts connections")
		}
	}
	waitDetach := func(before int) {
		t.Helper()
		waitFor(t, "attach cleanup", 5*time.Second, func() bool {
			log, _ := os.ReadFile(m.l.Log)
			return strings.Count(string(log), "controller detached:") > before
		})
	}

	first := connect(m, a.Addr().String())
	existing := paneSocket(first, "card1")
	invalid := attach1(t, m.home, m.id, "", longIdle, "SSH_AUTH_SOCK="+b.Addr().String())
	if rejected, err := dial(t, invalid, profileQ); err == nil {
		rejected.Close()
		t.Fatal("attach with the wrong identity was accepted")
	}
	check(existing, a)
	c, p := open(existing, a)
	first.cut()
	closed(c)
	closed(p)
	unavailable(existing)

	next := connect(m, b.Addr().String())
	if next.Peer().Instance != first.Peer().Instance {
		t.Fatal("reattached to a different supervisor")
	}
	fresh := paneSocket(next, "card2")
	check(fresh, b)
	check(existing, b)
	if existing != m.l.AgentSocket || fresh != existing {
		t.Fatalf("runs used different paths from the relay's private socket: %q and %q", existing, fresh)
	}

	// The other installation begins with a disabled attach. Its subsequent
	// forwarded streams and socket are independent, even on the same host.
	other := m.profile(profileQ)
	plain := connect(other, "")
	if got := paneSocket(plain, "card3"); got != "" {
		t.Fatalf("plain attach added SSH_AUTH_SOCK to a pane: %q", got)
	}
	unavailable(other.l.AgentSocket)
	check(existing, b)
	otherForwarded := connect(other, b.Addr().String())
	otherPath := paneSocket(otherForwarded, "card4")
	if otherPath != other.l.AgentSocket || otherPath == existing {
		t.Fatalf("profiles share an agent socket: %q and %q", otherPath, existing)
	}

	c, p = open(existing, b)
	replacement := connect(m, a.Addr().String())
	check(existing, a)
	closed(c)
	closed(p)
	oldLog, err := os.ReadFile(m.l.Log)
	if err != nil {
		t.Fatal(err)
	}
	next.cut()
	waitDetach(strings.Count(string(oldLog), "controller detached:"))
	check(existing, a)

	// A disabled alias can replace a forwarding attach before it disconnects.
	// Existing panes lose access and fresh panes get the ordinary unset value.
	c, p = open(existing, a)
	disabled := connect(m, "")
	if got := paneSocket(disabled, "card5"); got != "" {
		t.Fatalf("disabled attach forwarded an agent to a new pane: %q", got)
	}
	closed(c)
	closed(p)
	unavailable(existing)
	replacement.cut()
	check(otherPath, b)

	// Shutdown revokes streams even while the controller is still attached.
	c, p = open(otherPath, b)
	stopSupervisor(t, other.l)
	closed(c)
	closed(p)
	unavailable(otherPath)
}

// A new attach can reach an old supervisor without sending local metadata
// into its controller protocol.
func TestAgentForwardingLegacySupervisor(t *testing.T) {
	home := tempHome(t)
	l := relayOf(t, profileP, home)
	if err := l.Prepare(); err != nil {
		t.Fatal(err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: l.Socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		wire, err := ln.AcceptUnix()
		if err == nil {
			var peer *remote.Conn
			peer, err = remote.Accept(ctx, wire, remote.Config{Identity: profileP, Instance: "legacy"})
			if err == nil {
				<-peer.Done()
			}
		}
		result <- err
	}()
	at := attach1(t, home, profileP, "", longIdle, "SSH_AUTH_SOCK="+filepath.Join(home, "dummy"))
	c, err := dial(t, at, profileP)
	if err != nil {
		t.Fatal(err)
	}
	if c.Peer().Instance != "legacy" {
		t.Fatalf("attach reached %q instead of the legacy supervisor", c.Peer().Instance)
	}
	c.Close()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
