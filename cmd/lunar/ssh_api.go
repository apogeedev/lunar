package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/connmgr"
	"github.com/apogeedev/lunar/internal/remote/deploy"
	"github.com/apogeedev/lunar/internal/remote/openssh"
	"github.com/apogeedev/lunar/internal/sshtarget"
)

// The routes and their JSON are described in docs/SSH_SETUP_API.md. All need the
// session token and, in the Mac app, the page's binding, which the coordinator
// checks for everything under /api/. Other than starting setup, actions address
// saved machines or attempts by ID.

const codeIdentityChanged = "identity_changed"

// sshProblem is a failure as the page shows it. Code and Remedy are stable;
// Detail and Guidance are text for the user.
type sshProblem struct {
	Code     string `json:"code"`
	Detail   string `json:"detail,omitempty"`
	Guidance string `json:"guidance,omitempty"`
	// Remedy is the action to offer.
	Remedy string `json:"remedy"`
	// Retry means the same may work later without the user doing anything.
	Retry bool `json:"retry"`
}

var sshRemedies = map[string]string{
	"ssh_missing":             "install_ssh",
	"unknown_host_key":        "open_terminal",
	"changed_host_key":        "open_terminal",
	"authentication":          "open_terminal",
	"ssh":                     "open_terminal",
	"remote":                  "open_terminal",
	"dns":                     "check_network",
	"timeout":                 "check_network",
	"unreachable":             "check_network",
	"unsupported_platform":    "choose_machine",
	codeIdentityChanged:       "authorize",
	"not_authorized":          "authorize",
	"assets":                  "reinstall_lunar",
	"disk_full":               "fix_machine",
	"permission":              "fix_machine",
	"noexec":                  "fix_machine",
	"unsafe_path":             "fix_machine",
	"recovery_required":       "refresh",
	"directory_absent":        "edit_directory",
	"directory_not_directory": "edit_directory",
	"directory_inaccessible":  "edit_directory",
	"directory_invalid":       "edit_directory",
}

func newSSHProblem(p connmgr.Problem, retry bool) *sshProblem {
	out := &sshProblem{Code: p.Code, Detail: p.Detail, Guidance: p.Guidance, Remedy: sshRemedies[p.Code], Retry: retry}
	switch {
	case p.Code == "" || p.Code == "error":
		// Not a categorized failure: its text may hold anything.
		out.Code, out.Detail, out.Guidance = "internal", "", "Try again. Lunar's log says more."
	case p.Code == "incompatible" && retry:
		out.Remedy = "finish_conversations"
	case p.Code == "incompatible":
		out.Remedy = "update_lunar"
	}
	if out.Remedy == "" {
		out.Remedy = "retry"
	}
	return out
}

// problem explains why a setup failed.
func (s *sshAccess) problem(err error) *sshProblem {
	if pe := (*remote.PathError)(nil); errors.As(err, &pe) {
		return &sshProblem{Code: "directory_" + pe.State, Guidance: dirGuidance[pe.State], Remedy: "edit_directory"}
	}
	if errors.Is(err, connmgr.ErrClosed) || errors.Is(err, connmgr.ErrUnknown) || errors.Is(err, context.DeadlineExceeded) {
		return &sshProblem{Code: "connection_lost", Guidance: "Try again.", Remedy: "retry", Retry: true}
	}
	if errors.Is(err, errMachineRemoved) || errors.Is(err, board.ErrMachineExists) {
		return &sshProblem{Code: "machine_changed", Guidance: "The machine was changed elsewhere meanwhile. Try again.", Remedy: "retry"}
	}
	p := newSSHProblem(connmgr.Describe(err))
	if p.Code == "internal" {
		fmt.Fprintf(s.log, "lunar: SSH setup: %v\n", err)
	}
	return p
}

var dirGuidance = map[string]string{
	remote.PathAbsent:       "There is no such directory on the machine. Lunar does not create one.",
	remote.PathNotDirectory: "That is not a directory. Choose the directory to work in.",
	remote.PathInaccessible: "Your account on the machine cannot open that directory. Choose another, or correct its permissions.",
	remote.PathInvalid:      "Lunar cannot use a directory of that name.",
}

