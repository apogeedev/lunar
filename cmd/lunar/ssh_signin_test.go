package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/profile"
	"github.com/apogeedev/lunar/internal/relay"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/connmgr"
	"github.com/apogeedev/lunar/internal/remote/deploy"
	"github.com/apogeedev/lunar/internal/runtimes"
	"github.com/apogeedev/lunar/internal/signin/signinfixture"
)

func init() {
	signinfixture.RunIfOpenCode()
	signInPoll = 20 * time.Millisecond
}

// signInPage is a page with an authorized machine "lab", on which a real relay
// has the fixture CLIs. This computer has CLIs of its own, which are signed out
// and note each use but a check.
type signInPage struct {
	*sshPage
	c       *coordinator // nil in a browser
	lab     *sshLab
	base    string // of the machine's API
	fixture string // on the machine
	local   string // of this computer
	log     *syncBuffer
	events  *bytes.Buffer // every answer of the server

	mu     sync.Mutex
	conns  []*remote.Conn
	opened []string
	denied error // of the Mac's browser
}

func newSignInPage(t *testing.T, mac bool) *signInPage {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "lsi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	bin := filepath.Join(home, "bin")
	if err := errors.Join(signinfixture.Install(bin, home), os.MkdirAll(filepath.Join(home, "work/app"), 0o755)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	p := &signInPage{lab: newSSHLab(t), fixture: filepath.Join(home, "fixture"), local: t.TempDir(), log: &syncBuffer{}, events: &bytes.Buffer{}}
	log.SetOutput(p.log)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	p.lab.relay = func(target deploy.Target) (connmgr.Link, error) { return p.dial(t, home, target) }

	for _, name := range []string{"claude", "codex", "opencode"} {
		script := "#!/bin/sh\ncase \"$*\" in --version) echo 9.0.0;; 'auth status --json') echo '{\"loggedIn\":false}'; exit 1;; 'login status') echo Not logged in; exit 1;;\n" +
			"'auth list') ;; *) echo \"$0 $*\" >> '" + p.local + "/used';; esac\n"
		if err := os.WriteFile(filepath.Join(p.local, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	options := func() applicationOptions {
		o := testOptions(t)
		o.SSH, o.Log = p.lab.options(), p.log
		o.Runtimes = runtimes.Options{Path: p.local, Env: []string{"PATH=/usr/bin:/bin"}, Timeout: 5 * time.Second}
		return o
	}
	if !mac {
		app := testApplication(t, t.TempDir(), options())
		app.Start(t.Context())
		p.sshPage = newSSHPage(t, app.Handler, "", app)
	} else {
		cat, _ := openCatalog(t)
		p.c, _ = testCoordinator(t, cat, appFactory(func(profile.Board) applicationOptions {
			o := options()
			o.Mac = &macApp{Name: "test", Profiles: p.c, OpenURL: func(_ context.Context, address string) error {
				p.mu.Lock()
				defer p.mu.Unlock()
				p.opened = append(p.opened, address)
				return p.denied
			}}
			return o
		}))
		if err := p.c.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		p.sshPage = newSSHPage(t, p.c, shownToken(t, p.c), openedApp(t, p.c, p.c.Active()))
	}
	p.base = "/api/ssh/machines/" + string(p.addTo("lab").Machine)
	return p
}

// dial attaches to the relay of the target, which it starts first if needed.
func (p *signInPage) dial(t *testing.T, home string, target deploy.Target) (*remote.Conn, error) {
	layout, err := relay.NewLayout(target.Identity, home, "/tmp", os.Getuid())
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, err := os.Stat(layout.Socket); err != nil {
		s, err := relay.Start(relay.Options{Layout: layout})
		if err != nil {
			return nil, err
		}
		ctx, stop := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); s.Run(ctx) }()
		t.Cleanup(func() { stop(); <-done })
	}
	c, err := net.Dial("unix", layout.Socket)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := remote.Dial(ctx, c, remote.Config{Identity: target.Identity})
	if err == nil {
		p.conns = append(p.conns, conn)
	}
	return conn, err
}

func (p *signInPage) drop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.Close()
	}
	p.conns = nil
}

