package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/profile"
	"github.com/apogeedev/lunar/internal/relayassets"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/connmgr"
	"github.com/apogeedev/lunar/internal/remote/deploy"
	"github.com/apogeedev/lunar/internal/remote/openssh"
	"github.com/apogeedev/lunar/internal/runs"
)

// labSSH plays ssh and the machine behind it. Files in $LAB steer it: host is
// where the alias leads, down breaks the network, hang never answers. It
// counts the sessions, and runs the real scripts in a home of its own.
const labSSH = `#!/bin/sh
if [ "$1" = -G ]; then echo "user dev"; echo "hostname $(cat "$LAB/host")"; echo "port 2222"; exit 0; fi
echo x >> "$LAB/sessions"
if [ -e "$LAB/hang" ]; then sleep 60; fi
if [ -e "$LAB/down" ]; then echo "ssh: connect to host lab port 2222: Connection refused" >&2; exit 255; fi
while [ $# -gt 0 ]; do a=$1; shift; [ "$a" = "--" ] && break; done
shift
cd "$LAB/home" || exit 255
HOME=$LAB/home PATH=$LAB/bin:/usr/bin:/bin exec /bin/sh -c "$*"
`

type labAssets struct{}

func (labAssets) Artifact(arch string) (relayassets.Artifact, error) {
	return relayassets.Artifact{Target: "linux/" + arch, Size: 5, SHA256: strings.Repeat("a", 64)}, nil
}
func (labAssets) Binary(string) ([]byte, error)     { return []byte("relay"), nil }
func (labAssets) Compressed(string) ([]byte, error) { return []byte("relay"), nil }

// sshLab is a fake machine with its transport: Prepare and the refusals of
// Connect are the real ones, and a relay that answers about directories takes
// the place of an installed one.
type sshLab struct {
	t        *testing.T
	dir      string
	home     string
	assets   deploy.Assets
	installs atomic.Int32
	skew     atomic.Int64

	mu   sync.Mutex
	hold chan struct{} // when set, connecting waits for it or for the cancellation
	// runtimes answers readiness checks, by destination. Without it the relay is
	// one that does not serve them.
	runtimes func(ctx context.Context, destination string, only []string) (remote.Readiness, error)
	// relay, if set, gives the connections instead (ssh_signin_test.go).
	relay func(deploy.Target) (connmgr.Link, error)
	// setup serves the changes to tools. Without it the relay does not.
	setup func(*labLink, remote.Call) (remote.Reply, error)
}

func (l *sshLab) setupOf() func(*labLink, remote.Call) (remote.Reply, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.setup
}