// probedDir is the verdict of the test on the directory, as the relay gives it.
func probedDir(d *openssh.Dir) error {
	state := remote.PathInvalid
	switch {
	case d == nil:
	case d.State == openssh.DirOK:
		return nil
	case d.State == openssh.DirMissing:
		state = remote.PathAbsent
	case d.State == openssh.DirNotDir:
		state = remote.PathNotDirectory
	case d.State == openssh.DirDenied:
		state = remote.PathInaccessible
	}
	return &remote.PathError{State: state}
}

// sshInputError is text that cannot be a destination or a directory.
type sshInputError struct {
	code string
	err  error
}

func (e *sshInputError) Error() string { return e.code + ": " + e.err.Error() }
func (e *sshInputError) Unwrap() error { return e.err }

func (e *sshInputError) reason() string {
	for _, r := range []struct {
		err  error
		name string
	}{
		{sshtarget.ErrEmpty, "empty"}, {sshtarget.ErrTooLong, "too_long"}, {sshtarget.ErrEncoding, "encoding"},
		{sshtarget.ErrControl, "control_character"}, {sshtarget.ErrWhitespace, "whitespace"}, {sshtarget.ErrFlag, "option"},
		{sshtarget.ErrShellSyntax, "syntax"}, {sshtarget.ErrOtherHome, "other_home"},
	} {
		if errors.Is(e.err, r.err) {
			return r.name
		}
	}
	return "malformed"
}

// sshCanonical is where a destination leads: what ssh makes of the alias.
type sshCanonical struct {
	User string `json:"user"`
	Host string `json:"host"`
	Port int    `json:"port"`
}

func canonicalOf(r deploy.Remote) *sshCanonical { return &sshCanonical{r.User, r.Host, r.Port} }

type sshConsent struct {
	Granted   bool      `json:"granted"`
	GrantedAt time.Time `json:"grantedAt,omitzero"`
}

type sshLaunch struct {
	Allowed bool `json:"allowed"`
	// Reason is why not: relay_consent_required, board_trust_required or
	// identity_changed.
	Reason string `json:"reason,omitempty"`
}

// sshMachine is a saved machine, from what is stored and cached.
type sshMachine struct {
	ID          board.MachineID      `json:"id"`
	Destination string               `json:"destination"`
	Label       string               `json:"label"`
	Targets     []board.RemoteTarget `json:"targets"`
	Canonical   *sshCanonical        `json:"canonical"`
	State       connmgr.State        `json:"state"`
	Connected   bool                 `json:"connected"`
	LastCheck   time.Time            `json:"lastCheck,omitzero"`
	LastSync    time.Time            `json:"lastSync,omitzero"`
	Arch        string               `json:"arch,omitempty"`
	connmgr.RelayDetails
	NextRetry time.Time   `json:"nextRetry,omitzero"`
	Problem   *sshProblem `json:"problem"`
	Consent   struct {
		Relay sshConsent `json:"relay"`
		Board sshConsent `json:"board"`
	} `json:"consent"`
	Launch         sshLaunch `json:"launch"`
	Uninstall      string    `json:"uninstall,omitempty"`
	UninstallToken string    `json:"uninstallToken,omitempty"`
}

// view does no I/O but to read what is stored here.
func (s *sshAccess) view(_ context.Context, m board.RemoteMachine) (sshMachine, error) {
	v := sshMachine{ID: m.ID, Destination: m.Destination, Label: m.Label, Targets: m.Targets, State: connmgr.NeverChecked}
	r, ok, err := s.consent.Get(string(m.ID))
	if err != nil {
		return sshMachine{}, err
	}
	if ok && r.Relay.Covers(s.target(m.ID, m.Destination)) {
		v.Uninstall = r.Uninstall
		v.UninstallToken = uninstallToken(r.Relay)
		v.Canonical = canonicalOf(r.Relay.Remote)
		if r.Uninstall == "" {
			v.Consent.Relay = sshConsent{true, r.Relay.GrantedAt}
		}
		if r.Trusted() {
			v.Consent.Board = sshConsent{true, r.Board.GrantedAt}
		}
		if snap, known := s.manager.Snapshot(s.key(m.ID)); known && r.Uninstall == "" {
			v.State, v.Connected, v.LastCheck, v.LastSync, v.NextRetry = snap.State, snap.Connected, snap.LastCheck, snap.LastSync, snap.NextRetry
			v.Arch, v.RelayDetails = snap.Arch, snap.RelayDetails
			if snap.Problem != nil {
				v.Problem = newSSHProblem(*snap.Problem, snap.State == connmgr.Disconnected)
			}
		}
	}
	switch _, _, err := s.launchable(m.ID, m.Destination); {
	case err == nil && v.UpgradeBlocked():
		v.Launch.Reason = "relay_updating"
		if v.UpgradeState == deploy.UpgradeRecoveryRequired {
			v.Launch.Reason = "recovery_required"
		}
	case err == nil:
		v.Launch.Allowed = true
	default:
		if _, v.Launch.Reason = sshErrorCode(err); v.Launch.Reason == "" {
			return sshMachine{}, err
		}
	}
	return v, nil
}

