package deploy

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/relay"
	"github.com/apogeedev/lunar/internal/relayassets"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/openssh"
	"github.com/apogeedev/lunar/internal/sshtarget"
)

// relayEnv makes this test binary act as a relay of the version it names. The
// relays that the tests install are shell scripts that run it so.
const relayEnv = "LUNAR_DEPLOY_TEST_RELAY"

func TestMain(m *testing.M) {
	if v := os.Getenv(relayEnv); v != "" {
		os.Exit(relayMain(v, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// relayMain is a small lunar-relay on the real supervisor. A file "busy" in the
// home directory stands for live conversations.
func relayMain(version string, args []string) int {
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "lunar-relay attach:", err)
		if errors.Is(err, relay.ErrUnsafe) {
			return 3
		}
		return 1
	}
	if args[0] == "version" {
		fmt.Println(version)
		return 0
	}
	// Relays from before handover.v1 neither offer it nor tell their build.
	legacy := strings.HasPrefix(version, "0.")
	home := os.Getenv("HOME")
	id := remote.Identity{Installation: args[2], Machine: args[4]}
	l, err := relay.NewLayout(id, home, "/tmp", os.Getuid())
	if err != nil {
		return fail(err)
	}
	if args[0] == "serve" {
		syscall.CloseOnExec(3)
		idle, build := 30*time.Second, os.Getenv("RELAY_BUILD")
		if legacy {
			idle, build = 2*time.Second, ""
		}
		sup, err := relay.Start(relay.Options{Layout: l, Software: "lunar-relay/" + version, Idle: idle,
			Build: func() string { return build },
			LiveWork: func() bool {
				_, err := os.Stat(filepath.Join(home, "busy"))
				return err == nil
			}})
		relay.ReportReady(os.NewFile(3, "ready"), err)
		if err != nil {
			return 1
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		sup.Run(ctx)
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	self, _ := os.Executable()
	args[0] = "serve"
	conn, err := relay.Connect(ctx, l, relay.SpawnProcess(relay.Process{Path: self, Args: append([]string{"relay"}, args...), Env: os.Environ()}))
	if err != nil {
		return fail(err)
	}
	var out io.Writer = os.Stdout
	// The attach executable may be newer than the supervisor behind it.
	_, legacyPeer := os.Stat(filepath.Join(home, "legacy-peer"))
	if legacy || legacyPeer == nil {
		out = withoutHandover{out}
	}
	if err := relay.Splice(conn, os.Stdin, out); err != nil {
		return fail(err)
	}
	return 0
}

// withoutHandover passes on what a relay sends, with the capability changed to
// one that Lunar does not know.
type withoutHandover struct{ io.Writer }

func (w withoutHandover) Write(b []byte) (int, error) {
	return w.Writer.Write(bytes.ReplaceAll(b, []byte(remote.CapabilityHandover), []byte("handover.v0")))
}

// fakeSSH runs the command line in a fake remote home. It counts sessions, and
// FAKE_CUT lets only so many bytes through before the connection breaks.
const fakeSSH = `#!/bin/sh
if [ "$1" = -G ]; then echo "user me"; echo "hostname ${FAKE_HOST:-lab.example}"; echo "port 22"; exit 0; fi
echo x >> "$FAKE_LOG"
while [ $# -gt 0 ]; do a=$1; shift; [ "$a" = "--" ] && break; done
shift
cd "$FAKE_HOME" || exit 255
if [ -n "$FAKE_CUT" ]; then
  head -c "$FAKE_CUT" | HOME=$FAKE_HOME PATH=$FAKE_PATH ${FAKE_SHELL:-/bin/sh} -c "$*"
  echo "Connection reset by 192.0.2.1 port 22" >&2; exit 255
fi
HOME=$FAKE_HOME PATH=$FAKE_PATH exec ${FAKE_SHELL:-/bin/sh} -c "$*"
`

const fakeUname = `#!/bin/sh
case $1 in -s) echo Linux;; -m) echo "$FAKE_MACHINE";; -n) echo lab;; esac
`

var (
	profileP = remote.Identity{Installation: "ipppp", Machine: "m0001"}
	profileQ = remote.Identity{Installation: "iqqqq", Machine: "m0001"}
)

// machine is a fake Linux machine in a temporary directory.
type machine struct {
	t    *testing.T
	home string
	bin  string // first on the remote PATH
	log  string
	env  map[string]string
}

func newMachine(t *testing.T, uname string) *machine {
	t.Helper()
	// Short, for the relay's sockets, and not in the test's own directory.
	base, err := os.MkdirTemp("/tmp", "lrd")
	if err != nil {
		t.Fatal(err)
	}
	if base, err = filepath.EvalSymlinks(base); err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, home: filepath.Join(base, "h"), bin: filepath.Join(base, "bin"), log: filepath.Join(base, "log")}
	for _, d := range []string{m.home, m.bin} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	m.program("ssh", fakeSSH)
	m.program("uname", fakeUname)
	m.env = map[string]string{"PATH": "/usr/bin:/bin", "FAKE_HOME": m.home, "FAKE_LOG": m.log,
		"FAKE_MACHINE": uname, "FAKE_PATH": m.bin + ":/usr/bin:/bin:/sbin"}
	t.Cleanup(func() {
		pids, _ := filepath.Glob(filepath.Join(m.home, ".local/state/lunar-relay/*/lock"))
		for _, p := range pids {
			b, _ := os.ReadFile(p)
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 1 {
				syscall.Kill(pid, syscall.SIGTERM)
			}
		}
		exec.Command("chmod", "-R", "u+rwx", base).Run()
		os.RemoveAll(base)
	})
	return m
}

func (m *machine) program(name, text string) {
	m.t.Helper()
	if err := os.WriteFile(filepath.Join(m.bin, name), []byte(text), 0o755); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) sessions() int {
	b, _ := os.ReadFile(m.log)
	return bytes.Count(b, []byte("\n"))
}

// tree lists the remote home with each file's mode and content.
func (m *machine) tree() string {
	m.t.Helper()
	var b strings.Builder
	filepath.WalkDir(m.home, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, _ := e.Info()
		fmt.Fprintf(&b, "%s %v", strings.TrimPrefix(p, m.home), info.Mode())
		if info.Mode().IsRegular() {
			data, _ := os.ReadFile(p)
			fmt.Fprintf(&b, " %x", sha256.Sum256(data))
		}
		b.WriteByte('\n')
		return nil
	})
	return b.String()
}

// installed lists what is in the installation root, by path below it.
func (m *machine) installed() []string {
	root := filepath.Join(m.home, installRoot)
	var out []string
	filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err == nil && p != root && (!e.IsDir() || strings.HasPrefix(e.Name(), ".")) {
			out = append(out, strings.TrimPrefix(p, root+"/"))
		}
		return nil
	})
	return out
}

