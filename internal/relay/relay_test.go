package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/relayfixture"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/tmuxtest"
)

// TestMain lets the test binary stand in for a process of another user: with
// LUNAR_RELAY_TEST_LISTEN set it listens on that socket until killed.
// It is also the scripted agent of the runs started here.
func TestMain(m *testing.M) {
	relayfixture.RunIfAgent()
	if len(os.Args) >= 3 && os.Args[1] == "bdd" {
		os.Exit(Bdd(os.Args[2], os.Args[3:], os.Stdin, os.Stdout, os.Stderr))
	}
	if raw := os.Getenv("LUNAR_RELAY_TEST_REPLACEMENT"); raw != "" {
		os.Exit(runLiveReplacement(raw))
	}
	if path := os.Getenv("LUNAR_RELAY_TEST_LISTEN"); path != "" {
		ln, err := net.Listen("unix", path)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Chmod(path, 0o777)
		fmt.Println("listening")
		for {
			c, err := ln.Accept()
			if err != nil {
				os.Exit(1)
			}
			c.Close()
		}
	}
	os.Exit(m.Run())
}

var (
	idA = remote.Identity{Installation: "iaaaa0000", Machine: "m0001"}
	idB = remote.Identity{Installation: "ibbbb0000", Machine: "m0001"}
)

// home makes a short, disposable home directory under /tmp, so that socket
// paths stay within the system's limit without falling back.
func home(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "lrh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func layout(t *testing.T, id remote.Identity, h string) Layout {
	t.Helper()
	l, err := NewLayout(id, h, "/tmp", os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	if l.Fallback {
		t.Fatalf("socket fell back for home %s", h)
	}
	return l
}

func TestKey(t *testing.T) {
	k := Key(idA)
	if len(k) != KeyLen || k != Key(idA) {
		t.Fatalf("Key = %q, not stable or not %d long", k, KeyLen)
	}
	for _, c := range k {
		if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
			t.Fatalf("Key %q has %q", k, c)
		}
	}
	seen := map[string]remote.Identity{}
	for _, id := range []remote.Identity{idA, idB, {Installation: "iaaaa0000", Machine: "m0002"},
		{Installation: "iaaaa", Machine: "0000m0001"}, {Installation: "iaaaa0000m", Machine: "0001"}} {
		if prev, ok := seen[Key(id)]; ok {
			t.Fatalf("%v and %v share key %s", prev, id, Key(id))
		}
		seen[Key(id)] = id
	}
}

func TestSanitizeHint(t *testing.T) {
	for in, want := range map[string]string{
		"":                                  "",
		"Work":                              "work",
		"  My  Profile!! ":                  "my-profile",
		"../etc/passwd":                     "etc-passwd",
		"Été café":                          "t-caf",
		"$(rm -rf ~)":                       "rm-rf",
		"a\x00b\nc":                         "a-b-c",
		"---":                               "",
		strings.Repeat("abc ", 20):          "abc-abc-abc-abc-abc-abc",
		"abcdefghijklmnopqrstuvw xyz":       "abcdefghijklmnopqrstuvw",
		"abcdefghijklmnopqrstuvwxyz0123456": "abcdefghijklmnopqrstuvwx",
	} {
		got := SanitizeHint(in)
		if got != want {
			t.Errorf("SanitizeHint(%q) = %q, want %q", in, got, want)
		}
		if len(got) > MaxHintLen {
			t.Errorf("SanitizeHint(%q) is %d bytes", in, len(got))
		}
	}
	if got := Name("abc", "Work Laptop"); got != "work-laptop-abc" {
		t.Errorf("Name = %q", got)
	}
	if got := Name("abc", "!!"); got != "abc" {
		t.Errorf("Name without hint = %q", got)
	}
}