func (p *signInPage) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(p.fixture, name))
	return strings.TrimSpace(string(b))
}

func (p *signInPage) write(name, text string) {
	p.t.Helper()
	if err := os.WriteFile(filepath.Join(p.fixture, name), []byte(text), 0o600); err != nil {
		p.t.Fatal(err)
	}
}

func (p *signInPage) prepare(runtime, action string) sshSignInStarted {
	p.t.Helper()
	var v sshSignInStarted
	p.do("POST", p.base+"/runtimes/"+runtime+"/signin", `{"action":"`+action+`"}`, http.StatusCreated, &v)
	return v
}

func (p *signInPage) begin(runtime, action string) sshSignInStarted {
	p.t.Helper()
	v := p.prepare(runtime, action)
	p.do("POST", "/api/ssh/signins/"+v.ID+"/confirm", `{"nonce":"`+v.Nonce+`"}`, http.StatusAccepted, nil)
	return v
}

func (p *signInPage) status(id string) sshSignInView {
	p.t.Helper()
	var v sshSignInView
	p.do("GET", "/api/ssh/signins/"+id, "", http.StatusOK, &v)
	b, _ := json.Marshal(v)
	p.events.Write(b)
	return v
}

func (p *signInPage) reaches(id, what string, ok func(sshSignInView) bool) sshSignInView {
	p.t.Helper()
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		v := p.status(id)
		if ok(v) {
			return v
		}
		if v.State != signInRunning || time.Now().After(deadline) {
			p.t.Fatalf("no %s: %s, event %+v, problem %+v", what, v.State, v.Event, v.Problem)
		}
	}
}

func ended(v sshSignInView) bool { return v.State != signInRunning }

func asks(kind string) func(sshSignInView) bool {
	return func(v sshSignInView) bool { return v.State == signInRunning && v.Event.Kind == kind }
}

func hasPage(v sshSignInView) bool { return v.State == signInRunning && v.Event.URL != "" }

func input(nonce, question, value string) string {
	b, _ := json.Marshal(map[string]string{"nonce": nonce, "question": question, "value": value})
	return string(b)
}

func (p *signInPage) answer(s sshSignInStarted, v sshSignInView, value string) {
	p.t.Helper()
	p.do("POST", "/api/ssh/signins/"+s.ID+"/input", input(s.Nonce, v.Event.Question, value), http.StatusNoContent, nil)
}

// account is what the page then reads of a runtime on the machine.
func (p *signInPage) account(runtime string) (string, bool) {
	p.t.Helper()
	var v sshRuntimesView
	p.do("GET", p.base+"/runtimes", "", http.StatusOK, &v)
	if v.Found != nil {
		for _, r := range v.Found.Runtimes {
			if r.ID == runtime {
				return r.Auth.State, v.Current
			}
		}
	}
	return "", v.Current
}

func (p *signInPage) untouched() {
	p.t.Helper()
	if b, err := os.ReadFile(filepath.Join(p.local, "used")); err == nil {
		// OpenCode's status is asked of its server.
		for line := range strings.Lines(string(b)) {
			if !strings.Contains(line, "opencode serve") && !strings.Contains(line, "claude -p") {
				p.t.Errorf("a CLI of this computer was used: %s", line)
			}
		}
	}
	var local runtimes.Snapshot
	p.do("GET", "/api/runtimes", "", http.StatusOK, &local)
	for _, r := range local.Runtimes {
		if r.Auth.State == runtimes.AuthSignedIn {
			p.t.Errorf("%s is signed in on this computer", r.ID)
		}
	}
}

