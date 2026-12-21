package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/connmgr"
	"github.com/apogeedev/lunar/internal/remote/consent"
	"github.com/apogeedev/lunar/internal/remote/deploy"
)

// # Runtimes of SSH machines
//
// What a machine has for running agents is asked of its relay, which looks in
// the environment that the agents get. This Mac's or this server's own runtimes
// say nothing about it and are never used in its place.
//
// The answer is kept for each machine, for the page to show. It is current while
// the connection it came over lasts and nothing has changed what it says. A
// launch does not go by it: CheckRuntime asks again.

var (
	// ErrToolNotReady means that the machine lacks a tool every run needs.
	ErrToolNotReady = errors.New("the machine is not set up to run agents")
	// ErrRuntimeNotReady means that the runtime cannot be started there now.
	ErrRuntimeNotReady = errors.New("the runtime is not ready on the machine")
	// ErrRuntimeChoice means that the runtime there does not offer the model or
	// effort.
	ErrRuntimeChoice = errors.New("the runtime on the machine does not offer that model or effort")
)

// sshNotReady says what keeps a launch from starting. It is an ErrToolNotReady
// or an ErrRuntimeNotReady.
type sshNotReady struct {
	kind   error
	ID     string // of the tool or runtime
	State  remote.ReadyState
	Reason string
}

func (e *sshNotReady) Error() string {
	s := fmt.Sprintf("%v: %s is %s", e.kind, e.ID, e.State)
	if e.Reason != "" {
		s += " (" + e.Reason + ")"
	}
	return s
}

func (e *sshNotReady) Unwrap() error { return e.kind }

// sshReadiness is what is known of one machine. It changes under sshAccess.mu.
type sshReadiness struct {
	// epoch grows whenever something may have changed on the machine. What was
	// found in an earlier one is shown and not current.
	epoch uint64

	found      *remote.Readiness
	foundEpoch uint64
	at         time.Time
	link       connmgr.Link
	remote     deploy.Remote // the machine that answered

	problem *sshProblem // of the last check, if it failed
	check   *sshCheck   // the last one begun
}

type sshCheck struct {
	epoch  uint64
	remote deploy.Remote
	cancel context.CancelFunc
	done   chan struct{}
}

