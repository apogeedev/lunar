package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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
	// busy refuses notes for now.
	busy bool
	// afterNote is the same for a note.
	afterNote func(ctx context.Context)
	// trust is the user's, or empty.
	trust  string
	grants int
	// shells take the jobs of each run's agent, by run.
	shells map[string]*os.File
	jobs   atomic.Int64
}

func (m *machine) desk() *desk {
	m.t.Helper()
	d := &desk{machine: m, root: tempHome(m.t), shells: map[string]*os.File{}}
	initBoard(m.t, d.root, "lab")
	d.setTrust(true)
	d.host = boardhost.New(boardhost.Config{Workspace: d.root, Run: m.local.Run, Notes: m.local, Authorize: func(context.Context, runs.Source) (string, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.trust == "" {
			return "", errors.New("not trusted")
		}
		return d.trust, nil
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
	own := d.host.Handler(runs.Source{Relay: d.id, Identity: "lab"})
	c, err := remote.Dial(ctx, at, remote.Config{Identity: d.id, Limits: runsync.Limits, Capabilities: []string{remote.CapabilityBoard, remote.CapabilityBoardSync},
		Handler: remote.HandlerFunc(func(ctx context.Context, call remote.Call) (remote.Reply, error) {
			d.mu.Lock()
			busy := d.busy && call.Op == remote.OpBoardNote
			d.mu.Unlock()
			if busy {
				return remote.Reply{}, remote.Errorf(remote.CodeBusy, remote.NotApplied, "not now")
			}
			reply, err := own.ServeCall(ctx, call)
			d.mu.Lock()
			after := map[string]func(context.Context){remote.OpBoard: d.after, remote.OpBoardNote: d.afterNote}[call.Op]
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
	// The agent has a shell that runs, as its own commands, the jobs it is told.
	fifo, script := filepath.Join(d.home, "jobs-"+run.ID), filepath.Join(d.home, "shell-"+run.ID)
	d.shells[run.ID] = openFIFO(d.t, fifo)
	d.write(script, `while read -r job; do /bin/sh "$job" & done <`+fifo)
	reply, err := l.launch(run, argsOf(run, "hi fixture:sh="+script))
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

// prepare makes the bdd command as it would be found with the run's environment,
// but outside of its session: this test runs it.
func (d *desk) prepare(run runs.Run, args ...string) (*exec.Cmd, func() outcome) {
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
	return cmd, func() outcome {
		return outcome{cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()}
	}
}

func openFIFO(t *testing.T, path string) *os.File {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func (d *desk) write(path, text string) {
	d.t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		d.t.Fatal(err)
	}
}

// job is a command of a run's agent, started by a shell in its pane. Its files are
// path with a suffix.
type job struct {
	d    *desk
	path string
}

// openInput as the stdin of a job is a pipe that stays open and gives nothing.
const openInput = "\x00open"

// begin has the run's agent run a shell script, in a repository that has a tracker
// of its own.
func (d *desk) begin(run runs.Run, script, stdin string, args ...string) *job {
	d.t.Helper()
	j := &job{d, filepath.Join(d.home, fmt.Sprintf("job-%s-%d", run.ID, d.jobs.Add(1)))}
	if stdin == openInput {
		openFIFO(d.t, j.path+".in")
	} else {
		d.write(j.path+".in", stdin)
	}
	words := append([]string{"/bin/sh", "-c", `echo $$ >"$0.pid"; ` + script, j.path}, args...)
	for i, word := range words {
		words[i] = "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
	}
	d.write(j.path, fmt.Sprintf("cd '%[1]s'\nLUNAR_RELAY_TEST_MAIN=1 HOME='%[2]s' %[3]s <%[4]s.in >%[4]s.out 2>%[4]s.err\n"+
		"echo $? >%[4]s.tmp\nmv %[4]s.tmp %[4]s.exit\n", d.work, d.home, strings.Join(words, " "), j.path))
	if _, err := d.shells[run.ID].WriteString(j.path + "\n"); err != nil {
		d.t.Fatal(err)
	}
	return j
}

// read waits for a file of the job that holds a number.
func (j *job) read(suffix string) int {
	j.d.t.Helper()
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if text, err := os.ReadFile(j.path + suffix); err == nil && strings.HasSuffix(string(text), "\n") {
			n, err := strconv.Atoi(strings.TrimSpace(string(text)))
			if err != nil {
				j.d.t.Fatal(err)
			}
			return n
		}
	}
	j.d.t.Fatalf("no %s of a job in time", suffix)
	return 0
}

func (j *job) wait() outcome {
	j.d.t.Helper()
	o := outcome{exit: j.read(".exit")}
	stdout, err := os.ReadFile(j.path + ".out")
	stderr, err2 := os.ReadFile(j.path + ".err")
	if err := errors.Join(err, err2); err != nil {
		j.d.t.Fatal(err)
	}
	o.stdout, o.stderr = string(stdout), string(stderr)
	return o
}

const ownBdd = `exec bdd "$@"`

// bdd has the run's agent run its bdd command.
func (d *desk) bdd(run runs.Run, stdin string, args ...string) outcome {
	d.t.Helper()
	return d.begin(run, ownBdd, stdin, args...).wait()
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
	if !l.Peer().Has(remote.CapabilityBoard) || !l.Peer().Has(remote.CapabilitySetup) {
		t.Fatal("the relay does not announce the board and changes to tools")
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
	// Stdin that stays open is not waited for unless bdd reads it, which is not
	// told by how the arguments look.
	d.bdd(run, openInput, "list").want(t, "list with an open stdin", 0, card.ID, "")
	for i, args := range [][]string{{"note", card.ID, "-"}, {"note", card.ID, "--", "--stdin"}, {"note", card.ID, "inline", "--stdin=false"},
		{"update", card.ID, "--description", "--stdin"}, {"memory", "create", "-", "--key", "k"}} {
		if o := d.bdd(run, openInput, args...); o.exit != 0 || o.stderr != "" {
			t.Errorf("open stdin, case %d: %+v", i, o)
		}
	}
	d.bdd(run, openInput, "note", card.ID, "body", "--stdin").want(t, "a body and --stdin", cli.ExitUsage, "", "cannot combine")
	d.bdd(run, openInput, "note", "--stdin", "--help").want(t, "help on --stdin", 0, "Usage", "")
	// When bdd does read it, it gets all of it.
	d.bdd(run, "said so\n", "note", card.ID, "--stdin=true").want(t, "--stdin=true", 0, card.ID, "")
	d.bdd(run, "in full\n", "create", "piped", "--type", "feature", "--stdin").want(t, "create --stdin", 0, "lab-", "")
	d.bdd(run, "", "memory", "update", "k", "--stdin").want(t, "an empty stdin", 0, "k", "")
	d.bdd(run, strings.Repeat("a", remote.MaxBoardInput+1), "note", card.ID, "--stdin").want(t, "too much input", 2, "", "nothing was done")
	data := "\x00\xff\r\n" + strings.Repeat("binary", 1<<15)
	added := d.bdd(run, data, "attachment", "add", card.ID, "-", "--filename", "f.bin", "--json")
	var file struct{ UUID string }
	if json.Unmarshal([]byte(added.stdout), &file); added.exit != 0 || file.UUID == "" {
		t.Fatalf("attach: %+v", added)
	}
	if o := d.bdd(run, "", "attachment", "show", file.UUID, "--data"); o.stdout != data {
		t.Errorf("the attachment came back as %d bytes: %s", len(o.stdout), o.stderr)
	}
	if out := d.here("show", card.ID); !strings.Contains(out, "said so") || !strings.Contains(out, "inline") {
		t.Errorf("the notes are\n%s", out)
	}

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
	theirFile := filepath.Join(d.l.Bdd, other.ID, "session.json")
	theirs, err := os.ReadFile(theirFile)
	if err != nil {
		t.Fatal(err)
	}
	forged := strings.Replace(string(raw), run.ID, other.ID, 1)
	fake := filepath.Join(d.home, "fake")
	os.Mkdir(fake, 0o700)
	os.WriteFile(filepath.Join(fake, "session.json"), []byte(forged), 0o600)
	cmd, result := d.prepare(run, "list")
	cmd.Args = []string{os.Args[0], "bdd", fake, "list"}
	cmd.Path = os.Args[0]
	cmd.Run()
	result().want(t, "another run's name", 1, "", "no access")
	if now, _ := os.ReadFile(theirFile); !bytes.Equal(now, theirs) {
		t.Fatal("the other session changed")
	}

	// The end of a run ends its access.
	if _, err := d.local.OrphanRemote(t.Context(), other.ID); err != nil {
		t.Fatal(err)
	}
	d.bdd(other, "", "list").want(t, "orphaned", 1, "", "ended")
	d.bdd(run, "", "list").want(t, "the run beside it", 0, card.ID, "")
	// So does taking back the trust, at once and for good.
	d.setTrust(false)
	d.bdd(run, "", "list").want(t, "without trust", 1, "", "nothing was done")
	d.setTrust(true)
	d.bdd(run, "", "list").want(t, "under new trust", 1, "", "taken back")
	cmd, result = d.prepare(run, "list")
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
	patient := d.begin(run, ownBdd, "", "create", "patient", "--description", "d")
	plain := d.connect()
	time.Sleep(300 * time.Millisecond)
	if out := d.here("list"); strings.Contains(out, "patient") {
		t.Fatal("ran without a controller")
	}
	l = d.attach()
	if o := patient.wait(); o.exit != 0 || strings.Count(d.here("list"), "patient") != 1 {
		t.Fatalf("after reconnecting: %+v", o)
	}
	plain.Close()

	// The connection is lost once the command has run and before its answer.
	ran, release := make(chan struct{}), make(chan struct{})
	d.mu.Lock()
	d.after = func(context.Context) { close(ran); <-release }
	d.mu.Unlock()
	ambiguous := d.begin(run, ownBdd, "", "create", "ambiguous", "--description", "d")
	<-ran
	d.mu.Lock()
	d.after = nil
	d.mu.Unlock()
	l.cut()
	l = d.attach() // it could be sent again now
	close(release)
	ambiguous.wait().want(t, "a lost answer", 1, "", "unknown")
	time.Sleep(300 * time.Millisecond)
	if n := strings.Count(d.here("list"), "ambiguous"); n != 1 {
		t.Fatalf("%d cards", n)
	}

	// Another supervisor knows the run and its token.
	stopSupervisor(t, d.l)
	l = d.attach()
	d.bdd(run, "", "list").want(t, "after a restart", 0, "ambiguous", "")

	// A client that is killed has its command cancelled.
	begun, cancelled := make(chan struct{}), make(chan struct{})
	d.mu.Lock()
	d.after = func(ctx context.Context) { close(begun); <-ctx.Done(); close(cancelled) }
	d.mu.Unlock()
	killed := d.begin(run, ownBdd, "", "list")
	<-begun
	syscall.Kill(killed.read(".pid"), syscall.SIGKILL)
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
	cmd, result := p.prepare(a, "list")
	cmd.Path, cmd.Args = os.Args[0], []string{os.Args[0], "bdd", fake, "list"}
	cmd.Run()
	result().want(t, "the wrong profile", 1, "", "no access")

	var wg sync.WaitGroup
	for range 12 {
		many := p.begin(a, ownBdd, "", "create", "one of many", "--description", "d")
		wg.Go(func() {
			if o := many.wait(); o.exit != 0 {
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

// TestABorrowedCommandIsRefused has agents use the command and the token of another
// session, which they can read, as all agents of a machine are one user. The relay
// goes by the process that asks.
func TestABorrowedCommandIsRefused(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	p, q := m.desk(), m.profile(profileQ).desk()
	lp, lq := p.attach(), q.attach()
	a, b, c := p.start(lp, "card1"), p.start(lp, "card2"), q.start(lq, "card1")
	create := []string{"create", "stolen", "--description", "d"}
	const refused = "not started from the session"
	commandOf := func(d *desk, run runs.Run) string { return d.environment(run)["LUNAR_BDD"] }

	for name, bdd := range map[string]string{"another run's": commandOf(p, b), "another profile's": commandOf(q, c)} {
		p.begin(a, "exec "+bdd+` "$@"`, "", create...).wait().want(t, name+" command", 1, "", refused)
	}
	// The token, taken to a directory of its own.
	p.begin(a, fmt.Sprintf(`umask 077; mkdir "$0.d" && cp '%s' "$0.d/" && exec '%s' bdd "$0.d" "$@"`,
		filepath.Join(p.l.Bdd, b.ID, "session.json"), os.Args[0]), "", create...).wait().want(t, "a copied token", 1, "", refused)
	// A pane of its own making in the tmux server that has the other's.
	p.begin(a, fmt.Sprintf(`tmux -S '%s' new-session -d "LUNAR_RELAY_TEST_MAIN=1 %s list >$0.o 2>&1; echo 1 >$0.done"`,
		p.l.TmuxSocket, commandOf(p, b)), "").wait().want(t, "a new pane", 0, "", "")
	made := &job{p, filepath.Join(p.home, fmt.Sprintf("job-%s-%d", a.ID, p.jobs.Load()))}
	made.read(".done")
	if out, _ := os.ReadFile(made.path + ".o"); !strings.Contains(string(out), refused) {
		t.Fatalf("from a new pane: %s", out)
	}
	// No session at all.
	cmd, result := p.prepare(b, create...)
	cmd.Run()
	result().want(t, "from outside", 1, "", refused)
	for _, d := range []*desk{p, q} {
		if out := d.here("list"); strings.Contains(out, "stolen") {
			t.Fatalf("a refused command ran:\n%s", out)
		}
	}

	// Each run's own command works and is recorded as that run's, also when the
	// shell that started it is gone.
	for _, run := range []runs.Run{a, b} {
		title := "by " + run.ID
		p.begin(run, `(sleep 0.3; bdd "$@") &`, "", "create", title, "--description", "d", "--json").wait()
		var cards string
		waitFor(t, "the card of a background command", 30*time.Second, func() bool {
			cards = p.here("list", "--json")
			return strings.Contains(cards, title)
		})
		var id string
		for line := range strings.Lines(p.here("list")) {
			if strings.Contains(line, title) {
				id = "lab-" + strings.FieldsFunc(line[strings.Index(line, "lab-")+4:], func(r rune) bool { return r == ' ' || r == '\t' })[0]
			}
		}
		if out := p.here("show", id); !strings.Contains(out, boardhost.Actor(run)) {
			t.Errorf("the card of %s is\n%s", run.ID, out)
		}
	}
	for i, l := range []*link{lp, lp, lq} {
		reply, err := l.stop([]runs.Run{a, b, c}[i], fmt.Sprintf("stop-%d", i))
		decode(t, reply, err)
	}
}
