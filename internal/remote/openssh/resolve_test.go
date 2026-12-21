package openssh

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apogeedev/lunar/internal/sshtarget"
)

func TestParseRoute(t *testing.T) {
	r, err := parseRoute("user me\nhostname 192.0.2.7\nport 2222\nhostkeyalias lab\nproxyjump jump\n")
	if err != nil || r != (Route{User: "me", Host: "192.0.2.7", Port: 2222, HostKeyAlias: "lab"}) {
		t.Errorf("route %+v, %v", r, err)
	}
	for _, bad := range []string{"", "user me\nport 22\n", "user me\nhostname h\nport 0\n", "hostname h\nport 22\n"} {
		if r, err := parseRoute(bad); err == nil {
			t.Errorf("%q gave %+v", bad, r)
		}
	}
}

// TestResolveWithInstalledSSH follows an alias as it changes. ssh -G connects
// to nothing.
func TestResolveWithInstalledSSH(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(config, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c := &Client{ConfigFile: config}
	write("Host lab\n HostName one.invalid\n User me\n Port 2222\n")
	r, err := c.Resolve(context.Background(), "lab")
	if errors.Is(err, ErrSSHMissing) {
		t.Skip("no ssh installed")
	}
	if err != nil || r != (Route{User: "me", Host: "one.invalid", Port: 2222}) {
		t.Fatalf("route %+v, %v", r, err)
	}
	write("Host lab\n HostName two.invalid\n User me\n Port 2222\n")
	if r, err = c.Resolve(context.Background(), "lab"); err != nil || r.Host != "two.invalid" {
		t.Errorf("route %+v, %v", r, err)
	}
	write("Nonsense yes\n")
	var e *Error
	if _, err = c.Resolve(context.Background(), "lab"); !errors.As(err, &e) || e.Guidance == "" {
		t.Errorf("bad configuration: %v", err)
	}
	if _, err = c.Resolve(context.Background(), "-oProxyCommand=x"); !errors.Is(err, sshtarget.ErrInvalid) {
		t.Errorf("option as destination: %v", err)
	}
}

func TestHostDigest(t *testing.T) {
	id := strings.Repeat("ab", 16)
	a := HostDigest(id, "lab")
	if a != HostDigest(id, "renamed") || a == HostDigest(strings.Repeat("cd", 16), "lab") || strings.Contains(a, id) {
		t.Error("the machine ID does not decide")
	}
	if HostDigest("", "lab") != HostDigest("uninitialized", "lab") || HostDigest("", "lab") == HostDigest("", "other") {
		t.Error("the node name does not stand in for a missing machine ID")
	}
}
