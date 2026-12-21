package boardhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apogeedev/bdd"
	"github.com/apogeedev/bdd/cli"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

var here = runs.Source{Relay: remote.Identity{Installation: "i1", Machine: "m1"}, Identity: "r1"}

type lab struct {
	t       *testing.T
	root    string
	runs    *runs.Manager
	host    *Host
	mu      sync.Mutex
	trusted string // the trust that the user gives now, or none
	grants  int
	ops     int
}

func newLab(t *testing.T, change func(*Config)) *lab {
	t.Helper()
	l := &lab{t: t, root: t.TempDir()}
	l.trust()
	db, err := bdd.Init(t.Context(), bdd.InitOptions{DBPath: filepath.Join(mkdir(t, l.root, ".bdd"), "bdd.sqlite"), Prefix: "lab"})
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if l.runs, err = runs.Open(t.Context(), l.root, runs.Options{SocketDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.runs.Close() })
	cfg := Config{Workspace: l.root, Run: l.runs.Run, Notes: l.runs, Authorize: func(_ context.Context, from runs.Source) (string, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if from.Relay.Machine != here.Relay.Machine {
			return "", errors.New("another machine")
		}
		if l.trusted == "" {
			return "", errors.New("not trusted")
		}
		return l.trusted, nil
	}}
	if change != nil {
		change(&cfg)
	}
	l.host = New(cfg)
	t.Cleanup(l.host.Close)
	return l
}

// trust has the user trust the machine, anew each time.
func (l *lab) trust() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.grants++
	l.trusted = fmt.Sprint("trust", l.grants)
}

func (l *lab) revoke() {
	l.mu.Lock()
	l.trusted = ""
	l.mu.Unlock()
	if l.host != nil {
		l.host.Revoke(here.Relay.Machine)
	}
}

// restart is Lunar ending and starting again.
func (l *lab) restart() {
	l.t.Helper()
	l.host.Close()
	l.runs.Close()
	var err error
	if l.runs, err = runs.Open(l.t.Context(), l.root, runs.Options{SocketDir: l.t.TempDir()}); err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() { l.runs.Close() })
	cfg := l.host.cfg
	cfg.Run, cfg.Notes = l.runs.Run, l.runs
	l.host = New(cfg)
	l.t.Cleanup(l.host.Close)
}