// payloads are relays in memory, by architecture.
type payloads map[string][]byte

func sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func (p payloads) Artifact(arch string) (relayassets.Artifact, error) {
	b, ok := p[arch]
	if !ok {
		return relayassets.Artifact{}, relayassets.ErrTarget
	}
	return relayassets.Artifact{Target: "linux/" + arch, Size: int64(len(b)), SHA256: sum(b)}, nil
}
func (p payloads) Binary(arch string) ([]byte, error) { return p[arch], nil }
func (p payloads) Compressed(arch string) ([]byte, error) {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	w.Write(p[arch])
	w.Close()
	return buf.Bytes(), nil
}

// relays are working relays of a version, different for each architecture.
func relays(t *testing.T, version string) payloads {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p := payloads{}
	for _, arch := range relayassets.Archs() {
		p[arch] = []byte("#!/bin/sh\n# " + arch + "\n" +
			`RELAY_BUILD=$( (sha256sum "$0" || shasum -a 256 "$0") 2>/dev/null | cut -c1-64) ` +
			relayEnv + "=" + version + ` exec "` + self + `" "$@"` + "\n")
	}
	return p
}

func (m *machine) deployer(version string, a Assets) *Deployer {
	ssh := &openssh.Client{Program: filepath.Join(m.bin, "ssh")}
	for k, v := range m.env {
		ssh.Env = append(ssh.Env, k+"="+v)
	}
	return &Deployer{SSH: ssh, Assets: a, Version: version}
}

func target(id remote.Identity) Target {
	return Target{Identity: id, Destination: "lab", Hint: "My Profile"}
}

// granted is an agreement to the machine that d reaches now.
func (d *Deployer) granted(id remote.Identity) Grant {
	g := Grant{Installation: id.Installation, Machine: id.Machine, Destination: "lab", GrantedAt: time.Unix(1, 0)}
	if route, err := d.SSH.Resolve(context.Background(), "lab"); err == nil {
		p, _ := d.SSH.Probe(context.Background(), "lab", nil)
		g.Remote = remoteOf(route, p)
	}
	return g
}

func connect(t *testing.T, d *Deployer, id remote.Identity) (*Session, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	s, err := d.Connect(ctx, target(id), d.granted(id), nil)
	if err == nil {
		t.Cleanup(func() { s.Conn.Close() })
	}
	return s, err
}

func mustConnect(t *testing.T, d *Deployer, id remote.Identity) *Session {
	t.Helper()
	s, err := connect(t, d, id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func wantKind(t *testing.T, err, kind error, detail string) *Error {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || !errors.Is(err, kind) || !strings.Contains(err.Error(), detail) {
		t.Fatalf("error %v, want %v with %q", err, kind, detail)
	}
	if e.Guidance == "" || e.Code() == "" {
		t.Fatalf("no guidance or code: %+v", e)
	}
	return e
}

// TestConsentThenInstall goes the whole way on both architectures: nothing is
// changed until the user agreed, and then only the matching relay is there.
func TestConsentThenInstall(t *testing.T) {
	for uname, arch := range map[string]string{"x86_64": "amd64", "aarch64": "arm64"} {
		t.Run(arch, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t, uname)
			assets := relays(t, "1.0.0")
			d := m.deployer("1.0.0", assets)
			before := m.tree()
			ctx := context.Background()

			plan, err := d.Prepare(ctx, target(profileP))
			if err != nil {
				t.Fatal(err)
			}
			dir := "1.0.0-" + sum(assets[arch])
			if plan.Arch != arch || plan.Present || plan.SHA256 != sum(assets[arch]) ||
				plan.Path != filepath.Join(m.home, installRoot, dir, programName) {
				t.Fatalf("plan %+v", plan)
			}

			// Declined: the plan is gone, nothing is there, and without a grant
			// the machine is not even contacted.
			d.Decline(plan.ID)
			if _, err := d.Confirm(plan.ID, target(profileP)); !errors.Is(err, ErrPlan) {
				t.Fatalf("confirmed a declined plan: %v", err)
			}
			n := m.sessions()
			_, err = d.Connect(ctx, target(profileP), Grant{}, nil)
			wantKind(t, err, ErrNotAuthorized, "")
			if m.sessions() != n || m.tree() != before {
				t.Fatalf("changed or contacted without consent:\n%s", m.tree())
			}

			if plan, err = d.Prepare(ctx, target(profileP)); err != nil {
				t.Fatal(err)
			}
			g, err := d.Confirm(plan.ID, target(profileP))
			if err != nil {
				t.Fatal(err)
			}
			if m.tree() != before {
				t.Fatal("confirming changed the machine")
			}
			var stages []Stage
			s, err := d.Connect(ctx, target(profileP), g, func(s Stage) { stages = append(stages, s) })
			if err != nil {
				t.Fatal(err)
			}
			defer s.Conn.Close()
			if want := []Stage{StageResolving, StageProbing, StageInstalling, StageStarting, StageReady}; !slices.Equal(stages, want) {
				t.Errorf("stages %v, want %v", stages, want)
			}
			if !s.Installed || s.UpgradePending || s.Status.Build != plan.SHA256 || s.Status.Software != "lunar-relay/1.0.0" {
				t.Errorf("session %+v", s)
			}
			if got := m.installed(); !slices.Equal(got, []string{dir + "/" + programName}) {
				t.Errorf("installed %v", got)
			}
			for p, mode := range map[string]fs.FileMode{"": 0o700, dir: 0o700, dir + "/" + programName: 0o500} {
				if fi, err := os.Stat(filepath.Join(m.home, installRoot, p)); err != nil || fi.Mode().Perm() != mode {
					t.Errorf("%q: %v %v, want %v", p, fi.Mode(), err, mode)
				}
			}
		})
	}
}