func (c *sshCheck) running() bool {
	if c == nil {
		return false
	}
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

// sshRuntimesView is what the page sees.
type sshRuntimesView struct {
	Machine  board.MachineID `json:"machine"`
	Checking bool            `json:"checking"`
	// Current is false when the machine has to be checked again before what is
	// shown can be relied on.
	Current   bool      `json:"current"`
	CheckedAt time.Time `json:"checkedAt,omitzero"`
	// Found is null until a check has succeeded.
	Found   *remote.Readiness `json:"found"`
	Problem *sshProblem       `json:"problem"`
}

// Runtimes tells what is known of a machine. It contacts nothing.
func (s *sshAccess) Runtimes(ctx context.Context, id board.MachineID) (sshRuntimesView, error) {
	r, err := s.authorized(ctx, id)
	if err != nil {
		return sshRuntimesView{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewRuntimes(id, r), nil
}

// viewRuntimes leaves out what another machine answered that the destination led
// to before. s.mu is held.
func (s *sshAccess) viewRuntimes(id board.MachineID, r consent.Record) sshRuntimesView {
	v := sshRuntimesView{Machine: id}
	e := s.readiness[id]
	if e == nil {
		return v
	}
	if c := e.check; c != nil && c.remote == r.Relay.Remote {
		v.Checking, v.Problem = c.running(), e.problem
	}
	if e.found != nil && e.remote == r.Relay.Remote {
		v.Found, v.CheckedAt = e.found, e.at
		v.Current = e.foundEpoch == e.epoch && !linkEnded(e.link)
	}
	return v
}

func linkEnded(l connmgr.Link) bool {
	select {
	case <-l.Done():
		return true
	default:
		return false
	}
}

// authorized returns the consent of a machine on the list, which it also makes
// known to the connections.
func (s *sshAccess) authorized(ctx context.Context, id board.MachineID) (consent.Record, error) {
	m, err := s.machine(ctx, id)
	if err != nil {
		return consent.Record{}, err
	}
	r, ok, err := s.agreed(id, m.Destination)
	if err != nil {
		return consent.Record{}, err
	}
	if !ok {
		return consent.Record{}, ErrRelayConsent
	}
	if _, ok := s.manager.Snapshot(s.key(id)); !ok {
		// Another process of this data root may have saved the consent.
		if err := s.register(id, m.Destination); err != nil {
			return consent.Record{}, err
		}
	}
	return r, nil
}

// CheckRuntimes asks the machine now, connecting if needed. Callers at the same
// time share one check, unless something changed since it began. A failure is no
// error: the view has the problem, and what was found before.
func (s *sshAccess) CheckRuntimes(ctx context.Context, id board.MachineID) (sshRuntimesView, error) {
	for {
		r, err := s.authorized(ctx, id)
		if err != nil {
			return sshRuntimesView{}, err
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return sshRuntimesView{}, ErrClosing
		}
		e := s.readiness[id]
		if e == nil {
			e = &sshReadiness{}
			s.readiness[id] = e
		}
		c := e.check
		if !c.running() || c.epoch != e.epoch || c.remote != r.Relay.Remote {
			if c != nil {
				c.cancel()
			}
			c = s.startCheck(id, e, r.Relay.Remote)
		}
		s.mu.Unlock()

		select {
		case <-c.done:
		case <-ctx.Done():
			return sshRuntimesView{}, ctx.Err()
		case <-s.ctx.Done():
			return sshRuntimesView{}, ErrClosing
		}
		s.mu.Lock()
		if e.check == c && c.epoch == e.epoch && s.readiness[id] == e {
			v := s.viewRuntimes(id, r)
			s.mu.Unlock()
			return v, nil
		}
		// Overtaken: what it found may be out of date.
		s.mu.Unlock()
	}
}

// startCheck asks in the background, so that a caller who leaves does not take
// the answer from others. s.mu is held.
func (s *sshAccess) startCheck(id board.MachineID, e *sshReadiness, at deploy.Remote) *sshCheck {
	ctx, cancel := context.WithCancel(s.ctx)
	c := &sshCheck{epoch: e.epoch, remote: at, cancel: cancel, done: make(chan struct{})}
	e.check = c
	s.wg.Go(func() {
		defer cancel()
		found, link, err := s.askRuntimes(ctx, id)
		var problem *sshProblem
		if err != nil {
			problem = s.runtimesProblem(id, err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		defer close(c.done)
		if e.check != c {
			return
		}
		e.problem = problem
		if err == nil {
			e.found, e.foundEpoch, e.at, e.link, e.remote = &found, c.epoch, s.now(), link, at
		}
	})
	return c
}

func (s *sshAccess) askRuntimes(ctx context.Context, id board.MachineID) (remote.Readiness, connmgr.Link, error) {
	lease, err := s.Lease(ctx, id)
	if err != nil {
		return remote.Readiness{}, nil, err
	}
	defer lease.Release()
	caller, err := callerOf(lease.Link())
	if err != nil {
		return remote.Readiness{}, nil, err
	}
	found, err := remote.CheckReadiness(ctx, caller)
	return found, lease.Link(), err
}

func (s *sshAccess) runtimesProblem(id board.MachineID, err error) *sshProblem {
	if errors.Is(err, connmgr.ErrNeedsAction) || errors.Is(err, connmgr.ErrCoolingDown) {
		// Refused for what went wrong before.
		if snap, ok := s.manager.Snapshot(s.key(id)); ok && snap.Problem != nil {
			return newSSHProblem(*snap.Problem, snap.State == connmgr.Disconnected)
		}
	}
	var answer *remote.Error
	switch {
	case errors.As(err, &answer) && answer.Code == remote.CodeUnsupportedOp:
		return &sshProblem{Code: "relay_outdated", Remedy: "finish_conversations",
			Guidance: "An older Lunar relay still runs conversations on this machine and cannot check its runtimes. End them, then refresh."}
	case errors.As(err, &answer):
		return &sshProblem{Code: "check_failed", Guidance: "The relay could not check the machine. Try again.", Remedy: "retry", Retry: true}
	case errors.Is(err, context.DeadlineExceeded):
		return &sshProblem{Code: "check_timeout", Guidance: "The machine took too long to answer. Try again.", Remedy: "retry", Retry: true}
	case errors.Is(err, remote.ErrTransport), errors.Is(err, remote.ErrClosed):
		return &sshProblem{Code: "connection_lost", Guidance: "Try again.", Remedy: "retry", Retry: true}
	}
	return s.problem(err)
}

// RuntimesChanged says that something may have changed on the machine, such as an
// installation or a sign-in: what is known is no longer current, and a check at
// work is not enough.
func (s *sshAccess) RuntimesChanged(id board.MachineID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.readiness[id]; e != nil {
		e.epoch++
	}
}

// CheckRuntime asks the machine at the other end of lease whether a run with the
// runtime, model and effort can start there now. Call it before each launch, and
// send the launch over the same lease. It fails with a *sshNotReady, or an
// ErrRuntimeChoice. As for local runs, a model is refused only if the runtime's
// list was read and lacks it. An empty model is the runtime's default.
func (s *sshAccess) CheckRuntime(ctx context.Context, id board.MachineID, lease *connmgr.Lease, runtime, model, effort string) error {
	return s.checkRuntime(ctx, id, lease, runtime, model, effort, false)
}

func (s *sshAccess) checkRuntime(ctx context.Context, id board.MachineID, lease *connmgr.Lease, runtime, model, effort string, requireCatalog bool) error {
	caller, err := callerOf(lease.Link())
	if err != nil {
		return err
	}
	now, err := remote.CheckReadiness(ctx, caller, runtime)
	if err != nil {
		return err
	}
	s.compare(id, now)
	for _, t := range now.Tools {
		if t.State != remote.StateReady {
			return &sshNotReady{ErrToolNotReady, t.ID, t.State, t.Reason}
		}
	}
	i := slices.IndexFunc(now.Runtimes, func(r remote.RuntimeStatus) bool { return r.ID == runtime })
	if i < 0 {
		return &sshNotReady{ErrRuntimeNotReady, runtime, remote.StateUnsupported, remote.ReasonNotServed}
	}
	r := now.Runtimes[i]
	if r.State != remote.StateReady {
		return &sshNotReady{ErrRuntimeNotReady, r.ID, r.State, r.Reason}
	}
	if requireCatalog {
		if r.Models.State == remote.ModelsReady {
			for _, item := range r.Models.Items {
				if item.ID == model && (effort == "" || slices.Contains(item.Efforts, effort)) {
					return nil
				}
			}
		}
		return fmt.Errorf("%w: the machine must list the selected model and effort", ErrRuntimeChoice)
	}
	return offers(r.Models, model, effort)
}

func offers(models remote.RuntimeModels, model, effort string) error {
	if model == "" {
		if effort != "" {
			return fmt.Errorf("%w: an effort needs a model", ErrRuntimeChoice)
		}
		return nil
	}
	if models.State != remote.ModelsReady {
		return nil
	}
	for _, m := range models.Items {
		if m.ID != model && m.Resolved != model {
			continue
		}
		if effort != "" && !m.EffortsTruncated && !slices.Contains(m.Efforts, effort) {
			return fmt.Errorf("%w: effort %q of %s", ErrRuntimeChoice, effort, model)
		}
		return nil
	}
	if models.Truncated {
		return nil
	}
	return fmt.Errorf("%w: model %q", ErrRuntimeChoice, model)
}

// compare notes that what is shown of a machine no longer holds, if now says
// otherwise.
func (s *sshAccess) compare(id board.MachineID, now remote.Readiness) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.readiness[id]
	if e == nil || e.found == nil {
		return
	}
	same := reflect.DeepEqual(e.found.Tools, now.Tools)
	for _, r := range now.Runtimes {
		same = same && slices.ContainsFunc(e.found.Runtimes, func(old remote.RuntimeStatus) bool { return reflect.DeepEqual(old, r) })
	}
	if !same {
		e.epoch++
	}
}

// runtimeErrorCode is the answer to an error of CheckRuntime, or no code.
func runtimeErrorCode(err error) (int, string) {
	switch {
	case errors.Is(err, ErrToolNotReady):
		return http.StatusConflict, "tool_not_ready"
	case errors.Is(err, ErrRuntimeNotReady):
		return http.StatusConflict, "runtime_not_ready"
	case errors.Is(err, ErrRuntimeChoice):
		return http.StatusConflict, "model_not_offered"
	}
	return 0, ""
}