func mkdir(t *testing.T, elem ...string) string {
	t.Helper()
	dir := filepath.Join(elem...)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func (l *lab) reserve(card string) runs.Run {
	l.t.Helper()
	run, err := l.runs.ReserveRemote(l.t.Context(), runs.Spec{CardID: card, Runtime: "claude", Mode: "auto"},
		runs.RemoteTarget{Installation: here.Relay.Installation, Machine: here.Relay.Machine, Identity: here.Identity, Target: "t1", Label: "lab", Cwd: "/work", Trust: l.trusted}, "k", nil)
	if err != nil {
		l.t.Fatal(err)
	}
	return run
}

func (l *lab) call(ref remote.RunRef, stdin string, args ...string) remote.Call {
	raw, err := json.Marshal(remote.BoardArgs{Args: args, Stdin: []byte(stdin)})
	if err != nil {
		l.t.Fatal(err)
	}
	l.ops++
	return remote.Call{Op: remote.OpBoard, Operation: "op" + strings.Repeat("x", l.ops), Run: &ref, Args: raw}
}

func (l *lab) serve(from runs.Source, call remote.Call) (remote.BoardResult, error) {
	reply, err := l.host.Handler(from).ServeCall(l.t.Context(), call)
	var r remote.BoardResult
	if err == nil {
		err = json.Unmarshal(reply.Result, &r)
	}
	return r, err
}

// do runs a command that must be allowed.
func (l *lab) do(run runs.Run, stdin string, args ...string) remote.BoardResult {
	l.t.Helper()
	r, err := l.serve(here, l.call(run.Remote.Ref(run.ID), stdin, args...))
	if err != nil {
		l.t.Fatalf("%q: %v", args, err)
	}
	return r
}

func (l *lab) refused(err error, code string, outcome remote.Outcome) {
	l.t.Helper()
	var e *remote.Error
	if !errors.As(err, &e) || e.Code != code || e.Outcome != outcome {
		l.t.Fatalf("%v; want %s (%s)", err, code, outcome)
	}
}

func (l *lab) cards() string {
	l.t.Helper()
	var out strings.Builder
	cli.Runner{Workspace: l.root, Actor: "test", Stdout: &out, Profile: cli.ProfileDelegated}.Run(l.t.Context(), []string{"list", "--all"})
	return out.String()
}

func TestOnlyALiveRunOfTheRelayMayUseTheBoard(t *testing.T) {
	l := newLab(t, nil)
	run, other := l.reserve("card1"), l.reserve("card2")
	ref := run.Remote.Ref(run.ID)
	create := []string{"create", "from afar", "--description", "d"}

	for name, from := range map[string]runs.Source{
		"profile":         {Relay: remote.Identity{Installation: "i2", Machine: "m1"}, Identity: "r1"},
		"machine":         {Relay: remote.Identity{Installation: "i1", Machine: "m2"}, Identity: "r1"},
		"another account": {Relay: here.Relay, Identity: "r2"},
		"not verified":    {Relay: here.Relay},
	} {
		_, err := l.serve(from, l.call(ref, "", create...))
		t.Log(name)
		l.refused(err, remote.CodeNotAuthorized, remote.NotApplied)
	}
	for _, bad := range []remote.RunRef{{Run: "nobody", Generation: 1}, {Run: run.ID, Generation: 2}} {
		_, err := l.serve(here, l.call(bad, "", create...))
		l.refused(err, remote.CodeNotAuthorized, remote.NotApplied)
	}
	noRun := l.call(ref, "", create...)
	noRun.Run = nil
	_, err := l.serve(here, noRun)
	l.refused(err, remote.CodeInvalidArgs, remote.NotApplied)
	launch := l.call(ref, "", create...)
	launch.Op = remote.OpLaunch
	_, err = l.serve(here, launch)
	l.refused(err, remote.CodeUnsupportedOp, remote.NotApplied)

	// The user takes the trust back, and gives it again: not to the old sessions.
	l.revoke()
	_, err = l.serve(here, l.call(ref, "", create...))
	l.refused(err, remote.CodeNotAuthorized, remote.NotApplied)
	l.trust()
	_, err = l.serve(here, l.call(ref, "", create...))
	l.refused(err, remote.CodeNotAuthorized, remote.NotApplied)
	run, other = l.reserve("card3"), l.reserve("card4")
	ref = run.Remote.Ref(run.ID)
	if out := l.cards(); strings.Contains(out, "from afar") {
		t.Fatalf("a refused command ran: %s", out)
	}
	if r := l.do(run, "", create...); r.Exit != 0 {
		t.Fatalf("%d %s", r.Exit, r.Stderr)
	}

	// The end of a run, whichever way, ends its access and no other's.
	if _, err := l.runs.OrphanRemote(t.Context(), run.ID); err != nil {
		t.Fatal(err)
	}
	_, err = l.serve(here, l.call(ref, "", "list"))
	l.refused(err, remote.CodeNotAuthorized, remote.NotApplied)
	st := remote.RunStatus{Run: other.Remote.Ref(other.ID), State: remote.RunReady, Operation: other.Remote.Operation}
	if _, err := l.runs.ObserveRemote(t.Context(), other.ID, "relay1", st); err != nil {
		t.Fatal(err)
	}
	if r := l.do(other, "", "list"); r.Exit != 0 || !strings.Contains(string(r.Stdout), "from afar") {
		t.Fatalf("%+v", r)
	}
	st.State = remote.RunEnded
	if _, err := l.runs.ObserveRemote(t.Context(), other.ID, "relay1", st); err != nil {
		t.Fatal(err)
	}
	_, err = l.serve(here, l.call(other.Remote.Ref(other.ID), "", "list"))
	l.refused(err, remote.CodeNotAuthorized, remote.NotApplied)
}

func TestDelegatedCommandsStayOnTheBoard(t *testing.T) {
	l := newLab(t, nil)
	run := l.reserve("card1")
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("private words"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BDD_ACTOR", "ambient")
	t.Setenv("BDD_WORKSPACE", t.TempDir())

	r := l.do(run, "", "create", "a card", "--description", "d", "--json")
	var card struct{ ID string }
	if r.Exit != 0 || json.Unmarshal(r.Stdout, &card) != nil || card.ID == "" {
		t.Fatalf("%d %s %s", r.Exit, r.Stdout, r.Stderr)
	}
	for _, args := range [][]string{
		{"list", "--workspace", t.TempDir()}, {"list", "-C", "/"}, {"list", "--actor=me"},
		{"init", t.TempDir()}, {"snapshot"}, {"restore", secret, "--force"},
		{"create", "x", "--description-file", secret},
		{"attachment", "add", card.ID, secret},
		{"config", "set", "hooks.enabled", "true"},
	} {
		r := l.do(run, "", args...)
		if r.Exit != cli.ExitUsage || len(r.Stdout) != 0 || len(r.Stderr) == 0 || strings.Contains(string(r.Stderr), "private words") {
			t.Errorf("%q: %d %s %s", args, r.Exit, r.Stdout, r.Stderr)
		}
	}
	if r := l.do(run, "", "show", "lab-none"); r.Exit != cli.ExitNotFound || len(r.Stderr) == 0 {
		t.Errorf("%d %s", r.Exit, r.Stderr)
	}
	if r := l.do(run, "line one\nline two\n", "note", card.ID, "--stdin"); r.Exit != 0 {
		t.Errorf("%d %s", r.Exit, r.Stderr)
	}
	data := "\x00\xff binary"
	r = l.do(run, data, "attachment", "add", card.ID, "-", "--filename", "f.bin", "--json")
	var att struct{ UUID string }
	if json.Unmarshal(r.Stdout, &att); r.Exit != 0 || att.UUID == "" {
		t.Fatalf("%d %s %s", r.Exit, r.Stdout, r.Stderr)
	}
	if r := l.do(run, "", "attachment", "show", att.UUID, "--data"); string(r.Stdout) != data {
		t.Errorf("attachment %q %s", r.Stdout, r.Stderr)
	}
	if out := string(l.do(run, "", "show", card.ID).Stdout); !strings.Contains(out, "line two") ||
		!strings.Contains(out, Actor(run)) || strings.Contains(out, "ambient") {
		t.Errorf("card:\n%s", out)
	}
	if r := l.do(run, "", "delete", card.ID, "--force"); r.Exit != 0 || strings.Contains(l.cards(), card.ID) {
		t.Errorf("delete: %d %s", r.Exit, r.Stderr)
	}
}

// A command that reads stdin, and whose call has none, is refused before it does
// anything, whichever it is. No other command is.
func TestInputIsAskedForOnlyWhenItIsRead(t *testing.T) {
	l := newLab(t, nil)
	run := l.reserve("card1")
	ref := run.Remote.Ref(run.ID)
	without := func(args ...string) (remote.BoardResult, error) {
		call := l.call(ref, "", args...)
		call.Args, _ = json.Marshal(remote.BoardArgs{Args: args})
		return l.serve(here, call)
	}
	var card struct{ ID string }
	r, err := without("create", "a card", "--description", "d", "--json")
	if err != nil || json.Unmarshal(r.Stdout, &card) != nil || r.Exit != 0 {
		t.Fatalf("%+v, %v", r, err)
	}
	if r, err := without("memory", "create", "old", "--key", "k"); err != nil || r.Exit != 0 {
		t.Fatalf("%+v, %v", r, err)
	}
	state := func() string {
		return l.cards() + string(l.do(run, "", "show", card.ID, "--json").Stdout) + string(l.do(run, "", "memory", "list", "--json").Stdout)
	}
	before := state()
	for _, args := range [][]string{
		{"note", card.ID, "--stdin"}, {"note", "--stdin=true", card.ID}, {"create", "x", "--type", "feature", "--stdin"},
		{"memory", "create", "--key", "new", "--stdin"}, {"memory", "update", "k", "--stdin"},
		{"attachment", "add", card.ID, "-", "--filename", "f"},
	} {
		_, err := without(args...)
		t.Log(args)
		l.refused(err, remote.CodeInputNeeded, remote.NotApplied)
	}
	if after := state(); after != before {
		t.Fatalf("from\n%s\nto\n%s", before, after)
	}
	for _, args := range [][]string{{"note", card.ID, "-"}, {"note", card.ID, "--", "--stdin"},
		{"note", card.ID, "inline", "--stdin=false"}, {"update", card.ID, "--title", "--stdin"}} {
		if r, err := without(args...); err != nil || r.Exit != 0 {
			t.Errorf("%q: %+v, %v", args, r, err)
		}
	}
}

func TestAnOperationRunsOnce(t *testing.T) {
	l := newLab(t, nil)
	run := l.reserve("card1")
	call := l.call(run.Remote.Ref(run.ID), "", "create", "only one", "--description", "d")
	var wg sync.WaitGroup
	var mu sync.Mutex
	ran := 0
	for range 6 {
		wg.Go(func() {
			_, err := l.serve(here, call)
			var e *remote.Error
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				ran++
			} else if !errors.As(err, &e) || e.Code != remote.CodeOperationReused || e.Outcome != remote.Unknown {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n := strings.Count(l.cards(), "only one"); ran != 1 || n != 1 {
		t.Fatalf("ran %d times, %d cards", ran, n)
	}
}

// Revoke and Close leave no command behind, also one that was waiting.
func TestRevokeAndCloseEndWaitingCommands(t *testing.T) {
	entered := make(chan struct{}, 8)
	l := newLab(t, func(c *Config) {
		c.Enter = func(ctx context.Context) (func(), error) {
			entered <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		}
	})
	run := l.reserve("card1")
	for _, end := range []func(){func() { l.host.Revoke(here.Relay.Machine) }, l.host.Close} {
		call := l.call(run.Remote.Ref(run.ID), "", "create", "late", "--description", "d")
		errs := make(chan error, 1)
		go func() { _, err := l.serve(here, call); errs <- err }()
		<-entered
		l.host.Revoke("m2") // another machine's
		select {
		case err := <-errs:
			t.Fatal(err)
		case <-time.After(20 * time.Millisecond):
		}
		end()
		l.refused(<-errs, remote.CodeBusy, remote.NotApplied)
	}
	_, err := l.serve(here, l.call(run.Remote.Ref(run.ID), "", "list"))
	l.refused(err, remote.CodeClosing, remote.NotApplied)
	if strings.Contains(l.cards(), "late") {
		t.Fatal("a cancelled command ran")
	}
}

func TestOutputIsBounded(t *testing.T) {
	o := &output{left: 5}
	out, errs := o.to(&o.stdout), o.to(&o.stderr)
	out.Write([]byte("abc"))
	errs.Write([]byte("de"))
	if o.over {
		t.Fatal("over at the limit")
	}
	if n, err := out.Write([]byte("f")); n != 1 || err != nil || !o.over || o.stdout.String() != "abc" {
		t.Fatalf("%d, %v, %+v", n, err, o)
	}
}