func TestPlansAndGrantsAreBound(t *testing.T) {
	m := newMachine(t, "x86_64")
	d := m.deployer("1.0.0", relays(t, "1.0.0"))
	now := time.Unix(1000, 0)
	d.Now = func() time.Time { return now }
	prepare := func() Plan {
		p, err := d.Prepare(context.Background(), target(profileP))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := prepare()
	other := target(profileP)
	other.Destination = "elsewhere"
	for _, wrong := range []Target{target(profileQ), other} {
		if _, err := d.Confirm(p.ID, wrong); !errors.Is(err, ErrPlan) {
			t.Errorf("confirmed for %+v: %v", wrong, err)
		}
	}
	g, err := d.Confirm(p.ID, target(profileP))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Confirm(p.ID, target(profileP)); !errors.Is(err, ErrPlan) {
		t.Errorf("confirmed twice: %v", err)
	}
	if !g.Covers(target(profileP)) || g.Covers(target(profileQ)) || g.Covers(other) || (Grant{}).Covers(Target{}) {
		t.Error("the grant covers the wrong targets")
	}
	p = prepare()
	now = now.Add(PlanTTL)
	if _, err := d.Confirm(p.ID, target(profileP)); !errors.Is(err, ErrPlan) {
		t.Errorf("confirmed an expired plan: %v", err)
	}
}

// TestProfilesShareTheProgramOnly installs for one profile and then connects
// another: it sends nothing again, and each has a supervisor and state of its
// own.
func TestProfilesShareTheProgramOnly(t *testing.T) {
	m := newMachine(t, "x86_64")
	d := m.deployer("1.0.0", relays(t, "1.0.0"))
	a := mustConnect(t, d, profileP)
	state := func(id remote.Identity) string { return filepath.Join(relay.StateRoot(m.home), relay.Key(id)) }
	if _, err := os.Stat(state(profileQ)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the other profile has state: %v", err)
	}
	plan, err := d.Prepare(context.Background(), target(profileQ))
	if err != nil || !plan.Present {
		t.Fatalf("plan %+v, %v", plan, err)
	}
	b := mustConnect(t, d, profileQ)
	if !a.Installed || b.Installed || a.Status.Instance == b.Status.Instance {
		t.Fatalf("sessions %+v and %+v", a, b)
	}

	// An upgrade of one leaves the other's supervisor alone.
	b.Conn.Close()
	b2 := mustConnect(t, m.deployer("1.1.0", relays(t, "1.1.0")), profileQ)
	if b2.Status.Software != "lunar-relay/1.1.0" {
		t.Fatalf("not upgraded: %+v", b2.Status)
	}
	if _, err := a.Conn.Call(context.Background(), remote.Call{Op: remote.OpStatus}); err != nil {
		t.Fatalf("the other profile's connection: %v", err)
	}
}

// TestUpgrade keeps a supervisor with conversations through an upgrade, and
// replaces it once they ended, without asking again.
func TestUpgrade(t *testing.T) {
	m := newMachine(t, "aarch64")
	old := relays(t, "1.0.0")
	first := mustConnect(t, m.deployer("1.0.0", old), profileP)
	first.Conn.Close()
	busy := filepath.Join(m.home, "busy")
	if err := os.WriteFile(busy, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	oldFile := filepath.Join(m.home, installRoot, "1.0.0-"+sum(old["arm64"]), programName)
	before, err := os.Stat(oldFile)
	if err != nil {
		t.Fatal(err)
	}

	d := m.deployer("1.1.0", relays(t, "1.1.0"))
	during := mustConnect(t, d, profileP)
	if !during.Installed || !during.UpgradePending || during.UpgradeReason != UpgradeLegacyBusy || during.Status.Instance != first.Status.Instance ||
		during.Status.Software != "lunar-relay/1.0.0" {
		t.Fatalf("the busy supervisor was not kept: %+v", during)
	}
	during.Conn.Close()

	if err := os.Remove(busy); err != nil {
		t.Fatal(err)
	}
	after := mustConnect(t, d, profileP)
	if after.Installed || after.UpgradePending || after.UpgradeReason != "" || after.Status.Software != "lunar-relay/1.1.0" || after.Status.Build != after.SHA256 {
		t.Fatalf("not handed over: %+v", after)
	}
	if now, err := os.Stat(oldFile); err != nil || !os.SameFile(before, now) || !now.ModTime().Equal(before.ModTime()) {
		t.Fatalf("the old relay was touched: %v", err)
	}

	// An older Lunar uses the newer supervisor and does not replace it.
	after.Conn.Close()
	back := mustConnect(t, m.deployer("1.0.0", old), profileP)
	if back.UpgradePending || back.UpgradeReason != "" || back.Status.Instance != after.Status.Instance || back.Status.Build == back.SHA256 {
		t.Fatalf("downgraded: %+v", back)
	}
}

// TestUpgradeFromBeforeHandover has a supervisor that cannot be asked to make
// way. It is used as it is, busy or not, and is replaced after its idle exit.
func TestUpgradeFromBeforeHandover(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "x86_64")
	first := mustConnect(t, m.deployer("0.9.0", relays(t, "0.9.0")), profileP)
	if first.Conn.Peer().Has(remote.CapabilityHandover) || first.Status.Build != "" || first.UpgradePending || first.UpgradeReason != "" {
		t.Fatalf("not a relay from before: %+v", first.Status)
	}
	legacy := filepath.Join(m.home, "legacy-peer")
	if err := os.WriteFile(legacy, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	busy := filepath.Join(m.home, "busy")
	if err := os.WriteFile(busy, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	first.Conn.Close()
	d := m.deployer("1.0.0", relays(t, "1.0.0"))
	kept := func(what string) {
		t.Helper()
		s := mustConnect(t, d, profileP)
		if !s.UpgradePending || s.UpgradeReason != UpgradeUnsupported || s.Status.Instance != first.Status.Instance || s.Status.Build != "" {
			t.Fatalf("%s: %+v", what, s)
		}
		if _, err := s.Conn.Call(context.Background(), remote.Call{Op: remote.OpStatus}); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		s.Conn.Close()
	}
	kept("busy")
	time.Sleep(3 * time.Second) // longer than its idle time
	kept("busy for long")
	if err := os.Remove(busy); err != nil {
		t.Fatal(err)
	}
	l, err := relay.NewLayout(profileP, m.home, "/tmp", os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Lstat(l.Socket); errors.Is(err, fs.ErrNotExist) {
			break
		}
		if time.Now().After(end) {
			t.Fatal("no idle exit")
		}
	}
	if err := os.Remove(legacy); err != nil {
		t.Fatal(err)
	}
	if s := mustConnect(t, d, profileP); s.UpgradePending || s.Status.Build != s.SHA256 || s.Status.Instance == first.Status.Instance {
		t.Fatalf("not replaced: %+v", s)
	}
}

// TestRebuildOfSameVersion tells builds of one version apart by digest.
func TestRebuildOfSameVersion(t *testing.T) {
	m := newMachine(t, "x86_64")
	one := relays(t, "1.0.0")
	s := mustConnect(t, m.deployer("1.0.0", one), profileP)
	s.Conn.Close()
	two := relays(t, "1.0.0")
	two["amd64"] = append(two["amd64"], "# changed\n"...)
	d := m.deployer("1.0.0", two)
	busy := filepath.Join(m.home, "busy")
	if err := os.WriteFile(busy, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, installed := range []bool{true, false} {
		pending := mustConnect(t, d, profileP)
		if pending.Installed != installed || !pending.UpgradePending || pending.UpgradeReason != UpgradeLegacyBusy ||
			pending.RelayVersion() != pending.Version || pending.Status.Build != s.Status.Build ||
			pending.Status.Build == pending.SHA256 || pending.SHA256 != sum(two["amd64"]) {
			t.Fatalf("pending: %+v", pending)
		}
		pending.Conn.Close()
	}
	if err := os.Remove(busy); err != nil {
		t.Fatal(err)
	}
	s2 := mustConnect(t, d, profileP)
	if s2.Installed || s2.UpgradePending || s2.UpgradeReason != "" || s2.Status.Build != s2.SHA256 || s2.Status.Instance == s.Status.Instance {
		t.Fatalf("session %+v", s2)
	}
}

func TestRefreshWithSameDigestKeepsTransport(t *testing.T) {
	m := newMachine(t, "x86_64")
	d := m.deployer("1.0.0", relays(t, "1.0.0"))
	current := mustConnect(t, d, profileP)
	var stages []Stage
	refreshed, err := d.Refresh(t.Context(), target(profileP), d.granted(profileP),
		func(stage Stage) { stages = append(stages, stage) }, current, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { refreshed.Conn.Close() })
	if refreshed.Conn != current.Conn || refreshed.Status.Instance != current.Status.Instance ||
		refreshed.Conn.Err() != nil || refreshed.Installed || refreshed.Status.Build != refreshed.SHA256 ||
		refreshed.UpgradeState != UpgradeReady || refreshed.UpgradePending || slices.Contains(stages, StageUpdating) {
		t.Fatalf("unchanged digest caused churn: %+v, stages %v", refreshed, stages)
	}
}

// TestSimultaneousInstalls has installers of several profiles arrive at once:
// one sends the relay, and all get to use it.
func TestSimultaneousInstalls(t *testing.T) {
	m := newMachine(t, "x86_64")
	assets := relays(t, "1.0.0")
	// Slow enough for all to be there before the first is done.
	m.program("gzip", "#!/bin/sh\necho x >> \""+m.log+".gzip\"\nsleep 1\nexec /usr/bin/gzip \"$@\"\n")
	const n = 4
	sessions := make([]*Session, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			id := remote.Identity{Installation: fmt.Sprintf("i%04d", i), Machine: "m0001"}
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			d := m.deployer("1.0.0", assets)
			sessions[i], errs[i] = d.Connect(ctx, target(id), d.granted(id), nil)
		})
	}
	wg.Wait()
	sent := 0
	for i := range n {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		defer sessions[i].Conn.Close()
		if sessions[i].Installed {
			sent++
		}
	}
	runs, _ := os.ReadFile(m.log + ".gzip")
	if sent != 1 || bytes.Count(runs, []byte("\n")) != 1 {
		t.Fatalf("sent %d times, unpacked %q", sent, runs)
	}
	if got := m.installed(); len(got) != 1 {
		t.Fatalf("left behind: %v", got)
	}
}

// TestStaleLock takes over the lock of an installer that died.
func TestStaleLock(t *testing.T) {
	dead := exec.Command("true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	host := "lab"
	if b, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
		host = strings.TrimSpace(string(b))
	}
	ns, _ := os.Readlink("/proc/self/ns/pid")
	host += ":" + ns
	for name, tc := range map[string]struct {
		owner string
		age   time.Duration
	}{
		"dead process":       {fmt.Sprintf("%s %d - abc\n", host, dead.Process.Pid), 0},
		"reused PID":         {fmt.Sprintf("%s %d 1 abc\n", host, os.Getpid()), 0},
		"other machine, old": {"elsewhere: 1 1 abc\n", time.Hour},
		"empty, old":         {"", time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t, "x86_64")
			assets := relays(t, "1.0.0")
			dir := filepath.Join(m.home, installRoot, "1.0.0-"+sum(assets["amd64"]))
			lock := filepath.Join(m.home, installRoot, ".lock")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(lock, []byte(tc.owner), 0o600); err != nil {
				t.Fatal(err)
			}
			when := time.Now().Add(-tc.age)
			if err := os.Chtimes(lock, when, when); err != nil {
				t.Fatal(err)
			}
			if s := mustConnect(t, m.deployer("1.0.0", assets), profileP); !s.Installed {
				t.Fatal("not installed")
			}
			if got := m.installed(); len(got) != 1 {
				t.Fatalf("left behind: %v", got)
			}
		})
	}
}

