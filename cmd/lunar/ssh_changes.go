package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/deploy"
	"github.com/apogeedev/lunar/internal/runtimes"
	"github.com/apogeedev/lunar/internal/toolsetup"
)

// # Changes to the tools of SSH machines
//
// Installing or updating tmux or a runtime on a machine is asked of its relay in
// two steps. The relay first plans, which changes nothing, and the page shows the
// plan. Only a confirmation of that plan, single use and soon expired, has the
// relay carry it out, if what it would do then is still the same. Nothing else
// starts a change: not a setup, a check, a launch or an upgrade of the relay.
//
// The relay goes on if the connection is lost or Lunar ends, and is then asked
// what became of it.

var (
	ErrUnknownTool    = errors.New("no such tool")
	ErrChangeNotFound = errors.New("unknown change")
	// ErrChangeBusy means that the tool is being changed on that machine.
	ErrChangeBusy    = errors.New("the tool is being changed")
	ErrChangeConfirm = errors.New("the change is not confirmed")
	ErrChangeExpired = errors.New("the plan has expired")
)

// sshChangeError is a plan that could not be made. The problem says why.
type sshChangeError struct{ problem *sshProblem }

func (e *sshChangeError) Error() string { return "plan a change: " + e.problem.Code }

func changeErrorCode(err error) (int, string) {
	switch {
	case errors.Is(err, ErrUnknownTool):
		return http.StatusBadRequest, "invalid_tool"
	case errors.Is(err, ErrChangeNotFound):
		return http.StatusNotFound, "change_not_found"
	case errors.Is(err, ErrChangeBusy):
		return http.StatusConflict, "change_in_progress"
	case errors.Is(err, ErrChangeConfirm):
		return http.StatusConflict, "confirmation_invalid"
	case errors.Is(err, ErrChangeExpired):
		return http.StatusConflict, "confirmation_expired"
	}
	return 0, ""
}

// States of a change.
const (
	changeConfirm = "confirm" // waits for the user
	changeManual  = "manual"  // is the user's to make, in a terminal
	changeCurrent = "current" // nothing to do
	changeRunning = "running"
	// changeDone: agents would get the tool, at a version that works.
	changeDone      = "done"
	changeFailed    = "failed"
	changeCancelled = "cancelled"
	changeExpired   = "expired"
)

const (
	planLasts = 10 * time.Minute
	// maxChanges bounds the changes kept, and keptChanges how long.
	maxChanges  = 64
	keptChanges = 10 * time.Minute
	// changeLasts is when Lunar stops asking what became of a change.
	changeLasts = toolsetup.Timeout + 15*time.Minute
)

// changePoll is how often a relay is asked. Tests shorten it.
var changePoll = 2 * time.Second

// sshChange changes under sshAccess.mu.
type sshChange struct {
	sshChangeView
	remote deploy.Remote
	token  string
	ended  time.Time
}

// sshChangeView is what the page sees.
type sshChangeView struct {
	ID          string          `json:"id"`
	State       string          `json:"state"`
	Machine     board.MachineID `json:"machine"`
	Destination string          `json:"destination"`
	Canonical   *sshCanonical   `json:"canonical"`
	// Plan is what the relay would do or did. Its digest is not of interest.
	Plan remote.SetupPlan `json:"plan"`
	// Guidance is for the user, in the state that the change is in.
	Guidance string `json:"guidance,omitempty"`
	// Confirm is set in the state confirm.
	Confirm *sshChangeConfirm `json:"confirm"`
	// Result is set once the relay carried the plan out, well or not.
	Result  *remote.SetupResult `json:"result"`
	Problem *sshProblem         `json:"problem"`
}

type sshChangeConfirm struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func (c *sshChange) over() bool { return c.State != changeConfirm && c.State != changeRunning }

// finishChange ends a change. s.mu is held.
func (s *sshAccess) finishChange(c *sshChange, state string, p *sshProblem) {
	c.State, c.Problem, c.Confirm, c.token, c.ended = state, p, nil, "", s.now()
}

// tidyChanges expires and forgets. s.mu is held.
func (s *sshAccess) tidyChanges() {
	for id, c := range s.changes {
		if c.State == changeConfirm && !s.now().Before(c.Confirm.ExpiresAt) {
			s.finishChange(c, changeExpired, nil)
		}
		if c.over() && s.now().Sub(c.ended) >= keptChanges {
			delete(s.changes, id)
		}
	}
}

// forgetChanges drops those of a machine that is removed. s.mu is held.
func (s *sshAccess) forgetChanges(id board.MachineID) {
	for key, c := range s.changes {
		if c.Machine == id {
			delete(s.changes, key)
		}
	}
}

