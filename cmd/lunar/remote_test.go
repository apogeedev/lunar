package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/bdd"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/notify"
	"github.com/apogeedev/lunar/internal/profile"
	"github.com/apogeedev/lunar/internal/relay"
	"github.com/apogeedev/lunar/internal/relayfixture"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/connmgr"
	"github.com/apogeedev/lunar/internal/remote/deploy"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/tmuxtest"
)

// The test binary is also the scripted agent of the relay below, and the bdd
// command that the relay gives it.
func TestMain(m *testing.M) {
	relayfixture.RunIfAgent()
	if len(os.Args) > 2 && os.Args[1] == "bdd" {
		os.Exit(relay.Bdd(os.Args[2], os.Args[3:], os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// lab is a machine: a relay of this process with the scripted runtime, in a
// disposable home, and a transport to it that a test can break.
type lab struct {
	t    *testing.T
	home string
	work string  // a directory on it, by its canonical path
	ssh  *sshLab // what ssh finds there
	mac  *macApp

	mu      sync.Mutex
	down    bool
	dials   int
	wires   map[*wire]bool
	relays  map[place]relay.Layout
	stop    []func()
	started int // run.launch calls that were passed on
	inputs  int // run.input calls that were passed on
	// hooks, by operation, are given its next call in place of the relay.
	hooks map[string]func(w *wire, frame []byte)
	// decided counts user decisions passed on to the relay.
	decided int
	// held, if set before the relay starts, keeps launches there from getting a
	// process until it is closed.
	held <-chan struct{}
}

// place is a relay: those of one profile and machine record are apart on the
// hosts that the destination can lead to.
type place struct {
	host string
	remote.Identity
}

func newLab(t *testing.T) *lab {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	home, err := os.MkdirTemp("/tmp", "lrm") // short, for the relay's sockets
	if err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	l := &lab{t: t, home: home, ssh: newSSHLab(t), work: filepath.Join(real, "work"), wires: map[*wire]bool{}, relays: map[place]relay.Layout{},
		hooks: map[string]func(*wire, []byte){}}
	if err := os.Mkdir(l.work, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		l.setDown(true)
		for _, stop := range l.stop {
			stop()
		}
		for _, layout := range l.relays {
			if err := tmuxtest.StopSocket(layout.TmuxSocket); err != nil {
				t.Error(err)
			}
		}
		for deadline := time.Now().Add(5 * time.Second); len(l.agents()) > 0; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Errorf("agents %v were left running", l.agents())
				for _, pid := range l.agents() {
					syscall.Kill(pid, syscall.SIGKILL)
				}
				break
			}
		}
		os.RemoveAll(home)
	})
	return l
}

// agents are the pids of the scripted agents on the machine.
func (l *lab) agents() []int {
	out, err := exec.Command("ps", "-axww", "-o", "pid=,stat=,args=").Output()
	if err != nil {
		l.t.Fatal(err)
	}
	var pids []int
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) < 5 || f[1][0] == 'Z' || f[3] != relayfixture.AgentArg || !strings.HasPrefix(f[4], l.home+"/") {
			continue
		}
		var pid int
		fmt.Sscan(f[0], &pid)
		pids = append(pids, pid)
	}
	return pids
}

// wire is one connection. While it is stalled, nothing the relay sends arrives.
type wire struct {
	net.Conn
	l     *lab
	stall chan struct{} // closed when it may go on
}

func (w *wire) Read(b []byte) (int, error) {
	n, err := w.Conn.Read(b)
	w.l.mu.Lock()
	stall := w.stall
	w.l.mu.Unlock()
	if stall != nil {
		<-stall
		w.l.mu.Lock()
		defer w.l.mu.Unlock()
		if !w.l.wires[w] {
			return 0, net.ErrClosed // cut meanwhile: what was held back is lost
		}
	}
	return n, err
}

func (w *wire) Write(b []byte) (int, error) {
	for op, passed := range map[string]*int{
		remote.OpLaunch: &w.l.started, remote.OpInput: &w.l.inputs,
		remote.OpTrust: &w.l.decided, remote.OpRespond: &w.l.decided, remote.OpInterrupt: &w.l.decided,
	} {
		if !bytes.Contains(b, []byte(`"op":"`+op+`"`)) {
			continue
		}
		w.l.mu.Lock()
		hook := w.l.hooks[op]
		delete(w.l.hooks, op)
		if hook == nil {
			*passed++
		}
		w.l.mu.Unlock()
		if hook != nil {
			hook(w, b)
			return len(b), nil
		}
	}
	return w.Conn.Write(b)
}

func (w *wire) Close() error {
	w.l.mu.Lock()
	delete(w.l.wires, w)
	w.l.mu.Unlock()
	return w.Conn.Close()
}

type relayLink struct{ *remote.Conn }

func (l relayLink) Relay() *remote.Conn { return l.Conn }

func (l *lab) setDown(down bool) {
	l.mu.Lock()
	l.down = down
	var cut []*wire
	if down {
		for w := range l.wires {
			cut = append(cut, w)
		}
	}
	l.mu.Unlock()
	for _, w := range cut {
		w.Close()
	}
}

func (l *lab) counts() (dials, launches int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.dials, l.started
}

func (l *lab) setLaunchHook(fn func(w *wire, frame []byte)) { l.setHook(remote.OpLaunch, fn) }

func (l *lab) setHook(op string, fn func(w *wire, frame []byte)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hooks[op] = fn
}

func (l *lab) connect(ctx context.Context, d *deploy.Deployer, t deploy.Target, g deploy.Grant) (connmgr.Link, error) {
	l.mu.Lock()
	l.dials++
	down := l.down
	at := place{g.Remote.Host, t.Identity}
	layout, ok := l.relays[at]
	var err error
	if !ok && !down {
		layout, err = l.start(at)
	}
	l.mu.Unlock()
	if down {
		return nil, errors.New("the lab is down")
	}
	if err != nil {
		return nil, err
	}
	c, err := relay.Connect(ctx, layout, func(context.Context) error { return errors.New("no relay runs") })
	if err != nil {
		return nil, err
	}
	w := &wire{Conn: c, l: l}
	cfg := d.Config
	cfg.Identity, cfg.Handler = t.Identity, d.Serve(t, g.Remote)
	l.mu.Lock()
	l.wires[w] = true
	l.mu.Unlock()
	conn, err := remote.Dial(ctx, w, cfg)
	if err != nil {
		return nil, err
	}
	return relayLink{conn}, nil
}

// start runs a relay until the end of the test. l.mu is held.
func (l *lab) start(at place) (relay.Layout, error) {
	home := l.home
	if n := len(l.relays); n > 0 {
		home = filepath.Join(home, fmt.Sprint(n))
		if err := os.Mkdir(home, 0o755); err != nil {
			return relay.Layout{}, err
		}
	}
	layout, err := relay.NewLayout(at.Identity, home, "/tmp", os.Getuid())
	if err != nil {
		return layout, err
	}
	if layout.Fallback {
		return layout, errors.New("the relays of two hosts would share their sockets")
	}
	adapters := relayfixture.Adapters(layout.Runs)
	if l.held != nil {
		adapters["fixture"] = heldAdapter{adapters["fixture"], l.held}
	}
	sup, err := relay.Start(relay.Options{Layout: layout, Software: "lunar-relay/test", Idle: time.Minute,
		Adapters: adapters, Logf: func(format string, args ...any) { l.t.Logf("relay: "+format, args...) }})
	if err != nil {
		return layout, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); sup.Run(ctx) }()
	l.stop = append(l.stop, func() { cancel(); <-done })
	l.relays[at] = layout
	return layout, nil
}