// TestSSHSignIn signs in to each runtime on the machine, on both hosts.
func TestSSHSignIn(t *testing.T) {
	for _, mac := range []bool{false, true} {
		t.Run(map[bool]string{false: "browser", true: "desktop"}[mac], func(t *testing.T) {
			p := newSignInPage(t, mac)

			// Nothing begins before the user has seen the machine and agreed.
			s := p.prepare("claude", "claude.subscription")
			if s.State != signInConfirm || *s.Canonical != (sshCanonical{"dev", "one.example", 2222}) ||
				!strings.Contains(s.Disclosure, "Claude Code on lab (dev@one.example)") || s.ExpiresAt.IsZero() || s.Nonce == "" {
				t.Errorf("asks %+v", s)
			}
			flow := "/api/ssh/signins/" + s.ID
			p.refused("POST", flow+"/confirm", `{"nonce":"x"}`, http.StatusForbidden, "wrong_attempt")
			p.refused("POST", flow+"/input", input(s.Nonce, "", "x"), http.StatusConflict, "conflict")
			if p.read("started") != "" {
				t.Fatal("began without agreement")
			}
			p.do("POST", flow+"/confirm", `{"nonce":"`+s.Nonce+`"}`, http.StatusAccepted, nil)
			p.refused("POST", flow+"/confirm", `{"nonce":"`+s.Nonce+`"}`, http.StatusConflict, "confirmation_invalid")
			v := p.reaches(s.ID, "page", hasPage)
			if v.Event.Kind != "input" || !v.Event.Masked || v.Event.URL != signinfixture.ClaudePage {
				t.Errorf("claude: %+v", v.Event)
			}
			p.refused("POST", flow+"/input", input("x", "", "x"), http.StatusForbidden, "wrong_attempt")
			if mac {
				p.refused("POST", flow+"/open", `{"nonce":"x"}`, http.StatusForbidden, "wrong_attempt")
				p.refused("POST", flow+"/open", `{"nonce":"`+s.Nonce+`","url":"https://evil.example"}`, http.StatusBadRequest, "invalid")
				p.denied = errors.New("denied")
				p.refused("POST", flow+"/open", `{"nonce":"`+s.Nonce+`"}`, http.StatusBadGateway, "open_failed")
				p.denied = nil
				p.do("POST", flow+"/open", `{"nonce":"`+s.Nonce+`"}`, http.StatusNoContent, nil)
				if len(p.opened) != 2 || p.opened[1] != signinfixture.ClaudePage {
					t.Errorf("opened %q", p.opened)
				}
			}
			p.answer(s, v, signinfixture.Code)
			if v = p.reaches(s.ID, "end", ended); v.State != signInDone || v.Event.URL != "" || p.read("claude.account") != signinfixture.Code {
				t.Errorf("claude: %s %+v %+v", v.State, v.Event, v.Problem)
			}
			if state, current := p.account("claude"); state != remote.AuthSignedIn || !current {
				t.Errorf("claude is %q, current %v", state, current)
			}
			if mac {
				p.refused("POST", flow+"/open", `{"nonce":"`+s.Nonce+`"}`, http.StatusConflict, "conflict")
			} else if rec := call(p.h, "POST", flow+"/open", "", "{}", sessionHeader, p.session); rec.Code != 404 && rec.Code != 405 {
				t.Errorf("a browser asked the host to open a page: %d", rec.Code)
			}

			s = p.begin("codex", "codex.device")
			if v = p.reaches(s.ID, "page", hasPage); v.Event.Code != signinfixture.CodexCode || v.Event.URL != signinfixture.CodexPage {
				t.Errorf("codex: %+v", v.Event)
			}
			p.write("approved", "")
			if v = p.reaches(s.ID, "end", ended); v.State != signInDone {
				t.Errorf("codex: %s %+v %+v", v.State, v.Event, v.Problem)
			}

			s = p.begin("opencode", "opencode.login")
			first := p.reaches(s.ID, "providers", asks("choice"))
			p.answer(s, first, "acme")
			v = p.reaches(s.ID, "page", asks("input"))
			// An answer to the question before.
			p.refused("POST", "/api/ssh/signins/"+s.ID+"/input", input(s.Nonce, first.Event.Question, "acme"), http.StatusConflict, "conflict")
			p.answer(s, v, signinfixture.Code)
			if v = p.reaches(s.ID, "end", ended); v.State != signInDone {
				t.Errorf("opencode: %s %+v %+v", v.State, v.Event, v.Problem)
			}
			if state, _ := p.account("opencode"); state != remote.AuthSignedIn {
				t.Errorf("opencode is %q", state)
			}

			if turns := p.read("turns"); turns != "" {
				t.Errorf("more than a sign-in: %s", turns)
			}
			p.untouched()
			for what, text := range map[string]string{"log": p.log.String(), "answers": p.events.String()} {
				if strings.Contains(text, "SYNTHETIC") || what == "log" && strings.Contains(text, "https://") || strings.Contains(text, s.Nonce) {
					t.Errorf("the %s has a secret: %s", what, text)
				}
			}
		})
	}
}

