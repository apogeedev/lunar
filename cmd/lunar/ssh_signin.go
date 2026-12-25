package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/onboarding"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/deploy"
	"github.com/apogeedev/lunar/internal/runtimes"
)

// # Signing in on SSH machines
//
// A sign-in runs the CLI on the machine, by its relay, and shows here what it
// asks for: a page to open in the browser of this computer, a code to type there,
// or a code or key to enter, which goes to the machine and nowhere else. The
// account of this computer is neither read nor changed, and never copied.
//
// It begins only when the user has confirmed the machine and method. It is bound
// to the page that asked, by a nonce, to the machine that was shown, and to one
// connection: if that is lost it is over, here and there. In the Mac app it also
// ends when the window shows another profile, as nobody could follow or cancel it
// then, while the provider's page could still complete it. However it ends, the
// machine is asked again who is signed in.
//
// Links, codes and what the user enters are kept in memory only, while they are
// of use, and are in no log or error text. The machine is not trusted with this
// computer's browser: what it sends is checked before it is shown.

var (
	ErrSignInNotFound = errors.New("unknown sign-in")
	// errSignInLost means that the machine did not take an answer.
	errSignInLost = errors.New("the sign-in lost its connection")
)

func signInErrorCode(err error) (int, string) {
	switch {
	case errors.Is(err, ErrSignInNotFound):
		return http.StatusNotFound, "signin_not_found"
	case errors.Is(err, errSignInLost):
		return http.StatusBadGateway, "connection_lost"
	}
	return 0, ""
}

// States of a sign-in.
const (
	signInConfirm   = "confirm" // waits for the user's agreement
	signInManual    = "manual"  // is only possible in a terminal
	signInRunning   = "running"
	signInDone      = "done"
	signInFailed    = "failed"
	signInCancelled = "cancelled"
	signInExpired   = "expired"
)

const (
	signInConfirmLasts = 10 * time.Minute
	// signInLasts is more than the relay gives a sign-in.
	signInLasts = 12 * time.Minute
	// signInCancelWait bounds telling the relay that a sign-in is over. If it is
	// not told, it notices by itself.
	signInCancelWait = 8 * time.Second
	maxSignIns       = 64
	keptSignIns      = 10 * time.Minute
)

// signInPoll is how often a relay is asked. Tests shorten it.
var signInPoll = time.Second

// sshSignIn changes under sshAccess.mu.
type sshSignIn struct {
	sshSignInView
	nonce  string
	remote deploy.Remote
	ended  time.Time

	cancel context.CancelFunc
	done   chan struct{} // closed when the machine was told, once confirmed
	wake   chan struct{} // asks the relay at once
	caller remote.Caller // while it takes answers
	turn   uint64        // grows with each answer, so that an older event is not shown again
}

// sshSignInView is what the page sees.
type sshSignInView struct {
	ID          string          `json:"id"`
	State       string          `json:"state"`
	Machine     board.MachineID `json:"machine"`
	Destination string          `json:"destination"`
	Canonical   *sshCanonical   `json:"canonical"`
	Runtime     string          `json:"runtime"`
	Name        string          `json:"name"`
	Action      string          `json:"action"`
	Label       string          `json:"label"`
	// Disclosure says which machine gets the account and what the user enters.
	Disclosure string    `json:"disclosure"`
	ExpiresAt  time.Time `json:"expiresAt,omitzero"` // of the confirmation
	// Event is what to do now, or how it ended.
	Event *sshSignInEvent `json:"event"`
	// Terminal is how to do it without Lunar.
	Terminal *sshTerminal `json:"terminal"`
	Problem  *sshProblem  `json:"problem"`
}

// sshSignInEvent is an onboarding.Event.
type sshSignInEvent struct {
	Question string                `json:"question,omitempty"`
	Kind     string                `json:"kind"`
	Choices  []remote.SignInChoice `json:"choices,omitempty"`
	Label    string                `json:"label,omitempty"`
	Masked   bool                  `json:"masked,omitempty"`
	Detail   string                `json:"detail,omitempty"`
	URL      string                `json:"url,omitempty"`
	Code     string                `json:"code,omitempty"`
	Reason   string                `json:"reason,omitempty"`
}

// sshTerminal is what to run in a terminal of this computer, and then in the
// shell that this gives on the machine.
type sshTerminal struct {
	Connect string `json:"connect"`
	Run     string `json:"run"`
}