func TestNewLayout(t *testing.T) {
	l, err := NewLayout(idA, "/home/dev", "/tmp", 1000)
	if err != nil {
		t.Fatal(err)
	}
	k := Key(idA)
	want := Layout{Identity: idA, Key: k, UID: 1000,
		Root:         "/home/dev/.local/state/lunar-relay",
		Dir:          "/home/dev/.local/state/lunar-relay/" + k,
		Lock:         "/home/dev/.local/state/lunar-relay/" + k + "/lock",
		IDFile:       "/home/dev/.local/state/lunar-relay/" + k + "/identity.json",
		Log:          "/home/dev/.local/state/lunar-relay/" + k + "/relay.log",
		Journal:      "/home/dev/.local/state/lunar-relay/" + k + "/journal.db",
		Runs:         "/home/dev/.local/state/lunar-relay/" + k + "/runs",
		Bdd:          "/home/dev/.local/state/lunar-relay/" + k + "/bdd",
		TmuxDir:      "/home/dev/.local/state/lunar-relay/" + k + "/tmux",
		SocketDir:    "/home/dev/.local/state/lunar-relay/" + k,
		Socket:       "/home/dev/.local/state/lunar-relay/" + k + "/relay.sock",
		BoardSocket:  "/home/dev/.local/state/lunar-relay/" + k + "/bdd.sock",
		AttachSocket: "/home/dev/.local/state/lunar-relay/" + k + "/link.sock",
		AgentSocket:  "/home/dev/.local/state/lunar-relay/" + k + "/lunar-auth",
		TmuxSocket:   "/home/dev/.local/state/lunar-relay/" + k + "/tmux/tmux.sock",
	}
	if l != want {
		t.Fatalf("layout\n%+v\nwant\n%+v", l, want)
	}
	lb, _ := NewLayout(idB, "/home/dev", "/tmp", 1000)
	if lb.Dir == l.Dir || lb.TmuxSocket == l.TmuxSocket || lb.Socket == l.Socket || lb.BoardSocket == l.BoardSocket || lb.AttachSocket == l.AttachSocket || lb.AgentSocket == l.AgentSocket {
		t.Fatal("two identities share a path")
	}

	long := "/home/" + strings.Repeat("x", MaxSocketPath-40)
	f, err := NewLayout(idA, long, "/tmp", 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !f.Fallback || f.SocketBase != "/tmp/lunar-relay-1000" || f.Socket != "/tmp/lunar-relay-1000/"+k+"/relay.sock" ||
		f.TmuxSocket != "/tmp/lunar-relay-1000/"+k+"/tmux.sock" || f.TmuxDir != long+"/.local/state/lunar-relay/"+k+"/tmux" {
		t.Fatalf("fallback layout %+v", f)
	}
	for _, p := range []string{f.Socket, f.TmuxSocket, f.BoardSocket, f.AttachSocket, f.AgentSocket} {
		if len(p) > MaxSocketPath {
			t.Fatalf("%s is longer than %d", p, MaxSocketPath)
		}
	}
	if _, err := NewLayout(idA, long, "/"+strings.Repeat("t", MaxSocketPath), 1000); !errors.Is(err, ErrPathTooLong) {
		t.Fatalf("long tmp: %v", err)
	}
	for _, bad := range []remote.Identity{{Installation: "", Machine: "m"}, {Installation: "i", Machine: "../m"},
		{Installation: "-i", Machine: "m"}, {Installation: "i", Machine: "m n"}} {
		if _, err := NewLayout(bad, "/home/dev", "/tmp", 1000); err == nil {
			t.Errorf("NewLayout(%+v) accepted", bad)
		}
	}
	if _, err := NewLayout(idA, "home", "/tmp", 1000); err == nil {
		t.Error("relative home accepted")
	}
}

func mode(t *testing.T, path string) fs.FileMode {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode()
}

func TestPrepareMakesPrivateDirectories(t *testing.T) {
	old := syscall.Umask(0)
	defer syscall.Umask(old)
	h := home(t)
	l := layout(t, idA, h)
	if err := l.Prepare(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{l.Root, l.Dir, l.TmuxDir} {
		if m := mode(t, d); m != fs.ModeDir|0o700 {
			t.Errorf("%s mode %v", d, m)
		}
	}
	if err := l.Prepare(); err != nil {
		t.Fatalf("second Prepare: %v", err)
	}

	// The fallback socket directory is private too.
	tmp := home(t)
	long := filepath.Join(h, strings.Repeat("x", MaxSocketPath-40))
	f, err := NewLayout(idA, long, tmp, os.Getuid())
	if err != nil || !f.Fallback {
		t.Fatalf("fallback: %v %+v", err, f)
	}
	if err := f.Prepare(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{f.SocketBase, f.SocketDir, f.TmuxDir} {
		if m := mode(t, d); m != fs.ModeDir|0o700 {
			t.Errorf("%s mode %v", d, m)
		}
	}
}

func TestPrepareRefusesPathsThatAreNotPrivate(t *testing.T) {
	cases := map[string]func(l Layout) string{
		"open state directory": func(l Layout) string {
			must(t, os.MkdirAll(l.Dir, 0o700))
			must(t, os.Chmod(l.Dir, 0o755))
			return l.Dir
		},
		"group-writable root": func(l Layout) string {
			must(t, os.MkdirAll(l.Root, 0o700))
			must(t, os.Chmod(l.Root, 0o770))
			return l.Root
		},
		"symbolic link for the state directory": func(l Layout) string {
			must(t, os.MkdirAll(l.Root, 0o700))
			must(t, os.Symlink(t.TempDir(), l.Dir))
			return l.Dir
		},
		"file for the tmux directory": func(l Layout) string {
			must(t, os.MkdirAll(l.Dir, 0o700))
			must(t, os.WriteFile(l.TmuxDir, nil, 0o600))
			return l.TmuxDir
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			l := layout(t, idA, home(t))
			path := setup(l)
			before := mode(t, path)
			err := l.Prepare()
			var ue *UnsafeError
			if !errors.Is(err, ErrUnsafe) || !errors.As(err, &ue) || ue.Path != path {
				t.Fatalf("Prepare = %v, want unsafe %s", err, path)
			}
			if after := mode(t, path); after != before {
				t.Fatalf("Prepare changed %s from %v to %v", path, before, after)
			}
			_, err = Start(Options{Layout: l})
			if !errors.Is(err, ErrUnsafe) {
				t.Fatalf("Start = %v", err)
			}
		})
	}
}

// unsafeKinds put something other than a regular file at a relay file's path.
var unsafeKinds = map[string]func(t *testing.T, path string){
	"symbolic link": func(t *testing.T, path string) {
		target := filepath.Join(filepath.Dir(path), "target")
		must(t, os.WriteFile(target, nil, 0o600))
		must(t, os.Symlink(target, path))
	},
	"dangling symbolic link": func(t *testing.T, path string) {
		must(t, os.Symlink(filepath.Join(filepath.Dir(path), "missing"), path))
	},
	"directory":  func(t *testing.T, path string) { must(t, os.Mkdir(path, 0o700)) },
	"named pipe": func(t *testing.T, path string) { must(t, syscall.Mkfifo(path, 0o600)) },
}

// TestRelayFilesMustBeRegular puts a link, directory or named pipe at the
// lock, identity and log paths: every entry point refuses it at once, naming
// the path, without waiting on it, changing it or starting a supervisor.
func TestRelayFilesMustBeRegular(t *testing.T) {
	files := map[string]func(Layout) string{
		"lock":     func(l Layout) string { return l.Lock },
		"identity": func(l Layout) string { return l.IDFile },
		"log":      func(l Layout) string { return l.Log },
		"journal":  func(l Layout) string { return l.Journal },
	}
	for file, pathOf := range files {
		for kind, setup := range unsafeKinds {
			t.Run(file+"/"+kind, func(t *testing.T) {
				l := layout(t, idA, home(t))
				must(t, l.Prepare())
				path := pathOf(l)
				setup(t, path)
				before := mode(t, path)
				unsafe := func(what string, err error) {
					t.Helper()
					var ue *UnsafeError
					if !errors.As(err, &ue) || ue.Path != path {
						t.Fatalf("%s = %v, want unsafe %s", what, err, path)
					}
				}
				timed := func(what string, f func() error) {
					t.Helper()
					done := make(chan error, 1)
					go func() { done <- f() }()
					select {
					case err := <-done:
						unsafe(what, err)
					case <-time.After(2 * time.Second):
						t.Fatalf("%s blocked on %s", what, path)
					}
				}
				timed("Prepare", l.Prepare)
				timed("Start", func() error {
					s, err := Start(Options{Layout: l, LiveWork: func() bool { return false }})
					if err == nil {
						s.Run(canceled())
					}
					return err
				})
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				spawned := false
				timed("Connect", func() error {
					_, err := Connect(ctx, l, func(context.Context) error { spawned = true; return nil })
					return err
				})
				if spawned {
					t.Fatal("spawned a supervisor")
				}
				switch file {
				case "identity":
					timed("CheckIdentity", func() error { return l.CheckIdentity(true) })
				case "log":
					timed("OpenLog", func() error {
						f, err := l.OpenLog()
						if err == nil {
							f.Close()
						}
						return err
					})
				case "lock":
					timed("acquireLock", func() error {
						lf, err := acquireLock(l.Lock, l.UID)
						if err == nil {
							lf.release()
						}
						return err
					})
				}
				if after := mode(t, path); after != before {
					t.Fatalf("%s changed from %v to %v", path, before, after)
				}
				if _, err := os.Lstat(l.Socket); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("a supervisor listened: %v", err)
				}
			})
		}
	}
}

// TestOpenPrivateFile checks the open itself, apart from the Lstat before it.
func TestOpenPrivateFile(t *testing.T) {
	dir := home(t)
	uid := os.Getuid()
	reg := filepath.Join(dir, "reg")
	f, err := openPrivateFile(reg, os.O_WRONLY|os.O_APPEND|os.O_CREATE, uid)
	must(t, err)
	if _, err := f.WriteString("x"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if m := mode(t, reg); m != 0o600 {
		t.Fatalf("created with mode %v", m)
	}
	if _, err := openPrivateFile(reg, os.O_RDONLY, uid+1); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("another owner: %v", err)
	}
	if _, err := openPrivateFile(filepath.Join(dir, "absent"), os.O_RDONLY, uid); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("absent: %v", err)
	}
}

