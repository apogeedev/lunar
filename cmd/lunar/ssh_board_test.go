package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/connmgr"
	"github.com/apogeedev/lunar/internal/remote/deploy"
	"github.com/apogeedev/lunar/internal/runs"
)

// boardRelays plays the relays of a lab: the far ends of real connections, made
// with what the deployer would connect with.
type boardRelays struct {
	t  *testing.T
	l  *sshLab
	mu sync.Mutex
	// latest is the relay's end of the last connection.
	latest *remote.Conn
}

func (b *boardRelays) connector(d *deploy.Deployer) connmgr.Connector {
	return connmgr.ConnectorFunc(func(ctx context.Context, t deploy.Target, g deploy.Grant, _ func(deploy.Stage)) (connmgr.Link, error) {
		near, far := net.Pipe()
		accepted := make(chan *remote.Conn, 1)
		others := (&labLink{lab: b.l, destination: t.Destination, home: b.l.home, done: make(chan struct{})}).Call
		go func() {
			c, err := remote.Accept(ctx, far, remote.Config{Identity: t.Identity, Instance: "relay1", Limits: remote.Limits{MaxFrame: remote.MaxFrameLimit},
				Handler: remote.HandlerFunc(func(ctx context.Context, c remote.Call) (remote.Reply, error) {
					switch c.Op {
					case remote.OpStatus:
						raw, err := json.Marshal(remote.Status{Instance: "relay1", Runs: []remote.RunStatus{}})
						return remote.Reply{Result: raw}, err
					case remote.OpOperation:
						// Lunar follows the runs that a test reserves. Their launches
						// stay under way, so that it neither sends nor ends them.
						return remote.Reply{Pending: true}, nil
					}
					return others(ctx, c)
				})})
			if err != nil {
				b.t.Error(err)
			}
			accepted <- c
		}()
		cfg := d.Config
		cfg.Identity, cfg.Handler = t.Identity, d.Serve(t, g.Remote)
		conn, err := remote.Dial(ctx, near, cfg)
		if err != nil {
			return nil, err
		}
		b.mu.Lock()
		b.latest = <-accepted
		b.mu.Unlock()
		return &connmgr.DeployLink{Session: &deploy.Session{Conn: conn}}, nil
	})
}

func (b *boardRelays) bdd(run runs.Run, operation string, args ...string) (remote.BoardResult, error) {
	b.mu.Lock()
	c := b.latest
	b.mu.Unlock()
	raw, _ := json.Marshal(remote.BoardArgs{Args: args})
	ref := run.Remote.Ref(run.ID)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	reply, err := c.Call(ctx, remote.Call{Op: remote.OpBoard, Operation: operation, Run: &ref, Args: raw})
	var r remote.BoardResult
	if err == nil {
		err = json.Unmarshal(reply.Result, &r)
	}
	return r, err
}

// sourceOf is the machine that the user agreed to as id.
func sourceOf(t *testing.T, app *application, id board.MachineID) runs.Source {
	t.Helper()
	r, ok, err := app.ssh.consent.Get(string(id))
	if err != nil || !ok {
		t.Fatalf("no consent: %v", err)
	}
	return runs.Source{Relay: remote.Identity{Installation: app.ssh.installation, Machine: string(id)}, Identity: r.Relay.Remote.ID()}
}

func wantNoAccess(t *testing.T, what string, err error) {
	t.Helper()
	var e *remote.Error
	if !errors.As(err, &e) || e.Code != remote.CodeNotAuthorized || e.Outcome != remote.NotApplied {
		t.Fatalf("%s: %v", what, err)
	}
}