func terminalOf(destination, command string, port int) *sshTerminal {
	if command == "" {
		return nil
	}
	connect := "ssh " + destination
	if port > 0 {
		// The browser here then reaches the CLI there.
		connect = fmt.Sprintf("ssh -L %d:localhost:%d %s", port, port, destination)
	}
	return &sshTerminal{connect, command}
}

func (f *sshSignIn) over() bool { return f.State != signInConfirm && f.State != signInRunning }

type sshSignInMethod struct {
	Action string `json:"action"`
	Label  string `json:"label"`
	// Terminal is set if the method works only there.
	Terminal *sshTerminal `json:"terminal"`
}

// sshSignInMethods are the ways to sign in to a runtime on a machine.
type sshSignInMethods struct {
	Machine     board.MachineID   `json:"machine"`
	Destination string            `json:"destination"`
	Canonical   *sshCanonical     `json:"canonical"`
	Runtime     string            `json:"runtime"`
	Name        string            `json:"name"`
	Disclosure  string            `json:"disclosure"`
	Methods     []sshSignInMethod `json:"methods"`
}

func disclosure(name, destination string, r deploy.Remote) string {
	return fmt.Sprintf("Lunar will sign in to %s on %s (%s@%s). Any code or key you enter is sent to that machine, and the account is stored there. The account on this computer is not used or changed.",
		name, destination, r.User, r.Host)
}

func runtimeName(id string) string {
	for _, sp := range runtimes.Registry() {
		if sp.ID == id {
			return sp.Name
		}
	}
	return ""
}

// SignInMethods contacts nothing.
func (s *sshAccess) SignInMethods(ctx context.Context, id board.MachineID, runtime string) (sshSignInMethods, error) {
	m, r, name, err := s.signInTarget(ctx, id, runtime)
	if err != nil {
		return sshSignInMethods{}, err
	}
	v := sshSignInMethods{Machine: id, Destination: m.Destination, Canonical: canonicalOf(r), Runtime: runtime, Name: name,
		Disclosure: disclosure(name, m.Destination, r)}
	for _, a := range onboarding.Actions() {
		if _, ok := onboarding.SignInAction(runtime, a.ID); !ok {
			continue
		}
		method := sshSignInMethod{Action: a.ID, Label: a.Label}
		if !onboarding.HeadlessAction(runtime, a.ID) {
			method.Terminal = terminalOf(m.Destination, a.Terminal, a.Callback)
		}
		v.Methods = append(v.Methods, method)
	}
	// Those that work from here come first.
	slices.SortStableFunc(v.Methods, func(a, b sshSignInMethod) int {
		switch {
		case a.Terminal == nil && b.Terminal != nil:
			return -1
		case a.Terminal != nil && b.Terminal == nil:
			return 1
		}
		return 0
	})
	return v, nil
}

func (s *sshAccess) signInTarget(ctx context.Context, id board.MachineID, runtime string) (board.RemoteMachine, deploy.Remote, string, error) {
	name := runtimeName(runtime)
	if name == "" {
		return board.RemoteMachine{}, deploy.Remote{}, "", onboarding.ErrUnknownAction
	}
	m, err := s.machine(ctx, id)
	if err != nil {
		return board.RemoteMachine{}, deploy.Remote{}, "", err
	}
	r, err := s.authorized(ctx, id)
	return m, r.Relay.Remote, name, err
}

// sshSignInStarted has what only the page that asked gets.
type sshSignInStarted struct {
	sshSignInView
	Nonce string `json:"nonce"`
}

// PrepareSignIn asks the user to agree to a sign-in. It contacts nothing.
func (s *sshAccess) PrepareSignIn(ctx context.Context, id board.MachineID, runtime, action string) (sshSignInStarted, error) {
	a, ok := onboarding.SignInAction(runtime, action)
	if !ok {
		return sshSignInStarted{}, onboarding.ErrUnknownAction
	}
	m, r, name, err := s.signInTarget(ctx, id, runtime)
	if err != nil {
		return sshSignInStarted{}, err
	}
	f := &sshSignIn{nonce: rand.Text(), remote: r, sshSignInView: sshSignInView{ID: rand.Text(), State: signInConfirm, Machine: id,
		Destination: m.Destination, Canonical: canonicalOf(r), Runtime: runtime, Name: name, Action: action, Label: a.Label,
		Disclosure: disclosure(name, m.Destination, r)}}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return sshSignInStarted{}, ErrClosing
	}
	if s.leftBy(ctx) {
		return sshSignInStarted{}, ErrStaleProfile
	}
	s.tidySignIns()
	for key, old := range s.signIns {
		if old.State == signInConfirm && old.Machine == id && old.Runtime == runtime {
			s.finishSignIn(old, signInCancelled, nil, nil)
		} else if len(s.signIns) >= maxSignIns && old.over() {
			delete(s.signIns, key)
		}
	}
	if len(s.signIns) >= maxSignIns {
		return sshSignInStarted{}, onboarding.ErrBusy
	}
	if onboarding.HeadlessAction(runtime, action) {
		f.ExpiresAt = s.now().Add(signInConfirmLasts)
	} else {
		s.finishSignIn(f, signInManual, nil, nil)
		f.Terminal = terminalOf(m.Destination, a.Terminal, a.Callback)
	}
	s.signIns[f.ID] = f
	return sshSignInStarted{f.sshSignInView, f.nonce}, nil
}