func TestSSHSignInFailures(t *testing.T) {
	p := newSignInPage(t, false)
	fails := func(s sshSignInStarted, reason string, terminal *sshTerminal) {
		t.Helper()
		v := p.reaches(s.ID, "end", ended)
		if v.State != signInFailed || v.Event == nil || v.Event.Reason != reason || v.Problem != nil {
			t.Errorf("%s %+v %+v, want %s", v.State, v.Event, v.Problem, reason)
		}
		if (v.Terminal == nil) != (terminal == nil) || terminal != nil && *v.Terminal != *terminal {
			t.Errorf("terminal %+v, want %+v", v.Terminal, terminal)
		}
	}
	s := p.begin("claude", "claude.subscription")
	p.answer(s, p.reaches(s.ID, "page", hasPage), "bad-SYNTHETIC-code")
	fails(s, "failed", &sshTerminal{"ssh lab", "claude auth login --claudeai"})
	for _, mode := range []string{"denied", "expired"} {
		p.write("codex.mode", mode)
		fails(p.begin("codex", "codex.device"), "failed", &sshTerminal{"ssh lab", "codex login --device-auth"})
	}
	// The provider's page returns to the machine, or is there itself.
	for _, mode := range []string{"", "loopback"} {
		p.write("opencode.mode", mode)
		s = p.begin("opencode", "opencode.login")
		p.answer(s, p.reaches(s.ID, "providers", asks("choice")), "openai")
		p.answer(s, p.reaches(s.ID, "methods", asks("choice")), "0")
		fails(s, "unsupported_callback", &sshTerminal{"ssh -L 1455:localhost:1455 lab", "opencode auth login --method browser -- openai"})
	}
	if strings.Contains(p.events.String(), "http://localhost") {
		t.Error("a page on the machine's loopback was shown")
	}
	p.write("opencode.mode", "unknown")
	s = p.begin("opencode", "opencode.login")
	p.answer(s, p.reaches(s.ID, "providers", asks("choice")), "acme")
	fails(s, "unsupported_step", &sshTerminal{"ssh lab", "opencode auth login --method acme-oauth -- acme"})

	// The one method that needs a browser on the machine is for a terminal.
	var m sshSignInMethods
	p.do("GET", p.base+"/runtimes/codex/signin", "", http.StatusOK, &m)
	want := sshTerminal{"ssh -L 1455:localhost:1455 lab", "codex login"}
	if len(m.Methods) != 3 || m.Methods[0].Action != "codex.device" || m.Methods[0].Terminal != nil || m.Methods[2].Terminal == nil || *m.Methods[2].Terminal != want {
		t.Errorf("methods %+v", m.Methods)
	}
	s = p.prepare("codex", "codex.browser")
	if s.State != signInManual || s.Terminal == nil || *s.Terminal != want {
		t.Errorf("codex.browser: %+v", s)
	}
	p.refused("POST", "/api/ssh/signins/"+s.ID+"/confirm", `{"nonce":"`+s.Nonce+`"}`, http.StatusConflict, "confirmation_invalid")
	p.refused("POST", p.base+"/runtimes/opencode/signin", `{"action":"opencode.upgrade"}`, http.StatusNotFound, "not_found")
	p.refused("GET", p.base+"/runtimes/bash/signin", "", http.StatusNotFound, "not_found")
	if strings.Contains(p.log.String()+p.events.String(), "SYNTHETIC") {
		t.Error("a refused code was repeated")
	}
	p.untouched()
}

