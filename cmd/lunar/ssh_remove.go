package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote/consent"
	"github.com/apogeedev/lunar/internal/remote/deploy"
)

var errAbandonRequired = errors.New("orphan cleanup is pending")
var errUninstallWork = errors.New("the machine still has pending cleanup")

func (s *sshAccess) guardReservation(ctx context.Context, where board.RemoteLaunch) (func(), error) {
	unlock, err := s.consent.LockManagement(string(where.Machine), false)
	if err != nil {
		return nil, err
	}
	current, err := s.PrepareLaunch(ctx, where.Target)
	if err == nil && (current.Identity != where.Identity || current.BoardTrust != where.BoardTrust || current.Machine != where.Machine ||
		current.Installation != where.Installation || current.Dir != where.Dir || current.Target != where.Target) {
		err = ErrIdentityChanged
	}
	if err == nil && current.PermissionMode != where.PermissionMode {
		err = launch.ErrModeChanged
	}
	if err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

func (s *sshAccess) removableWork(ctx context.Context, machine board.MachineID, target board.TargetID) ([]string, error) {
	work, err := s.agents.RemoteWork(ctx)
	if err != nil {
		return nil, err
	}
	var orphans []string
	for _, run := range work {
		r := run.Remote
		if r.Installation != s.installation || r.Machine != string(machine) || target != "" && r.Target != string(target) {
			continue
		}
		if run.Live() {
			return nil, ErrMachineBusy
		}
		orphans = append(orphans, run.ID)
	}
	return orphans, nil
}

func (s *sshAccess) forgetTarget(ctx context.Context, machine board.MachineID, target board.TargetID) (sshMachine, error) {
	s.admin.Lock()
	defer s.admin.Unlock()
	unlock, err := s.consent.LockManagement(string(machine), true)
	if err != nil {
		return sshMachine{}, err
	}
	defer unlock()
	t, m, err := s.board.RemoteTarget(ctx, target)
	if err != nil {
		return sshMachine{}, err
	}
	if m.Removed || t.Machine != machine {
		return sshMachine{}, board.ErrTargetNotFound
	}
	if _, err := s.removableWork(ctx, machine, target); err != nil {
		return sshMachine{}, err
	}
	// A setup for the same directory must not finish by restoring it.
	s.end(func(st *sshSetup) bool { return st.machine == machine && st.dir != nil })
	if err := s.board.RemoveRemoteTarget(ctx, target); err != nil {
		return sshMachine{}, err
	}
	m, err = s.machine(ctx, machine)
	if err != nil {
		return sshMachine{}, err
	}
	return s.view(ctx, m)
}

func (s *sshAccess) uninstall(ctx context.Context, id board.MachineID, confirmed bool, token string) (sshMachine, error) {
	if !confirmed {
		return sshMachine{}, ErrSetupConfirm
	}
	s.admin.Lock()
	defer s.admin.Unlock()
	unlock, err := s.consent.LockManagement(string(id), true)
	if err != nil {
		return sshMachine{}, err
	}
	defer unlock()
	m, err := s.machine(ctx, id)
	if err != nil {
		return sshMachine{}, err
	}
	target := s.target(id, m.Destination)
	r, ok, err := s.consent.Get(string(id))
	if err != nil {
		return sshMachine{}, err
	}
	if !ok || !r.Relay.Covers(target) {
		return sshMachine{}, ErrRelayConsent
	}
	if token != uninstallToken(r.Relay) {
		return sshMachine{}, ErrSetupConfirm
	}
	if r.Uninstall == "done" {
		return s.view(ctx, m)
	}
	orphans, err := s.removableWork(ctx, id, "")
	if err != nil {
		return sshMachine{}, err
	}
	if len(orphans) != 0 {
		return sshMachine{}, errUninstallWork
	}
	s.mu.Lock()
	busy := false
	for _, st := range s.setups {
		busy = busy || st.machine == id && st.state == setupConnecting
	}
	for _, f := range s.signIns {
		busy = busy || f.Machine == id && !f.over()
	}
	for _, c := range s.changes {
		busy = busy || c.Machine == id && !c.over()
	}
	s.mu.Unlock()
	if busy {
		return sshMachine{}, ErrMachineBusy
	}
	s.end(func(st *sshSetup) bool { return st.machine == id })
	if err := s.consent.SetUninstall(r.Relay, "pending"); err != nil {
		return sshMachine{}, err
	}
	s.manager.Remove(s.key(id))

	// Complete the confirmed action even if the settings page closes.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
	defer cancel()
	err = s.deploy.Uninstall(ctx, target, r.Relay)
	if err != nil {
		if errors.Is(err, deploy.ErrUninstallBusy) || r.Uninstall == "" && !errors.Is(err, deploy.ErrUninstallIncomplete) {
			restore := s.consent.SetUninstall(r.Relay, "")
			if restore == nil {
				restore = s.register(id, m.Destination)
			}
			err = errors.Join(err, restore)
		}
		return sshMachine{}, err
	}
	if err := s.consent.SetUninstall(r.Relay, "done"); err != nil {
		return sshMachine{}, errors.Join(deploy.ErrUninstallIncomplete, err)
	}
	s.host.Revoke(string(id))
	s.mu.Lock()
	delete(s.readiness, id)
	s.forgetChanges(id)
	s.mu.Unlock()
	return s.view(ctx, m)
}

func removalErrorCode(err error) string {
	switch {
	case errors.Is(err, errAbandonRequired):
		return "orphan_cleanup_pending"
	case errors.Is(err, errUninstallWork):
		return "uninstall_cleanup_pending"
	case errors.Is(err, consent.ErrMaintenance):
		return "machine_maintenance"
	case errors.Is(err, deploy.ErrUninstallBusy):
		return "uninstall_busy"
	case errors.Is(err, deploy.ErrUninstallUnsafe):
		return "uninstall_unsafe"
	case errors.Is(err, deploy.ErrUninstallUnavailable):
		return "uninstall_unavailable"
	case errors.Is(err, deploy.ErrUninstallIncomplete):
		return "uninstall_incomplete"
	case errors.Is(err, deploy.ErrIdentity):
		return codeIdentityChanged
	}
	return ""
}

// uninstallToken binds the page's confirmation to the saved agreement it
// displayed. Session and desktop binding checks still authorize the request.
func uninstallToken(grant deploy.Grant) string {
	sum := sha256.Sum256([]byte(grant.Installation + "\x00" + grant.Machine + "\x00" +
		grant.Remote.ID() + "\x00" + grant.GrantedAt.UTC().Format(time.RFC3339Nano)))
	return hex.EncodeToString(sum[:])
}