// Agents on a machine reach the board only while its user trusts the machine with
// it, over the connections that Lunar itself makes.
func TestSSHAgentsUseTheBoardWhileTrusted(t *testing.T) {
	l := newSSHLab(t)
	relays := &boardRelays{t: t, l: l}
	opts := testOptions(t)
	opts.SSH = l.options()
	opts.SSH.Connector = relays.connector
	app := testApplication(t, t.TempDir(), opts)
	app.Start(t.Context())
	p := newSSHPage(t, app.Handler, "", app)

	// The relay is agreed to, the board is not.
	v := p.until(p.add("~/work/app").ID, setupConfirm)
	v = p.until(p.confirm(v, `"relay":true,"board":false`).ID, setupDone)
	target := *v.Target
	where := runs.RemoteTarget{Installation: app.ssh.installation, Machine: string(target.Machine),
		Identity: sourceOf(t, app, target.Machine).Identity, Target: string(target.ID), Label: "lab", Cwd: target.Path}
	reserve := func(card string) runs.Run {
		if l, err := app.ssh.PrepareLaunch(t.Context(), target.ID); err == nil {
			where.Trust = l.BoardTrust
		}
		run, err := app.Runs.ReserveRemote(t.Context(), runs.Spec{CardID: card, Runtime: "claude", Mode: "auto"}, where, "k", nil)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	run := reserve("card1")
	_, err := relays.bdd(run, "op1", "list")
	wantNoAccess(t, "without trust", err)

	authorize := func() {
		var v sshSetupView
		p.do("POST", "/api/ssh/machines/"+string(target.Machine)+"/authorize", "", http.StatusCreated, &v)
		v = p.until(v.ID, setupConfirm)
		p.until(p.confirm(v, `"board":true`).ID, setupDone)
	}
	authorize()
	_, err = relays.bdd(run, "op1b", "list")
	wantNoAccess(t, "started without trust", err)
	run = reserve("card1b")
	r, err := relays.bdd(run, "op2", "create", "from afar", "--description", "d")
	if err != nil || r.Exit != 0 {
		t.Fatalf("%+v, %v", r, err)
	}
	// What the relay keeps for the run is served as well.
	ref := run.Remote.Ref(run.ID)
	if !relays.latest.Peer().Has(remote.CapabilityBoardSync) {
		t.Fatal("Lunar does not announce the board's copies and notes")
	}
	reply, err := relays.latest.Call(t.Context(), remote.Call{Op: remote.OpBoardContext, Run: &ref})
	if err != nil || !strings.Contains(string(reply.Result), run.CardID) {
		t.Fatalf("%s, %v", reply.Result, err)
	}
	cards, err := app.Board.Search(t.Context(), "from afar")
	if err != nil || len(cards) != 1 {
		t.Fatalf("the board has %+v, %v", cards, err)
	}

	p.do("DELETE", "/api/ssh/machines/"+string(target.Machine)+"/trust", "", http.StatusOK, nil)
	_, err = relays.bdd(run, "op3", "list")
	wantNoAccess(t, "revoked", err)
	if err := p.launch(target.ID); !errors.Is(err, ErrBoardTrust) {
		t.Fatal(err)
	}
	// Nobody asks between these two.
	before := run
	authorize()
	run = reserve("card1c")
	p.do("DELETE", "/api/ssh/machines/"+string(target.Machine)+"/trust", "", http.StatusOK, nil)
	authorize()
	for _, old := range []runs.Run{before, run} {
		_, err = relays.bdd(old, "op4"+old.ID, "list")
		wantNoAccess(t, "trusted again", err)
	}
	run = reserve("card1d")
	if r, err := relays.bdd(run, "op4", "list"); err != nil || !strings.Contains(string(r.Stdout), "from afar") {
		t.Fatalf("trusted again: %+v, %v", r, err)
	}

	// A command waits for maintenance to end rather than write during it.
	resume, err := app.Pause(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := relays.bdd(run, "op5", "create", "held back", "--description", "d"); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("ran during maintenance: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	resume()
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// An abandoned run has no access, though the machine is trusted.
	if _, err := app.Runs.OrphanRemote(t.Context(), run.ID); err != nil {
		t.Fatal(err)
	}
	_, err = relays.bdd(run, "op6", "list")
	wantNoAccess(t, "orphaned", err)

	// A profile that closes ends the access with its connections.
	next := reserve("card2")
	if r, err := relays.bdd(next, "op7", "list"); err != nil || r.Exit != 0 {
		t.Fatalf("%+v, %v", r, err)
	}
	app.Cancel()
	var e *remote.Error
	if _, err := relays.bdd(next, "op8", "list"); !errors.As(err, &e) || e.Code != remote.CodeClosing || e.Outcome != remote.NotApplied {
		t.Fatalf("closing: %v", err)
	}
	if err := app.Stop(); err != nil {
		t.Fatal(err)
	}
	if _, err := relays.bdd(next, "op9", "list"); !errors.Is(err, remote.ErrClosed) {
		t.Fatalf("closed: %v", err)
	}
}

// The machine that a destination has come to lead to is trusted with the board, but
// not as a run of the one before, though both go by the same IDs.
func TestSSHAnotherMachineIsNotTheRun(t *testing.T) {
	l := newSSHLab(t)
	relays := &boardRelays{t: t, l: l}
	opts := testOptions(t)
	opts.SSH = l.options()
	opts.SSH.Connector = relays.connector
	app := testApplication(t, t.TempDir(), opts)
	app.Start(t.Context())
	p := newSSHPage(t, app.Handler, "", app)
	v := p.until(p.add("~/work/app").ID, setupConfirm)
	target := *p.until(p.confirm(v, `"relay":true,"board":true`).ID, setupDone).Target
	reserve := func(card string) runs.Run {
		l, err := app.ssh.PrepareLaunch(t.Context(), target.ID)
		if err != nil {
			t.Fatal(err)
		}
		run, err := app.Runs.ReserveRemote(t.Context(), runs.Spec{CardID: card, Runtime: "claude", Mode: "auto"},
			runs.RemoteTarget{Installation: app.ssh.installation, Machine: string(target.Machine),
				Identity: l.Identity, Target: string(target.ID), Label: "lab", Cwd: target.Path, Trust: l.BoardTrust}, "k", nil)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	leadTo := func(host string) {
		l.write("host", host)
		var v sshSetupView
		p.do("POST", "/api/ssh/machines/"+string(target.Machine)+"/authorize", "", http.StatusCreated, &v)
		p.confirm(p.until(v.ID, setupConfirm), `"relay":true,"board":true`)
	}
	first := reserve("card1")
	if r, err := relays.bdd(first, "op1", "list"); err != nil || r.Exit != 0 {
		t.Fatalf("%+v, %v", r, err)
	}
	before := sourceOf(t, app, target.Machine)

	leadTo("two.example")
	_, err := relays.bdd(first, "op2", "create", "from elsewhere", "--description", "d")
	wantNoAccess(t, "as a run of the machine before", err)
	if cards, err := app.Board.Search(t.Context(), "from elsewhere"); err != nil || len(cards) != 0 {
		t.Fatalf("the board has %+v, %v", cards, err)
	}
	if r, err := relays.bdd(reserve("card2"), "op3", "list"); err != nil || r.Exit != 0 {
		t.Fatalf("its own run: %+v, %v", r, err)
	}
	// A connection to the machine before that is still open here has no trust.
	if _, err := app.ssh.boardAccess(t.Context(), before); !errors.Is(err, ErrIdentityChanged) {
		t.Fatal(err)
	}

	// The first machine is trusted anew, so the run from before stays refused.
	leadTo("one.example")
	_, err = relays.bdd(first, "op4", "list")
	wantNoAccess(t, "back on its machine", err)
	if r, err := relays.bdd(reserve("card3"), "op5", "list"); err != nil || r.Exit != 0 {
		t.Fatalf("a new run there: %+v, %v", r, err)
	}
}

// Removing a machine takes its agents' access with it, also when it is saved
// again.
func TestSSHRemovedMachineHasNoBoardAccess(t *testing.T) {
	l := newSSHLab(t)
	opts := testOptions(t)
	opts.SSH = l.options()
	app := testApplication(t, t.TempDir(), opts)
	app.Start(t.Context())
	p := newSSHPage(t, app.Handler, "", app)
	v := p.until(p.add("~/work/app").ID, setupConfirm)
	v = p.until(p.confirm(v, `"relay":true,"board":true`).ID, setupDone)
	id := v.Target.Machine
	from := sourceOf(t, app, id)
	if _, err := app.ssh.boardAccess(t.Context(), from); err != nil {
		t.Fatal(err)
	}
	p.do("DELETE", "/api/ssh/machines/"+string(id), "", http.StatusNoContent, nil)
	if _, err := app.ssh.boardAccess(t.Context(), from); !errors.Is(err, board.ErrMachineNotFound) {
		t.Fatal(err)
	}
	v = p.until(p.add("~/work/app").ID, setupConfirm)
	p.until(p.confirm(v, `"relay":true,"board":false`).ID, setupDone)
	if _, err := app.ssh.boardAccess(t.Context(), from); !errors.Is(err, ErrBoardTrust) {
		t.Fatal(err)
	}
}