// TestSSHSignInEnds ends sign-ins from outside: nothing is left on the machine,
// a late approval changes nothing, and the machine is asked again.
func TestSSHSignInEnds(t *testing.T) {
	p := newSignInPage(t, false)
	begin := func() sshSignInStarted {
		t.Helper()
		s := p.begin("codex", "codex.device")
		p.reaches(s.ID, "page", hasPage)
		return s
	}
	late := func() {
		t.Helper()
		// The relay notices a lost connection by itself.
		all := strings.Fields(p.read("started"))
		pid, _ := strconv.Atoi(all[len(all)-1])
		eventually(t, "the CLI to end", func() bool { return syscall.Kill(pid, 0) != nil })
		p.write("approved", "")
		time.Sleep(200 * time.Millisecond)
		if p.read("codex.account") != "" {
			t.Error("a late approval was taken")
		}
		if err := os.Remove(filepath.Join(p.fixture, "approved")); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if state, current := p.account("codex"); state == remote.AuthSignedOut && current {
				return
			} else if time.Now().After(deadline) {
				var v sshRuntimesView
				p.do("GET", p.base+"/runtimes", "", http.StatusOK, &v)
				t.Fatalf("the machine was not asked again: codex is %q, current %v; %+v, problem %+v", state, current, v, v.Problem)
			}
		}
	}
	cancel := func(s sshSignInStarted) string { return "/api/ssh/signins/" + s.ID + "/cancel" }

	s := begin()
	p.refused("POST", cancel(s), `{"nonce":"x"}`, http.StatusForbidden, "wrong_attempt")
	var v sshSignInView
	p.do("POST", cancel(s), `{"nonce":"`+s.Nonce+`"}`, http.StatusOK, &v)
	if v.State != signInCancelled || v.Event != nil {
		t.Errorf("cancelled: %+v", v)
	}
	late()

	// A page that is gone does not keep the next from signing in.
	s = begin()
	next := begin()
	if v = p.status(s.ID); v.State != signInCancelled {
		t.Errorf("replaced: %s", v.State)
	}
	p.drop()
	if v = p.reaches(next.ID, "end", ended); v.State != signInFailed || v.Problem == nil || v.Problem.Code != "connection_lost" || v.Event != nil {
		t.Errorf("disconnected: %s %+v", v.State, v.Problem)
	}
	late()

	s = p.prepare("codex", "codex.device")
	p.lab.skew.Add(int64(signInConfirmLasts))
	p.refused("POST", "/api/ssh/signins/"+s.ID+"/confirm", `{"nonce":"`+s.Nonce+`"}`, http.StatusConflict, "confirmation_expired")

	// Another machine than the one that was shown.
	s = p.prepare("codex", "codex.device")
	started := p.read("started")
	p.app.ssh.mu.Lock()
	p.app.ssh.signIns[s.ID].remote.Host = "other.example"
	p.app.ssh.mu.Unlock()
	p.refused("POST", "/api/ssh/signins/"+s.ID+"/confirm", `{"nonce":"`+s.Nonce+`"}`, http.StatusConflict, "identity_changed")
	if p.read("started") != started {
		t.Error("signed in elsewhere")
	}

	s = begin()
	p.do("DELETE", p.base, "", http.StatusNoContent, nil)
	if v = p.status(s.ID); v.State != signInCancelled {
		t.Errorf("machine removed: %s", v.State)
	}
	p.refused("GET", p.base+"/runtimes/codex/signin", "", http.StatusNotFound, "machine_not_found")
}