func canceled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestPrepareRefusesAnotherOwner(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to make a directory of another user")
	}
	t.Run("state directory", func(t *testing.T) {
		l := layout(t, idA, home(t))
		must(t, os.MkdirAll(l.Dir, 0o700))
		must(t, os.Chown(l.Dir, 65534, 65534))
		if err := l.Prepare(); !errors.Is(err, ErrUnsafe) || !strings.Contains(err.Error(), "belongs to uid 65534") {
			t.Fatalf("Prepare = %v", err)
		}
	})
	t.Run("fallback socket directory in tmp", func(t *testing.T) {
		h, tmp := home(t), home(t)
		l, err := NewLayout(idA, filepath.Join(h, strings.Repeat("x", MaxSocketPath-40)), tmp, os.Getuid())
		if err != nil || !l.Fallback {
			t.Fatal(err)
		}
		// Another user got to the shared name first.
		must(t, os.Mkdir(l.SocketBase, 0o700))
		must(t, os.Chown(l.SocketBase, 65534, 65534))
		if err := l.Prepare(); !errors.Is(err, ErrUnsafe) || !strings.Contains(err.Error(), l.SocketBase) {
			t.Fatalf("Prepare = %v", err)
		}
	})
	t.Run("lock file", func(t *testing.T) {
		l := layout(t, idA, home(t))
		must(t, l.Prepare())
		must(t, os.WriteFile(l.Lock, nil, 0o600))
		must(t, os.Chown(l.Lock, 65534, 65534))
		if _, err := Start(Options{Layout: l}); !errors.Is(err, ErrUnsafe) {
			t.Fatalf("Start = %v", err)
		}
	})
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestCheckIdentity(t *testing.T) {
	h := home(t)
	l := layout(t, idA, h)
	must(t, l.Prepare())
	must(t, l.CheckIdentity(false))
	if _, err := os.Stat(l.IDFile); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("CheckIdentity(false) wrote the file: %v", err)
	}
	must(t, l.CheckIdentity(true))
	if m := mode(t, l.IDFile); m != 0o600 {
		t.Fatalf("identity mode %v", m)
	}
	must(t, l.CheckIdentity(false))

	// A state directory recording another identity at this key.
	other := l
	other.Identity = idB
	if err := other.CheckIdentity(true); !errors.Is(err, ErrNamespace) {
		t.Fatalf("other identity: %v", err)
	}
	if _, err := Start(Options{Layout: other}); !errors.Is(err, ErrNamespace) {
		t.Fatalf("Start for other identity: %v", err)
	}
	must(t, os.WriteFile(l.IDFile, []byte("not json"), 0o600))
	if err := l.CheckIdentity(false); !errors.Is(err, ErrNamespace) {
		t.Fatalf("garbage identity: %v", err)
	}
	must(t, os.Remove(l.IDFile))
	must(t, os.Symlink(filepath.Join(h, "elsewhere"), l.IDFile))
	if err := l.CheckIdentity(true); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("symbolic link identity: %v", err)
	}
}

