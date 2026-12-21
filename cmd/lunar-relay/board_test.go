package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apogeedev/bdd"
	"github.com/apogeedev/bdd/cli"

	"github.com/apogeedev/lunar/internal/boardhost"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/runsync"
)

// desk is a profile's own computer: a disposable board, and the host that runs
// commands on it.
type desk struct {
	*machine
	root string
	host *boardhost.Host
	mu   sync.Mutex
	// after, if set, runs once a command has run and before its answer is sent.
	after func(ctx context.Context)
	trust bool
}

func (m *machine) desk() *desk {
	m.t.Helper()
	d := &desk{machine: m, root: tempHome(m.t), trust: true}
	initBoard(m.t, d.root, "lab")
	d.host = boardhost.New(boardhost.Config{Workspace: d.root, Run: m.local.Run, Authorize: func(context.Context, string) error {
		d.mu.Lock()
		defer d.mu.Unlock()
		if !d.trust {
			return errors.New("not trusted")
		}
		return nil
	}})
	m.t.Cleanup(d.host.Close)
	return d
}

func initBoard(t *testing.T, root, prefix string) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(root, ".bdd"), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := bdd.Init(t.Context(), bdd.InitOptions{DBPath: filepath.Join(root, ".bdd", "bdd.sqlite"), Prefix: prefix})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
}

// attach connects as Lunar does, serving the board.
func (d *desk) attach() *link {
	d.t.Helper()
	at := attach1(d.t, d.home, d.id, "", longIdle, d.env...)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	own := d.host.Handler(d.id)
	c, err := remote.Dial(ctx, at, remote.Config{Identity: d.id, Limits: runsync.Limits, Capabilities: []string{remote.CapabilityBoard},
		Handler: remote.HandlerFunc(func(ctx context.Context, call remote.Call) (remote.Reply, error) {
			reply, err := own.ServeCall(ctx, call)
			d.mu.Lock()
			after := d.after
			d.mu.Unlock()
			if after != nil {
				after(ctx)
			}
			return reply, err
		})})
	if err != nil {
		d.t.Fatalf("dial: %v (attach: %s)", err, at.stderr)
	}
	return &link{c, d.machine, at}
}

func (d *desk) start(l *link, card string) runs.Run {
	d.t.Helper()
	run := d.reserve(card)
	reply, err := l.launch(run, argsOf(run, "hi"))
	st := decode(d.t, reply, err)
	if _, err := d.local.ObserveRemote(context.Background(), run.ID, l.Peer().Instance, st); err != nil {
		d.t.Fatal(err)
	}
	return run
}

// environment is what the run's pane was started with.
func (d *desk) environment(run runs.Run) map[string]string {
	d.t.Helper()
	out, err := exec.Command("tmux", "-S", d.l.TmuxSocket, "show-environment", "-t", "=lunar-"+run.ID).Output()
	if err != nil {
		d.t.Fatal(err)
	}
	env := map[string]string{}
	for line := range strings.Lines(string(out)) {
		name, value, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
		env[name] = value
	}
	return env
}

type outcome struct {
	exit           int
	stdout, stderr string
}