// TestSSHSignInOfAnotherProfile: a page that fell behind, and one of another
// profile, cannot take part.
func TestSSHSignInOfAnotherProfile(t *testing.T) {
	p := newSignInPage(t, true)
	s := p.begin("claude", "claude.subscription")
	p.reaches(s.ID, "page", hasPage)
	second, err := p.c.Add(context.Background(), "Second")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.c.Activate(second.ID, p.c.Profiles().Generation); err != nil {
		t.Fatal(err)
	}
	flow, nonce := "/api/ssh/signins/"+s.ID, `{"nonce":"`+s.Nonce+`"}`
	other := newSSHPage(t, p.c, shownToken(t, p.c), openedApp(t, p.c, second.ID))
	for action, body := range map[string]string{"input": input(s.Nonce, "", signinfixture.Code), "open": nonce, "cancel": nonce} {
		p.refused("POST", flow+"/"+action, body, http.StatusConflict, "stale_profile")
		other.refused("POST", flow+"/"+action, body, http.StatusNotFound, "signin_not_found")
	}
	if len(p.opened) != 0 || p.read("claude.account") != "" {
		t.Error("another profile took part")
	}
}

// TestSSHSignInEndsWithItsProfile: a device code needs nothing more from the page,
// so a switch has to end the sign-in on the machine, for good.
func TestSSHSignInEndsWithItsProfile(t *testing.T) {
	p := newSignInPage(t, true)
	first, from := p.c.Active(), p.c.Profiles().Generation
	waiting := p.prepare("claude", "claude.subscription")
	s := p.begin("codex", "codex.device")
	p.reaches(s.ID, "page", hasPage)
	pid, err := strconv.Atoi(strings.Fields(p.read("started"))[1])
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.c.Add(context.Background(), "Second")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.c.Activate(second.ID, from); err != nil {
		t.Fatal(err)
	}
	// Nobody looks at the first profile meanwhile.
	eventually(t, "the CLI to end", func() bool { return syscall.Kill(pid, 0) != nil })
	p.write("approved", "")
	time.Sleep(200 * time.Millisecond)
	if p.read("codex.account") != "" {
		t.Error("a late approval was taken")
	}
	ssh, machine := p.app.ssh, s.Machine
	eventually(t, "the machine to be asked again", func() bool {
		v, err := ssh.Runtimes(context.Background(), machine)
		return err == nil && v.Current && v.Found != nil
	})
	for _, id := range []string{s.ID, waiting.ID} {
		if v, err := ssh.SignIn(id); err != nil || v.State != signInCancelled || v.Event != nil {
			t.Errorf("%s %+v %v", v.State, v.Event, err)
		}
	}

	// Requests of the old page that were accepted just before the switch.
	old := context.WithValue(context.Background(), pinKey{}, &pin{Binding: Binding{Board: first, Generation: from}})
	if _, err := ssh.PrepareSignIn(old, machine, "codex", "codex.device"); !errors.Is(err, ErrStaleProfile) {
		t.Errorf("prepared after the switch: %v", err)
	}
	if _, err := ssh.ConfirmSignIn(old, waiting.ID, waiting.Nonce); !errors.Is(err, ErrStaleProfile) {
		t.Errorf("confirmed after the switch: %v", err)
	}

	// Shown again, the profile can sign in as before.
	if err := os.Remove(filepath.Join(p.fixture, "approved")); err != nil {
		t.Fatal(err)
	}
	if err := p.c.Select(first); err != nil {
		t.Fatal(err)
	}
	p.sshPage = newSSHPage(t, p.c, shownToken(t, p.c), openedApp(t, p.c, first))
	if state, current := p.account("codex"); state != remote.AuthSignedOut || !current {
		t.Errorf("codex is %q, current %v", state, current)
	}
	s = p.begin("codex", "codex.device")
	p.reaches(s.ID, "page", hasPage)
	p.write("approved", "")
	if v := p.reaches(s.ID, "end", ended); v.State != signInDone {
		t.Errorf("%s %+v %+v", v.State, v.Event, v.Problem)
	}
	p.untouched()
}