// running starts a supervisor of l and runs it until the test ends.
func running(t *testing.T, opts Options) (*Supervisor, <-chan error) {
	t.Helper()
	s, err := Start(opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		done <- s.Run(ctx)
		close(finished)
	}()
	t.Cleanup(func() {
		cancel()
		<-finished
	})
	return s, done
}

// status dials the relay at socket as a controller for id and asks its status.
func status(t *testing.T, socket string, id remote.Identity) (remote.Status, error) {
	t.Helper()
	c, err := dialSupervisor(socket, os.Getuid())
	if err != nil {
		return remote.Status{}, err
	}
	return statusOver(t, c, id)
}

func statusOver(t *testing.T, c net.Conn, id remote.Identity) (remote.Status, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := remote.Dial(ctx, c, remote.Config{Identity: id})
	if err != nil {
		return remote.Status{}, err
	}
	defer conn.Close()
	r, err := conn.Call(ctx, remote.Call{Op: remote.OpStatus})
	if err != nil {
		return remote.Status{}, err
	}
	var s remote.Status
	return s, json.Unmarshal(r.Result, &s)
}

func TestSupervisorServesStatusAndRefusesOtherProfiles(t *testing.T) {
	l := layout(t, idA, home(t))
	s, _ := running(t, Options{Layout: l, Software: "lunar-relay/test", LiveWork: func() bool { return false }})
	if m := mode(t, l.Socket); m != fs.ModeSocket|0o600 {
		t.Errorf("socket mode %v", m)
	}
	st, err := status(t, l.Socket, idA)
	if err != nil {
		t.Fatal(err)
	}
	if st.Instance != s.Instance() || st.Software != "lunar-relay/test" || st.Runs == nil || len(st.Runs) != 0 {
		t.Fatalf("status %+v", st)
	}
	for _, id := range []remote.Identity{idB, {Installation: idA.Installation, Machine: "m0002"}} {
		if _, err := status(t, l.Socket, id); !errors.Is(err, remote.ErrWrongProfile) {
			t.Fatalf("status as %+v: %v", id, err)
		}
	}
	// Ops are names in a fixed table; anything else is not applied.
	c, err := dialSupervisor(l.Socket, os.Getuid())
	must(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := remote.Dial(ctx, c, remote.Config{Identity: idA})
	must(t, err)
	defer conn.Close()
	for _, op := range []string{remote.OpLaunch, "sh -c id", "relay.exec"} {
		_, err := conn.Call(ctx, remote.Call{Op: op, Operation: "op1", Run: &remote.RunRef{Run: "run1", Generation: 1}, Args: json.RawMessage(`{"cwd":"/"}`)})
		var re *remote.Error
		if !errors.As(err, &re) || re.Code != remote.CodeUnsupportedOp || re.Outcome != remote.NotApplied {
			t.Fatalf("%s: %v", op, err)
		}
	}
	if st, err := status(t, l.Socket, idA); err != nil || st.Instance != s.Instance() {
		t.Fatalf("status after refusals: %+v %v", st, err)
	}
}

func TestOneSupervisorPerLayout(t *testing.T) {
	l := layout(t, idA, home(t))
	s, _ := running(t, Options{Layout: l, LiveWork: func() bool { return false }})
	if _, err := Start(Options{Layout: l}); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Start = %v", err)
	}
	// The loser left the live socket alone.
	if st, err := status(t, l.Socket, idA); err != nil || st.Instance != s.Instance() {
		t.Fatalf("status %+v %v", st, err)
	}
	data, err := os.ReadFile(l.Lock)
	must(t, err)
	if strings.TrimSpace(string(data)) != fmt.Sprint(os.Getpid()) {
		t.Fatalf("lock records %q", data)
	}
}