func newSSHLab(t *testing.T) *sshLab {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l := &sshLab{t: t, dir: dir, home: filepath.Join(dir, "home")}
	for _, d := range []string{"bin", "home/work/app", "home/work/other"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	l.write("bin/uname", "#!/bin/sh\ncase $1 in -s) echo Linux;; -m) echo x86_64;; -n) echo lab;; esac\n")
	l.write("ssh", labSSH)
	l.write("host", "one.example")
	return l
}

func (l *sshLab) write(name, text string) {
	l.t.Helper()
	if err := os.WriteFile(filepath.Join(l.dir, name), []byte(text), 0o755); err != nil {
		l.t.Fatal(err)
	}
}

func (l *sshLab) remove(name string) { os.Remove(filepath.Join(l.dir, name)) }

func (l *sshLab) sessions() int {
	b, _ := os.ReadFile(filepath.Join(l.dir, "sessions"))
	return strings.Count(string(b), "\n")
}

func (l *sshLab) options() sshOptions {
	assets := l.assets
	if assets == nil {
		assets = labAssets{}
	}
	return sshOptions{
		Client:    &openssh.Client{Program: filepath.Join(l.dir, "ssh"), Env: []string{"PATH=/usr/bin:/bin", "LAB=" + l.dir}},
		Assets:    assets,
		Version:   "1.0.0",
		Now:       func() time.Time { return time.Now().Add(time.Duration(l.skew.Load())) },
		Connector: l.connector,
	}
}

func (l *sshLab) connector(d *deploy.Deployer) connmgr.Connector {
	return connmgr.ConnectorFunc(func(ctx context.Context, t deploy.Target, g deploy.Grant, p func(deploy.Stage)) (connmgr.Link, error) {
		route, err := d.SSH.Resolve(ctx, t.Destination)
		_, down := os.Stat(filepath.Join(l.dir, "down"))
		if err != nil || route != g.Remote.Route || down == nil {
			return connmgr.Deploy(d).Connect(ctx, t, g, p) // refuses before it installs
		}
		p(deploy.StageInstalling)
		l.mu.Lock()
		hold := l.hold
		l.mu.Unlock()
		if hold != nil {
			select {
			case <-hold:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		l.installs.Add(1)
		if l.relay != nil {
			return l.relay(t)
		}
		return &labLink{lab: l, destination: t.Destination, home: l.home, done: make(chan struct{})}, nil
	})
}

type labLink struct {
	lab         *sshLab
	destination string

	home    string
	done    chan struct{}
	once    sync.Once
	details connmgr.RelayDetails
}

func (l *labLink) Done() <-chan struct{} { return l.done }
func (l *labLink) Close() error          { l.once.Do(func() { close(l.done) }); return nil }

func (l *labLink) MachineDetails() (string, connmgr.RelayDetails) {
	details := l.details
	if details.RelayVersion == "" {
		details.RelayVersion = "1.0.0"
	}
	return "amd64", details
}

func (l *labLink) Call(ctx context.Context, c remote.Call) (remote.Reply, error) {
	if c.Op == remote.OpReadiness {
		l.lab.mu.Lock()
		answer := l.lab.runtimes
		l.lab.mu.Unlock()
		if answer == nil {
			return remote.Reply{}, remote.Errorf(remote.CodeUnsupportedOp, remote.NotApplied, "unknown")
		}
		var args remote.ReadinessArgs
		if err := json.Unmarshal(c.Args, &args); err != nil {
			return remote.Reply{}, err
		}
		found, err := answer(ctx, l.destination, args.Only)
		if err != nil {
			return remote.Reply{}, err
		}
		b, err := json.Marshal(found)
		return remote.Reply{Result: b}, err
	}
	if setup := l.lab.setupOf(); setup != nil && (c.Op == remote.OpSetupPlan || c.Op == remote.OpSetupApply || c.Op == remote.OpOperation) {
		select {
		case <-l.done:
			return remote.Reply{}, remote.ErrClosed
		default:
		}
		return setup(l, c)
	}
	if c.Op == remote.OpSetupPlan {
		return remote.Reply{}, remote.Errorf(remote.CodeUnsupportedOp, remote.NotApplied, "unknown")
	}
	var a remote.PathArgs
	if json.Unmarshal(c.Args, &a) != nil {
		return remote.Reply{}, errors.New("unexpected call")
	}
	if c.Op == remote.OpPathComplete && a.Base == "~" && a.Rel == "work/" {
		return remote.Reply{Result: json.RawMessage(`{"names":["app","other"]}`)}, nil
	}
	if c.Op != remote.OpPathInspect {
		return remote.Reply{}, errors.New("unexpected call")
	}
	path := "/" + a.Rel
	if a.Base == "~" {
		path = filepath.Join(l.home, a.Rel)
	}
	info := remote.PathInfo{State: remote.PathAbsent}
	if canonical, err := filepath.EvalSymlinks(path); err == nil {
		info = remote.PathInfo{State: remote.PathOK, Canonical: canonical}
	}
	b, err := json.Marshal(info)
	return remote.Reply{Result: b}, err
}

// sshPage is a page of either host.
type sshPage struct {
	t       *testing.T
	h       http.Handler
	binding string
	session string
	app     *application
}

func newSSHPage(t *testing.T, h http.Handler, binding string, app *application) *sshPage {
	t.Helper()
	p := &sshPage{t: t, h: h, binding: binding, app: app}
	var s struct{ Token string }
	json.Unmarshal(call(h, "GET", "/api/session", binding, "").Body.Bytes(), &s)
	p.session = s.Token
	return p
}

func browserPage(t *testing.T, root string, l *sshLab) *sshPage {
	t.Helper()
	opts := testOptions(t)
	opts.SSH = l.options()
	app := testApplication(t, root, opts)
	app.Start(t.Context())
	return newSSHPage(t, app.Handler, "", app)
}

func desktopPage(t *testing.T, l *sshLab) (*sshPage, *coordinator) {
	t.Helper()
	cat, _ := openCatalog(t)
	var c *coordinator
	c, _ = testCoordinator(t, cat, appFactory(func(profile.Board) applicationOptions {
		o := testOptions(t)
		o.SSH = l.options()
		o.Mac = &macApp{Name: "test", Profiles: c}
		return o
	}))
	if err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return newSSHPage(t, c, shownToken(t, c), openedApp(t, c, c.Active())), c
}

func (p *sshPage) do(method, path, body string, status int, out any) {
	p.t.Helper()
	rec := call(p.h, method, path, p.binding, body, sessionHeader, p.session)
	if rec.Code != status {
		p.t.Fatalf("%s %s: status %d, want %d: %s", method, path, rec.Code, status, rec.Body)
	}
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			p.t.Fatalf("%s %s: %v in %s", method, path, err, rec.Body)
		}
	}
}

func (p *sshPage) refused(method, path, body string, status int, code string) {
	p.t.Helper()
	var out struct{ Error string }
	p.do(method, path, body, status, &out)
	if out.Error != code {
		p.t.Fatalf("%s %s: error %q, want %q", method, path, out.Error, code)
	}
}

func (p *sshPage) add(dir string) sshSetupView {
	p.t.Helper()
	var v sshSetupView
	p.do("POST", "/api/ssh/setups", `{"destination":"lab","directory":"`+dir+`"}`, http.StatusCreated, &v)
	return v
}

// until polls the setup as the page does.
func (p *sshPage) until(id string, states ...string) sshSetupView {
	p.t.Helper()
	var v sshSetupView
	for range 1000 {
		p.do("GET", "/api/ssh/setups/"+id, "", http.StatusOK, &v)
		for _, s := range states {
			if v.State == s {
				return v
			}
		}
		if v.State != setupTesting && v.State != setupConnecting {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	p.t.Fatalf("setup is %+v (problem %+v), want %v", v, v.Problem, states)
	return v
}

func (p *sshPage) confirm(v sshSetupView, scopes string) sshSetupView {
	p.t.Helper()
	p.do("POST", "/api/ssh/setups/"+v.ID+"/confirm", `{"token":"`+v.Confirm.Token+`",`+scopes+`}`, http.StatusAccepted, nil)
	return p.until(v.ID, setupDone)
}

func (p *sshPage) machines() []sshMachine {
	p.t.Helper()
	var out struct{ Machines []sshMachine }
	p.do("GET", "/api/ssh/machines", "", http.StatusOK, &out)
	return out.Machines
}

func TestSSHMachineRelayDiagnosticsJSON(t *testing.T) {
	l := newSSHLab(t)
	running, expected := strings.Repeat("b", 64), strings.Repeat("a", 64)
	l.relay = func(t deploy.Target) (connmgr.Link, error) {
		return &labLink{lab: l, destination: t.Destination, home: l.home, done: make(chan struct{}),
			details: connmgr.RelayDetails{
				RelayVersion: "1.0.0", RelayBuild: running, ExpectedRelayVersion: "1.0.0", ExpectedRelayBuild: expected,
				UpgradePending: true, UpgradeReason: deploy.UpgradeBusy, UpgradeState: deploy.UpgradeDeferred,
			}}, nil
	}
	p := browserPage(t, t.TempDir(), l)
	v := p.until(p.add("~/work/app").ID, setupConfirm)
	p.confirm(v, `"relay":true,"board":false`)

	var out struct{ Machines []map[string]any }
	p.do("GET", "/api/ssh/machines", "", http.StatusOK, &out)
	if len(out.Machines) != 1 {
		t.Fatalf("machines: %+v", out.Machines)
	}
	for field, want := range map[string]any{
		"connected": true, "relayVersion": "1.0.0", "relayBuild": running,
		"expectedRelayVersion": "1.0.0", "expectedRelayBuild": expected,
		"upgradePending": true, "upgradeReason": "handover_busy", "upgradeState": "deferred",
	} {
		if got := out.Machines[0][field]; got != want {
			t.Errorf("%s = %v, want %v", field, got, want)
		}
	}
}

func TestSSHRelayRecoveryRefusesLaunchAndControlsUntilRefresh(t *testing.T) {
	l := newSSHLab(t)
	var phase atomic.Int32
	l.relay = func(target deploy.Target) (connmgr.Link, error) {
		details := connmgr.RelayDetails{UpgradeState: deploy.UpgradeReady}
		switch phase.Load() {
		case 1:
			details.UpgradeState, details.UpgradePending = deploy.UpgradeUpdating, true
		case 2:
			return nil, &deploy.Error{Kind: deploy.ErrRecoveryRequired}
		}
		return &labLink{lab: l, destination: target.Destination, home: l.home, done: make(chan struct{}), details: details}, nil
	}
	p := browserPage(t, t.TempDir(), l)
	v := p.confirm(p.until(p.add("~/work/app").ID, setupConfirm), `"relay":true,"board":true`)
	machine := "/api/ssh/machines/" + string(v.Machine)
	refresh := machine + "/refresh"
	check := machine + "/folders/" + string(v.Target.ID) + "/check"
	phase.Store(1)
	p.do("POST", refresh, "", http.StatusOK, nil)

	run, err := p.app.Runs.ReserveRemote(t.Context(), runs.Spec{CardID: "c1", Runtime: "claude"}, runs.RemoteTarget{
		Installation: p.app.ssh.installation, Machine: string(v.Machine), Target: string(v.Target.ID), Label: "app", Cwd: v.Path,
	}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.app.Runs.ObserveRemote(t.Context(), run.ID, "source", remote.RunStatus{
		Run: run.Remote.Ref(run.ID), Operation: run.Remote.Operation, State: remote.RunReady,
		Prompts: remote.Prompts{Request: "approval"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.app.Runs.Append(t.Context(), run.ID, "request-1", runs.EventRequest, json.RawMessage(`{"id":"approval","type":"approval"}`)); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"relay_updating", "recovery_required"} {
		if reason == "recovery_required" {
			phase.Store(2)
			p.do("POST", refresh, "", http.StatusOK, nil)
		}
		m := p.machines()[0]
		if m.Launch.Allowed || m.Launch.Reason != reason || !m.UpgradePending {
			t.Fatalf("launch during %s: %+v", reason, m)
		}
		if reason == "recovery_required" && (m.State != connmgr.ActionNeeded || m.Problem == nil ||
			m.Problem.Code != reason || m.Problem.Remedy != "refresh" || m.Problem.Retry || !m.NextRetry.IsZero()) {
			t.Fatalf("recovery problem: %+v", m)
		}
		p.refused("POST", check, "{}", http.StatusConflict, "relay_updating")
		p.refused("POST", "/api/runs/"+run.ID+"/requests/approval", `{"decision":"approve"}`, http.StatusConflict, "relay_updating")
		p.refused("POST", "/api/runs/"+run.ID+"/interrupt", `{"request":"approval"}`, http.StatusConflict, "relay_updating")
		p.refused("POST", "/api/runs/"+run.ID+"/end", "", http.StatusConflict, "relay_updating")
	}
	decisions, err := p.app.Runs.Decisions(t.Context(), run.ID)
	if err != nil || len(decisions) != 0 {
		t.Fatalf("refused controls recorded decisions: %v, %v", decisions, err)
	}
	if pending, err := p.app.Runs.Pending(t.Context(), run.ID); err != nil || pending == nil {
		t.Fatalf("refused controls lost the pending approval: %v, %v", pending, err)
	}
	if _, err := p.app.Runs.OrphanRemote(t.Context(), run.ID); err != nil {
		t.Fatal(err)
	}
	phase.Store(0)
	var m sshMachine
	p.do("POST", refresh, "", http.StatusOK, &m)
	if !m.Launch.Allowed || !m.Connected || m.UpgradeState != deploy.UpgradeReady || m.UpgradePending ||
		m.UpgradeReason != "" || m.Problem != nil || !m.NextRetry.IsZero() {
		t.Fatalf("progress remained after recovery: %+v", m)
	}
	p.do("POST", check, "{}", http.StatusNoContent, nil)
}

func (p *sshPage) launch(id board.TargetID) error {
	_, err := p.app.ssh.PrepareLaunch(context.Background(), id)
	return err
}

func steps(v sshSetupView) string {
	var b strings.Builder
	for _, s := range v.Steps {
		b.WriteString(s.ID + ":" + s.Status + " ")
	}
	return strings.TrimSpace(b.String())
}

// TestSSHSetupOnBothHosts goes the whole way in a browser and in the Mac app:
// nothing is installed or saved before each agreement, a second folder reuses
// the machine without asking, and a folder is registered once.
func TestSSHSetupOnBothHosts(t *testing.T) {
	for _, host := range []string{"browser", "desktop"} {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			l := newSSHLab(t)
			var p *sshPage
			if host == "browser" {
				p = browserPage(t, t.TempDir(), l)
			} else {
				p, _ = desktopPage(t, l)
			}
			// Local folders keep their integer IDs beside the machines.
			folder, err := p.app.Board.AddFolder(t.Context(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}

			v := p.until(p.add("~/work/app").ID, setupConfirm)
			if steps(v) != "resolve:ok connect:ok relay:ok directory:ok install:pending save:pending" {
				t.Errorf("steps %s", steps(v))
			}
			if *v.Canonical != (sshCanonical{"dev", "one.example", 2222}) || v.Path != filepath.Join(l.home, "work/app") {
				t.Errorf("found %+v at %q", v.Canonical, v.Path)
			}
			if v.Confirm.Relay == nil || v.Confirm.Relay.Reason != "first_install" || !v.Confirm.Board || v.Confirm.Relay.Arch != "amd64" {
				t.Errorf("asks for %+v", v.Confirm)
			}
			if l.installs.Load() != 0 || len(p.machines()) != 0 {
				t.Fatal("installed or saved before the confirmation")
			}
			confirm := "/api/ssh/setups/" + v.ID + "/confirm"
			p.refused("POST", confirm, `{"token":"wrong","relay":true}`, http.StatusConflict, "confirmation_invalid")
			p.refused("POST", confirm, `{"token":"`+v.Confirm.Token+`","board":true}`, http.StatusConflict, "relay_consent_required")
			p.refused("POST", confirm, `{"token":"`+v.Confirm.Token+`","relay":true,"runtimes":true}`, http.StatusBadRequest, "invalid")
			if l.installs.Load() != 0 {
				t.Fatal("installed on a refused confirmation")
			}

			// The relay alone: the folder is saved, and nothing can be launched.
			v = p.confirm(v, `"relay":true,"board":false`)
			if steps(v) != "resolve:ok connect:ok relay:ok directory:ok install:ok save:ok" || v.Target == nil || v.Target.Original != "~/work/app" || v.Confirm != nil {
				t.Errorf("done: %s %+v", steps(v), v)
			}
			first := *v.Target
			if err := p.launch(first.ID); !errors.Is(err, ErrBoardTrust) {
				t.Errorf("launch without board trust: %v", err)
			}
			p.refused("POST", confirm, `{"token":"x","relay":true}`, http.StatusConflict, "confirmation_invalid")

			// Another folder, and the first again in another spelling.
			second := p.until(p.add("work/other").ID, setupDone)
			again := p.until(p.add(first.Path).ID, setupDone)
			all := p.machines()
			if len(all) != 1 || len(all[0].Targets) != 2 || second.Machine != first.Machine || again.Target.ID != first.ID {
				t.Fatalf("machines %+v", all)
			}
			m := all[0]
			if m.State != connmgr.Reachable || m.LastCheck.IsZero() || !m.Consent.Relay.Granted || m.Consent.Board.Granted || m.Launch != (sshLaunch{false, "board_trust_required"}) {
				t.Errorf("machine %+v", m)
			}

			if m.Arch != "amd64" || m.RelayVersion != "1.0.0" {
				t.Errorf("missing cached platform or supervisor version: %+v", m)
			}
			sessions := l.sessions()
			p.machines()
			p.runtimes(m.ID, false)
			if l.sessions() != sessions {
				t.Fatal("reading saved targets or readiness contacted SSH")
			}

			// Trust in the board is asked for by itself, and can be taken back.
			path := "/api/ssh/machines/" + string(m.ID)
			p.do("POST", path+"/authorize", "", http.StatusCreated, &v)
			v = p.until(v.ID, setupConfirm)
			if v.Confirm.Relay != nil || !v.Confirm.Board {
				t.Errorf("asks for %+v", v.Confirm)
			}
			p.refused("POST", "/api/ssh/setups/"+v.ID+"/confirm", `{"token":"`+v.Confirm.Token+`"}`, http.StatusConflict, "board_trust_required")
			p.confirm(v, `"board":true`)
			if err := p.launch(first.ID); err != nil {
				t.Errorf("launch with board trust: %v", err)
			}
			p.do("DELETE", path+"/trust", "", http.StatusOK, &m)
			if m.Launch.Allowed || !m.Consent.Relay.Granted {
				t.Errorf("after revoking trust: %+v", m)
			}
			if err := p.launch(first.ID); !errors.Is(err, ErrBoardTrust) {
				t.Errorf("launch after revoking trust: %v", err)
			}

			settings, err := p.app.Board.Settings(t.Context())
			if err != nil || len(settings.Folders) != 1 || settings.Folders[0].ID != folder.ID {
				t.Errorf("local folders %+v, %v", settings.Folders, err)
			}
		})
	}
}

func TestSSHNeedsSessionAndBinding(t *testing.T) {
	l := newSSHLab(t)
	p, c := desktopPage(t, l)
	routes := [][2]string{{"GET", "/api/ssh/aliases"}, {"GET", "/api/ssh/machines"}, {"POST", "/api/ssh/setups"}, {"GET", "/api/ssh/setups/x"},
		{"POST", "/api/ssh/machines/x/directories/suggest"}, {"POST", "/api/ssh/machines/x/folders/x/check"},
		{"POST", "/api/ssh/setups/x/confirm"}, {"POST", "/api/ssh/setups/x/cancel"}, {"POST", "/api/ssh/machines/x/authorize"},
		{"POST", "/api/ssh/machines/x/refresh"}, {"DELETE", "/api/ssh/machines/x/trust"}, {"DELETE", "/api/ssh/machines/x"},
		{"GET", "/api/ssh/machines/x/runtimes/codex/signin"}, {"POST", "/api/ssh/machines/x/runtimes/codex/signin"},
		{"GET", "/api/ssh/signins/x"}, {"POST", "/api/ssh/signins/x/confirm"}, {"POST", "/api/ssh/signins/x/input"},
		{"POST", "/api/ssh/signins/x/open"}, {"POST", "/api/ssh/signins/x/cancel"},
		{"GET", "/api/ssh/machines/x/changes"}, {"POST", "/api/ssh/machines/x/changes"},
		{"GET", "/api/ssh/changes/x"}, {"POST", "/api/ssh/changes/x/confirm"}, {"POST", "/api/ssh/changes/x/cancel"}}
	for _, r := range routes {
		if rec := call(p.h, r[0], r[1], p.binding, "{}"); rec.Code != 403 || errorCode(t, rec) != "no_session" {
			t.Errorf("%v without a session: %d %s", r, rec.Code, rec.Body)
		}
		if rec := call(p.h, r[0], r[1], "", "{}", sessionHeader, p.session); rec.Code != 403 || errorCode(t, rec) != "binding_required" {
			t.Errorf("%v without a binding: %d %s", r, rec.Code, rec.Body)
		}
	}
	// The page of the board shown before cannot answer for the one shown now.
	v := p.until(p.add("~/work/app").ID, setupConfirm)
	second, err := c.Add(context.Background(), "Second")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Activate(second.ID, c.Profiles().Generation); err != nil {
		t.Fatal(err)
	}
	body := `{"token":"` + v.Confirm.Token + `","relay":true,"board":true}`
	p.refused("POST", "/api/ssh/setups/"+v.ID+"/confirm", body, http.StatusConflict, "stale_profile")
	other := newSSHPage(t, c, shownToken(t, c), openedApp(t, c, second.ID))
	other.refused("POST", "/api/ssh/setups/"+v.ID+"/confirm", body, http.StatusNotFound, "setup_not_found")
	if l.installs.Load() != 0 {
		t.Error("another profile's page installed the relay")
	}
}

func TestSSHSavedTargetsAreScopedToTheShownProfile(t *testing.T) {
	l := newSSHLab(t)
	first, c := desktopPage(t, l)
	firstID := c.Active()
	a := first.confirm(first.until(first.add("~/work/app").ID, setupConfirm), `"relay":true,"board":true`)
	secondProfile, err := c.Add(t.Context(), "Second")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Activate(secondProfile.ID, c.Profiles().Generation); err != nil {
		t.Fatal(err)
	}
	second := newSSHPage(t, c, shownToken(t, c), openedApp(t, c, secondProfile.ID))
	sessions := l.sessions()
	if got := second.machines(); len(got) != 0 || l.sessions() != sessions {
		t.Fatalf("opening a second profile exposed or contacted the first profile's targets: %+v", got)
	}
	refresh := "/api/ssh/machines/" + string(a.Machine) + "/refresh"
	first.refused("POST", refresh, "", http.StatusConflict, "stale_profile")
	second.refused("POST", refresh, "", http.StatusNotFound, "machine_not_found")

	b := second.confirm(second.until(second.add("~/work/other").ID, setupConfirm), `"relay":true,"board":true`)
	if got := second.machines(); len(got) != 1 || got[0].Destination != "lab" ||
		len(got[0].Targets) != 1 || got[0].Targets[0].ID != b.Target.ID {
		t.Fatalf("the same destination in the second profile: %+v", got)
	}
	if _, err := c.Activate(firstID, c.Profiles().Generation); err != nil {
		t.Fatal(err)
	}
	first = newSSHPage(t, c, shownToken(t, c), openedApp(t, c, firstID))
	sessions = l.sessions()
	if got := first.machines(); len(got) != 1 || len(got[0].Targets) != 1 ||
		got[0].Targets[0].ID != a.Target.ID || l.sessions() != sessions {
		t.Fatalf("returning to the first profile exposed or contacted other targets: %+v", got)
	}
}

func TestSSHInputAndSavedActionsTakeNothingElse(t *testing.T) {
	l := newSSHLab(t)
	p := browserPage(t, t.TempDir(), l)
	for body, want := range map[string][2]string{
		`{"destination":"-oProxyCommand=x","directory":"~"}`:     {"invalid_destination", "option"},
		`{"destination":"a b","directory":"~"}`:                  {"invalid_destination", "whitespace"},
		`{"destination":"","directory":"~"}`:                     {"invalid_destination", "empty"},
		`{"destination":"lab;id","directory":"~"}`:               {"invalid_destination", "syntax"},
		`{"destination":"lab","directory":""}`:                   {"invalid_directory", "empty"},
		`{"destination":"lab","directory":"~root/x"}`:            {"invalid_directory", "other_home"},
		`{"destination":"lab","directory":"~","command":"true"}`: {"invalid", ""},
	} {
		var out struct{ Error, Reason string }
		p.do("POST", "/api/ssh/setups", body, http.StatusBadRequest, &out)
		if out.Error != want[0] || out.Reason != want[1] {
			t.Errorf("%s: %+v", body, out)
		}
	}
	for _, action := range []string{"refresh", "authorize"} {
		p.refused("POST", "/api/ssh/machines/m1/"+action, `{"directory":"/etc"}`, http.StatusBadRequest, "invalid")
		p.refused("POST", "/api/ssh/machines/m1/"+action, ``, http.StatusNotFound, "machine_not_found")
	}
	if l.sessions() != 0 {
		t.Error("contacted a machine")
	}
	v := p.until(p.add("~/nowhere").ID, setupFailed)
	if v.Problem.Code != "directory_absent" || v.Problem.Remedy != "edit_directory" || !strings.Contains(steps(v), "directory:failed install:skipped") {
		t.Errorf("absent directory: %s %+v", steps(v), v.Problem)
	}
}

func TestSSHConfirmationExpires(t *testing.T) {
	l := newSSHLab(t)
	p := browserPage(t, t.TempDir(), l)
	v := p.until(p.add("~/work/app").ID, setupConfirm)
	l.skew.Store(int64(deploy.PlanTTL + time.Second))
	p.refused("POST", "/api/ssh/setups/"+v.ID+"/confirm", `{"token":"`+v.Confirm.Token+`","relay":true}`, http.StatusConflict, "confirmation_expired")
	if got := p.until(v.ID, setupExpired); got.Confirm != nil || l.installs.Load() != 0 || len(p.machines()) != 0 {
		t.Errorf("expired: %+v", got)
	}
}

// TestSSHAliasChange follows an alias that comes to lead elsewhere: between the
// test and the confirmation, and after the machine was saved and trusted.
func TestSSHAliasChange(t *testing.T) {
	l := newSSHLab(t)
	p := browserPage(t, t.TempDir(), l)
	v := p.until(p.add("~/work/app").ID, setupConfirm)
	l.write("host", "two.example")
	p.do("POST", "/api/ssh/setups/"+v.ID+"/confirm", `{"token":"`+v.Confirm.Token+`","relay":true,"board":true}`, http.StatusAccepted, nil)
	v = p.until(v.ID, setupFailed)
	if v.Problem.Code != "identity_changed" || v.Problem.Remedy != "authorize" || l.installs.Load() != 0 || len(p.machines()) != 0 {
		t.Fatalf("changed before confirming: %+v", v.Problem)
	}

	l.write("host", "one.example")
	v = p.confirm(p.until(p.add("~/work/app").ID, setupConfirm), `"relay":true,"board":true`)
	id := v.Target.ID
	if err := p.launch(id); err != nil {
		t.Fatal(err)
	}
	l.write("host", "two.example")
	sessions, installs := l.sessions(), l.installs.Load()
	path := "/api/ssh/machines/" + string(v.Machine)
	var m sshMachine
	p.do("POST", path+"/refresh", "", http.StatusOK, &m)
	if m.State != connmgr.ActionNeeded || m.Problem.Code != "identity_changed" || m.Launch.Reason != "identity_changed" || l.sessions() != sessions {
		t.Errorf("changed after saving: %+v, problem %+v", m, m.Problem)
	}
	if err := p.launch(id); !errors.Is(err, ErrIdentityChanged) {
		t.Errorf("launch on a changed machine: %v", err)
	}

	// The next folder asks again, and trust in the board does not carry over.
	v = p.until(p.add("~/work/other").ID, setupConfirm)
	if v.Confirm.Relay == nil || v.Confirm.Relay.Reason != "identity_changed" || !v.Confirm.Board || l.installs.Load() != installs {
		t.Fatalf("asks for %+v", v.Confirm)
	}
	v = p.confirm(v, `"relay":true`)
	if all := p.machines(); len(all) != 1 || all[0].Canonical.Host != "two.example" || len(all[0].Targets) != 2 {
		t.Errorf("machines %+v", all)
	}
	if err := p.launch(id); !errors.Is(err, ErrBoardTrust) {
		t.Errorf("launch without fresh trust: %v", err)
	}
}

func TestSSHCancel(t *testing.T) {
	l := newSSHLab(t)
	root := t.TempDir()
	p := browserPage(t, root, l)
	cancel := func(id string) {
		t.Helper()
		var v sshSetupView
		p.do("POST", "/api/ssh/setups/"+id+"/cancel", "", http.StatusOK, &v)
		if v.State != setupCancelled || v.Problem != nil || v.Confirm != nil {
			t.Errorf("cancelled: %+v", v)
		}
	}
	l.write("hang", "")
	cancel(p.add("~/work/app").ID)
	l.remove("hang")

	v := p.until(p.add("~/work/app").ID, setupConfirm)
	cancel(v.ID)
	p.refused("POST", "/api/ssh/setups/"+v.ID+"/confirm", `{"token":"`+v.Confirm.Token+`","relay":true}`, http.StatusConflict, "confirmation_invalid")

	l.mu.Lock()
	l.hold = make(chan struct{})
	l.mu.Unlock()
	v = p.until(p.add("~/work/app").ID, setupConfirm)
	p.do("POST", "/api/ssh/setups/"+v.ID+"/confirm", `{"token":"`+v.Confirm.Token+`","relay":true}`, http.StatusAccepted, nil)
	eventually(t, "the installation to begin", func() bool {
		var now sshSetupView
		p.do("GET", "/api/ssh/setups/"+v.ID, "", http.StatusOK, &now)
		return now.Steps[4].Stage == string(deploy.StageInstalling)
	})
	p.refused("POST", "/api/ssh/setups", `{"destination":"lab","directory":"~"}`, http.StatusConflict, "setup_in_progress")
	cancel(v.ID)
	if l.installs.Load() != 0 || len(p.machines()) != 0 {
		t.Error("a cancelled setup installed or saved something")
	}
	if b, _ := os.ReadFile(filepath.Join(root, "ssh", "consent.json")); len(b) != 0 {
		t.Errorf("a cancelled setup left consent: %s", b)
	}
	// A newer request replaces one that waits.
	v = p.until(p.add("~/work/app").ID, setupConfirm)
	p.add("~/work/other")
	p.until(v.ID, setupCancelled)
}

// TestSSHOfflineAndRestart checks saved machines: a start connects to none, a
// refresh of one that is off says so, and removing one revokes everything.
func TestSSHOfflineAndRestart(t *testing.T) {
	l := newSSHLab(t)
	root := t.TempDir()
	p := browserPage(t, root, l)
	v := p.confirm(p.until(p.add("~/work/app").ID, setupConfirm), `"relay":true,"board":true`)
	p.app.Stop()

	sessions, installs := l.sessions(), l.installs.Load()
	p = browserPage(t, root, l)
	all := p.machines()
	if len(all) != 1 || all[0].State != connmgr.NeverChecked || !all[0].Launch.Allowed || all[0].Targets[0].ID != v.Target.ID {
		t.Fatalf("after a restart: %+v", all)
	}
	if l.sessions() != sessions || l.installs.Load() != installs {
		t.Fatal("a start contacted a saved machine")
	}
	l.write("down", "")
	path := "/api/ssh/machines/" + string(v.Machine)
	var m sshMachine
	p.do("POST", path+"/refresh", "{}", http.StatusOK, &m)
	if m.State != connmgr.Disconnected || m.Problem == nil || m.Problem.Code != "unreachable" || m.Problem.Remedy != "check_network" ||
		!m.Problem.Retry || m.LastCheck.IsZero() || len(m.Targets) != 1 || !m.Consent.Board.Granted {
		t.Errorf("offline: %+v, problem %+v", m, m.Problem)
	}
	l.remove("down")
	p.do("POST", path+"/refresh", "", http.StatusOK, &m)
	if m.State != connmgr.Reachable || m.Problem != nil {
		t.Errorf("back online: %+v", m)
	}

	// Another process of the same root revokes: this one obeys at once.
	if err := p.app.ssh.consent.Revoke(string(v.Machine)); err != nil {
		t.Fatal(err)
	}
	installs = l.installs.Load()
	p.refused("POST", path+"/refresh", "", http.StatusConflict, "relay_consent_required")
	if err := p.launch(v.Target.ID); !errors.Is(err, ErrRelayConsent) || l.installs.Load() != installs {
		t.Errorf("launch without consent: %v", err)
	}
	p.confirm(p.until(p.add("~/work/app").ID, setupConfirm), `"relay":true,"board":true`)

	// A run that has not ended holds the machine.
	run, err := p.app.Runs.ReserveRemote(t.Context(), runs.Spec{CardID: "c1", Runtime: "claude"}, runs.RemoteTarget{
		Installation: p.app.ssh.installation, Machine: string(v.Machine), Target: string(v.Target.ID), Label: "app", Cwd: v.Path}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	p.refused("DELETE", path, "", http.StatusConflict, "machine_busy")
	if _, err := p.app.Runs.OrphanRemote(t.Context(), run.ID); err != nil {
		t.Fatal(err)
	}
	p.do("DELETE", path, "", http.StatusNoContent, nil)
	if err := p.launch(v.Target.ID); !errors.Is(err, board.ErrTargetNotFound) || len(p.machines()) != 0 {
		t.Errorf("after removal: %v", err)
	}
	if _, err := p.app.ssh.Lease(t.Context(), v.Machine); !errors.Is(err, connmgr.ErrUnknown) {
		t.Errorf("a removed machine can be connected to: %v", err)
	}
	// It returns under its ID, and has to be agreed to again.
	v2 := p.until(p.add("~/work/app").ID, setupConfirm)
	if v2.Machine != v.Machine || v2.Confirm.Relay == nil || !v2.Confirm.Board {
		t.Errorf("added again: %+v", v2)
	}
}

// TestSSHCopiedProfileAsksAgain gives a machine a board's records without the
// board's identity, as a transferred copy has them.
func TestSSHCopiedProfileAsksAgain(t *testing.T) {
	l := newSSHLab(t)
	root := t.TempDir()
	p := browserPage(t, root, l)
	v := p.confirm(p.until(p.add("~/work/app").ID, setupConfirm), `"relay":true,"board":true`)
	p.app.Stop()

	copied := filepath.Join(t.TempDir(), "copy")
	if err := os.CopyFS(copied, os.DirFS(root)); err != nil {
		t.Fatal(err)
	}
	installs := l.installs.Load()
	q := browserPage(t, copied, l)
	all := q.machines()
	if len(all) != 1 || all[0].Consent.Relay.Granted || all[0].Launch.Reason != "relay_consent_required" {
		t.Fatalf("a copy has %+v", all)
	}
	if err := q.launch(v.Target.ID); !errors.Is(err, ErrRelayConsent) {
		t.Errorf("launch from a copy: %v", err)
	}
	q.refused("POST", "/api/ssh/machines/"+string(v.Machine)+"/refresh", "", http.StatusConflict, "relay_consent_required")
	if w := q.until(q.add("~/work/other").ID, setupConfirm); w.Confirm.Relay == nil || l.installs.Load() != installs {
		t.Errorf("a copy asks for %+v", w.Confirm)
	}
}

// TestSSHSetupHoldsNoWritesInMaintenance keeps an export's view of the board
// still: a setup that is ready to save waits until the pause ends.
func TestSSHSetupHoldsNoWritesInMaintenance(t *testing.T) {
	l := newSSHLab(t)
	p := browserPage(t, t.TempDir(), l)
	v := p.until(p.add("~/work/app").ID, setupConfirm)
	resume, err := p.app.Pause(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p.do("POST", "/api/ssh/setups/"+v.ID+"/confirm", `{"token":"`+v.Confirm.Token+`","relay":true}`, http.StatusAccepted, nil)
	eventually(t, "the relay to be installed", func() bool { return l.installs.Load() == 1 })
	time.Sleep(50 * time.Millisecond)
	if len(p.machines()) != 0 {
		t.Error("saved during maintenance")
	}
	resume()
	p.until(v.ID, setupDone)
}

func TestSSHDirectorySuggestionsOnlyBorrowReadyLinks(t *testing.T) {
	lab := newSSHLab(t)
	page := browserPage(t, t.TempDir(), lab)
	setup := page.until(page.add("~/work/app").ID, setupConfirm)
	setup = page.confirm(setup, `"relay":true,"board":false`)
	endpoint := "/api/ssh/machines/" + string(setup.Machine) + "/directories/suggest"
	suggest := func(prefix string) []string {
		var answer struct{ Names []string }
		page.do("POST", endpoint, `{"prefix":"`+prefix+`"}`, http.StatusOK, &answer)
		return answer.Names
	}
	if names := suggest("~/work/"); strings.Join(names, ",") != "app,other" {
		t.Fatalf("suggestions over the existing link: %v", names)
	}
	page.app.ssh.manager.Remove(page.app.ssh.key(setup.Machine))
	if err := page.app.ssh.register(setup.Machine, setup.Destination); err != nil {
		t.Fatal(err)
	}
	sessions, installs := lab.sessions(), lab.installs.Load()
	if names := suggest("~/work/"); names == nil || len(names) != 0 {
		t.Fatalf("suggestions with no ready link: %v", names)
	}
	if lab.sessions() != sessions || lab.installs.Load() != installs {
		t.Fatal("a suggestion caused a connection")
	}
}

func TestSSHSetupShowsResolvedMachineWhenProbeFails(t *testing.T) {
	lab := newSSHLab(t)
	lab.write("down", "")
	page := browserPage(t, t.TempDir(), lab)
	setup := page.until(page.add("~/work/app").ID, setupFailed)
	if setup.Canonical == nil || *setup.Canonical != (sshCanonical{"dev", "one.example", 2222}) {
		t.Fatalf("failed setup did not retain its resolved machine: %+v", setup.Canonical)
	}
}

func TestSSHLaunchDirectoryCheck(t *testing.T) {
	lab := newSSHLab(t)
	p := browserPage(t, t.TempDir(), lab)
	pending := p.until(p.add("~/work/app").ID, setupConfirm)
	v := p.confirm(pending, `"relay":true,"board":true`)
	path := "/api/ssh/machines/" + string(v.Machine) + "/folders/" + string(v.Target.ID) + "/check"
	p.do("POST", path, "{}", http.StatusNoContent, nil)
	p.refused("POST", path, `{"directory":"/"}`, http.StatusBadRequest, "invalid")
	wrongMachine := "/api/ssh/machines/unknown/folders/" + string(v.Target.ID) + "/check"
	p.refused("POST", wrongMachine, "{}", http.StatusNotFound, "target_not_found")

	if err := os.Remove(v.Target.Path); err != nil {
		t.Fatal(err)
	}
	p.refused("POST", path, "{}", http.StatusUnprocessableEntity, "remote_directory_unavailable")
	if err := os.Symlink(filepath.Join(lab.home, "work", "other"), v.Target.Path); err != nil {
		t.Fatal(err)
	}
	p.refused("POST", path, "{}", http.StatusUnprocessableEntity, "remote_directory_unavailable")
}