// Machines lists the saved machines from what is cached: it contacts none.
func (s *sshAccess) Machines(ctx context.Context) ([]sshMachine, error) {
	all, err := s.board.RemoteMachines(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]sshMachine, 0, len(all))
	for _, m := range all {
		v, err := s.view(ctx, m)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *sshAccess) suggestDirectories(ctx context.Context, id board.MachineID, prefix string) []string {
	started := time.Now()
	ctx, cancel := context.WithDeadline(ctx, started.Add(remote.SuggestDeadline))
	defer cancel()
	dir, err := sshtarget.ParseDir(prefix)
	if err != nil {
		return nil
	}
	machine, err := s.machine(ctx, id)
	if err != nil || machine.Removed {
		return nil
	}
	consent, ok, err := s.agreed(id, machine.Destination)
	if err != nil || !ok {
		return nil
	}
	lease := s.manager.AcquireReady(s.key(id), consent.Relay.Remote)
	if lease == nil {
		return nil
	}
	defer lease.Release()
	caller, err := callerOf(lease.Link())
	if err != nil {
		return nil
	}
	rel := dir.Rel
	if rel != "" && strings.HasSuffix(prefix, "/") {
		rel += "/"
	}
	suggest := remote.Suggester{Caller: caller}
	result, err := suggest.Suggest(ctx, started, remote.PathArgs{Base: string(dir.Base), Rel: rel})
	if err != nil {
		return nil
	}
	return result.Names
}

type sshSetupView struct {
	ID          string              `json:"id"`
	State       string              `json:"state"`
	Machine     board.MachineID     `json:"machine"`
	Destination string              `json:"destination"`
	Canonical   *sshCanonical       `json:"canonical"`
	Directory   string              `json:"directory,omitempty"`
	Path        string              `json:"path,omitempty"`
	Steps       []sshStep           `json:"steps"`
	Confirm     *sshRequest         `json:"confirm"`
	Target      *board.RemoteTarget `json:"target"`
	Problem     *sshProblem         `json:"problem"`
}

// viewSetup copies what the page may see. s.mu is held.
func (s *sshAccess) viewSetup(st *sshSetup) sshSetupView {
	v := sshSetupView{ID: st.id, State: st.state, Machine: st.machine, Destination: st.destination, Path: st.path,
		Steps: slices.Clone(st.steps), Confirm: st.request, Target: st.target, Problem: st.problem}
	if st.route != nil {
		v.Canonical = &sshCanonical{st.route.User, st.route.Host, st.route.Port}
	}
	if st.dir != nil {
		v.Directory = st.dir.String()
	}
	return v
}

// sshErrorCode is the answer to an error of sshAccess, or no code.
func sshErrorCode(err error) (int, string) {
	if code := removalErrorCode(err); code != "" {
		return http.StatusConflict, code
	}
	switch {
	case errors.Is(err, connmgr.ErrRelayUpdating):
		return http.StatusConflict, "relay_updating"
	case errors.Is(err, ErrRelayConsent):
		return http.StatusConflict, "relay_consent_required"
	case errors.Is(err, ErrBoardTrust):
		return http.StatusConflict, "board_trust_required"
	case errors.Is(err, ErrIdentityChanged):
		return http.StatusConflict, codeIdentityChanged
	case errors.Is(err, ErrSetupNotFound):
		return http.StatusNotFound, "setup_not_found"
	case errors.Is(err, ErrSetupBusy):
		return http.StatusConflict, "setup_in_progress"
	case errors.Is(err, ErrSetupConfirm):
		return http.StatusConflict, "confirmation_invalid"
	case errors.Is(err, ErrSetupExpired):
		return http.StatusConflict, "confirmation_expired"
	case errors.Is(err, ErrMachineBusy):
		return http.StatusConflict, "machine_busy"
	case errors.Is(err, board.ErrMachineNotFound):
		return http.StatusNotFound, "machine_not_found"
	case errors.Is(err, board.ErrTargetNotFound):
		return http.StatusNotFound, "target_not_found"
	}
	if status, code := signInErrorCode(err); code != "" {
		return status, code
	}
	if status, code := changeErrorCode(err); code != "" {
		return status, code
	}
	return runtimeErrorCode(err)
}