func TestStaleSocketIsReplaced(t *testing.T) {
	l := layout(t, idA, home(t))
	must(t, l.Prepare())
	// A dead supervisor's socket: bound, nobody listening.
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: l.Socket, Net: "unix"})
	must(t, err)
	ln.SetUnlinkOnClose(false)
	ln.Close()
	if _, err := dialSupervisor(l.Socket, os.Getuid()); !errors.Is(err, errNoSupervisor) {
		t.Fatalf("dial stale socket: %v", err)
	}
	s, _ := running(t, Options{Layout: l, LiveWork: func() bool { return false }})
	if st, err := status(t, l.Socket, idA); err != nil || st.Instance != s.Instance() {
		t.Fatalf("status %+v %v", st, err)
	}
}

func TestRemovedSocketIsRestored(t *testing.T) {
	l := layout(t, idA, home(t))
	s, _ := running(t, Options{Layout: l, Idle: 40 * time.Millisecond, LiveWork: func() bool { return true }})
	must(t, os.Remove(l.Socket))
	waitFor(t, "socket restored", func() bool {
		st, err := status(t, l.Socket, idA)
		return err == nil && st.Instance == s.Instance()
	})
	// Replaced by something else: listen again in its place.
	must(t, os.Remove(l.Socket))
	must(t, os.WriteFile(l.Socket, nil, 0o600))
	waitFor(t, "socket restored over a file", func() bool {
		st, err := status(t, l.Socket, idA)
		return err == nil && st.Instance == s.Instance()
	})
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestIdleExitWaitsForConnectionsAndLiveWork(t *testing.T) {
	l := layout(t, idA, home(t))
	var live atomic.Bool
	live.Store(true)
	idle := 60 * time.Millisecond
	s, done := running(t, Options{Layout: l, Idle: idle, LiveWork: live.Load})

	// Live work keeps it, with nobody attached.
	time.Sleep(5 * idle)
	if st, err := status(t, l.Socket, idA); err != nil || st.Instance != s.Instance() {
		t.Fatalf("exited with live work: %+v %v", st, err)
	}

	// An attached controller keeps it, without live work.
	c, err := dialSupervisor(l.Socket, os.Getuid())
	must(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := remote.Dial(ctx, c, remote.Config{Identity: idA})
	must(t, err)
	live.Store(false)
	time.Sleep(5 * idle)
	if _, err := conn.Call(ctx, remote.Call{Op: remote.OpStatus}); err != nil {
		t.Fatalf("exited with a controller attached: %v", err)
	}
	select {
	case err := <-done:
		t.Fatalf("Run returned %v", err)
	default:
	}

	// Once alone and idle, it exits, removes its socket and frees the lock.
	conn.Close()
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("did not exit when idle")
	}
	if _, err := os.Lstat(l.Socket); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("socket left behind: %v", err)
	}
	s2, _ := running(t, Options{Layout: l, LiveWork: func() bool { return false }})
	if s2.Instance() == s.Instance() {
		t.Fatal("instance reused")
	}
}