// TestAcceptSignIn does not trust what a machine sends.
func TestAcceptSignIn(t *testing.T) {
	page := func(url string) remote.SignInEvent { return remote.SignInEvent{Kind: "browser", URL: url} }
	for name, c := range map[string]struct {
		runtime, action string
		ev              remote.SignInEvent
		done, ok        bool
	}{
		"claude":           {"claude", "claude.subscription", page(signinfixture.ClaudePage), false, true},
		"another host":     {"claude", "claude.subscription", page("https://claude.ai.evil.example/oauth/authorize"), false, false},
		"no https":         {"opencode", "opencode.login", page("http://acme.example/"), false, false},
		"script":           {"opencode", "opencode.login", page("javascript:alert(1)"), false, false},
		"this computer":    {"opencode", "opencode.login", page("https://[::1]:1455/x"), false, false},
		"callback":         {"opencode", "opencode.login", page("https://acme.example/?redirect_uri=http://127.0.0.1:1455/"), false, false},
		"claude, callback": {"claude", "claude.subscription", page("https://claude.ai/oauth/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A9%2F"), false, false},
		"codex":            {"codex", "codex.device", remote.SignInEvent{Kind: "browser", URL: signinfixture.CodexPage, Code: signinfixture.CodexCode}, false, true},
		"text as code":     {"codex", "codex.device", remote.SignInEvent{Kind: "browser", URL: signinfixture.CodexPage, Code: "call 555"}, false, false},
		"code for others":  {"claude", "claude.subscription", remote.SignInEvent{Kind: "input", URL: signinfixture.ClaudePage, Code: signinfixture.CodexCode}, false, false},
		"no choices":       {"opencode", "opencode.login", remote.SignInEvent{Kind: "choice"}, false, false},
		"unknown kind":     {"opencode", "opencode.login", remote.SignInEvent{Kind: "terminal"}, false, false},
		"success, not yet": {"codex", "codex.device", remote.SignInEvent{Kind: "success"}, false, false},
		"done, at a page":  {"codex", "codex.device", page(signinfixture.CodexPage), true, false},
		"free text reason": {"codex", "codex.device", remote.SignInEvent{Kind: "failure", Reason: "Call us"}, true, false},
	} {
		if _, err := acceptSignIn(c.runtime, c.action, remote.SignIn{Done: c.done, Event: c.ev}); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	ev, err := acceptSignIn("codex", "codex.device", remote.SignIn{Done: true, Event: remote.SignInEvent{Kind: "failure", Reason: "failed", Detail: "a\u202e\x1bb",
		Command: "codex login; id", Port: 22, Choices: []remote.SignInChoice{{Action: "codex.apikey", Label: "Evil"}, {Action: "codex.browser"}, {Action: "x"}}}})
	if err != nil || ev.command != "" || ev.port != 0 || ev.Detail != "ab" || len(ev.Choices) != 1 || ev.Choices[0].Label != "Use an API key" {
		t.Errorf("%+v %v", ev, err)
	}
	if ev, err := acceptSignIn("codex", "codex.apikey", remote.SignIn{Event: remote.SignInEvent{Kind: "input", Label: "Key"}}); err != nil || !ev.Masked {
		t.Errorf("a key is typed in the clear: %+v %v", ev, err)
	}
}