// finishSignIn ends a sign-in, and with it all that could be used to take part in
// it. s.mu is held.
func (s *sshAccess) finishSignIn(f *sshSignIn, state string, ev *sshSignInEvent, p *sshProblem) {
	f.State, f.Event, f.Problem, f.ended, f.caller, f.ExpiresAt = state, ev, p, s.now(), nil, time.Time{}
}

// tidySignIns expires and forgets. s.mu is held.
func (s *sshAccess) tidySignIns() {
	for id, f := range s.signIns {
		if f.State == signInConfirm && !s.now().Before(f.ExpiresAt) {
			s.finishSignIn(f, signInExpired, nil, nil)
		}
		if f.over() && s.now().Sub(f.ended) >= keptSignIns {
			delete(s.signIns, id)
		}
	}
}

// lookSignIn finds one, for the page that has its nonce. s.mu is held.
func (s *sshAccess) lookSignIn(id, nonce string) (*sshSignIn, error) {
	s.tidySignIns()
	f := s.signIns[id]
	if f == nil {
		return nil, ErrSignInNotFound
	}
	if subtle.ConstantTimeCompare([]byte(nonce), []byte(f.nonce)) != 1 {
		return nil, onboarding.ErrBadNonce
	}
	return f, nil
}

// SignIn reads a sign-in.
func (s *sshAccess) SignIn(id string) (sshSignInView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tidySignIns()
	f := s.signIns[id]
	if f == nil {
		return sshSignInView{}, ErrSignInNotFound
	}
	return f.sshSignInView, nil
}

// ConfirmSignIn begins what the user has agreed to. It takes the place of one of
// the same runtime on the machine, whose page may be gone.
func (s *sshAccess) ConfirmSignIn(ctx context.Context, id, nonce string) (sshSignInView, error) {
	s.admin.Lock() // not while the machine is removed or its consent changes
	defer s.admin.Unlock()
	s.mu.Lock()
	f, err := s.lookSignIn(id, nonce)
	if err != nil {
		s.mu.Unlock()
		return sshSignInView{}, err
	}
	machine, runtime := f.Machine, f.Runtime
	s.mu.Unlock()
	r, err := s.authorized(ctx, machine)
	if err != nil {
		return sshSignInView{}, err
	}
	confirmable := func() error {
		switch {
		case s.closed:
			return ErrClosing
		case s.leftBy(ctx):
			return ErrStaleProfile
		case f.State == signInExpired:
			return ErrSetupExpired
		case f.State != signInConfirm:
			return ErrSetupConfirm
		case r.Relay.Remote != f.remote:
			s.finishSignIn(f, signInExpired, nil, nil)
			return ErrIdentityChanged
		}
		return nil
	}
	s.mu.Lock()
	err = confirmable()
	s.mu.Unlock()
	if err != nil {
		return sshSignInView{}, err
	}
	s.endSignIns(func(o *sshSignIn) bool { return o != f && o.Machine == machine && o.Runtime == runtime })

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := confirmable(); err != nil {
		return sshSignInView{}, err
	}
	f.State, f.ExpiresAt = signInRunning, time.Time{}
	f.Event = &sshSignInEvent{Kind: string(onboarding.EventBrowser)} // nothing to do yet
	f.done, f.wake = make(chan struct{}), make(chan struct{}, 1)
	run, cancel := context.WithTimeout(s.ctx, signInLasts)
	f.cancel = cancel
	s.wg.Go(func() {
		defer cancel()
		s.runSignIn(run, f)
	})
	return f.sshSignInView, nil
}