// changing reports whether the tool is being changed. s.mu is held.
func (s *sshAccess) changing(id board.MachineID, tool string) bool {
	for _, c := range s.changes {
		if c.Machine == id && c.Plan.Tool == tool && c.State == changeRunning {
			return true
		}
	}
	return false
}

// PlanChange asks the machine how a tool can be installed or updated there. It
// takes the place of an earlier plan for it that was not confirmed.
func (s *sshAccess) PlanChange(ctx context.Context, id board.MachineID, tool string) (sshChangeView, error) {
	if !toolsetup.Known(tool) {
		return sshChangeView{}, ErrUnknownTool
	}
	r, err := s.authorized(ctx, id)
	if err != nil {
		return sshChangeView{}, err
	}
	m, err := s.machine(ctx, id)
	if err != nil {
		return sshChangeView{}, err
	}
	s.mu.Lock()
	busy := s.changing(id, tool)
	s.mu.Unlock()
	if busy {
		return sshChangeView{}, ErrChangeBusy
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	plan, err := func() (remote.SetupPlan, error) {
		lease, err := s.Lease(ctx, id)
		if err != nil {
			return remote.SetupPlan{}, err
		}
		defer lease.Release()
		caller, err := callerOf(lease.Link())
		if err != nil {
			return remote.SetupPlan{}, err
		}
		return remote.PlanSetup(ctx, caller, tool)
	}()
	switch {
	case s.ctx.Err() != nil:
		return sshChangeView{}, ErrClosing
	case ctx.Err() != nil:
		return sshChangeView{}, ctx.Err()
	case err != nil:
		return sshChangeView{}, &sshChangeError{s.runtimesProblem(id, err)}
	}
	// It may have been authorized for another machine meanwhile.
	if now, err := s.authorized(ctx, id); err != nil {
		return sshChangeView{}, err
	} else if now.Relay.Remote != r.Relay.Remote {
		return sshChangeView{}, ErrIdentityChanged
	}

	c := &sshChange{remote: r.Relay.Remote, sshChangeView: sshChangeView{ID: rand.Text(), Machine: id, Destination: m.Destination,
		Canonical: canonicalOf(r.Relay.Remote), Plan: plan}}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tidyChanges()
	if s.changing(id, tool) {
		return sshChangeView{}, ErrChangeBusy
	}
	for key, old := range s.changes {
		if old.Machine == id && old.Plan.Tool == tool && old.State == changeConfirm {
			s.finishChange(old, changeCancelled, nil)
		} else if len(s.changes) >= maxChanges && old.over() {
			delete(s.changes, key)
		}
	}
	if len(s.changes) >= maxChanges {
		return sshChangeView{}, ErrChangeBusy
	}
	switch {
	case plan.Automatic:
		c.State, c.token = changeConfirm, rand.Text()
		c.Confirm = &sshChangeConfirm{c.token, s.now().Add(planLasts)}
	case plan.Action == remote.SetupNone:
		s.finishChange(c, changeCurrent, nil)
	default:
		s.finishChange(c, changeManual, nil)
		c.Guidance = manualGuidance(plan)
	}
	s.changes[c.ID] = c
	return c.sshChangeView, nil
}

// Change reads a change.
func (s *sshAccess) Change(id string) (sshChangeView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tidyChanges()
	c := s.changes[id]
	if c == nil {
		return sshChangeView{}, ErrChangeNotFound
	}
	return c.sshChangeView, nil
}

// Changes lists those of a machine that are kept, for a page that was reloaded.
func (s *sshAccess) Changes(ctx context.Context, id board.MachineID) ([]sshChangeView, error) {
	if _, err := s.machine(ctx, id); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tidyChanges()
	out := []sshChangeView{}
	for _, c := range s.changes {
		if c.Machine == id {
			out = append(out, c.sshChangeView)
		}
	}
	slices.SortFunc(out, func(a, b sshChangeView) int {
		if a.Plan.Tool != b.Plan.Tool {
			if a.Plan.Tool < b.Plan.Tool {
				return -1
			}
			return 1
		}
		if a.ID < b.ID {
			return -1
		}
		return 1
	})
	return out, nil
}

// CancelChange declines a plan. One that is confirmed goes on.
func (s *sshAccess) CancelChange(id string) (sshChangeView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tidyChanges()
	c := s.changes[id]
	switch {
	case c == nil:
		return sshChangeView{}, ErrChangeNotFound
	case c.State == changeRunning:
		return sshChangeView{}, ErrChangeBusy
	case c.State == changeConfirm:
		s.finishChange(c, changeCancelled, nil)
	}
	return c.sshChangeView, nil
}

// ConfirmChange has the relay carry out the plan that the user has seen.
func (s *sshAccess) ConfirmChange(ctx context.Context, id, token string) (sshChangeView, error) {
	s.admin.Lock() // not while the machine is removed or its consent changes
	defer s.admin.Unlock()
	v, err := s.Change(id)
	if err != nil {
		return sshChangeView{}, err
	}
	r, err := s.authorized(ctx, v.Machine)
	if err != nil {
		return sshChangeView{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.changes[id]
	switch {
	case s.closed:
		return sshChangeView{}, ErrClosing
	case c == nil:
		return sshChangeView{}, ErrChangeNotFound
	case c.State == changeExpired:
		return sshChangeView{}, ErrChangeExpired
	case c.State != changeConfirm || subtle.ConstantTimeCompare([]byte(token), []byte(c.token)) != 1:
		return sshChangeView{}, ErrChangeConfirm
	case r.Relay.Remote != c.remote:
		s.finishChange(c, changeExpired, nil)
		return sshChangeView{}, ErrIdentityChanged
	case s.changing(c.Machine, c.Plan.Tool):
		return sshChangeView{}, ErrChangeBusy
	}
	c.State, c.Confirm, c.token = changeRunning, nil, ""
	s.wg.Go(func() { s.runChange(c) })
	return c.sshChangeView, nil
}

func (s *sshAccess) runChange(c *sshChange) {
	ctx, cancel := context.WithTimeout(s.ctx, changeLasts)
	defer cancel()
	result, err := s.applyChange(ctx, c)
	if s.ctx.Err() != nil {
		return // the relay goes on
	}
	s.RuntimesChanged(c.Machine)
	if err == nil {
		// So that what the page shows next is what agents get now.
		if _, err := s.CheckRuntimes(ctx, c.Machine); err != nil && s.ctx.Err() == nil {
			fmt.Fprintf(s.log, "lunar: check after a change: %v\n", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.finishChange(c, changeFailed, s.changeProblem(c.Machine, err))
		return
	}
	c.Result = &result
	switch result.Outcome {
	case remote.SetupChanged, remote.SetupCurrent:
		s.finishChange(c, changeDone, nil)
	default:
		s.finishChange(c, changeFailed, outcomeProblem(c.Plan, result.Outcome))
		c.Guidance = c.Problem.Guidance
	}
}

// applyChange sends the plan, and asks after it until the outcome is known.
func (s *sshAccess) applyChange(ctx context.Context, c *sshChange) (remote.SetupResult, error) {
	args, err := json.Marshal(remote.SetupApplyArgs{Tool: c.Plan.Tool, Digest: c.Plan.Digest})
	if err != nil {
		return remote.SetupResult{}, err
	}
	operation := "setup-" + c.ID
	call := remote.Call{Op: remote.OpSetupApply, Operation: operation, Args: args}
	sent := false
	for {
		reply, err := s.callChange(ctx, c, call, &sent)
		var answer *remote.Error
		switch {
		case err == nil && !reply.Pending:
			var out remote.SetupResult
			if err := json.Unmarshal(reply.Result, &out); err != nil {
				return out, fmt.Errorf("%s result: %w", remote.OpSetupApply, err)
			}
			return out, nil
		case !sent:
			return remote.SetupResult{}, err // nothing was started
		case errors.As(err, &answer) && (answer.Outcome == remote.NotApplied || answer.Outcome == remote.Failed):
			return remote.SetupResult{}, err
		case errors.Is(err, ErrIdentityChanged), errors.Is(err, ErrRelayConsent), errors.Is(err, board.ErrMachineNotFound):
			return remote.SetupResult{}, err
		}
		// At work, or the connection was lost: from now on only ask, so that a
		// change is never started later than the user expects.
		q, err := json.Marshal(remote.OperationArgs{Operation: operation})
		if err != nil {
			return remote.SetupResult{}, err
		}
		call = remote.Call{Op: remote.OpOperation, Args: q}
		select {
		case <-time.After(changePoll):
		case <-ctx.Done():
			return remote.SetupResult{}, ctx.Err()
		}
	}
}

func (s *sshAccess) callChange(ctx context.Context, c *sshChange, call remote.Call, sent *bool) (remote.Reply, error) {
	lease, err := s.Lease(ctx, c.Machine)
	if err != nil {
		return remote.Reply{}, err
	}
	defer lease.Release()
	// The connection is to the machine that the consent names now.
	if r, err := s.authorized(ctx, c.Machine); err != nil {
		return remote.Reply{}, err
	} else if r.Relay.Remote != c.remote {
		return remote.Reply{}, ErrIdentityChanged
	}
	caller, err := callerOf(lease.Link())
	if err != nil {
		return remote.Reply{}, err
	}
	*sent = true
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return caller.Call(ctx, call)
}

// changeProblem explains why it is not known that a plan was carried out.
func (s *sshAccess) changeProblem(id board.MachineID, err error) *sshProblem {
	var answer *remote.Error
	if errors.As(err, &answer) {
		switch answer.Code {
		case remote.CodePlanChanged, remote.CodeManual:
			return &sshProblem{Code: "plan_changed", Remedy: "plan_again",
				Guidance: "The machine has changed since the plan was made, so nothing was done. Review the new plan."}
		case remote.CodeBusy:
			return &sshProblem{Code: "change_busy", Remedy: "plan_again", Retry: true,
				Guidance: "This tool is being changed on the machine already, or its relay is being replaced. Nothing more was started. Try again in a few minutes."}
		case remote.CodeNotFound:
			return &sshProblem{Code: "connection_lost", Remedy: "plan_again", Retry: true,
				Guidance: "The connection was lost before the change began, so nothing was done. Try again."}
		}
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return &sshProblem{Code: "change_unknown", Remedy: "retry",
			Guidance: "Lunar could not find out what became of the change. Check the machine again."}
	case errors.Is(err, ErrIdentityChanged), errors.Is(err, ErrRelayConsent):
		return &sshProblem{Code: codeIdentityChanged, Remedy: "authorize",
			Guidance: "The destination no longer leads to the machine that the change was confirmed for."}
	}
	return s.runtimesProblem(id, err)
}

// outcomeProblem explains a plan that was carried out and did not help.
func outcomeProblem(p remote.SetupPlan, outcome string) *sshProblem {
	hint := ""
	if len(p.Commands) > 0 {
		hint = " To see why, run the commands shown in a terminal on the machine, then check again."
	}
	out := &sshProblem{Code: "change_" + outcome, Remedy: "fix_machine"}
	switch outcome {
	case remote.SetupStillOutdated:
		out.Guidance = p.Name + " is still older than " + p.Floor + ", which Lunar needs. Another copy may come first on the PATH, or its settings may hold the version back."
	case remote.SetupNotFound:
		out.Guidance = "The installer finished, but agents would not find " + p.Name + " on the machine." + hint
	case remote.SetupTimeout:
		out.Guidance = "Changing " + p.Name + " took too long and was stopped." + hint
	case remote.SetupInterrupted:
		out.Guidance, out.Remedy = "Changing "+p.Name+" was interrupted, as by a restart of the machine. Check the machine, then try again.", "plan_again"
	default:
		out.Code = "change_failed"
		out.Guidance = "Changing " + p.Name + " failed." + hint
	}
	return out
}

// manualGuidance says why a plan is left to the user, and what to do. The
// commands are in the plan.
func manualGuidance(p remote.SetupPlan) string {
	run := " Run the commands shown in a terminal on the machine, then check again."
	if len(p.Commands) == 0 {
		run = " Change it with the tool that installed it, then check again."
		if p.Action == remote.SetupInstall {
			run = " Install " + p.Name + " " + p.Floor + " or later in a terminal on the machine, then check again."
		}
	}
	switch p.Reason {
	case remote.SetupUnsupportedSystem:
		return "Lunar changes tools only on supported versions of Ubuntu and Debian." + run
	case remote.SetupNeedsRoot:
		return "This needs administrator rights, which Lunar does not ask for." + run
	case remote.SetupNoPermission:
		return "Your account on the machine cannot write to where " + p.Name + " belongs. Correct that, or ask whoever administers it." + run
	case remote.SetupMissingProgram:
		if p.Missing == "npm" || p.Missing == "node" {
			return p.Name + " was installed with npm, but agents would not find " + p.Missing + ". Install Node.js again." + run
		}
		return "The machine lacks " + p.Missing + ", which the installer needs." + run
	case remote.SetupPathTaken:
		return "A file that is not from " + p.Name + "’s installer is where it would go. Move it away, then check again."
	case remote.SetupReleaseTooOld:
		return fmt.Sprintf("The packages of %s have only tmux %s, and Lunar needs %s or later. Upgrade the system, or build a later tmux into ~/.local/bin, then check again.", p.System.Name, p.Target, runtimes.TmuxFloor)
	case remote.SetupInUse:
		return "Conversations are running in tmux on the machine. End them, then try again."
	}
	return p.Name + " was not installed by a method that Lunar operates." + run
}