// held is an installer that has the lock and does not send the relay yet.
type held struct {
	file, lock string
	release    func() (*Session, error)
}

func hold(t *testing.T, m *machine, assets payloads, id remote.Identity) held {
	t.Helper()
	dir := filepath.Join(m.home, installRoot, "1.0.0-"+sum(assets["amd64"]))
	at, goOn, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var s *Session
	var err error
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		d := m.deployer("1.0.0", assets)
		s, err = d.Connect(ctx, target(id), d.granted(id), func(st Stage) {
			if st == StageInstalling {
				close(at)
				<-goOn
			}
		})
	}()
	release := sync.OnceFunc(func() { close(goOn); <-done })
	t.Cleanup(func() {
		release()
		if err == nil {
			s.Conn.Close()
		}
	})
	select {
	case <-at:
	case <-done:
		t.Fatalf("did not get to installing: %v", err)
	}
	return held{file: filepath.Join(dir, programName), lock: filepath.Join(m.home, installRoot, ".lock"),
		release: func() (*Session, error) { release(); return s, err }}
}

// TestLiveInstallerKeepsLock has a live installer hold the lock for longer than
// a lock from elsewhere is respected. Another one waits for it all the same.
func TestLiveInstallerKeepsLock(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "x86_64")
	assets := relays(t, "1.0.0")
	a := hold(t, m, assets, profileP)
	old := time.Now().Add(-6 * time.Minute)
	if err := os.Chtimes(a.lock, old, old); err != nil {
		t.Fatal(err)
	}
	type result struct {
		s   *Session
		err error
	}
	waiting, got := make(chan struct{}), make(chan result, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		d := m.deployer("1.0.0", assets)
		s, err := d.Connect(ctx, target(profileQ), d.granted(profileQ), func(st Stage) {
			if st == StageWaiting {
				close(waiting)
			}
		})
		got <- result{s, err}
	}()
	select {
	case <-waiting:
	case r := <-got:
		t.Fatalf("did not wait: %+v, %v", r.s, r.err)
	}
	// The holder touches its lock, by which another machine knows of it.
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		fi, err := os.Stat(a.lock)
		if err != nil {
			t.Fatal(err)
		}
		if time.Since(fi.ModTime()) < time.Minute {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the lock was not touched")
		}
	}
	select {
	case r := <-got:
		t.Fatalf("did not wait: %+v, %v", r.s, r.err)
	default:
	}
	first, err := a.release()
	if err != nil {
		t.Fatal(err)
	}
	r := <-got
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer r.s.Conn.Close()
	if !first.Installed || r.s.Installed {
		t.Fatalf("installed %v and %v, want only the first", first.Installed, r.s.Installed)
	}
	if got := m.installed(); len(got) != 1 {
		t.Fatalf("left behind: %v", got)
	}
}