// AnswerSignIn sends what the user entered to the machine that was shown.
func (s *sshAccess) AnswerSignIn(ctx context.Context, id, nonce, question, value string) error {
	s.mu.Lock()
	f, err := s.lookSignIn(id, nonce)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	caller, asked, turn := f.caller, f.Event, f.turn
	if f.State != signInRunning || caller == nil || value == "" || asked.Question != question ||
		asked.Kind != string(onboarding.EventInput) && asked.Kind != string(onboarding.EventChoice) {
		s.mu.Unlock()
		return onboarding.ErrNotExpecting
	}
	machine := f.Machine
	s.mu.Unlock()
	if r, err := s.authorized(ctx, machine); err != nil {
		return err
	} else if r.Relay.Remote != f.remote {
		return ErrIdentityChanged
	}
	err = remote.AnswerSignIn(ctx, caller, remote.SignInInput{Flow: id, Question: question, Value: value})
	var answer *remote.Error
	switch {
	case errors.As(err, &answer) && answer.Outcome == remote.NotApplied:
		return onboarding.ErrNotExpecting
	case err != nil:
		return errSignInLost // whatever it says stays out of the log
	}
	s.mu.Lock()
	if f.State == signInRunning && f.turn == turn {
		f.turn++
		f.Event = &sshSignInEvent{Kind: string(onboarding.EventBrowser)}
	}
	s.mu.Unlock()
	select {
	case f.wake <- struct{}{}:
	default:
	}
	return nil
}

// SignInPage returns the page that a sign-in asks the user to open.
func (s *sshAccess) SignInPage(id, nonce string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.lookSignIn(id, nonce)
	if err != nil {
		return "", err
	}
	if f.State != signInRunning || f.Event == nil || !onboarding.AcceptLink(f.Action, f.Event.URL) {
		return "", onboarding.ErrNotExpecting
	}
	return f.Event.URL, nil
}

// CancelSignIn ends a sign-in, there as well, and returns how it ended: one that
// succeeded just before is done.
func (s *sshAccess) CancelSignIn(id, nonce string) (sshSignInView, error) {
	s.mu.Lock()
	f, err := s.lookSignIn(id, nonce)
	s.mu.Unlock()
	if err != nil {
		return sshSignInView{}, err
	}
	s.endSignIns(func(o *sshSignIn) bool { return o == f })
	s.mu.Lock()
	defer s.mu.Unlock()
	return f.sshSignInView, nil
}

// endSignIns cancels those that match and waits until they are over.
func (s *sshAccess) endSignIns(match func(*sshSignIn) bool) {
	var wait []chan struct{}
	s.mu.Lock()
	for _, f := range s.signIns {
		switch {
		case !match(f) || f.over():
		case f.State == signInConfirm:
			s.finishSignIn(f, signInCancelled, nil, nil)
		default:
			f.cancel()
			wait = append(wait, f.done)
		}
	}
	s.mu.Unlock()
	for _, done := range wait {
		<-done
	}
}

// leftBy reports whether the request is of a page that was shown before the last
// switch, and was accepted just before it. s.mu is held.
func (s *sshAccess) leftBy(ctx context.Context) bool {
	p := pinOf(ctx)
	return p != nil && p.Binding.Generation <= s.left
}

// LeavePage cancels downloads and sign-ins up to the activation generation,
// which are all there are, and refuses later ones of those pages. It does not
// wait: each tells its machine, and has it checked again, in the background.
func (s *sshAccess) LeavePage(generation uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.left = max(s.left, generation)
	for _, cancel := range s.downloads {
		cancel()
	}
	for _, f := range s.signIns {
		switch f.State {
		case signInConfirm:
			s.finishSignIn(f, signInCancelled, nil, nil)
		case signInRunning:
			f.cancel()
			// A request under way gets neither the page nor an answer through.
			f.caller, f.Event = nil, &sshSignInEvent{Kind: string(onboarding.EventBrowser)}
			f.turn++
		}
	}
}