// TestConcurrentConnectsShareOneSupervisor races attaches against each other
// and against a supervisor's idle exit: every one reaches a live supervisor,
// and never two supervisors run at once.
func TestConcurrentConnectsShareOneSupervisor(t *testing.T) {
	l := layout(t, idA, home(t))
	var (
		mu      sync.Mutex
		running int
		most    int
		started []string
		wg      sync.WaitGroup
	)
	t.Cleanup(wg.Wait)
	spawn := func(context.Context) error {
		s, err := Start(Options{Layout: l, Idle: 30 * time.Millisecond, LiveWork: func() bool { return false }})
		if err != nil {
			return err
		}
		mu.Lock()
		running++
		most = max(most, running)
		started = append(started, s.Instance())
		mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.Run(context.Background())
			mu.Lock()
			running--
			mu.Unlock()
		}()
		return nil
	}
	for round := range 5 {
		var cw sync.WaitGroup
		instances := make([]string, 8)
		errs := make([]error, 8)
		for i := range instances {
			cw.Add(1)
			go func() {
				defer cw.Done()
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				c, err := Connect(ctx, l, spawn)
				if err != nil {
					errs[i] = err
					return
				}
				st, err := statusOver(t, c, idA)
				instances[i], errs[i] = st.Instance, err
			}()
		}
		cw.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d connect %d: %v", round, i, err)
			}
		}
		// Let it go idle and exit, or catch it exiting, next round.
		time.Sleep(time.Duration(round) * 25 * time.Millisecond)
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if most != 1 {
		t.Fatalf("%d supervisors ran at once", most)
	}
	if len(started) == 0 {
		t.Fatal("no supervisor started")
	}
}