// prepare makes the bdd command as a shell of the run's agent would find it, in a
// repository that has a tracker of its own.
func (d *desk) prepare(run runs.Run, stdin string, args ...string) (*exec.Cmd, func() outcome) {
	d.t.Helper()
	cmd := exec.Command("/bin/sh", append([]string{"-c", `exec bdd "$@"`, "sh"}, args...)...)
	cmd.Dir = d.work
	cmd.Env = append(os.Environ(), "LUNAR_RELAY_TEST_MAIN=1", "HOME="+d.home)
	for name, value := range d.environment(run) {
		if name == "PATH" || name == "LUNAR_BDD" || name == "BDD_WORKSPACE" {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	return cmd, func() outcome {
		return outcome{cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()}
	}
}

func (d *desk) bdd(run runs.Run, stdin string, args ...string) outcome {
	d.t.Helper()
	cmd, result := d.prepare(run, stdin, args...)
	var exit *exec.ExitError
	if err := cmd.Run(); err != nil && !errors.As(err, &exit) {
		d.t.Fatal(err)
	}
	return result()
}

// here runs bdd on the board itself.
func (d *desk) here(args ...string) string {
	d.t.Helper()
	var out bytes.Buffer
	cli.Runner{Workspace: d.root, Actor: "test", Stdout: &out, Stderr: &out, Profile: cli.ProfileDelegated}.Run(context.Background(), args)
	return out.String()
}

func (o outcome) want(t *testing.T, what string, exit int, stdout, stderr string) {
	t.Helper()
	if o.exit != exit || !strings.Contains(o.stdout, stdout) || !strings.Contains(o.stderr, stderr) ||
		stdout == "" && o.stdout != "" || stderr == "" && o.stderr != "" {
		t.Fatalf("%s: exit %d\nstdout: %s\nstderr: %s\nwant exit %d, %q and %q", what, o.exit, o.stdout, o.stderr, exit, stdout, stderr)
	}
}

// TestAgentsUseTheBoardOfTheirProfile runs the bdd command of real agents against
// a board that only the controller's side has.
func TestAgentsUseTheBoardOfTheirProfile(t *testing.T) {
	t.Parallel()
	d := newMachine(t).desk()
	initBoard(t, d.work, "repo") // the repository's tracker
	l := d.attach()
	if !l.Peer().Has(remote.CapabilityBoard) {
		t.Fatal("the relay does not announce the board")
	}
	run, other := d.start(l, "card1"), d.start(l, "card2")

	created := d.bdd(run, "", "create", "remote work", "--description", "first", "--json")
	var card struct{ ID string }
	if json.Unmarshal([]byte(created.stdout), &card); created.exit != 0 || !strings.HasPrefix(card.ID, "lab-") {
		t.Fatalf("create: %+v", created)
	}
	d.bdd(run, "", "prime").want(t, "prime", 0, "lab", "")
	d.bdd(run, "", "--help").want(t, "help", 0, "bdd", "")
	d.bdd(run, "", "list").want(t, "list", 0, card.ID, "")
	d.bdd(run, "two\nlines; $(id) `id` 'q'\n", "note", card.ID, "--stdin").want(t, "note", 0, card.ID, "")
	d.bdd(run, "", "update", card.ID, "--title", `new "title" $HOME; exit 3`).want(t, "update", 0, card.ID, "")
	d.bdd(other, "", "show", card.ID).want(t, "show from another run", 0, "lines; $(id) `id` 'q'", "")
	if out := d.here("show", card.ID); !strings.Contains(out, `new "title" $HOME; exit 3`) || !strings.Contains(out, boardhost.Actor(run)) {
		t.Fatalf("the board has\n%s", out)
	}
	// bdd's own answers, failures included, arrive as they are.
	d.bdd(run, "", "show", "lab-none").want(t, "show nothing", cli.ExitNotFound, "", "lab-none")
	d.bdd(run, "", "nonsense").want(t, "unknown command", cli.ExitUsage, "", "nonsense")
	for _, args := range [][]string{{"-C", d.work, "list"}, {"list", "--actor", "me"}, {"snapshot"},
		{"create", "x", "--description-file", "/etc/hosts"}, {"attachment", "add", card.ID, "/etc/hosts"}} {
		if o := d.bdd(run, "", args...); o.exit != cli.ExitUsage || o.stdout != "" || o.stderr == "" {
			t.Errorf("%q: %+v", args, o)
		}
	}
	// Stdin that stays open is not waited for unless the command reads it.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	defer r.Close()
	cmd, result := d.prepare(run, "", "list")
	cmd.Stdin = r
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stuck := time.AfterFunc(20*time.Second, func() { cmd.Process.Kill() })
	cmd.Wait()
	stuck.Stop()
	result().want(t, "list with an open stdin", 0, card.ID, "")

	// A bdd that is not Lunar's fails, and does not find the repository's.
	env := d.environment(run)
	var out bytes.Buffer
	if code := (cli.Runner{Stdout: &out, Stderr: &out}).Run(t.Context(), []string{"list", "--workspace", env["BDD_WORKSPACE"]}); code == 0 {
		t.Fatalf("another bdd found a tracker: %s", out.String())
	}
	// The token is in the run's own file and nowhere else.
	var session struct{ Token string }
	raw, err := os.ReadFile(filepath.Join(d.l.Bdd, run.ID, "session.json"))
	if json.Unmarshal(raw, &session); err != nil || len(session.Token) < 20 {
		t.Fatalf("session %d bytes, %v", len(raw), err)
	}
	ps, _ := exec.Command("ps", "-axwwE", "-o", "args=").Output()
	logged, _ := os.ReadFile(d.l.Log)
	for name, text := range map[string]string{"processes": string(ps), "log": string(logged), "environment": strings.Join(mapValues(env), "\n")} {
		if strings.Contains(text, session.Token) {
			t.Errorf("the token shows in the %s", name)
		}
	}

	// A run's token is good for that run alone.
	file := filepath.Join(d.l.Bdd, other.ID, "session.json")
	theirs, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	forged := strings.Replace(string(raw), run.ID, other.ID, 1)
	fake := filepath.Join(d.home, "fake")
	os.Mkdir(fake, 0o700)
	os.WriteFile(filepath.Join(fake, "session.json"), []byte(forged), 0o600)
	cmd, result = d.prepare(run, "", "list")
	cmd.Args = []string{os.Args[0], "bdd", fake, "list"}
	cmd.Path = os.Args[0]
	cmd.Run()
	result().want(t, "another run's name", 1, "", "no access")
	if now, _ := os.ReadFile(file); !bytes.Equal(now, theirs) {
		t.Fatal("the other session changed")
	}

	// Trust taken back holds at once, and so does the end of a run.
	d.mu.Lock()
	d.trust = false
	d.mu.Unlock()
	d.bdd(run, "", "list").want(t, "without trust", 1, "", "nothing was done")
	d.mu.Lock()
	d.trust = true
	d.mu.Unlock()
	if _, err := d.local.OrphanRemote(t.Context(), other.ID); err != nil {
		t.Fatal(err)
	}
	d.bdd(other, "", "list").want(t, "orphaned", 1, "", "ended")
	d.bdd(run, "", "list").want(t, "the run beside it", 0, card.ID, "")
	cmd, result = d.prepare(run, "", "list")
	reply, err := l.stop(run, "stop-1")
	decode(t, reply, err)
	l.waitRun(run.ID, "the end", isEnded)
	if _, err := os.Stat(filepath.Join(d.l.Bdd, run.ID, "session.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the token outlived the run: %v", err)
	}
	cmd.Run()
	result().want(t, "after the end", 1, "", "ended")
	reply, err = l.stop(other, "stop-2")
	decode(t, reply, err)
}

func mapValues(m map[string]string) (out []string) {
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// TestBoardAcrossReconnects loses the connection between, before and during
// commands. What may have run is never run again.
func TestBoardAcrossReconnects(t *testing.T) {
	t.Parallel()
	d := newMachine(t).desk()
	l := d.attach()
	run := d.start(l, "card1")
	l.cut()

	// A command that comes while nobody is attached waits for the next connection,
	// with the token it has. A controller without the board does not get it.
	cmd, result := d.prepare(run, "", "create", "patient", "--description", "d")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	plain := d.connect()
	time.Sleep(300 * time.Millisecond)
	if out := d.here("list"); strings.Contains(out, "patient") {
		t.Fatal("ran without a controller")
	}
	l = d.attach()
	cmd.Wait()
	if o := result(); o.exit != 0 || strings.Count(d.here("list"), "patient") != 1 {
		t.Fatalf("after reconnecting: %+v", o)
	}
	plain.Close()

	// The connection is lost once the command has run and before its answer.
	ran, release := make(chan struct{}), make(chan struct{})
	d.mu.Lock()
	d.after = func(context.Context) { close(ran); <-release }
	d.mu.Unlock()
	cmd, result = d.prepare(run, "", "create", "ambiguous", "--description", "d")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	<-ran
	d.mu.Lock()
	d.after = nil
	d.mu.Unlock()
	l.cut()
	l = d.attach() // it could be sent again now
	close(release)
	cmd.Wait()
	result().want(t, "a lost answer", 1, "", "unknown")
	time.Sleep(300 * time.Millisecond)
	if n := strings.Count(d.here("list"), "ambiguous"); n != 1 {
		t.Fatalf("%d cards", n)
	}

	// Another supervisor knows the run and its token.
	stopSupervisor(t, d.l)
	l = d.attach()
	d.bdd(run, "", "list").want(t, "after a restart", 0, "ambiguous", "")

	// A client that is killed has its command cancelled.
	cancelled := make(chan struct{})
	d.mu.Lock()
	d.after = func(ctx context.Context) { <-ctx.Done(); close(cancelled) }
	d.mu.Unlock()
	cmd, _ = d.prepare(run, "", "list")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	cmd.Process.Kill()
	cmd.Wait()
	select {
	case <-cancelled:
	case <-time.After(10 * time.Second):
		t.Fatal("the command was not cancelled")
	}
	d.mu.Lock()
	d.after = nil
	d.mu.Unlock()

	reply, err := l.stop(run, "stop-1")
	decode(t, reply, err)
}

// TestBoardsOfTwoProfiles has two profiles on one machine, each with the board of
// its own, and many commands at once.
func TestBoardsOfTwoProfiles(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	p, q := m.desk(), m.profile(profileQ).desk()
	lp, lq := p.attach(), q.attach()
	a, b := p.start(lp, "card1"), q.start(lq, "card1")
	p.bdd(a, "", "create", "of p", "--description", "d").want(t, "p", 0, "lab-", "")
	q.bdd(b, "", "create", "of q", "--description", "d").want(t, "q", 0, "lab-", "")
	if out := p.here("list"); strings.Contains(out, "of q") || !strings.Contains(out, "of p") {
		t.Fatalf("p has %s", out)
	}
	q.bdd(b, "", "list").want(t, "q's list", 0, "of q", "")

	// p's token at q's relay.
	raw, err := os.ReadFile(filepath.Join(p.l.Bdd, a.ID, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(m.home, "fake")
	os.Mkdir(fake, 0o700)
	os.WriteFile(filepath.Join(fake, "session.json"), []byte(strings.Replace(string(raw), p.l.BoardSocket, q.l.BoardSocket, 1)), 0o600)
	cmd, result := p.prepare(a, "", "list")
	cmd.Path, cmd.Args = os.Args[0], []string{os.Args[0], "bdd", fake, "list"}
	cmd.Run()
	result().want(t, "the wrong profile", 1, "", "no access")

	var wg sync.WaitGroup
	for range 12 {
		cmd, result := p.prepare(a, "", "create", "one of many", "--description", "d")
		wg.Go(func() {
			cmd.Run()
			if o := result(); o.exit != 0 {
				t.Errorf("%+v", o)
			}
		})
	}
	wg.Wait()
	if n := strings.Count(p.here("list"), "one of many"); n != 12 {
		t.Errorf("%d cards", n)
	}
	for i, l := range []*link{lp, lq} {
		reply, err := l.stop([]runs.Run{a, b}[i], "stop-1")
		decode(t, reply, err)
	}
}