// TestInstallersOfOtherBuildsWait has an installer of one version hold the lock
// while another profile wants a newer one. That waits, and both get theirs. A
// profile whose version is installed already does not wait.
func TestInstallersOfOtherBuildsWait(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "x86_64")
	present := relays(t, "0.9.0")
	mustConnect(t, m.deployer("0.9.0", present), profileP).Conn.Close()
	a := hold(t, m, relays(t, "1.0.0"), profileP)

	third := remote.Identity{Installation: "i0003", Machine: "m0001"}
	if s := mustConnect(t, m.deployer("0.9.0", present), third); s.Installed {
		t.Fatal("installed again")
	}

	newer := relays(t, "1.1.0")
	newerDir := filepath.Join(m.home, installRoot, "1.1.0-"+sum(newer["amd64"]))
	type result struct {
		s   *Session
		err error
	}
	stages, got := make(chan Stage, 8), make(chan result, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		d := m.deployer("1.1.0", newer)
		s, err := d.Connect(ctx, target(profileQ), d.granted(profileQ), func(st Stage) { stages <- st })
		got <- result{s, err}
	}()
	for st := StageProbing; st != StageWaiting; {
		select {
		case st = <-stages:
			if st == StageInstalling {
				t.Fatal("installed beside the installer of another version")
			}
		case r := <-got:
			t.Fatalf("did not wait: %+v, %v", r.s, r.err)
		}
	}
	// Long enough for it to have looked at the lock again.
	select {
	case st := <-stages:
		t.Fatalf("went on to %q while the lock was held", st)
	case r := <-got:
		t.Fatalf("did not wait: %+v, %v", r.s, r.err)
	case <-time.After(2500 * time.Millisecond):
	}
	if _, err := os.Stat(filepath.Join(newerDir, programName)); !os.IsNotExist(err) {
		t.Fatalf("published while the lock was held: %v", err)
	}

	first, err := a.release()
	if err != nil {
		t.Fatal(err)
	}
	r := <-got
	if r.err != nil {
		t.Fatal(r.err)
	}
	defer r.s.Conn.Close()
	if !first.Installed || !r.s.Installed || r.s.Status.Software != "lunar-relay/1.1.0" {
		t.Fatalf("not both installed: %+v, %+v", first, r.s)
	}
	for _, s := range []*Session{first, r.s} {
		if _, err := s.Conn.Call(t.Context(), remote.Call{Op: remote.OpStatus}); err != nil {
			t.Fatalf("not ready: %v", err)
		}
	}
	if got := m.installed(); len(got) != 3 {
		t.Fatalf("want the three relays and nothing else: %v", got)
	}
}