func TestConnectReportsRefusals(t *testing.T) {
	l := layout(t, idA, home(t))
	must(t, l.Prepare())
	must(t, os.Chmod(l.TmuxDir, 0o755))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	spawned := false
	if _, err := Connect(ctx, l, func(context.Context) error { spawned = true; return nil }); !errors.Is(err, ErrUnsafe) {
		t.Fatalf("Connect = %v", err)
	}
	if spawned {
		t.Fatal("spawned a supervisor for an unsafe layout")
	}
	must(t, os.Chmod(l.TmuxDir, 0o700))

	// A supervisor that never comes up is reported once the time is out.
	short, cancel2 := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel2()
	_, err := Connect(short, l, func(context.Context) error { return ErrLocked })
	if !errors.Is(err, ErrStart) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Connect = %v", err)
	}
	_, err = Connect(ctx, l, func(context.Context) error { return fmt.Errorf("%w: from the supervisor", ErrNamespace) })
	if !errors.Is(err, ErrNamespace) {
		t.Fatalf("Connect = %v", err)
	}
}

func TestDialRefusesAnotherUsersListener(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root to run a listener as another user")
	}
	dir := home(t)
	must(t, os.Chmod(dir, 0o777))
	sock := filepath.Join(dir, "s")
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "LUNAR_RELAY_TEST_LISTEN="+sock)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	out, err := cmd.StdoutPipe()
	must(t, err)
	must(t, cmd.Start())
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	buf := make([]byte, 16)
	if n, err := out.Read(buf); err != nil || !strings.HasPrefix(string(buf[:n]), "listening") {
		t.Fatalf("helper: %q %v", buf[:n], err)
	}
	_, err = dialSupervisor(sock, os.Getuid())
	if !errors.Is(err, ErrUnsafe) || !strings.Contains(err.Error(), "served by uid 65534") {
		t.Fatalf("dial = %v", err)
	}
}

func TestReadyRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want error
	}{
		{nil, nil},
		{ErrLocked, ErrLocked},
		{&UnsafeError{Path: "/x", Reason: "is a\nsymbolic link"}, ErrUnsafe},
		{fmt.Errorf("%w: other", ErrNamespace), ErrNamespace},
		{fmt.Errorf("%w: long", ErrPathTooLong), ErrPathTooLong},
	} {
		r, w, err := os.Pipe()
		must(t, err)
		ReportReady(w, tc.err)
		buf := make([]byte, 256)
		n, _ := r.Read(buf)
		r.Close()
		line := strings.TrimSuffix(string(buf[:n]), "\n")
		if strings.Contains(line, "\n") {
			t.Fatalf("ready line %q spans lines", line)
		}
		got := parseReady(line)
		if tc.want == nil && got != nil || tc.want != nil && !errors.Is(got, tc.want) {
			t.Fatalf("%v: parsed %v", tc.err, got)
		}
	}
	if err := parseReady("other text"); err == nil {
		t.Fatal("unknown line accepted")
	}
}

func TestTmuxLive(t *testing.T) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	sock := filepath.Join(tmuxtest.Dir(t, "lunar-relay-live"), "t")
	if TmuxLive(sock) {
		t.Fatal("live without a socket")
	}
	run := func(args ...string) error {
		return exec.Command(tmux, append([]string{"-S", sock, "-f", "/dev/null"}, args...)...).Run()
	}
	must(t, run("new-session", "-d", "-s", "work", "sleep 60"))
	if !TmuxLive(sock) {
		t.Fatal("not live with a session")
	}
	must(t, run("kill-server"))
	waitFor(t, "tmux server gone", func() bool { return !TmuxLive(sock) })
	// A socket left by a server that died is no live work.
	os.Remove(sock)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	must(t, err)
	ln.SetUnlinkOnClose(false)
	ln.Close()
	if TmuxLive(sock) {
		t.Fatal("live with a stale socket")
	}
}

