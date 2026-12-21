package openssh

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/sshtarget"
)

// fakeSSH stands in for system ssh. It records its arguments, environment and
// whether it could open a terminal, then acts as FAKE_SSH_MODE says. By
// default it plays a server: it prints a login banner on stderr and login
// script output on stdout, and runs the command line through a login shell, in
// a fake remote home, with a fake uname first on PATH.
const fakeSSH = `#!/bin/sh
log=$FAKE_SSH_LOG
: > "$log.args"
for a in "$@"; do printf '%s\0' "$a" >> "$log.args"; done
env > "$log.env"
if (: < /dev/tty) 2>/dev/null; then echo yes > "$log.tty"; else echo no > "$log.tty"; fi
echo $$ > "$log.pid"
while [ $# -gt 0 ]; do a=$1; shift; [ "$a" = "--" ] && break; done
shift
cmd=$*
case $FAKE_SSH_MODE in
fail) printf '%s\n' "$FAKE_SSH_STDERR" >&2; exit 255;;
hang) sleep 300 & echo $! > "$log.child"; wait; exit 0;;
esac
[ -n "$FAKE_SSH_BANNER" ] && printf '%s\n' "$FAKE_SSH_BANNER" >&2
[ -n "$FAKE_SSH_MOTD" ] && printf '%s' "$FAKE_SSH_MOTD"
cd "$FAKE_REMOTE_HOME" || exit 255
HOME=$FAKE_REMOTE_HOME PATH=$FAKE_REMOTE_PATH exec "${FAKE_REMOTE_SHELL:-/bin/sh}" -c "$cmd"
`

const fakeUname = `#!/bin/sh
case $1 in
-s) printf '%s\n' "${FAKE_UNAME_S:-Linux}";;
-m) printf '%s\n' "${FAKE_UNAME_M:-x86_64}";;
*) exit 1;;
esac
`

type fake struct {
	t      *testing.T
	client *Client
	log    string
	home   string // the fake remote home, links resolved
	env    map[string]string
}

func writeScript(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
}