// options are an application's whose machines are all the lab. Setups and the
// check of where the destination leads are the real ones, on a fake ssh.
func (l *lab) options() applicationOptions {
	opts := testOptions(l.t)
	opts.Mac = l.mac
	opts.SSH = l.ssh.options()
	opts.SSH.allowFixtureRuntime = true
	opts.SSH.Retry = 200 * time.Millisecond
	opts.SSH.Connector = func(d *deploy.Deployer) connmgr.Connector {
		return connmgr.ConnectorFunc(func(ctx context.Context, t deploy.Target, g deploy.Grant, p func(deploy.Stage)) (connmgr.Link, error) {
			began := time.Now()
			route, err := d.SSH.Resolve(ctx, t.Destination)
			if err != nil {
				l.t.Logf("ssh -G failed after %v: %v", time.Since(began), err)
				return nil, err
			}
			if route != g.Remote.Route || g.Remote.Digest == "" {
				return connmgr.Deploy(d).Connect(ctx, t, g, p) // refuses
			}
			return l.connect(ctx, d, t, g)
		})
	}
	return opts
}

// client is an application on a data root with a card and a directory of the lab.
type client struct {
	*application
	l      *lab
	root   string
	card   string
	target board.TargetID

	machine board.MachineID
}

func newClient(l *lab) *client {
	l.t.Helper()
	c := &client{l: l, root: l.t.TempDir()}
	c.open()
	card, err := c.Board.CreateCard(l.t.Context(), "", "Remote work", "Remote work")
	if err != nil {
		l.t.Fatal(err)
	}
	target := c.agree(true)
	c.card, c.target, c.machine = card.ID, target.ID, target.Machine
	return c
}

// agree adds the lab's directory as the user does, trusting it with the board or
// not.
func (c *client) agree(trust bool) board.RemoteTarget {
	c.l.t.Helper()
	p := newSSHPage(c.l.t, c.Handler, "", c.application)
	v := p.until(p.add(c.l.work).ID, setupConfirm, setupDone)
	if v.State == setupConfirm {
		v = p.confirm(v, fmt.Sprintf(`"relay":true,"board":%t`, trust))
	}
	if v.Target.Path != c.l.work {
		c.l.t.Fatalf("added %+v", v.Target)
	}
	return *v.Target
}

func (c *client) connected() bool {
	snap, _ := c.ssh.manager.Snapshot(c.ssh.key(c.machine))
	return snap.Connected
}

// open opens and starts the application, as a new process on the same data would.
func (c *client) open() {
	c.l.t.Helper()
	c.application = testApplication(c.l.t, c.root, c.l.options())
	c.Start(context.Background())
}

// beside is another process on the same data.
func (c *client) beside() *client {
	other := *c
	other.open()
	return &other
}

func (c *client) request(key, prompt string) launch.RemoteRequest {
	return launch.RemoteRequest{Key: key, CardID: c.card, TargetID: c.target, Runtime: "fixture", Prompt: prompt}
}

func (c *client) launch(key, prompt string) runs.Run {
	c.l.t.Helper()
	run, err := c.control.LaunchRemote(c.l.t.Context(), c.request(key, prompt))
	if err != nil || run.State == runs.Reserved || run.Remote == nil || run.Cwd != "" {
		snap, _ := c.ssh.manager.Snapshot(c.ssh.key(c.machine))
		c.l.t.Logf("connection %+v, problem %+v", snap, snap.Problem)
		c.l.t.Fatalf("launched %+v, %v", run, err)
	}
	return run
}

func (c *client) run(id string) runs.Run {
	c.l.t.Helper()
	run, err := c.Runs.Run(context.Background(), id)
	if err != nil {
		c.l.t.Fatal(err)
	}
	return run
}

func (c *client) wait(what string, ok func() bool) {
	c.l.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			snap, _ := c.ssh.manager.Snapshot(c.ssh.key(c.machine))
			c.l.t.Fatalf("timed out waiting for %s; connection %+v, problem %+v", what, snap, snap.Problem)
		}
	}
}

// transcript is a run's stored messages and statuses in order.
func (c *client) transcript(id string) (lines []string) {
	c.l.t.Helper()
	after := int64(0)
	for {
		events, err := c.Runs.Events(context.Background(), id, runs.Page{After: &after})
		if err != nil {
			c.l.t.Fatal(err)
		}
		if len(events) == 0 {
			return lines
		}
		for _, ev := range events {
			after = ev.Seq
			var p struct{ Role, Text, Delta, State string }
			if err := json.Unmarshal(ev.Payload, &p); err != nil {
				c.l.t.Fatal(err)
			}
			lines = append(lines, strings.TrimSpace(strings.Join([]string{p.Role, p.State, p.Delta, p.Text}, " ")))
		}
	}
}

func (c *client) waitLines(id string, n int) {
	c.l.t.Helper()
	c.wait(fmt.Sprintf("%d events", n), func() bool { return len(c.transcript(id)) >= n })
}

// whole is the transcript of one turn of n deltas, each event once.
func whole(prompt string, n int) []string {
	lines, text := []string{"user   " + prompt, "working"}, ""
	for i := 1; i <= n; i++ {
		lines = append(lines, fmt.Sprintf("assistant  tick %d", i))
		text += fmt.Sprintf("tick %d\n", i)
	}
	return append(lines, strings.TrimSpace("assistant   "+text), "idle")
}

func (c *client) wantTranscript(id, prompt string, n int) {
	c.l.t.Helper()
	want := whole(prompt, n)
	c.waitLines(id, len(want))
	if got := c.transcript(id); !slices.Equal(got, want) {
		c.l.t.Fatalf("transcript %q, want %q", got, want)
	}
}

func (c *client) ended(id string, reason runs.EndReason) runs.Run {
	c.l.t.Helper()
	c.wait("the end of the run", func() bool { return !c.run(id).Live() })
	run := c.run(id)
	if run.EndReason != reason || run.Disconnected {
		c.l.t.Fatalf("ended as %+v, want %s", run, reason)
	}
	return run
}