// registerSSH serves the SSH aliases and, unless ssh is nil, the machines. mac is
// nil in a browser.
func registerSSH(mux *http.ServeMux, app appSession, ssh *sshAccess, mac *macApp) {
	// Suggestions for an SSH destination: only the literal Host aliases of
	// this server user's OpenSSH configuration, read locally on each request.
	// Nothing else from the configuration is sent, and nothing is run.
	mux.HandleFunc("GET /api/ssh/aliases", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string][]string{"aliases": sshtarget.UserAliases()})
	}))
	if ssh == nil {
		return
	}
	// decode takes the named fields and no others: a scope or a path that the
	// request does not have is refused rather than ignored.
	decode := func(w http.ResponseWriter, r *http.Request, v any) bool {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSSHRequest))
		dec.DisallowUnknownFields()
		if err := dec.Decode(v); err != nil || dec.More() {
			writeError(w, board.ErrInvalid)
			return false
		}
		return true
	}
	// An action on something saved has an empty body, or an empty object.
	bare := func(w http.ResponseWriter, r *http.Request) bool {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&struct{}{}); err != nil && !errors.Is(err, io.EOF) || dec.More() {
			writeError(w, board.ErrInvalid)
			return false
		}
		return true
	}
	answer := func(w http.ResponseWriter, status int, v any, err error) {
		var in *sshInputError
		var plan *sshChangeError
		switch {
		case errors.As(err, &in):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": in.code, "reason": in.reason()})
		case errors.As(err, &plan):
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "plan_failed", "problem": plan.problem})
		case errors.Is(err, context.Canceled):
			// The page has gone.
		case err != nil:
			writeError(w, err)
		default:
			writeJSON(w, status, v)
		}
	}
	machineOf := func(r *http.Request) board.MachineID { return board.MachineID(r.PathValue("machine")) }

	mux.HandleFunc("GET /api/ssh/machines", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		all, err := ssh.Machines(r.Context())
		answer(w, http.StatusOK, map[string]any{"machines": all}, err)
	}))
	mux.HandleFunc("POST /api/ssh/machines/{machine}/directories/suggest", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Prefix string `json:"prefix"`
		}
		if !decode(w, r, &in) {
			return
		}
		names := ssh.suggestDirectories(r.Context(), machineOf(r), in.Prefix)
		if names == nil {
			names = []string{}
		}
		writeJSON(w, http.StatusOK, map[string][]string{"names": names})
	}))
	mux.HandleFunc("POST /api/ssh/setups", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Destination string `json:"destination"`
			Directory   string `json:"directory"`
		}
		if !decode(w, r, &in) {
			return
		}
		v, err := ssh.Add(r.Context(), in.Destination, in.Directory)
		answer(w, http.StatusCreated, v, err)
	}))
	mux.HandleFunc("GET /api/ssh/setups/{setup}", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		v, err := ssh.Setup(r.PathValue("setup"))
		answer(w, http.StatusOK, v, err)
	}))
	mux.HandleFunc("POST /api/ssh/setups/{setup}/confirm", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in sshConfirmation
		if !decode(w, r, &in) {
			return
		}
		v, err := ssh.Confirm(r.PathValue("setup"), in)
		answer(w, http.StatusAccepted, v, err)
	}))
	mux.HandleFunc("POST /api/ssh/setups/{setup}/cancel", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		if !bare(w, r) {
			return
		}
		v, err := ssh.CancelSetup(r.PathValue("setup"))
		answer(w, http.StatusOK, v, err)
	}))
	mux.HandleFunc("POST /api/ssh/machines/{machine}/authorize", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		if !bare(w, r) {
			return
		}
		v, err := ssh.Authorize(r.Context(), machineOf(r))
		answer(w, http.StatusCreated, v, err)
	}))
	mux.HandleFunc("POST /api/ssh/machines/{machine}/refresh", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		if !bare(w, r) {
			return
		}
		v, err := ssh.Refresh(r.Context(), machineOf(r))
		answer(w, http.StatusOK, v, err)
	}))
	mux.HandleFunc("GET /api/ssh/machines/{machine}/runtimes", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		v, err := ssh.Runtimes(r.Context(), machineOf(r))
		answer(w, http.StatusOK, v, err)
	}))
	mux.HandleFunc("POST /api/ssh/machines/{machine}/runtimes/check", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		if !bare(w, r) {
			return
		}
		v, err := ssh.CheckRuntimes(r.Context(), machineOf(r))
		answer(w, http.StatusOK, v, err)
	}))
	registerSSHSignIns(mux, app, ssh, mac, decode, answer)
	mux.HandleFunc("GET /api/ssh/machines/{machine}/changes", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		all, err := ssh.Changes(r.Context(), machineOf(r))
		answer(w, http.StatusOK, map[string]any{"changes": all}, err)
	}))
	mux.HandleFunc("POST /api/ssh/machines/{machine}/changes", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Tool string `json:"tool"`
		}
		if !decode(w, r, &in) {
			return
		}
		v, err := ssh.PlanChange(r.Context(), machineOf(r), in.Tool)
		answer(w, http.StatusCreated, v, err)
	}))
	mux.HandleFunc("GET /api/ssh/changes/{change}", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		v, err := ssh.Change(r.PathValue("change"))
		answer(w, http.StatusOK, v, err)
	}))
	mux.HandleFunc("POST /api/ssh/changes/{change}/confirm", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Token string `json:"token"`
		}
		if !decode(w, r, &in) {
			return
		}
		v, err := ssh.ConfirmChange(r.Context(), r.PathValue("change"), in.Token)
		answer(w, http.StatusAccepted, v, err)
	}))
	mux.HandleFunc("POST /api/ssh/changes/{change}/cancel", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		if !bare(w, r) {
			return
		}
		v, err := ssh.CancelChange(r.PathValue("change"))
		answer(w, http.StatusOK, v, err)
	}))
	mux.HandleFunc("DELETE /api/ssh/machines/{machine}/trust", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		v, err := ssh.RevokeTrust(r.Context(), machineOf(r))
		answer(w, http.StatusOK, v, err)
	}))
	mux.HandleFunc("POST /api/ssh/machines/{machine}/folders/{target}/check", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		if !bare(w, r) {
			return
		}
		if err := ssh.checkLaunchDirectory(r.Context(), machineOf(r), board.TargetID(r.PathValue("target"))); err != nil {
			answer(w, http.StatusNoContent, nil, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("DELETE /api/ssh/machines/{machine}/folders/{target}", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		if !bare(w, r) {
			return
		}
		v, err := ssh.forgetTarget(r.Context(), machineOf(r), board.TargetID(r.PathValue("target")))
		answer(w, http.StatusOK, v, err)
	}))
	mux.HandleFunc("POST /api/ssh/machines/{machine}/uninstall", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Confirmed bool   `json:"confirmed"`
			Token     string `json:"token"`
		}
		if !decode(w, r, &in) {
			return
		}
		v, err := ssh.uninstall(r.Context(), machineOf(r), in.Confirmed, in.Token)
		var transport *openssh.Error
		if removalErrorCode(err) == "" && errors.As(err, &transport) {
			p := newSSHProblem(connmgr.Describe(err))
			p.Detail = ""
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": p.Code, "problem": p})
			return
		}
		answer(w, http.StatusOK, v, err)
	}))
	mux.HandleFunc("POST /api/ssh/machines/{machine}/abandon-cleanup", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Confirmed bool `json:"confirmed"`
		}
		if !decode(w, r, &in) {
			return
		}
		if !in.Confirmed {
			answer(w, 0, nil, ErrSetupConfirm)
			return
		}
		if err := ssh.removeMachine(r.Context(), machineOf(r), true); err != nil {
			answer(w, 0, nil, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("DELETE /api/ssh/machines/{machine}", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		if err := ssh.Remove(r.Context(), machineOf(r)); err != nil {
			answer(w, 0, nil, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
}

// maxSSHRequest fits a directory at its limit, whose characters JSON may escape
// with up to six bytes each.
const maxSSHRequest = 6*sshtarget.MaxDirBytes + maxRequestBytes
