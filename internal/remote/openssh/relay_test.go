package openssh

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
)

// relayEnv makes this test binary act as a relay on stdin and stdout, for the
// fake remote to run behind the stream.
const relayEnv = "LUNAR_OPENSSH_TEST_RELAY"

var labIdentity = remote.Identity{Installation: "install-1", Machine: "machine-1"}

func TestMain(m *testing.M) {
	if os.Getenv(relayEnv) == "1" {
		os.Exit(serveRelay())
	}
	os.Exit(m.Run())
}

type stdio struct {
	io.Reader
	io.Writer
}

func (stdio) Close() error { return os.Stdout.Close() }

func serveRelay() int {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := remote.Accept(ctx, stdio{os.Stdin, os.Stdout}, remote.Config{
		Identity: labIdentity,
		Instance: "relay-1",
		Handler: remote.HandlerFunc(func(ctx context.Context, call remote.Call) (remote.Reply, error) {
			result, _ := json.Marshal(remote.Status{Instance: "relay-1", Runs: []remote.RunStatus{}})
			return remote.Reply{Result: result}, nil
		}),
	})
	if err != nil {
		return 3
	}
	<-conn.Done()
	return 0
}

// TestRelayAttachOverStream runs the protocol handshake and a call through
// ssh, behind login script output that the protocol itself would refuse.
func TestRelayAttachOverStream(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := newFake(t)
	b, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.home, "relay"), b, 0o755); err != nil {
		t.Fatal(err)
	}
	f.set(relayEnv, "1", "FAKE_SSH_MOTD", "Last login: yesterday\nlunar-relay-frames/9\n")
	f.sync()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := f.client.Open(ctx, "lab", []string{"./relay"})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := remote.Dial(ctx, s, remote.Config{Identity: labIdentity})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := conn.Call(ctx, remote.Call{Op: remote.OpStatus})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(reply.Result), "relay-1") || conn.Peer().Instance != "relay-1" {
		t.Fatalf("reply %s from %+v", reply.Result, conn.Peer())
	}
	conn.Close()
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("ssh did not end with the connection")
	}
}