// TestPublishedRelayIsNotReplaced takes the lock from a live installer, as
// nothing but a fault could, and lets another one publish and start the relay.
// The first then uses that one, and does not put its own in its place.
func TestPublishedRelayIsNotReplaced(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "x86_64")
	assets := relays(t, "1.0.0")
	a := hold(t, m, assets, profileP)
	if err := os.Remove(a.lock); err != nil {
		t.Fatal(err)
	}
	if s := mustConnect(t, m.deployer("1.0.0", assets), profileQ); !s.Installed {
		t.Fatal("not installed")
	}
	before, err := os.Stat(a.file)
	if err != nil {
		t.Fatal(err)
	}
	s, err := a.release()
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(a.file)
	if err != nil || !os.SameFile(before, after) || s.Installed {
		t.Fatalf("the running relay was replaced: installed %v, %v", s.Installed, err)
	}
	if got := m.installed(); len(got) != 1 {
		t.Fatalf("left behind: %v", got)
	}
}

// TestVanishedLunar leaves an installer on the machine with a connection that
// nobody closed. It gives up by itself, and the next one gets on.
func TestVanishedLunar(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "x86_64")
	d := m.deployer("1.0.0", relays(t, "1.0.0"))
	b, err := d.build("amd64")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	x, err := d.script(ctx, "lab", installScript, b, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer x.stream.Close()
	if answer, err := x.answer(); answer != "send gzip" {
		t.Fatalf("answer %q, %v", answer, err)
	}
	if s := mustConnect(t, d, profileP); !s.Installed {
		t.Fatal("not installed")
	}
	if got := m.installed(); len(got) != 1 {
		t.Fatalf("left behind: %v", got)
	}
}

// broken is payloads whose gzip files are changed on the way.
type broken struct {
	payloads
	change func([]byte) []byte
}

func (b broken) Compressed(arch string) ([]byte, error) {
	data, err := b.payloads.Compressed(arch)
	return b.change(data), err
}

// TestFailuresLeaveNothingAndRetry makes the installation fail in every way it
// can, checks what the user is told and that nothing is left in place, and then
// that the same request works once the cause is gone.
func TestFailuresLeaveNothingAndRetry(t *testing.T) {
	good := relays(t, "1.0.0")
	says := func(name, message string, status int) func(*machine) {
		return func(m *machine) {
			m.program(name, fmt.Sprintf("#!/bin/sh\necho %q >&2\nexit %d\n", message, status))
		}
	}
	fixed := func(names ...string) func(*machine) {
		return func(m *machine) {
			for _, n := range names {
				os.Remove(filepath.Join(m.bin, n))
			}
		}
	}
	other := payloads{"amd64": []byte("#!/bin/sh\nexit 0\n")}
	for name, tc := range map[string]struct {
		assets Assets
		breaks func(*machine)
		fixes  func(*machine)
		kind   error
		detail string
		retry  bool
	}{
		"disk full": {breaks: says("gzip", "gzip: stdout: No space left on device", 1), fixes: fixed("gzip"),
			kind: ErrDiskFull, detail: "No space left"},
		"quota":     {breaks: says("gzip", "gzip: stdout: Disk quota exceeded", 1), fixes: fixed("gzip"), kind: ErrDiskFull},
		"truncated": {assets: broken{good, func(b []byte) []byte { return b[:len(b)/2] }}, kind: ErrTransfer, retry: true},
		"not gzip": {assets: broken{good, func(b []byte) []byte { return []byte("hello, this is no relay") }},
			kind: ErrTransfer, retry: true},
		"another payload": {assets: broken{good, func([]byte) []byte { b, _ := other.Compressed("amd64"); return b }},
			kind: ErrTransfer, detail: "SHA-256", retry: true},
		"read-only directory": {
			breaks: func(m *machine) { os.Mkdir(filepath.Join(m.home, ".local"), 0o500) },
			fixes:  func(m *machine) { os.Chmod(filepath.Join(m.home, ".local"), 0o700) },
			kind:   ErrPermission, detail: "Permission denied"},
		"read-only file system": {breaks: says("mkdir", "mkdir: cannot create directory: Read-only file system", 1),
			fixes: fixed("mkdir"), kind: ErrPermission},
		"no digest tool": {
			breaks: func(m *machine) {
				for _, n := range []string{"sh", "ls", "cat", "mkdir", "rm", "mv", "chmod", "find", "sleep", "head", "env"} {
					p, err := exec.LookPath(n)
					if err != nil {
						m.t.Fatal(err)
					}
					os.Symlink(p, filepath.Join(m.bin, n))
				}
				m.env["FAKE_PATH"] = m.bin
			},
			fixes: func(m *machine) { m.env["FAKE_PATH"] = m.bin + ":/usr/bin:/bin:/sbin" },
			kind:  ErrInstall, detail: "sha256sum"},
		"open directory": {
			breaks: func(m *machine) {
				os.MkdirAll(filepath.Join(m.home, installRoot), 0o755)
				os.Chmod(filepath.Join(m.home, installRoot), 0o755)
			},
			fixes: func(m *machine) { os.Chmod(filepath.Join(m.home, installRoot), 0o700) },
			kind:  ErrUnsafePath, detail: installRoot},
		"linked directory": {
			breaks: func(m *machine) {
				os.MkdirAll(filepath.Join(m.home, ".local/share"), 0o700)
				os.Mkdir(filepath.Join(m.home, "elsewhere"), 0o700)
				os.Symlink(filepath.Join(m.home, "elsewhere"), filepath.Join(m.home, installRoot))
			},
			fixes: func(m *machine) { os.Remove(filepath.Join(m.home, installRoot)) },
			kind:  ErrUnsafePath},
		"connection lost": {
			breaks: func(m *machine) { m.env["FAKE_CUT"] = "300" },
			fixes:  func(m *machine) { delete(m.env, "FAKE_CUT") },
			kind:   openssh.ErrUnreachable, detail: "Connection reset"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if os.Getuid() == 0 && tc.kind == ErrPermission && tc.detail != "" {
				t.Skip("root can write anywhere")
			}
			m := newMachine(t, "x86_64")
			if tc.breaks != nil {
				tc.breaks(m)
			}
			if tc.assets == nil {
				tc.assets = good
			}
			_, err := connect(t, m.deployer("1.0.0", tc.assets), profileP)
			if tc.kind == openssh.ErrUnreachable {
				if !errors.Is(err, tc.kind) || !strings.Contains(err.Error(), tc.detail) {
					t.Fatalf("error %v", err)
				}
			} else if e := wantKind(t, err, tc.kind, tc.detail); e.Retry != tc.retry {
				t.Errorf("Retry = %v", e.Retry)
			}
			// The remote side may still be cleaning up after a lost connection.
			for end := time.Now().Add(5 * time.Second); len(m.installed()) > 0; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("left behind: %v", m.installed())
				}
			}
			if _, err := os.Stat(relay.StateRoot(m.home)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a relay was started: %v", err)
			}
			if tc.fixes != nil {
				tc.fixes(m)
			}
			if s := mustConnect(t, m.deployer("1.0.0", good), profileP); !s.Installed {
				t.Error("the retry did not install")
			}
		})
	}
}