// The whole of a remote conversation, with Lunar quitting while the agent writes.
func TestRemoteConversationSurvivesARestart(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	const n = 50
	prompt := fmt.Sprintf("hello fixture:count=%d fixture:every=50ms", n)
	run := c.launch("k1", prompt)
	if run.Remote.Cwd != l.work || run.Remote.Label != "work" {
		t.Fatalf("launched at %+v", run.Remote)
	}

	// The same request again is the same run, another one is refused.
	if again := c.launch("k1", prompt); again.ID != run.ID {
		t.Fatalf("a retry launched %s", again.ID)
	}
	if _, err := c.control.LaunchRemote(t.Context(), c.request("k1", "something else")); !errors.Is(err, runs.ErrConflict) {
		t.Fatalf("the key with another message: %v", err)
	}
	if held, err := c.control.LaunchRemote(t.Context(), c.request("k2", prompt)); !errors.Is(err, runs.ErrCardBusy) || held.ID != run.ID {
		t.Fatalf("a second launch: %+v, %v", held, err)
	}

	c.waitLines(run.ID, 6)
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	pids := l.agents()
	if len(pids) != 1 {
		t.Fatalf("agents %v after Lunar quit", pids)
	}
	c.open()
	if got := c.transcript(run.ID); len(got) >= len(whole(prompt, n)) {
		t.Fatal("the turn was over before Lunar quit")
	}
	c.wantTranscript(run.ID, prompt, n)
	c.wait("a ready run", func() bool { return c.run(run.ID).State == runs.Ready })
	if in, err := c.Runs.Input(t.Context(), run.ID, runs.Kickoff); err != nil || in.State != runs.Delivered {
		t.Fatalf("kickoff %+v, %v", in, err)
	}
	if now := l.agents(); !slices.Equal(now, pids) {
		t.Fatalf("agents %v, want %v", now, pids)
	}
	if _, launches := l.counts(); launches != 1 {
		t.Fatalf("the launch was sent %d times", launches)
	}

	// The page's own request to end a run.
	var session struct{ Token string }
	if err := json.Unmarshal(ask(c.application, "GET", "/api/session", "", "").Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	rec := ask(c.application, "POST", "/api/runs/"+run.ID+"/end", session.Token, "")
	var ended runs.Run
	if err := json.Unmarshal(rec.Body.Bytes(), &ended); err != nil || rec.Code != http.StatusOK || ended.ID != run.ID {
		t.Fatalf("end: %d %s", rec.Code, rec.Body)
	}
	c.ended(run.ID, runs.Stopped)
	if left := l.agents(); len(left) != 0 {
		t.Fatalf("agents %v after the end", left)
	}
	c.wantTranscript(run.ID, prompt, n)
	// The card is free again.
	next := c.launch("k3", "again fixture:exit=0")
	c.ended(next.ID, runs.Exited)
	c.wantTranscript(next.ID, "again fixture:exit=0", 3)
}

// The connection breaks while the agent writes, and the agent exits before it is
// back: until then the run is only out of sight.
func TestRemoteRunEndsWhileAway(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	l.mac = &macApp{Name: "Lunar Test"}
	c := newClient(l)
	prompt := "hello fixture:count=80 fixture:every=50ms fixture:exit=0"
	run := c.launch("k1", prompt)
	c.waitLines(run.ID, 5)
	if err := c.Board.SetRemoteMachineLabel(t.Context(), c.machine, "Research host"); err != nil {
		t.Fatal(err)
	}
	c.wait("the initial catch-up to finish", func() bool {
		return !c.run(run.ID).Remote.CatchingUp
	})
	system := &fakeSystem{permission: notify.Granted}
	watcher := c.notifications(&macApp{Notifier: system})
	watcher.Prefs = func(context.Context) (notify.Prefs, error) { return notify.Prefs{Finish: true}, nil }
	watcher.Tick(t.Context())
	l.setDown(true)
	c.wait("a disconnected run", func() bool { return c.run(run.ID).Disconnected })
	watcher.Tick(t.Context())
	if got := system.take(); got != "" {
		t.Fatalf("disconnect notified: %q", got)
	}
	c.wait("the agent to exit", func() bool { return len(l.agents()) == 0 })
	time.Sleep(500 * time.Millisecond) // a few failed attempts
	if now := c.run(run.ID); !now.Live() || !now.Disconnected {
		t.Fatalf("while away: %+v", now)
	}
	if held, err := c.control.LaunchRemote(t.Context(), c.request("k2", prompt)); !errors.Is(err, runs.ErrCardBusy) || held.ID != run.ID {
		t.Fatalf("a launch while away: %+v, %v", held, err)
	}
	if _, err := c.control.End(t.Context(), run.ID); !errors.Is(err, launch.ErrRemoteUnavailable) {
		t.Fatalf("end while away: %v", err)
	}
	l.setDown(false)
	c.ended(run.ID, runs.Exited)
	c.wantTranscript(run.ID, prompt, 80)
	watcher.Tick(t.Context())
	want := "Agent finished|Remote work · work on Research host|remote:" + run.Remote.Machine + ":" + run.ID + "|" + c.card + "|" + run.ID
	if got := system.take(); got != want {
		t.Fatalf("finish after reconnect = %q, want %q", got, want)
	}
	watcher.Tick(t.Context())
	if got := system.take(); got != "" {
		t.Fatalf("end repeated: %q", got)
	}
	if in, err := c.Runs.Input(t.Context(), run.ID, runs.Kickoff); err != nil || in.State != runs.Delivered {
		t.Fatalf("kickoff %+v, %v", in, err)
	}
}

// Whatever happens to a launch on its way, one agent comes of it.
func TestRemoteLaunchWithoutAnAnswer(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		hook func(l *lab, w *wire, frame []byte, over func())
		sent int // launches passed on after it
	}{
		"request lost": {func(l *lab, w *wire, _ []byte, over func()) { l.setDown(true); over() }, 1},
		"answer lost": {func(l *lab, w *wire, frame []byte, over func()) {
			l.mu.Lock()
			w.stall = make(chan struct{}) // nothing more arrives
			stall := w.stall
			l.mu.Unlock()
			w.Conn.Write(frame)
			time.AfterFunc(time.Second, func() { l.setDown(true); close(stall); over() })
		}, 0},
		"answer late": {func(l *lab, w *wire, frame []byte, over func()) {
			l.mu.Lock()
			w.stall = make(chan struct{})
			stall := w.stall
			l.mu.Unlock()
			w.Conn.Write(frame)
			time.AfterFunc(3*time.Second, func() { close(stall) })
			over()
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLab(t)
			c := newClient(l)
			hooked := make(chan struct{})
			l.setLaunchHook(func(w *wire, frame []byte) { test.hook(l, w, frame, func() { close(hooked) }) })
			// The page gives up waiting; the launch does not.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() { <-hooked; cancel() }()
			run, err := c.control.LaunchRemote(ctx, c.request("k1", "hello"))
			if !errors.Is(err, context.Canceled) || run.State != runs.Reserved {
				t.Fatalf("launched %+v, %v", run, err)
			}
			if held, err := c.control.LaunchRemote(t.Context(), c.request("k2", "hello")); !errors.Is(err, runs.ErrCardBusy) || held.ID != run.ID {
				t.Fatalf("another launch meanwhile: %+v, %v", held, err)
			}
			l.setDown(false)
			if again := c.launch("k1", "hello"); again.ID != run.ID {
				t.Fatalf("a retry launched %s", again.ID)
			}
			c.wantTranscript(run.ID, "hello", 3)
			if _, sent := l.counts(); sent != test.sent || len(l.agents()) != 1 {
				t.Fatalf("%d launches passed on, want %d; agents %v", sent, test.sent, l.agents())
			}
		})
	}
}

// heldAdapter is a runtime whose command takes until held is closed to build.
type heldAdapter struct {
	launch.Adapter
	held <-chan struct{}
}