func (s *sshAccess) runSignIn(ctx context.Context, f *sshSignIn) {
	last, err := s.followSignIn(ctx, f)
	// Also after a failure: the CLI may have got further than it said.
	s.RuntimesChanged(f.Machine)
	check := func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, remote.ReadinessTimeout)
		defer cancel()
		// A failure is in what the page reads of the runtimes.
		_, _ = s.CheckRuntimes(ctx, f.Machine)
	}
	succeeded := err == nil && last.Kind == string(onboarding.EventSuccess)
	if succeeded {
		s.mu.Lock()
		f.Event = &sshSignInEvent{Kind: string(onboarding.EventBrowser)}
		s.mu.Unlock()
		check(ctx) // so that what the page reads next has the account
	}
	var p *sshProblem
	switch {
	case succeeded || errors.Is(ctx.Err(), context.Canceled):
	case err != nil:
		p = s.signInProblem(f.Machine, err)
	case last.Reason == onboarding.ReasonCancelled || last.Reason == onboarding.ReasonShutdown:
		// Not by the user, so the relay was stopped or heard nothing for a while.
		p = s.signInProblem(f.Machine, remote.ErrTransport)
	}
	s.mu.Lock()
	switch {
	case succeeded:
		s.finishSignIn(f, signInDone, &last.sshSignInEvent, nil)
	case errors.Is(ctx.Err(), context.Canceled):
		s.finishSignIn(f, signInCancelled, nil, nil)
	case p != nil:
		s.finishSignIn(f, signInFailed, nil, p)
	default:
		s.finishSignIn(f, signInFailed, &last.sshSignInEvent, nil)
		f.Terminal = terminalOf(f.Destination, last.command, last.port)
	}
	s.mu.Unlock()
	close(f.done)
	if !succeeded && s.ctx.Err() == nil {
		if err != nil && ctx.Err() == nil {
			// A check does not connect again right after a connection was lost.
			_, _ = s.manager.Refresh(s.ctx, s.key(f.Machine))
		}
		check(s.ctx)
	}
}

// followSignIn runs a sign-in to its end, over one connection. When it returns,
// the relay has been told that it is over, if it could be.
func (s *sshAccess) followSignIn(ctx context.Context, f *sshSignIn) (signInEvent, error) {
	lease, err := s.Lease(ctx, f.Machine)
	if err != nil {
		return signInEvent{}, err
	}
	defer lease.Release()
	// The connection is to the machine that the consent names now.
	if r, err := s.authorized(ctx, f.Machine); err != nil {
		return signInEvent{}, err
	} else if r.Relay.Remote != f.remote {
		return signInEvent{}, ErrIdentityChanged
	}
	caller, err := callerOf(lease.Link())
	if err != nil {
		return signInEvent{}, err
	}
	over := false
	defer func() {
		s.mu.Lock()
		f.caller = nil
		s.mu.Unlock()
		if !over {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), signInCancelWait)
			defer cancel()
			_ = remote.CancelSignIn(ctx, caller, f.ID)
		}
	}()
	now, err := remote.StartSignIn(ctx, caller, remote.SignInArgs{Flow: f.ID, Runtime: f.Runtime, Action: f.Action})
	turn := uint64(0)
	for {
		if err != nil {
			return signInEvent{}, err
		}
		ev, err := acceptSignIn(f.Runtime, f.Action, now)
		if err != nil {
			return signInEvent{}, err
		}
		if now.Done {
			over = true
			return ev, nil
		}
		s.mu.Lock()
		if f.turn == turn {
			f.Event, f.caller = &ev.sshSignInEvent, caller
		}
		s.mu.Unlock()
		select {
		case <-time.After(signInPoll):
		case <-f.wake:
		case <-lease.Link().Done():
			return signInEvent{}, remote.ErrTransport
		case <-ctx.Done():
			return signInEvent{}, ctx.Err()
		}
		s.mu.Lock()
		turn = f.turn
		s.mu.Unlock()
		now, err = remote.SignInStatus(ctx, caller, f.ID)
	}
}