// TestRelayThatCannotRun covers a home directory mounted with noexec, where the
// shell reports 126, and a relay that starts and fails.
func TestRelayThatCannotRun(t *testing.T) {
	for status, kind := range map[int]error{126: ErrNoExec, 1: ErrInstall} {
		m := newMachine(t, "x86_64")
		bad := payloads{"amd64": fmt.Appendf(nil, "#!/bin/sh\necho 'sh: Permission denied' >&2\nexit %d\n", status)}
		_, err := connect(t, m.deployer("1.0.0", bad), profileP)
		wantKind(t, err, kind, "Permission denied")
		if got := m.installed(); len(got) != 0 {
			t.Errorf("left behind: %v", got)
		}
	}
}

// TestDamagedInstallation replaces a relay that is not whole by a new file, as
// a process may still run the old one.
func TestDamagedInstallation(t *testing.T) {
	m := newMachine(t, "x86_64")
	assets := relays(t, "1.0.0")
	d := m.deployer("1.0.0", assets)
	mustConnect(t, d, profileP).Conn.Close()
	file := filepath.Join(m.home, installRoot, "1.0.0-"+sum(assets["amd64"]), programName)
	os.Chmod(file, 0o700)
	if err := os.WriteFile(file, []byte("damaged"), 0o700); err != nil {
		t.Fatal(err)
	}
	inUse, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer inUse.Close()
	if s := mustConnect(t, d, profileP); !s.Installed {
		t.Fatal("a damaged relay was used")
	}
	b := make([]byte, 7)
	if _, err := inUse.ReadAt(b, 0); err != nil || string(b) != "damaged" {
		t.Fatalf("the old file was written to: %q %v", b, err)
	}
}

// TestIncompatibleRelay has a supervisor that speaks no version this Lunar does.
func TestIncompatibleRelay(t *testing.T) {
	for _, tc := range []struct {
		min, max int
		says     string
		retry    bool
	}{
		{remote.MaxProtocol + 1, remote.MaxProtocol + 2, "Update this Lunar", false},
		{remote.MinProtocol - 1, remote.MinProtocol - 1, "Finish its conversations", true},
	} {
		reject, _ := json.Marshal(map[string]any{"type": "reject", "body": map[string]any{
			"code": remote.CodeUnsupportedVersion, "min": tc.min, "max": tc.max}})
		m := newMachine(t, "x86_64")
		if err := os.WriteFile(filepath.Join(m.home, "answer"),
			append([]byte("lunar-relay-frames/1\n\x00\x00\x00"+string(rune(len(reject)))), reject...), 0o600); err != nil {
			t.Fatal(err)
		}
		d := m.deployer("1.0.0", payloads{"amd64": []byte("#!/bin/sh\n[ \"$1\" = version ] || cat \"$HOME/answer\"\n")})
		_, err := connect(t, d, profileP)
		e := wantKind(t, err, ErrIncompatible, "protocol versions")
		if !strings.Contains(e.Guidance, tc.says) || !strings.Contains(e.Guidance, "kept their history") || e.Retry != tc.retry {
			t.Errorf("%+v", e)
		}
	}
}

// TestAttachFailures passes on what the relay says before a handshake.
func TestAttachFailures(t *testing.T) {
	for status, kind := range map[int]error{3: ErrUnsafePath, 4: ErrStart, 1: ErrStart, 126: ErrNoExec} {
		m := newMachine(t, "x86_64")
		d := m.deployer("1.0.0", payloads{"amd64": fmt.Appendf(nil,
			"#!/bin/sh\n[ \"$1\" = version ] && exit 0\necho banner >&2\necho 'lunar-relay attach: the reason' >&2\nexit %d\n", status)})
		_, err := connect(t, d, profileP)
		wantKind(t, err, kind, "the reason")
	}
}