func (a heldAdapter) Command(ctx context.Context, s launch.Start) (runs.Command, error) {
	<-a.held
	return a.Adapter.Command(ctx, s)
}

// While the relay prepares a process it lists the run as starting. That is not a
// start: the launch stays unconfirmed, and can still fail.
func TestRemoteLaunchHeldBeforeItsProcess(t *testing.T) {
	t.Parallel()
	for _, model := range []string{"", "fail"} {
		t.Run("model "+model, func(t *testing.T) {
			t.Parallel()
			l := newLab(t)
			held := make(chan struct{})
			release := sync.OnceFunc(func() { close(held) })
			t.Cleanup(release) // before the relay is stopped
			l.held = held
			c := newClient(l)
			req := c.request("k1", "hello")
			req.Model = model
			type result struct {
				run runs.Run
				err error
			}
			first := make(chan result, 1)
			go func() {
				run, err := c.control.LaunchRemote(context.Background(), req)
				first <- result{run, err}
			}()
			listed := func() []remote.RunStatus {
				t.Helper()
				lease, err := c.ssh.Lease(t.Context(), c.machine)
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Release()
				reply, err := lease.Link().(relayLink).Call(t.Context(), remote.Call{Op: remote.OpStatus})
				var st remote.Status
				if err == nil {
					err = json.Unmarshal(reply.Result, &st)
				}
				if err != nil {
					t.Fatal(err)
				}
				return st.Runs
			}
			c.wait("the relay to list the run", func() bool { return len(listed()) == 1 })
			if st := listed()[0]; st.State != remote.RunStarting {
				t.Fatalf("listed as %+v", st)
			}
			id := listed()[0].Run.Run
			for until := time.Now().Add(3 * time.Second); time.Now().Before(until); time.Sleep(50 * time.Millisecond) { // a few polls
				if run := c.run(id); run.State != runs.Reserved {
					t.Fatalf("recorded as %+v", run)
				}
			}
			release()
			got := <-first
			if got.run.ID != id {
				t.Fatalf("launched %+v, %v", got.run, got.err)
			}
			if model == "" {
				c.wantTranscript(id, "hello", 3)
			} else {
				c.ended(id, runs.SpawnFailed)
				if run, err := c.control.LaunchRemote(t.Context(), req); !errors.Is(err, launch.ErrRemoteLaunch) || run.ID != id {
					t.Fatalf("confirmed %+v, %v", run, err)
				}
			}
			if _, sent := l.counts(); sent != 1 {
				t.Fatalf("%d launches sent", sent)
			}
		})
	}
}

