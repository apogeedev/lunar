package relay

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/relay/journal"
	"github.com/apogeedev/lunar/internal/remote"
)

func TestUninstallPreservesSiblingRelayAndTmux(t *testing.T) {
	h := home(t)
	a, b := layout(t, idA, h), layout(t, idB, h)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := func(l Layout) <-chan error {
		s, err := Start(Options{Layout: l})
		must(t, err)
		done := make(chan error, 1)
		go func() { done <- s.Run(ctx) }()
		return done
	}
	doneA, doneB := start(a), start(b)
	defer func() {
		cancel()
		must(t, <-doneB)
	}()
	marker := filepath.Join(a.Root, "unrelated")
	must(t, os.WriteFile(marker, []byte("keep"), 0o600))
	tmux, err := exec.LookPath("tmux")
	if err == nil {
		tmuxRun := func(l Layout, args ...string) error {
			return exec.Command(tmux, append([]string{"-S", l.TmuxSocket, "-f", "/dev/null"}, args...)...).Run()
		}
		must(t, tmuxRun(a, "new-session", "-d", "-s", "selected", "sleep 30"))
		defer tmuxRun(a, "kill-server")
		must(t, tmuxRun(b, "new-session", "-d", "-s", "sibling", "sleep 30"))
		defer tmuxRun(b, "kill-server")
		if err := Uninstall(ctx, a); !isUninstallBusy(err) {
			t.Fatalf("live private tmux = %v", err)
		}
		must(t, tmuxRun(a, "kill-server"))
		waitFor(t, "selected tmux gone", func() bool { return !TmuxLive(a.TmuxSocket) })
		defer func() { must(t, tmuxRun(b, "has-session", "-t", "sibling")) }()
	}

	c := controller(t, a)
	if err := Uninstall(ctx, a); !isUninstallBusy(err) {
		t.Fatalf("another controller attached = %v", err)
	}
	c.Close()
	waitFor(t, "controller detached", func() bool {
		// Let the supervisor observe the separate connection closing.
		err := Uninstall(ctx, a)
		if err != nil && !isUninstallBusy(err) {
			t.Fatal(err)
		}
		return err == nil
	})
	must(t, <-doneA)
	must(t, Uninstall(ctx, a))
	if _, err := os.Lstat(a.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("selected relay state survived: %v", err)
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "keep" {
		t.Fatalf("unrelated marker changed: %q, %v", got, err)
	}
	peer := controller(t, b)
	_, err = peer.Call(ctx, remote.Call{Op: remote.OpStatus})
	must(t, err)
	peer.Close()
}

func isUninstallBusy(err error) bool {
	var refusal *remote.Error
	return errors.Is(err, ErrUninstallBusy) || errors.As(err, &refusal) && refusal.Code == remote.CodeBusy
}

func TestUninstallResumesNamespacedCleanupAndRefusesLinks(t *testing.T) {
	h := home(t)
	l := layout(t, idA, h)
	ctx := t.Context()
	must(t, l.Prepare())
	must(t, l.CheckIdentity(true))
	marker := filepath.Join(h, "repository")
	must(t, os.Mkdir(marker, 0o700))
	link := filepath.Join(l.Dir, "substitution")
	must(t, os.Symlink(marker, link))
	if err := Uninstall(ctx, l); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("substituted link = %v", err)
	}
	must(t, os.Remove(link))

	// Replay the durable state after an interrupted cleanup. An attach must
	// not create a replacement namespace while this intent exists.
	must(t, os.Rename(l.Dir, l.removing()))
	if _, err := Start(Options{Layout: l}); !errors.Is(err, ErrUninstallFailed) {
		t.Fatalf("start during partial uninstall = %v", err)
	}
	must(t, os.Symlink(marker, filepath.Join(l.removing(), "substitution")))
	if err := Uninstall(ctx, l); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("partial cleanup followed a substituted link: %v", err)
	}
	must(t, os.Remove(filepath.Join(l.removing(), "substitution")))
	must(t, Uninstall(ctx, l))
	must(t, Uninstall(ctx, l))
	if _, err := os.Stat(marker); err != nil {
		t.Fatal(err)
	}
	// Fresh authorization can run the same profile namespace again.
	s, err := Start(Options{Layout: l})
	must(t, err)
	stopped, stop := context.WithCancel(ctx)
	stop()
	must(t, s.Run(stopped))
}

func TestUninstallRefusesUnsettledRecordsAndWrongIdentity(t *testing.T) {
	l := layout(t, idA, home(t))
	ctx := t.Context()
	must(t, l.Prepare())
	wrong := l
	wrong.Identity = idB
	must(t, wrong.CheckIdentity(true))
	if err := Uninstall(ctx, l); !errors.Is(err, ErrNamespace) {
		t.Fatalf("wrong identity = %v", err)
	}
	must(t, os.Remove(l.IDFile))
	must(t, l.CheckIdentity(true))
	j, err := journal.Open(ctx, l.Journal, journal.Options{})
	must(t, err)
	must(t, j.Create(ctx, remote.RunRef{Run: "run-a", Generation: 1}))
	must(t, j.Close())
	if err := Uninstall(ctx, l); !errors.Is(err, ErrUninstallBusy) {
		t.Fatalf("unsealed stream = %v", err)
	}
	if _, err := os.Stat(l.Journal); err != nil {
		t.Fatal(err)
	}
}

func TestUninstallRemovesOnlyPrivateFallbackSockets(t *testing.T) {
	tmp := home(t)
	h := filepath.Join(home(t), "a-home-directory-long-enough-to-require-the-relay-socket-fallback")
	must(t, os.Mkdir(h, 0o700))
	l, err := NewLayout(idA, h, tmp, os.Getuid())
	must(t, err)
	if !l.Fallback {
		t.Fatal("fixture did not use fallback sockets")
	}
	must(t, l.Prepare())
	must(t, l.CheckIdentity(true))
	sibling, err := NewLayout(idB, h, tmp, os.Getuid())
	must(t, err)
	must(t, sibling.Prepare())
	marker := filepath.Join(sibling.SocketDir, "marker")
	must(t, os.WriteFile(marker, []byte("sibling"), 0o600))
	must(t, os.Symlink(marker, l.TmuxSocket))
	if err := Uninstall(t.Context(), l); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("substituted fallback socket = %v", err)
	}
	must(t, os.Remove(l.TmuxSocket))
	for _, path := range []string{l.TmuxSocket, l.AttachSocket, l.AgentSocket} {
		listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		must(t, err)
		listener.SetUnlinkOnClose(false)
		must(t, listener.Close())
	}
	must(t, Uninstall(t.Context(), l))
	if _, err := os.Stat(l.SocketDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fallback socket directory survived: %v", err)
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "sibling" {
		t.Fatalf("sibling socket state changed: %q, %v", got, err)
	}
}