func TestUnusableAssets(t *testing.T) {
	m := newMachine(t, "x86_64")
	before := m.tree()
	for _, d := range []*Deployer{m.deployer("1.0.0", payloads{}), m.deployer("../1.0.0", relays(t, "1.0.0"))} {
		_, err := d.Prepare(context.Background(), target(profileP))
		wantKind(t, err, ErrAssets, "")
		_, err = connect(t, d, profileP)
		wantKind(t, err, ErrAssets, "")
	}
	if m.tree() != before {
		t.Fatal("the machine was changed")
	}
}

func TestUnsupportedMachine(t *testing.T) {
	m := newMachine(t, "riscv64")
	before := m.tree()
	d := m.deployer("1.0.0", relays(t, "1.0.0"))
	if _, err := d.Prepare(context.Background(), target(profileP)); !errors.Is(err, openssh.ErrUnsupportedPlatform) {
		t.Fatal(err)
	}
	if _, err := connect(t, d, profileP); !errors.Is(err, openssh.ErrUnsupportedPlatform) {
		t.Fatal(err)
	}
	if m.tree() != before {
		t.Fatal("the machine was changed")
	}
}

// TestCancel ends a transfer that does not get on.
func TestCancel(t *testing.T) {
	m := newMachine(t, "x86_64")
	m.program("gzip", "#!/bin/sh\nsleep 30\n")
	ctx, cancel := context.WithCancel(context.Background())
	d := m.deployer("1.0.0", relays(t, "1.0.0"))
	_, err := d.Connect(ctx, target(profileP), d.granted(profileP), func(s Stage) {
		if s == StageInstalling {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error %v", err)
	}
}

// TestShells runs the scripts through every login shell there is, and in every
// sh a machine may have.
func TestShells(t *testing.T) {
	for _, shell := range []string{"bash", "zsh", "dash", "ksh", "csh", "tcsh", "fish"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		t.Run(shell, func(t *testing.T) {
			t.Parallel()
			m := newMachine(t, "x86_64")
			m.env["FAKE_SHELL"] = path
			if s := mustConnect(t, m.deployer("1.0.0", relays(t, "1.0.0")), profileP); !s.Installed {
				t.Fatal("not installed")
			}
		})
	}
}

func TestNewer(t *testing.T) {
	for _, tc := range []struct {
		software, version string
		want              bool
	}{
		{"lunar-relay/1.10.0", "1.9.0", true}, {"lunar-relay/1.0.0", "1.0.0", false}, {"lunar-relay/1.0.0", "1.0.1", false},
		{"lunar-relay/dev", "1.0.0", false}, {"lunar-relay/2.0.0", "dev", false}, {"", "1.0.0", false},
	} {
		if got := remote.NewerRelayRelease(tc.software, tc.version); got != tc.want {
			t.Errorf("newer(%q, %q) = %v", tc.software, tc.version, got)
		}
	}
}

// TestIdentityChange binds the agreement to the machine and account it was given
// for: a destination that leads elsewhere now is not contacted, and another
// account that answers is not touched.
func TestIdentityChange(t *testing.T) {
	m := newMachine(t, "x86_64")
	assets := relays(t, "1.0.0")
	ctx := context.Background()
	d := m.deployer("1.0.0", assets)
	p, err := d.Prepare(ctx, target(profileP))
	if err != nil {
		t.Fatal(err)
	}
	if p.Remote.User != "me" || p.Remote.Host != "lab.example" || p.Remote.Port != 22 || p.Remote.Home != m.home || p.Remote.UID == "" || p.Remote.Digest == "" {
		t.Fatalf("remote %+v", p.Remote)
	}
	g, err := d.Confirm(p.ID, target(profileP))
	if err != nil || g.Remote != p.Remote {
		t.Fatalf("grant %+v, %v", g, err)
	}
	before, n := m.tree(), m.sessions()

	m.env["FAKE_HOST"] = "other.example"
	_, err = m.deployer("1.0.0", assets).Connect(ctx, target(profileP), g, nil)
	if e := wantKind(t, err, ErrIdentity, "SSH configuration"); e.Code() != "identity_changed" || e.Retry {
		t.Errorf("error %+v", e)
	}
	if m.sessions() != n {
		t.Error("the other machine was contacted")
	}

	delete(m.env, "FAKE_HOST")
	m.program("id", "#!/bin/sh\necho 4242\n")
	_, err = m.deployer("1.0.0", assets).Connect(ctx, target(profileP), g, nil)
	wantKind(t, err, ErrIdentity, "answered")
	if m.tree() != before {
		t.Error("the other account was changed")
	}

	// A grant that names no machine is good for none.
	g.Remote = Remote{}
	_, err = m.deployer("1.0.0", assets).Connect(ctx, target(profileP), g, nil)
	wantKind(t, err, ErrIdentity, "")
}

// TestPrepareDir looks at the directory in the connection that Prepare makes.
func TestPrepareDir(t *testing.T) {
	m := newMachine(t, "x86_64")
	d := m.deployer("1.0.0", relays(t, "1.0.0"))
	if err := os.Mkdir(filepath.Join(m.home, "a repo"), 0o755); err != nil {
		t.Fatal(err)
	}
	for typed, want := range map[string]openssh.DirState{"~/a repo": openssh.DirOK, "nope": openssh.DirMissing} {
		dir, err := sshtarget.ParseDir(typed)
		if err != nil {
			t.Fatal(err)
		}
		var stages []Stage
		p, err := d.PrepareDir(context.Background(), target(profileP), &dir, func(s Stage, _ openssh.Route) { stages = append(stages, s) })
		if err != nil || p.Dir == nil || p.Dir.State != want {
			t.Fatalf("%q: %+v, %v", typed, p.Dir, err)
		}
		if !slices.Equal(stages, []Stage{StageResolving, StageProbing, StageChecking}) {
			t.Errorf("stages %v", stages)
		}
	}
}