// The answer to a launch is lost, and the user then agrees to another machine
// behind the same destination, which has the same directory. That one is not given
// the launch, and the first one still tells what became of it.
func TestRemoteLaunchStaysOnItsMachine(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	lost := make(chan struct{})
	l.setLaunchHook(func(w *wire, frame []byte) {
		l.mu.Lock()
		w.stall = make(chan struct{}) // no answer arrives
		stall := w.stall
		l.mu.Unlock()
		w.Conn.Write(frame)
		time.AfterFunc(time.Second, func() { l.setDown(true); close(stall); close(lost) })
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { <-lost; cancel() }()
	run, err := c.control.LaunchRemote(ctx, c.request("k1", "hello"))
	if !errors.Is(err, context.Canceled) || run.State != runs.Reserved {
		t.Fatalf("launched %+v, %v", run, err)
	}
	// The relay may have waited for the card until the connection was lost.
	c.wait("the agent", func() bool { return len(l.agents()) == 1 })

	l.ssh.write("host", "two.example")
	l.setDown(false)
	c.agree(true)
	other := func() []remote.RunStatus {
		t.Helper()
		lease, err := c.ssh.Lease(t.Context(), c.machine)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Release()
		if host := lease.Remote().Host; host != "two.example" {
			t.Fatalf("connected to %s", host)
		}
		reply, err := lease.Link().(relayLink).Call(t.Context(), remote.Call{Op: remote.OpStatus})
		var st remote.Status
		if err == nil {
			err = json.Unmarshal(reply.Result, &st)
		}
		if err != nil {
			t.Fatal(err)
		}
		return st.Runs
	}
	const why = "leads to another machine or account"
	c.wait("the change in the run's record", func() bool {
		got := c.transcript(run.ID)
		return len(got) == 1 && strings.Contains(got[0], why)
	})
	time.Sleep(time.Second) // a few ticks
	if again, err := c.control.LaunchRemote(t.Context(), c.request("k1", "hello")); err != nil || again.ID != run.ID || again.State != runs.Reserved {
		t.Fatalf("a retry on the other machine: %+v, %v", again, err)
	}
	if known := other(); len(known) != 0 {
		t.Fatalf("the other machine has runs %+v", known)
	}
	if _, sent := l.counts(); sent != 0 || len(l.agents()) != 1 {
		t.Fatalf("%d launches passed on, agents %v", sent, l.agents())
	}

	l.ssh.write("host", "one.example")
	c.agree(true)
	c.wait("the outcome", func() bool { now := c.run(run.ID); return now.State == runs.Ready && !now.Disconnected })
	want := whole("hello", 3)
	c.waitLines(run.ID, 1+len(want))
	if got := c.transcript(run.ID); !strings.Contains(got[0], why) || !slices.Equal(got[1:], want) {
		t.Fatalf("transcript %q, want %q after the change", got, want)
	}
	if _, sent := l.counts(); sent != 0 || len(l.agents()) != 1 {
		t.Fatalf("%d launches passed on, agents %v", sent, l.agents())
	}
	if _, err := c.control.End(t.Context(), run.ID); err != nil {
		t.Fatal(err)
	}
	c.ended(run.ID, runs.Stopped)
}

// Two processes on one data root: one follows the runs, and the other takes over
// when it quits. Neither sends or stores anything twice.
func TestRemoteRunsWithTwoProcesses(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	first := newClient(l)
	const n = 60
	prompt := fmt.Sprintf("hello fixture:count=%d fixture:every=50ms", n)
	first.launch("warm", "hello fixture:exit=0") // so that it follows
	first.wait("a free card", func() bool {
		r, err := first.Runs.Latest(context.Background(), first.card)
		return err == nil && !r.Live()
	})
	second := first.beside()

	var wg sync.WaitGroup
	got := make([]runs.Run, 6)
	for i := range got {
		c := []*client{first, second}[i%2]
		wg.Go(func() {
			var err error
			if got[i], err = c.control.LaunchRemote(t.Context(), c.request("k1", prompt)); err != nil {
				t.Errorf("launch %d: %v", i, err)
			}
		})
	}
	wg.Wait()
	run := got[0]
	for _, r := range got {
		if r.ID != run.ID || r.State == runs.Reserved {
			t.Fatalf("launched %+v and %+v", run, r)
		}
	}
	second.waitLines(run.ID, 5)
	if err := first.Stop(); err != nil {
		t.Fatal(err)
	}
	second.wantTranscript(run.ID, prompt, n)
	if _, sent := l.counts(); sent != 2 || len(l.agents()) != 1 {
		t.Fatalf("%d launches sent, agents %v", sent, l.agents())
	}
	if _, err := second.control.End(t.Context(), run.ID); err != nil {
		t.Fatal(err)
	}
	second.ended(run.ID, runs.Stopped)
}

// What the machine certainly refuses leaves the card free, with the reason on
// record if a run was reserved.
func TestRemoteLaunchRefused(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	gone, err := c.Board.AddRemoteTarget(t.Context(), "lab", l.work+"/gone")
	if err != nil {
		t.Fatal(err)
	}
	in := c.request("k1", "hello")
	in.TargetID = gone.ID
	if run, err := c.control.LaunchRemote(t.Context(), in); !errors.Is(err, launch.ErrRemoteDirectory) || run.ID != "" {
		t.Fatalf("in a missing directory: %+v, %v", run, err)
	}
	l.setDown(true)
	c.wait("the link to end", func() bool { return !c.connected() })
	if run, err := c.control.LaunchRemote(t.Context(), c.request("k1", "hello")); !errors.Is(err, launch.ErrRemoteUnavailable) || run.ID != "" {
		t.Fatalf("with the machine away: %+v, %v", run, err)
	}
	if _, err := c.Runs.Latest(t.Context(), c.card); !errors.Is(err, runs.ErrNotFound) {
		t.Fatalf("something was reserved: %v", err)
	}
	l.setDown(false)
	if _, err := c.ssh.Refresh(t.Context(), c.machine); err != nil {
		t.Fatal(err)
	}
	rec := ask(c.application, "GET", "/api/session", "", "")
	var session struct{ Token string }
	if err := json.Unmarshal(rec.Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(launch.Request{Key: "runtime", TargetID: c.target, Runtime: "unknown", Prompt: "hello"})
	rec = ask(c.application, "POST", "/api/cards/"+c.card+"/run", session.Token, string(body))
	if rec.Code != http.StatusConflict || errorCode(t, rec) != "runtime_not_ready" {
		t.Fatalf("unknown runtime: %d %s", rec.Code, rec.Body)
	}
	if _, err := c.Runs.Latest(t.Context(), c.card); !errors.Is(err, runs.ErrNotFound) {
		t.Fatalf("unknown runtime reserved a run: %v", err)
	}
	for key, change := range map[string]func(*launch.RemoteRequest){
		"process": func(r *launch.RemoteRequest) { r.Model = "fail" },
		"input":   func(r *launch.RemoteRequest) { r.Prompt = "<pasted_content" },
	} {
		in := c.request(key, "hello")
		change(&in)
		run, err := c.control.LaunchRemote(t.Context(), in)
		if !errors.Is(err, launch.ErrRemoteLaunch) || run.EndReason != runs.SpawnFailed {
			t.Fatalf("%s: %+v, %v", key, run, err)
		}
		if got := c.transcript(run.ID); len(got) != 1 || !strings.HasPrefix(got[0], "Lunar could not start the runtime on work. The machine answered: ") {
			t.Fatalf("%s: record %q", key, got)
		}
	}
	if left := l.agents(); len(left) != 0 {
		t.Fatalf("agents %v", left)
	}
}

// What the user allows is asked for before a run is reserved and again before its
// launch is sent, whichever process changed it.
func TestRemoteLaunchNeedsConsent(t *testing.T) {
	t.Parallel()
	refused := func(t *testing.T, c *client, want error) {
		t.Helper()
		dials, sent := c.l.counts()
		if run, err := c.control.LaunchRemote(t.Context(), c.request("refused", "hello")); !errors.Is(err, want) || run.ID != "" {
			t.Fatalf("launched %+v, %v, want %v", run, err, want)
		}
		if d, s := c.l.counts(); d != dials || s != sent {
			t.Fatal("the machine was contacted")
		}
	}
	t.Run("at the reservation", func(t *testing.T) {
		t.Parallel()
		l := newLab(t)
		c := newClient(l)
		if _, err := c.ssh.RevokeTrust(t.Context(), c.machine); err != nil {
			t.Fatal(err)
		}
		refused(t, c, ErrBoardTrust)
		if err := c.ssh.consent.Revoke(string(c.machine)); err != nil {
			t.Fatal(err)
		}
		refused(t, c, ErrRelayConsent)

		c.agree(true)
		l.setDown(true)
		c.wait("the link to end", func() bool { return !c.connected() })
		l.setDown(false)
		l.ssh.write("host", "two.example")
		if _, err := c.ssh.Refresh(t.Context(), c.machine); err != nil {
			t.Fatal(err)
		}
		refused(t, c, ErrIdentityChanged)
		if _, err := c.Runs.Latest(t.Context(), c.card); !errors.Is(err, runs.ErrNotFound) {
			t.Fatalf("something was reserved: %v", err)
		}
	})
	t.Run("on connecting", func(t *testing.T) {
		t.Parallel()
		l := newLab(t)
		c := newClient(l)
		if err := c.Stop(); err != nil {
			t.Fatal(err)
		}
		c.open()
		l.ssh.write("host", "two.example")
		refused(t, c, ErrIdentityChanged)
	})
	t.Run("before sending", func(t *testing.T) {
		t.Parallel()
		l := newLab(t)
		c := newClient(l)
		lost := make(chan struct{})
		l.setLaunchHook(func(*wire, []byte) { l.setDown(true); close(lost) })
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() { <-lost; cancel() }()
		run, err := c.control.LaunchRemote(ctx, c.request("k1", "hello"))
		if !errors.Is(err, context.Canceled) || run.State != runs.Reserved {
			t.Fatalf("launched %+v, %v", run, err)
		}
		// Another process of the same data root takes the trust back.
		other := c.beside()
		if _, err := other.ssh.RevokeTrust(t.Context(), c.machine); err != nil {
			t.Fatal(err)
		}
		l.setDown(false)
		c.ended(run.ID, runs.SpawnFailed)
		if got := c.transcript(run.ID); len(got) != 1 || !strings.Contains(got[0], "It was not sent: "+ErrBoardTrust.Error()) {
			t.Fatalf("record %q", got)
		}
		if _, sent := l.counts(); sent != 0 || len(l.agents()) != 0 {
			t.Fatalf("%d launches passed on, agents %v", sent, l.agents())
		}
		c.agree(true)
		p := newSSHPage(t, c.Handler, "", c.application)
		var v sshSetupView
		p.do("POST", "/api/ssh/machines/"+string(c.machine)+"/authorize", "", http.StatusCreated, &v)
		p.confirm(p.until(v.ID, setupConfirm), `"board":true`)
		c.launch("k2", "hello") // the card was free
	})
}

// shell has the agent of a run whose prompt holds the returned word run commands.
func (c *client) shell() (word string, run func(name, command string) string) {
	t, l := c.l.t, c.l
	t.Helper()
	jobs := filepath.Join(l.home, "jobs")
	if err := os.Mkdir(jobs, 0o700); err != nil {
		t.Fatal(err)
	}
	// Runs each job that appears, as the agent would its commands.
	script := filepath.Join(l.home, "shell")
	if err := os.WriteFile(script, []byte(`cd '`+jobs+`' || exit
while [ -d . ] && [ ! -e quit ]; do
	for job in *.sh; do
		[ -e "$job" ] || continue
		/bin/sh "./$job" >"$job.tmp" 2>&1
		echo "exit $?" >>"$job.tmp"
		mv "$job" "$job.ran" && mv "$job.tmp" "$job.out"
	done
	sleep 0.05
done
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.WriteFile(filepath.Join(jobs, "quit"), nil, 0o600) })
	return "fixture:sh=" + script, func(name, command string) string {
		t.Helper()
		path := filepath.Join(jobs, name+".sh")
		if err := errors.Join(os.WriteFile(path+".new", []byte(command), 0o600), os.Rename(path+".new", path)); err != nil {
			t.Fatal(err)
		}
		var out []byte
		c.wait("the agent's command "+name, func() (ok bool) {
			var err error
			out, err = os.ReadFile(path + ".out")
			return err == nil
		})
		return string(out)
	}
}

// The agent of a launched run is told of its bdd command, which works on the board
// here for as long as the user trusts its machine.
func TestRemoteAgentUsesTheBoard(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	word, bdd := c.shell()
	prompt := "hello " + word
	run := c.launch("k1", prompt)
	in, err := c.Runs.Input(t.Context(), run.ID, runs.Kickoff)
	var args remote.LaunchArgs
	if err == nil {
		err = json.Unmarshal([]byte(in.Wire), &args)
	}
	card, cardErr := c.Board.Card(t.Context(), c.card)
	if err != nil || cardErr != nil || args.System != launch.RemoteKickoff(card) {
		t.Fatalf("launched with %q, %v, %v", args.System, err, cardErr)
	}
	if out := bdd("show", "bdd show "+c.card); !strings.Contains(out, "Remote work") || !strings.HasSuffix(out, "exit 0\n") {
		t.Fatalf("show: %s", out)
	}
	if out := bdd("create", `"$LUNAR_BDD" create "from the agent" --description d`); !strings.HasSuffix(out, "exit 0\n") {
		t.Fatalf("create: %s", out)
	}
	if cards, err := c.Board.Search(t.Context(), "from the agent"); err != nil || len(cards) != 1 {
		t.Fatalf("the board has %+v, %v", cards, err)
	}
	if _, err := c.ssh.RevokeTrust(t.Context(), c.machine); err != nil {
		t.Fatal(err)
	}
	if out := bdd("revoked", "bdd list"); !strings.Contains(out, "does not trust this machine") || !strings.HasSuffix(out, "exit 1\n") {
		t.Fatalf("without trust: %s", out)
	}
	c.wantTranscript(run.ID, prompt, 3)
	if _, err := c.control.End(t.Context(), run.ID); err != nil {
		t.Fatal(err)
	}
	c.ended(run.ID, runs.Stopped)
}

// Notes that an agent writes while Lunar is away reach its card, those of a run that
// ended meanwhile as well.
func TestRemoteNotesWrittenWhileAway(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	word, bdd := c.shell()
	run := c.launch("k1", "hello "+word)
	away := func(name, text string) {
		t.Helper()
		l.setDown(true)
		c.wait("a disconnected run", func() bool { return c.run(run.ID).Disconnected })
		if out := bdd(name, "bdd note "+c.card+" '"+text+"'"); !strings.Contains(out, "pending") || !strings.HasSuffix(out, "exit 0\n") {
			t.Fatalf("%s: %s", name, out)
		}
	}
	away("first", "written away")
	l.setDown(false)
	c.wait("the note", func() bool { return slices.Equal(c.notes(), []string{"written away"}) })
	if out := bdd("back", "bdd note "+c.card+" 'back again'"); !strings.HasSuffix(out, "exit 0\n") || strings.Contains(out, "pending") {
		t.Fatalf("connected again: %s", out)
	}

	away("last", "last words")
	for _, pid := range l.agents() {
		syscall.Kill(pid, syscall.SIGKILL)
	}
	c.wait("the agent to end", func() bool { return len(l.agents()) == 0 })
	l.setDown(false)
	c.wait("the end", func() bool { return !c.run(run.ID).Live() })
	if got := c.notes(); !slices.Equal(got, []string{"written away", "back again", "last words"}) {
		t.Fatalf("notes %q, transcript %q", got, c.transcript(run.ID))
	}
}

// notes are those of the client's card.
func (c *client) notes() (out []string) {
	c.l.t.Helper()
	db, err := bdd.Open(c.l.t.Context(), bdd.OpenOptions{Path: filepath.Join(c.root, ".bdd", "bdd.sqlite"), ReadOnly: true})
	if err != nil {
		c.l.t.Fatal(err)
	}
	defer db.Close()
	notes, err := db.Notes(c.l.t.Context(), c.card)
	if err != nil {
		c.l.t.Fatal(err)
	}
	for _, n := range notes {
		out = append(out, n.Body)
	}
	return out
}

// Notes queued on one machine wait for it when the destination leads to another. The
// first is then trusted anew, which is not for a run from before: they are refused,
// and the user is told.
func TestRemoteNotesStayOnTheirMachine(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	word, bdd := c.shell()
	run := c.launch("k1", "hello "+word)
	l.setDown(true)
	c.wait("a disconnected run", func() bool { return c.run(run.ID).Disconnected })
	if out := bdd("queued", "bdd note "+c.card+" 'for the first'"); !strings.HasSuffix(out, "exit 0\n") {
		t.Fatalf("queued: %s", out)
	}
	told := func() bool {
		return slices.ContainsFunc(c.transcript(run.ID), func(s string) bool { return strings.Contains(s, "for the first") })
	}
	l.ssh.write("host", "two.example")
	l.setDown(false)
	c.agree(true)
	c.wait("the change in the run's record", func() bool {
		return slices.ContainsFunc(c.transcript(run.ID), func(s string) bool { return strings.Contains(s, "leads to another machine or account") })
	})
	time.Sleep(3 * time.Second) // more than a round of the relays' deliveries
	if got := c.notes(); len(got) != 0 || told() || !c.run(run.ID).Live() {
		t.Fatalf("on the other machine: notes %q, transcript %q", got, c.transcript(run.ID))
	}
	l.ssh.write("host", "one.example")
	c.agree(true)
	c.wait("the refusal", told)
	if out := bdd("again", "bdd list"); !strings.Contains(out, "taken back") || !strings.HasSuffix(out, "exit 1\n") {
		t.Fatalf("under new trust: %s", out)
	}
	if got := c.notes(); len(got) != 0 {
		t.Fatalf("notes %q", got)
	}
	c.wait("the run on its machine", func() bool { return !c.run(run.ID).Disconnected })
	if _, err := c.control.End(t.Context(), run.ID); err != nil {
		t.Fatal(err)
	}
	c.ended(run.ID, runs.Stopped)
}

// Trust is for launches: a run that goes on is followed and can be ended without.
func TestRemoteRunWithoutTrustGoesOn(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	run := c.launch("k1", "hello")
	if _, err := c.ssh.RevokeTrust(t.Context(), c.machine); err != nil {
		t.Fatal(err)
	}
	c.wantTranscript(run.ID, "hello", 3)
	if m, err := c.ssh.Machines(t.Context()); err != nil || len(m) != 1 || !m[0].Connected {
		t.Fatalf("machines %+v, %v", m, err)
	}
	if _, err := c.control.End(t.Context(), run.ID); err != nil {
		t.Fatal(err)
	}
	c.ended(run.ID, runs.Stopped)
}

// A card held by a local run is refused without asking the machine.
func TestRemoteLaunchOnACardHeldLocally(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	held, err := c.Runs.Start(t.Context(), runs.Spec{CardID: c.card, Runtime: "claude", Cwd: dir}, "local",
		func(runs.Run) (runs.Command, error) { return runs.Command{Argv: []string{"/bin/sleep", "60"}}, nil })
	if err != nil {
		t.Fatal(err)
	}
	l.setDown(true)
	c.wait("the link to end", func() bool { return !c.connected() })
	dials, _ := l.counts()
	if run, err := c.control.LaunchRemote(t.Context(), c.request("k1", "hello")); !errors.Is(err, runs.ErrCardBusy) || run.ID != held.ID {
		t.Fatalf("launched %+v, %v", run, err)
	}
	if now, _ := l.counts(); now != dials {
		t.Fatal("the machine was contacted")
	}
	if _, err := c.Runs.End(t.Context(), held.ID); err != nil {
		t.Fatal(err)
	}
}

// A pause lets nothing write the stores, and a saved machine alone is not
// contacted.
func TestRemoteRunsPause(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	before, _ := l.counts()
	c.open()
	time.Sleep(time.Second)
	if dials, _ := l.counts(); dials != before {
		t.Fatalf("%d connections without a remote run", dials-before)
	}
	if _, err := os.Stat(filepath.Join(c.root, "runs", "remote.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a data root without remote runs has a lock for them: %v", err)
	}
	prompt := "hello fixture:count=60 fixture:every=50ms"
	run := c.launch("k1", prompt)
	c.waitLines(run.ID, 5)
	resume, err := c.Pause(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	stored := len(c.transcript(run.ID))
	time.Sleep(time.Second)
	if now := len(c.transcript(run.ID)); now != stored || stored >= 60 {
		t.Fatalf("%d events, then %d, during a pause", stored, now)
	}
	resume()
	c.wantTranscript(run.ID, prompt, 60)
	if now := c.run(run.ID); !now.Live() || now.Disconnected {
		t.Fatalf("after the pause: %+v", now)
	}
}

// An application given other runtimes than the installed ones summarizes with none
// of those either: they are signed in to somebody's account.
func TestSummariesKeepToTheGivenRuntimes(t *testing.T) {
	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "log")
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\necho called >>'"+log+"'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("HOME", t.TempDir())
	app := testApplication(t, t.TempDir(), testOptions(t))
	run, err := app.Runs.ReserveRemote(t.Context(), runs.Spec{CardID: "c1", Runtime: "claude"},
		runs.RemoteTarget{Installation: "i1", Machine: "m1", Target: "t1", Label: "lab", Cwd: "/work"}, "k", nil)
	if err != nil {
		t.Fatal(err)
	}
	text, _ := json.Marshal(map[string]string{"id": "m1", "role": "assistant", "text": strings.Repeat("something to summarize ", 50)})
	if _, _, err := app.Runs.Append(t.Context(), run.ID, "e1", "message", text); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Runs.OrphanRemote(t.Context(), run.ID); err != nil {
		t.Fatal(err)
	}
	app.Start(t.Context())
	time.Sleep(1500 * time.Millisecond) // the summaries tick every second, at once first
	if data, err := os.ReadFile(log); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the Codex on PATH was run: %s", data)
	}
}

func TestRemoteOrphanOfferThroughEndAPI(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	run := c.launch("orphan", "hello fixture:count=100000 fixture:every=20ms")
	c.waitLines(run.ID, 5)
	l.setDown(true)
	c.wait("disconnected run", func() bool { return c.run(run.ID).Disconnected })

	token := func() string {
		var session struct{ Token string }
		if err := json.Unmarshal(ask(c.application, "GET", "/api/session", "", "").Body.Bytes(), &session); err != nil {
			t.Fatal(err)
		}
		return session.Token
	}
	end := "/api/runs/" + run.ID + "/end"
	for range 2 {
		rec := ask(c.application, "POST", end, token(), "")
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"error":"remote_orphan_offer"`) {
			t.Fatalf("offer = %d %s", rec.Code, rec.Body)
		}
	}
	for _, decision := range []string{"no", "dismiss", "yes", "yes"} {
		rec := ask(c.application, "POST", end+"/orphan", token(), `{"decision":"`+decision+`"}`)
		wantLive := decision != "yes"
		current := c.run(run.ID)
		if rec.Code != http.StatusOK || current.Live() != wantLive || current.Remote.Stop == nil {
			t.Fatalf("decision %s = %d %s", decision, rec.Code, rec.Body)
		}
	}
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	c.open()
	orphan := c.ended(run.ID, runs.Orphaned)
	if orphan.Remote.Stop == nil || len(c.transcript(run.ID)) < 5 {
		t.Fatal("restart lost orphan cleanup or history")
	}
	l.setDown(false)
	if _, err := c.ssh.manager.Refresh(t.Context(), c.ssh.key(c.machine)); err != nil {
		t.Fatal(err)
	}
	c.wait("orphan cleanup after reconnect", func() bool {
		return c.run(run.ID).Remote.Stop == nil && len(l.agents()) == 0
	})
	next := c.launch("replacement", "new run")
	if rec := ask(c.application, "POST", end+"/orphan", token(), `{"decision":"yes"}`); rec.Code != http.StatusOK {
		t.Fatalf("late decision = %d %s", rec.Code, rec.Body)
	}
	if !c.run(next.ID).Live() {
		t.Fatal("late decision affected the replacement")
	}
}

func TestRemoteHistorySurvivesAForgottenAlias(t *testing.T) {
	l := newLab(t)
	c := newClient(l)
	prompt := "record this"
	run := c.launch("k", prompt)
	c.wantTranscript(run.ID, prompt, 3)
	c.Stop()

	// SSH can no longer resolve the alias to the saved host. A restarted
	// application must still serve the original conversation and card owner.
	l.ssh.remove("host")
	c.open()
	c.wait("the unavailable alias", func() bool { return c.run(run.ID).Disconnected })
	p := newSSHPage(t, c.Handler, "", c.application)
	var latest runs.Run
	p.do("GET", "/api/cards/"+c.card+"/run", "", http.StatusOK, &latest)
	if latest.ID != run.ID || latest.Remote == nil || latest.Remote.Machine != run.Remote.Machine ||
		!latest.Live() || !latest.Disconnected || c.run(run.ID).Remote.Identity != run.Remote.Identity {
		t.Fatalf("cached run: %+v", latest)
	}
	var events struct{ Events []runs.Event }
	p.do("GET", "/api/runs/"+run.ID+"/events", "", http.StatusOK, &events)
	if len(events.Events) != len(whole(prompt, 3)) {
		t.Fatalf("cached events: %+v", events.Events)
	}
	body, _ := json.Marshal(launch.Request{Key: "other", TargetID: c.target, Runtime: "fixture", Prompt: "hello"})
	var held struct {
		Error string
		Run   runs.Run
	}
	p.do("POST", "/api/cards/"+c.card+"/run", string(body), http.StatusConflict, &held)
	if held.Error != "card_busy" || held.Run.ID != run.ID {
		t.Fatalf("replacement launch: %+v", held)
	}
	if _, launches := l.counts(); launches != 1 {
		t.Fatalf("launches %d, want 1", launches)
	}
	l.ssh.write("host", "one.example")
	if _, err := c.control.End(t.Context(), run.ID); err != nil {
		var offer *launch.OrphanOffer
		if !errors.As(err, &offer) {
			t.Fatal(err)
		}
	}
	c.ended(run.ID, runs.Stopped)
}

func TestRemoteRunFollowsItsProfileWithoutAPage(t *testing.T) {
	l := newLab(t)
	cat, _ := openCatalog(t)
	boards, _ := testCoordinator(t, cat, appFactory(func(profile.Board) applicationOptions {
		opts := l.options()
		opts.Runs.Tmux = filepath.Join(t.TempDir(), "no-local-tmux")
		return opts
	}))
	if err := boards.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	first := boards.Active()
	second, err := boards.Add(t.Context(), "Second")
	if err != nil {
		t.Fatal(err)
	}
	lease, err := boards.Acquire(first)
	if err != nil {
		t.Fatal(err)
	}
	c := &client{l: l, application: lease.Service.app}
	lease.Release()
	card, err := c.Board.CreateCard(t.Context(), "", "Remote work", "Remote work")
	if err != nil {
		t.Fatal(err)
	}
	target := c.agree(true)
	c.card, c.target, c.machine = card.ID, target.ID, target.Machine
	binding := shownToken(t, boards)
	headers := []string{sessionHeader, sessionOf(t, boards, binding)}
	prompt := "keep working fixture:count=80 fixture:every=50ms"
	body, _ := json.Marshal(launch.Request{Key: "k", TargetID: c.target, Runtime: "fixture", Prompt: prompt, Mode: board.ModeYOLO})
	path := "/api/cards/" + c.card + "/run"
	send := func() *httptest.ResponseRecorder {
		return call(boards, "POST", path, binding, string(body), headers...)
	}
	if rec := send(); rec.Code != http.StatusConflict || errorCode(t, rec) != "mode_changed" {
		t.Fatalf("stale mode: %d %s", rec.Code, rec.Body)
	}
	if err := c.Board.SetPermissionMode(t.Context(), board.ModeYOLO); err != nil {
		t.Fatal(err)
	}
	mixed, _ := json.Marshal(launch.Request{Key: "k", FolderID: 1, TargetID: c.target, Runtime: "fixture", Prompt: prompt})
	if rec := call(boards, "POST", path, binding, string(mixed), headers...); rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid" {
		t.Fatalf("mixed selectors: %d %s", rec.Code, rec.Body)
	}
	rec := send()
	var run runs.Run
	if err := json.Unmarshal(rec.Body.Bytes(), &run); err != nil || rec.Code != http.StatusOK || run.Remote == nil ||
		run.Remote.Machine != string(c.machine) || run.Remote.Cwd != l.work || run.Cwd != "" || run.Mode != string(board.ModeYOLO) {
		t.Fatalf("launch: %d %s (%v)", rec.Code, rec.Body, err)
	}
	if err := c.Board.SetPermissionMode(t.Context(), board.ModeAuto); err != nil {
		t.Fatal(err)
	}
	if rec := send(); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), run.ID) {
		t.Fatalf("retry: %d %s", rec.Code, rec.Body)
	}
	if _, err := boards.Activate(second.ID, boards.Profiles().Generation); err != nil {
		t.Fatal(err)
	}
	if rec := send(); rec.Code != http.StatusConflict || errorCode(t, rec) != "stale_profile" {
		t.Fatalf("stale page: %d %s", rec.Code, rec.Body)
	}
	// With another profile selected and no page polling, the original
	// application still syncs the conversation and can finish the run.
	c.wantTranscript(run.ID, prompt, 80)
	if _, err := c.control.End(t.Context(), run.ID); err != nil {
		t.Fatal(err)
	}
	c.wait("the stopped run", func() bool {
		r, err := c.Runs.Run(t.Context(), run.ID)
		return err == nil && r.EndReason == runs.Stopped
	})
	secondLease, err := boards.Acquire(second.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer secondLease.Release()
	if _, err := secondLease.Service.app.Runs.Run(t.Context(), run.ID); !errors.Is(err, runs.ErrNotFound) {
		t.Fatalf("second profile sees the first profile's run: %v", err)
	}
	if _, launches := l.counts(); launches != 1 {
		t.Fatalf("launches %d, want 1", launches)
	}
}

func TestCardLaunchUsesTheRemoteRuntimeCatalog(t *testing.T) {
	l := newLab(t)
	t.Setenv("HOME", l.ssh.home)
	t.Setenv("PATH", filepath.Join(l.ssh.dir, "bin")+":"+os.Getenv("PATH"))
	l.ssh.write("bin/claude", `#!/bin/sh
case "$1" in
  --version) echo "2.1.400 (Claude Code)";;
  auth) echo '{"loggedIn":true}';;
  -p) read -r line
      printf '{"type":"control_response","response":{"subtype":"success","request_id":"models","response":{"models":[%s]}}}\n' "$(cat "${0%/*}/models")";;
esac
`)
	l.ssh.write("bin/models", `{"value":"first","displayName":"First","supportedEffortLevels":["low"]}`)
	c := newClient(l)
	p := newSSHPage(t, c.Handler, "", c.application)
	if snapshot := p.runtimes(c.machine, true); !snapshot.Current || snapshot.Found == nil {
		t.Fatalf("remote runtime snapshot: %+v", snapshot)
	}
	l.ssh.write("bin/models", `{"value":"current","displayName":"Current","supportedEffortLevels":["low"]}`)
	in := launch.Request{Key: "k", TargetID: c.target, Runtime: "claude", Model: "first", Effort: "low", Prompt: "hello"}
	send := func(status int, out any) {
		t.Helper()
		body, _ := json.Marshal(in)
		p.do("POST", "/api/cards/"+c.card+"/run", string(body), status, out)
	}
	var refused struct{ Error string }
	send(http.StatusConflict, &refused)
	if refused.Error != "model_not_offered" || p.runtimes(c.machine, false).Current {
		t.Fatalf("stale model: %+v", refused)
	}
	in.Model, in.Effort = "current", "high"
	send(http.StatusConflict, &refused)
	if refused.Error != "model_not_offered" {
		t.Fatalf("stale effort: %+v", refused)
	}
	if _, err := c.Runs.Latest(t.Context(), c.card); !errors.Is(err, runs.ErrNotFound) {
		t.Fatalf("refused selections reserved a run: %v", err)
	}
	in.Effort = "low"
	var run runs.Run
	send(http.StatusOK, &run)
	if run.Remote == nil || run.Model != in.Model || run.Effort != in.Effort {
		t.Fatalf("launched %+v", run)
	}
	c.wantTranscript(run.ID, in.Prompt, 3)
	if _, err := c.control.End(t.Context(), run.ID); err != nil {
		t.Fatal(err)
	}
	c.ended(run.ID, runs.Stopped)
}