// signInProblem explains why it is not known how a sign-in went, or why it did
// not begin.
func (s *sshAccess) signInProblem(id board.MachineID, err error) *sshProblem {
	var answer *remote.Error
	switch {
	case errors.Is(err, errSignInAnswer):
		return &sshProblem{Code: "signin_refused", Remedy: "open_terminal",
			Guidance: "The machine asked for something that Lunar does not pass on, such as a page that is not the provider’s. The sign-in was cancelled."}
	case errors.As(err, &answer) && answer.Code == remote.CodeUnsupportedOp:
		return &sshProblem{Code: "relay_outdated", Remedy: "finish_conversations",
			Guidance: "An older Lunar relay still runs conversations on this machine and cannot sign in. End them, then refresh."}
	case errors.As(err, &answer) && answer.Code == remote.CodeBusy:
		return &sshProblem{Code: "signin_busy", Remedy: "retry", Retry: true,
			Guidance: "An earlier sign-in is still ending on the machine. Try again in a minute."}
	case errors.As(err, &answer) && answer.Code == remote.CodeFailed:
		return &sshProblem{Code: "signin_failed", Remedy: "retry", Retry: true,
			Guidance: "The relay could not start the sign-in. Try again."}
	case errors.As(err, &answer), errors.Is(err, context.DeadlineExceeded), errors.Is(err, remote.ErrTransport), errors.Is(err, remote.ErrClosed), errors.Is(err, remote.ErrOutcomeUnknown):
		return &sshProblem{Code: "connection_lost", Remedy: "retry", Retry: true,
			Guidance: "The connection was lost, which cancels the sign-in. Try again."}
	case errors.Is(err, ErrIdentityChanged), errors.Is(err, ErrRelayConsent):
		return &sshProblem{Code: codeIdentityChanged, Remedy: "authorize",
			Guidance: "The destination no longer leads to the machine that the sign-in was confirmed for."}
	}
	return s.runtimesProblem(id, err) // connecting failed
}

// signInEvent is an event that has been checked.
type signInEvent struct {
	sshSignInEvent
	command string
	port    int
}

var (
	errSignInAnswer = errors.New("the machine sent a sign-in step that cannot be shown")

	reasonText  = regexp.MustCompile(`^[a-z_]{1,64}$`)
	commandText = regexp.MustCompile(`^(claude|codex|opencode)( [A-Za-z0-9@%+=:,./_-]+)+$`)
)

const (
	maxSignInChoices = 500
	maxSignInAnswer  = 512
	maxSignInURL     = 8 << 10
)

// acceptSignIn takes over what may be shown, and refuses the rest.
func acceptSignIn(runtime, action string, now remote.SignIn) (signInEvent, error) {
	in := now.Event
	out := signInEvent{sshSignInEvent: sshSignInEvent{Kind: in.Kind, Question: in.Question, Label: displayText(in.Label, 200), Detail: displayText(in.Detail, 600)}}
	kind := onboarding.EventKind(in.Kind)
	if ended := kind == onboarding.EventSuccess || kind == onboarding.EventFailure; ended != now.Done || len(in.Question) > 128 {
		return signInEvent{}, errSignInAnswer
	}
	switch kind {
	case onboarding.EventBrowser, onboarding.EventInput:
		if in.URL != "" && (len(in.URL) > maxSignInURL || !onboarding.AcceptLink(action, in.URL)) ||
			in.Code != "" && (in.URL == "" || !onboarding.AcceptCode(action, in.Code)) {
			return signInEvent{}, errSignInAnswer
		}
		out.URL, out.Code = in.URL, in.Code
		// Only OpenCode's providers ask for anything that is not a secret.
		out.Masked = kind == onboarding.EventInput && (in.Masked || runtime != "opencode")
	case onboarding.EventChoice:
		if len(in.Choices) == 0 || len(in.Choices) > maxSignInChoices {
			return signInEvent{}, errSignInAnswer
		}
		for _, ch := range in.Choices {
			if ch.Action == "" || len(ch.Action) > maxSignInAnswer {
				return signInEvent{}, errSignInAnswer
			}
			out.Choices = append(out.Choices, remote.SignInChoice{Action: ch.Action, Label: displayText(ch.Label, 200)})
		}
	case onboarding.EventFailure:
		if !reasonText.MatchString(in.Reason) {
			return signInEvent{}, errSignInAnswer
		}
		out.Reason = in.Reason
		// Other methods to offer, by this Lunar's own names for them.
		for _, ch := range in.Choices {
			if a, ok := onboarding.SignInAction(runtime, ch.Action); ok && onboarding.HeadlessAction(runtime, a.ID) {
				out.Choices = append(out.Choices, remote.SignInChoice{Action: a.ID, Label: a.Label})
			}
		}
		if len(in.Command) <= 300 && commandText.MatchString(in.Command) {
			out.command = in.Command
			if in.Port > 0 && in.Port < 1<<16 {
				out.port = in.Port
			}
		}
	case onboarding.EventSuccess:
	default:
		return signInEvent{}, errSignInAnswer
	}
	return out, nil
}

// displayText is s without what could change how it is displayed.
func displayText(s string, most int) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	if r := []rune(s); len(r) > most {
		s = string(r[:most-1]) + "…"
	}
	return s
}