// controller attaches to the relay of l and stays.
func controller(t *testing.T, l Layout) *remote.Conn {
	t.Helper()
	c, err := dialSupervisor(l.Socket, os.Getuid())
	must(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := remote.Dial(ctx, c, remote.Config{Identity: l.Identity})
	must(t, err)
	t.Cleanup(func() { conn.Close() })
	return conn
}

// TestHandover makes a supervisor leave for its successor, but only when that
// interrupts nothing.
func TestHandover(t *testing.T) {
	l := layout(t, idA, home(t))
	var live atomic.Bool
	live.Store(true)
	s, done := running(t, Options{Layout: l, LiveWork: live.Load, Build: func() string { return "sum" }})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn := controller(t, l)
	if !conn.Peer().Has(remote.CapabilityHandover) {
		t.Fatal("the capability is not advertised")
	}
	if conn.Peer().Has(remote.CapabilityLiveHandover) {
		t.Fatal("advertised live handover without a handler")
	}
	if _, err := conn.Call(ctx, remote.Call{Op: remote.OpLiveHandover}); err == nil {
		t.Fatal("accepted live handover without a handler")
	} else {
		var e *remote.Error
		if !errors.As(err, &e) || e.Code != remote.CodeUnsupportedOp || e.Outcome != remote.NotApplied {
			t.Fatalf("unimplemented live handover: %v", err)
		}
	}
	handover := func(what string, want bool) {
		t.Helper()
		_, err := conn.Call(ctx, remote.Call{Op: remote.OpHandover})
		var e *remote.Error
		if want && err != nil || !want && (!errors.As(err, &e) || e.Code != remote.CodeBusy || e.Outcome != remote.NotApplied) {
			t.Fatalf("%s: %v", what, err)
		}
	}
	handover("with live work", false)
	live.Store(false)

	j, err := s.Journal()
	must(t, err)
	if _, _, err := j.Begin(ctx, remote.Call{Op: remote.OpStop, Operation: "op-1", Run: &remote.RunRef{Run: "run-1", Generation: 1}}); err != nil {
		t.Fatal(err)
	}
	handover("with an unsettled operation", false)
	must(t, j.Finish(ctx, "op-1", remote.Reply{}, nil))

	other := controller(t, l)
	handover("with another controller", false)
	other.Close()
	waitFor(t, "the other controller to leave", func() bool { return s.attached() == 1 })
	if st, err := status(t, l.Socket, idA); err != nil || st.Instance != s.Instance() || st.Build != "sum" {
		t.Fatalf("status %+v, %v", st, err)
	}
	waitFor(t, "the status controller to leave", func() bool { return s.attached() == 1 })

	handover("when free", true)
	if _, err := os.Lstat(l.Socket); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the socket is still there: %v", err)
	}
	if _, err := conn.Call(ctx, remote.Call{Op: remote.OpStatus}); err == nil {
		t.Fatal("served a call after the handover")
	}
	conn.Close()
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("did not exit")
	}
	next, _ := running(t, Options{Layout: l, LiveWork: live.Load})
	if next.Instance() == s.Instance() {
		t.Fatal("same instance")
	}
}

// TestHandoverIsTakenBack has work become live after the handover was granted.
func TestHandoverIsTakenBack(t *testing.T) {
	l := layout(t, idA, home(t))
	var live atomic.Bool
	s, done := running(t, Options{Layout: l, LiveWork: live.Load})
	conn := controller(t, l)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := conn.Call(ctx, remote.Call{Op: remote.OpHandover}); err != nil {
		t.Fatal(err)
	}
	live.Store(true)
	conn.Close()
	waitFor(t, "the relay to listen again", func() bool {
		st, err := status(t, l.Socket, idA)
		return err == nil && st.Instance == s.Instance()
	})
	select {
	case err := <-done:
		t.Fatalf("exited: %v", err)
	default:
	}
}

// TestRefusedControllersDoNotKeepRelay lets an incompatible controller that
// keeps trying not hold off the idle exit it is waiting for.
func TestRefusedControllersDoNotKeepRelay(t *testing.T) {
	l := layout(t, idA, home(t))
	_, done := running(t, Options{Layout: l, Idle: 400 * time.Millisecond, LiveWork: func() bool { return false }})
	end := time.After(10 * time.Second)
	for {
		if c, err := dialSupervisor(l.Socket, os.Getuid()); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			remote.Dial(ctx, c, remote.Config{Identity: idA, Min: remote.MaxProtocol + 1, Max: remote.MaxProtocol + 1})
			cancel()
		}
		select {
		case err := <-done:
			must(t, err)
			return
		case <-end:
			t.Fatal("still running")
		case <-time.After(150 * time.Millisecond):
		}
	}
}