func newFake(t *testing.T) *fake {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fake{t: t, log: filepath.Join(base, "log", "ssh"), home: filepath.Join(base, "remote home")}
	writeScript(t, filepath.Join(base, "local bin", "ssh"), fakeSSH)
	writeScript(t, filepath.Join(base, "remote bin", "uname"), fakeUname)
	if err := os.MkdirAll(filepath.Join(base, "log"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(f.home, 0o755); err != nil {
		t.Fatal(err)
	}
	f.env = map[string]string{
		"PATH":                "/usr/bin:/bin",
		"HOME":                filepath.Join(base, "local home"),
		"SSH_AUTH_SOCK":       filepath.Join(base, "agent.sock"),
		"FAKE_SSH_LOG":        f.log,
		"FAKE_REMOTE_HOME":    f.home,
		"FAKE_REMOTE_PATH":    filepath.Join(base, "remote bin") + ":/usr/bin:/bin",
		"FAKE_SSH_BANNER":     "Authorized use only. SECRET-BANNER-TEXT",
		"FAKE_SSH_MOTD":       "welcome from .bashrc SECRET-MOTD-TEXT\nno newline at the end",
		"SSH_ASKPASS_REQUIRE": "force",
	}
	f.client = &Client{Program: filepath.Join(base, "local bin", "ssh"), ProbeTimeout: 10 * time.Second}
	return f
}

func (f *fake) set(kv ...string) {
	for i := 0; i < len(kv); i += 2 {
		f.env[kv[i]] = kv[i+1]
	}
}

func (f *fake) sync() {
	f.client.Env = f.client.Env[:0]
	for k, v := range f.env {
		f.client.Env = append(f.client.Env, k+"="+v)
	}
}

func (f *fake) probe(dest string, dir *sshtarget.Dir) (Platform, error) {
	f.t.Helper()
	f.sync()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return f.client.Probe(ctx, dest, dir)
}

func (f *fake) args() []string {
	f.t.Helper()
	b, err := os.ReadFile(f.log + ".args")
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
}

func (f *fake) read(suffix string) string {
	f.t.Helper()
	b, err := os.ReadFile(f.log + suffix)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

func (f *fake) mkdir(rel string) string {
	f.t.Helper()
	p := filepath.Join(f.home, rel)
	if err := os.MkdirAll(p, 0o755); err != nil {
		f.t.Fatal(err)
	}
	return p
}

func dir(t *testing.T, s string) *sshtarget.Dir {
	t.Helper()
	d, err := sshtarget.ParseDir(s)
	if err != nil {
		t.Fatal(err)
	}
	return &d
}

func TestArguments(t *testing.T) {
	f := newFake(t)
	if _, err := f.probe("lab-box", nil); err != nil {
		t.Fatal(err)
	}
	want := []string{"-T", "-x", "-e", "none", "-o", "BatchMode=yes", "-o", "ClearAllForwardings=yes", "--", "lab-box", probeCommand}
	if got := f.args(); !slices.Equal(got, want) {
		t.Fatalf("ssh ran with\n%q\nwant\n%q", got, want)
	}
	f.client.ConfigFile = "/tmp/a config"
	if _, err := f.probe("user@lab.example", nil); err != nil {
		t.Fatal(err)
	}
	want = slices.Concat([]string{"-F", "/tmp/a config"}, want[:9], []string{"user@lab.example", probeCommand})
	got := f.args()
	if !slices.Equal(got, want) {
		t.Fatalf("ssh ran with\n%q\nwant\n%q", got, want)
	}
	// Nothing about the agent, host keys, identity, port or sharing is set:
	// the user's configuration decides them.
	for _, a := range got[:len(got)-1] {
		low := strings.ToLower(a)
		for _, bad := range []string{"forwardagent", "stricthostkey", "knownhosts", "identity", "port", "control", "proxy", "user="} {
			if strings.Contains(low, bad) {
				t.Errorf("argument %q overrides %s", a, bad)
			}
		}
		if a == "-A" || a == "-a" || a == "-i" || a == "-p" || a == "-J" || a == "-S" || a == "-M" {
			t.Errorf("argument %q overrides the user's configuration", a)
		}
	}
}

func TestEnvironmentAndNoTerminal(t *testing.T) {
	f := newFake(t)
	if _, err := f.probe("lab", nil); err != nil {
		t.Fatal(err)
	}
	env := strings.Split(f.read(".env"), "\n")
	if !slices.Contains(env, "SSH_AUTH_SOCK="+f.env["SSH_AUTH_SOCK"]) {
		t.Error("SSH_AUTH_SOCK did not reach ssh")
	}
	if !slices.Contains(env, "SSH_ASKPASS_REQUIRE=never") || slices.Contains(env, "SSH_ASKPASS_REQUIRE=force") {
		t.Error("SSH_ASKPASS_REQUIRE is not never")
	}
	if got := strings.TrimSpace(f.read(".tty")); got != "no" {
		t.Errorf("ssh could open a terminal to prompt on: %s", got)
	}
}

// TestEffectiveConfiguration asks the installed ssh what it would use with
// Lunar's options and a temporary configuration file. ssh -G connects to
// nothing.
func TestEffectiveConfiguration(t *testing.T) {
	sshPath, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh installed")
	}
	tmp := t.TempDir()
	config := filepath.Join(tmp, "ssh config")
	text := `Host on
  HostName on.invalid
  ForwardAgent yes
Host off
  HostName off.invalid
  ForwardAgent no
Host *
  Port 2222
  User lab-user
  ProxyJump jump.invalid
  IdentityFile ` + tmp + `/id_lab
  ControlMaster auto
  ControlPath ` + tmp + `/cm-%C
  ControlPersist 10m
  StrictHostKeyChecking yes
  LocalForward 8080 localhost:80
  DynamicForward 1080
`
	if err := os.WriteFile(config, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Client{ConfigFile: config}
	for _, tc := range []struct{ dest, agent string }{{"on", "yes"}, {"off", "no"}, {"plain.invalid", "no"}} {
		args := append([]string{"-G"}, c.args(tc.dest, "true")...)
		cmd := exec.Command(sshPath, args...)
		cmd.Env = []string{"HOME=" + tmp, "PATH=/usr/bin:/bin"}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("ssh -G: %v", err)
		}
		got := map[string]string{}
		for _, l := range strings.Split(string(out), "\n") {
			k, v, _ := strings.Cut(l, " ")
			got[k] = v
		}
		for k, v := range map[string]string{
			"forwardagent":          tc.agent,
			"port":                  "2222",
			"user":                  "lab-user",
			"proxyjump":             "jump.invalid",
			"controlmaster":         "auto",
			"controlpersist":        "600",
			"stricthostkeychecking": "true",
			"batchmode":             "yes",
			"clearallforwardings":   "yes",
			"forwardx11":            "no",
			"requesttty":            "false",
			"escapechar":            "none",
		} {
			if got[k] != v {
				t.Errorf("%s: %s is %q, want %q", tc.dest, k, got[k], v)
			}
		}
		if !strings.Contains(got["identityfile"], "id_lab") {
			t.Errorf("%s: identityfile is %q", tc.dest, got["identityfile"])
		}
		for _, k := range []string{"localforward", "dynamicforward"} {
			if _, ok := got[k]; ok {
				t.Errorf("%s: %s survived ClearAllForwardings", tc.dest, k)
			}
		}
	}
}

func TestProbeReportsPlatformAndDirectory(t *testing.T) {
	f := newFake(t)
	beta := f.mkdir("work/beta folder")
	if err := os.Symlink(beta, filepath.Join(f.home, "link to beta")); err != nil {
		t.Fatal(err)
	}
	odd := f.mkdir(`odd $(touch pwned) 'q' "d" \n; x`)
	if err := os.WriteFile(filepath.Join(f.home, "a file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	absolute := f.mkdir("abs dir/with space")
	for _, tc := range []struct {
		machine, arch string
		dir           string
		state         DirState
		path          string
	}{
		{"x86_64", "amd64", "", "", ""},
		{"aarch64", "arm64", "~/work/beta folder", DirOK, beta},
		{"x86_64", "amd64", "work/beta folder", DirOK, beta},
		{"x86_64", "amd64", "~/link to beta", DirOK, beta},
		{"x86_64", "amd64", "~", DirOK, f.home},
		{"x86_64", "amd64", absolute, DirOK, absolute},
		{"x86_64", "amd64", `~/odd $(touch pwned) 'q' "d" \n; x`, DirOK, odd},
		{"x86_64", "amd64", "~/not there", DirMissing, ""},
		{"x86_64", "amd64", "~/a file", DirNotDir, ""},
	} {
		f.set("FAKE_UNAME_M", tc.machine)
		var d *sshtarget.Dir
		if tc.dir != "" {
			d = dir(t, tc.dir)
		}
		plat, err := f.probe("lab", d)
		if err != nil {
			t.Fatalf("%s %q: %v", tc.machine, tc.dir, err)
		}
		if plat.OS != "Linux" || plat.Machine != tc.machine || plat.Arch != tc.arch || plat.Home != f.home {
			t.Errorf("%q: got %+v", tc.dir, plat)
		}
		switch {
		case d == nil && plat.Dir != nil:
			t.Errorf("unasked directory reported: %+v", plat.Dir)
		case d != nil && (plat.Dir == nil || plat.Dir.Requested != *d || plat.Dir.State != tc.state || plat.Dir.Path != tc.path):
			t.Errorf("%q: directory %+v, want %s %q", tc.dir, plat.Dir, tc.state, tc.path)
		}
	}
	if _, err := os.Stat(filepath.Join(f.home, "pwned")); err == nil {
		t.Error("a directory name was run as a command")
	}
}

func TestProbeDeniedDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root enters any directory")
	}
	f := newFake(t)
	locked := f.mkdir("locked")
	if err := os.Chmod(locked, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	plat, err := f.probe("lab", dir(t, "~/locked"))
	if err != nil {
		t.Fatal(err)
	}
	if plat.Dir == nil || plat.Dir.State != DirDenied {
		t.Fatalf("got %+v", plat.Dir)
	}
}

// TestProbeThroughLoginShells runs the fixed command through each login shell
// installed here, as sshd would.
func TestProbeThroughLoginShells(t *testing.T) {
	f := newFake(t)
	f.mkdir("work/beta folder")
	ran := 0
	for _, sh := range []string{"/bin/sh", "/bin/bash", "/bin/zsh", "/bin/dash", "/bin/ksh", "/bin/csh", "/bin/tcsh", "/usr/bin/fish", "/opt/homebrew/bin/fish", "/usr/local/bin/fish"} {
		if _, err := os.Stat(sh); err != nil {
			continue
		}
		ran++
		f.set("FAKE_REMOTE_SHELL", sh)
		plat, err := f.probe("lab", dir(t, "~/work/beta folder"))
		if err != nil {
			t.Errorf("%s: %v", sh, err)
			continue
		}
		if plat.Dir == nil || plat.Dir.State != DirOK || plat.Arch != "amd64" {
			t.Errorf("%s: got %+v %+v", sh, plat, plat.Dir)
		}
		s, err := f.client.Open(context.Background(), "lab", []string{"printf", "through-" + filepath.Base(sh)})
		if err != nil {
			t.Errorf("%s: open: %v", sh, err)
			continue
		}
		out, _ := io.ReadAll(s)
		if string(out) != "through-"+filepath.Base(sh) {
			t.Errorf("%s: stream read %q", sh, out)
		}
		s.Close()
	}
	if ran < 2 {
		t.Skip("fewer than two shells installed")
	}
}

func TestUnsupportedPlatforms(t *testing.T) {
	f := newFake(t)
	for _, tc := range [][2]string{{"Darwin", "arm64"}, {"Linux", "armv7l"}, {"Linux", "riscv64"}, {"Linux", "i686"}, {"FreeBSD", "amd64"}} {
		f.set("FAKE_UNAME_S", tc[0], "FAKE_UNAME_M", tc[1])
		plat, err := f.probe("lab", nil)
		var e *Error
		if !errors.Is(err, ErrUnsupportedPlatform) || !errors.As(err, &e) || e.Guidance == "" {
			t.Errorf("%v: got %v", tc, err)
			continue
		}
		if plat.OS != tc[0] || plat.Machine != tc[1] {
			t.Errorf("%v: platform %+v", tc, plat)
		}
		if !strings.Contains(e.Detail, tc[0]) || !strings.Contains(e.Detail, tc[1]) {
			t.Errorf("%v: detail %q", tc, e.Detail)
		}
	}
}

func TestGoArch(t *testing.T) {
	for m, want := range map[string]string{
		"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64",
		"armv7l": "", "armv8l": "", "i686": "", "aarch64_be": "", "riscv64": "", "": "",
	} {
		if got := GoArch(m); got != want {
			t.Errorf("GoArch(%q) = %q, want %q", m, got, want)
		}
	}
}

func TestInvalidTargetsRunNothing(t *testing.T) {
	f := newFake(t)
	for _, dest := range []string{"", "-oProxyCommand=touch /tmp/x", "lab box", "lab;id", "$(id)", "a\nb", "user@-x", "-A"} {
		_, err := f.probe(dest, nil)
		if !errors.Is(err, sshtarget.ErrInvalid) {
			t.Errorf("%q: got %v", dest, err)
		}
		f.sync()
		if _, err := f.client.Open(context.Background(), dest, []string{"true"}); !errors.Is(err, sshtarget.ErrInvalid) {
			t.Errorf("open %q: got %v", dest, err)
		}
	}
	for _, d := range []sshtarget.Dir{{Base: sshtarget.Home, Rel: "a\nb"}, {Base: "x", Rel: "a"}, {Base: sshtarget.Root, Rel: "/a"}, {Base: sshtarget.Home, Rel: "a//b"}} {
		if _, err := f.probe("lab", &d); !errors.Is(err, sshtarget.ErrInvalid) {
			t.Errorf("dir %+v: got %v", d, err)
		}
	}
	if _, err := os.Stat(f.log + ".args"); !errors.Is(err, os.ErrNotExist) {
		t.Error("ssh ran for an invalid target")
	}
}

func TestCategorizedFailures(t *testing.T) {
	f := newFake(t)
	f.set("FAKE_SSH_MODE", "fail")
	banner := "Authorized use only. SECRET-BANNER-TEXT\n"
	for _, tc := range []struct {
		stderr string
		kind   error
		mfa    bool
	}{
		{"Host key verification failed.", ErrUnknownHostKey, false},
		{"No ED25519 host key is known for lab and you have requested strict checking.\r\nHost key verification failed.", ErrUnknownHostKey, false},
		{"@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@\n@    WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!     @\n@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@@\nIT IS POSSIBLE THAT SOMEONE IS DOING SOMETHING NASTY!\nHost key for lab has changed and you have requested strict checking.\nHost key verification failed.", ErrChangedHostKey, false},
		{"@ WARNING: REVOKED HOST KEY DETECTED! @\nHost key verification failed.", ErrChangedHostKey, false},
		{banner + "lab-user@lab: Permission denied (publickey).", ErrAuthentication, false},
		{banner + "lab-user@lab: Permission denied (publickey,keyboard-interactive).", ErrAuthentication, true},
		{"lab-user@lab: Permission denied (publickey,password).", ErrAuthentication, true},
		{"Received disconnect from 10.0.0.1 port 22:2: Too many authentication failures", ErrAuthentication, false},
		{"ssh: Could not resolve hostname lab.invalid: nodename nor servname provided, or not known", ErrDNS, false},
		{"ssh: Could not resolve hostname lab.invalid: Name or service not known", ErrDNS, false},
		{"ssh: Could not resolve hostname lab: Temporary failure in name resolution", ErrDNS, false},
		{"ssh: connect to host 10.0.0.9 port 22: Operation timed out", ErrTimeout, false},
		{"ssh: connect to host 10.0.0.9 port 22: Connection timed out", ErrTimeout, false},
		{"Connection timed out during banner exchange", ErrTimeout, false},
		{"ssh: connect to host lab port 22: Connection refused", ErrUnreachable, false},
		{"ssh: connect to host lab port 22: No route to host", ErrUnreachable, false},
		{"ssh: connect to host lab port 22: Network is unreachable", ErrUnreachable, false},
		{"kex_exchange_identification: Connection closed by remote host\nConnection closed by UNKNOWN port 65535", ErrUnreachable, false},
		{"channel 0: open failed: connect failed: Name or service not known\nstdio forwarding failed\nConnection closed by UNKNOWN port 65535", ErrDNS, false},
		{banner + "something ssh never says", ErrSSH, false},
		{"", ErrSSH, false},
	} {
		f.set("FAKE_SSH_STDERR", tc.stderr)
		_, err := f.probe("lab", nil)
		var e *Error
		if !errors.As(err, &e) || !errors.Is(err, tc.kind) {
			t.Errorf("%q: got %v, want %v", tc.stderr, err, tc.kind)
			continue
		}
		if e.MFA != tc.mfa || e.Guidance == "" || e.Destination != "lab" {
			t.Errorf("%q: got %+v", tc.stderr, e)
		}
		all := e.Error() + e.Detail + e.Guidance
		if strings.Contains(all, "SECRET") {
			t.Errorf("%q: banner text reached the error: %q", tc.stderr, all)
		}
		f.sync()
		if _, err := f.client.Open(context.Background(), "lab", []string{"relay"}); !errors.Is(err, tc.kind) {
			t.Errorf("open %q: got %v, want %v", tc.stderr, err, tc.kind)
		}
	}
}

func TestMissingSSH(t *testing.T) {
	for _, prog := range []string{"/nonexistent/ssh", "lunar-no-such-ssh"} {
		c := &Client{Program: prog, Env: []string{"PATH=/nonexistent"}}
		_, err := c.Probe(context.Background(), "lab", nil)
		var e *Error
		if !errors.Is(err, ErrSSHMissing) || !errors.As(err, &e) || e.Guidance == "" {
			t.Errorf("%s: got %v", prog, err)
		}
	}
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func pidFrom(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, err := os.ReadFile(path)
		if err == nil && len(bytes.TrimSpace(b)) > 0 {
			pid, err := strconv.Atoi(string(bytes.TrimSpace(b)))
			if err != nil {
				t.Fatal(err)
			}
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitGone(t *testing.T, what string, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for alive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("%s %d still runs", what, pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCancellationReapsChildren(t *testing.T) {
	f := newFake(t)
	f.set("FAKE_SSH_MODE", "hang")
	f.sync()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := f.client.Probe(ctx, "lab", nil)
		errc <- err
	}()
	ssh, child := pidFrom(t, f.log+".pid"), pidFrom(t, f.log+".child")
	start := time.Now()
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrTimeout) {
			t.Errorf("got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Probe did not return after cancellation")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("cancellation took %v", d)
	}
	waitGone(t, "ssh", ssh)
	waitGone(t, "ssh's child", child)
}

func TestProbeTimeout(t *testing.T) {
	f := newFake(t)
	f.set("FAKE_SSH_MODE", "hang")
	f.client.ProbeTimeout = 300 * time.Millisecond
	_, err := f.probe("lab", nil)
	var e *Error
	if !errors.Is(err, ErrTimeout) || !errors.As(err, &e) || e.Guidance == "" {
		t.Fatalf("got %v", err)
	}
	waitGone(t, "ssh's child", pidFrom(t, f.log+".child"))
}

func TestOpenStartCancellationReapsChildren(t *testing.T) {
	f := newFake(t)
	f.set("FAKE_SSH_MODE", "hang")
	f.sync()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := f.client.Open(ctx, "lab", []string{"relay"})
		errc <- err
	}()
	ssh, child := pidFrom(t, f.log+".pid"), pidFrom(t, f.log+".child")
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	waitGone(t, "ssh", ssh)
	waitGone(t, "ssh's child", child)
}

func TestStream(t *testing.T) {
	f := newFake(t)
	f.sync()
	ctx := context.Background()
	s, err := f.client.Open(ctx, "lab", []string{"cat"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(s, "lunar-relay-frames/1\n\x00\x01binary"); err != nil {
		t.Fatal(err)
	}
	if err := s.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(s)
	if err != nil || string(out) != "lunar-relay-frames/1\n\x00\x01binary" {
		t.Fatalf("read %q, %v: login script output must not reach the stream", out, err)
	}
	if err := s.Err(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	want := []string{"-T", "-x", "-e", "none", "-o", "BatchMode=yes", "-o", "ClearAllForwardings=yes", "--", "lab", streamCommand([]string{"cat"})}
	if got := f.args(); !slices.Equal(got, want) {
		t.Fatalf("ssh ran with %q", got)
	}

	// Output right behind the marker is kept, and arguments arrive whole.
	s, err = f.client.Open(ctx, "lab", []string{"printf", "%s|", "a", "--flag=v", ".local/share/x"})
	if err == nil {
		t.Fatal("% was accepted in a remote argument")
	}
	s, err = f.client.Open(ctx, "lab", []string{"/bin/echo", "a", "--flag=v", ".local/share/x"})
	if err != nil {
		t.Fatal(err)
	}
	out, _ = io.ReadAll(s)
	if string(out) != "a --flag=v .local/share/x\n" {
		t.Errorf("read %q", out)
	}
	s.Close()
}

func TestStreamCloseReapsChildren(t *testing.T) {
	f := newFake(t)
	f.sync()
	s, err := f.client.Open(context.Background(), "lab", []string{"sleep", "300"})
	if err != nil {
		t.Fatal(err)
	}
	ssh := pidFrom(t, f.log+".pid")
	s.Close()
	s.Close()
	select {
	case <-s.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("ssh did not exit")
	}
	waitGone(t, "ssh", ssh)
	if err := s.Err(); err == nil {
		t.Error("a killed stream reported success")
	}
}

func TestStreamRemoteProgramMissing(t *testing.T) {
	f := newFake(t)
	f.sync()
	s, err := f.client.Open(context.Background(), "lab", []string{".local/share/lunar/no-such-relay"})
	if err != nil {
		t.Fatal(err) // the marker comes before exec, so the start succeeds
	}
	io.Copy(io.Discard, s)
	err = s.Err()
	var e *Error
	if !errors.Is(err, ErrRemote) || !errors.As(err, &e) || !strings.Contains(e.Detail, "remote exit status 12") {
		t.Fatalf("got %v", err)
	}
	s.Close()
}

func TestRemoteShellRefuses(t *testing.T) {
	f := newFake(t)
	nologin := filepath.Join(t.TempDir(), "nologin")
	writeScript(t, nologin, "#!/bin/sh\necho 'This account is currently not available.'\nexit 1\n")
	f.set("FAKE_REMOTE_SHELL", nologin)
	_, err := f.probe("lab", nil)
	var e *Error
	if !errors.Is(err, ErrRemote) || !errors.As(err, &e) || strings.Contains(e.Error(), "not available") {
		t.Fatalf("got %v", err)
	}
	f.sync()
	if _, err := f.client.Open(context.Background(), "lab", []string{"relay"}); !errors.Is(err, ErrRemote) {
		t.Fatalf("open: got %v", err)
	}
}

func TestTooMuchPrelude(t *testing.T) {
	f := newFake(t)
	f.set("FAKE_SSH_MOTD", strings.Repeat("x", maxPrelude))
	if _, err := f.probe("lab", nil); err != nil {
		t.Fatalf("at the limit: %v", err)
	}
	f.set("FAKE_SSH_MOTD", strings.Repeat("x", maxPrelude+10))
	if _, err := f.probe("lab", nil); !errors.Is(err, ErrRemote) {
		t.Fatalf("got %v", err)
	}
}

func TestValidCommand(t *testing.T) {
	for _, argv := range [][]string{{"relay"}, {".local/share/lunar/relay/1.2.3/lunar-relay", "--socket=run/x", "-v", "a:b+c"}, {"/bin/echo", "-n"}} {
		if err := ValidCommand(argv); err != nil {
			t.Errorf("%q: %v", argv, err)
		}
	}
	for _, argv := range [][]string{nil, {}, {""}, {"-x"}, {"=x"}, {"a", "=b"}, {"a b"}, {"$HOME"}, {"~/relay"}, {"a;b"}, {"a'b"}, {`a"b`}, {`a\b`}, {"a*"}, {"a?"}, {"{a,b}"}, {"a!"}, {"a%"}, {"a\nb"}, {"é"}, {strings.Repeat("a", MaxCommandArgBytes+1)}, make([]string, MaxCommandArgs+1)} {
		if err := ValidCommand(argv); !errors.Is(err, ErrCommand) {
			t.Errorf("%q: got %v", argv, err)
		}
	}
}

func TestClassifyPrefersTheSpecific(t *testing.T) {
	kind, line := classify("debug\nHost key verification failed.\n@ WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED! @\n")
	if kind != ErrChangedHostKey || line != "WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!" {
		t.Errorf("got %v %q", kind, line)
	}
}

func TestCaptureIsBounded(t *testing.T) {
	var c capture
	c.Write([]byte("Host key verification failed.\n"))
	for range 100 {
		c.Write(bytes.Repeat([]byte("y"), 4096))
	}
	c.Write([]byte("\nConnection closed by remote host\n"))
	text := c.Text()
	if len(text) > 2*captureHalf+1 || !strings.HasPrefix(text, "Host key") || !strings.HasSuffix(text, "remote host\n") {
		t.Errorf("kept %d bytes", len(text))
	}
}

// TestOpenScript passes values to a script on stdin, and reads all of its
// output though it has long exited.
func TestOpenScript(t *testing.T) {
	f := newFake(t)
	f.sync()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := f.client.OpenScript(ctx, "lab", `IFS= read -r v; printf "%s-%s" "$v" "${#n}"; echo; printf "%s" "relay: it is $v" >&2; exit 7`)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	value := `$(touch pwned) 'q' "d" \n`
	if _, err := io.WriteString(s, value+"\n"); err != nil {
		t.Fatal(err)
	}
	<-s.Done()
	if out, err := io.ReadAll(s); err != nil || string(out) != value+"-32\n" {
		t.Fatalf("output %q, %v", out, err)
	}
	if s.ExitStatus() != 7 || s.Diagnostic("relay: ") != "it is "+value || s.Diagnostic("other: ") != "" {
		t.Fatalf("status %d, diagnostic %q", s.ExitStatus(), s.Diagnostic("relay: "))
	}
	if _, err := os.Stat(filepath.Join(f.home, "pwned")); err == nil {
		t.Fatal("a value was executed")
	}
	for _, bad := range []string{"", "echo 'x'", `echo \n`, "[ ! -e x ]", "a\nb"} {
		if _, err := f.client.OpenScript(ctx, "lab", bad); !errors.Is(err, ErrScript) {
			t.Errorf("OpenScript(%q): %v", bad, err)
		}
	}
	if _, err := f.client.OpenScript(ctx, "-oProxyCommand=x", "echo"); err == nil {
		t.Error("an invalid destination was accepted")
	}
}
