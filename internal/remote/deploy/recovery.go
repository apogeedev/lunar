package deploy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
)

// ObserveLiveRecovery reads the attempt from an already authenticated attach.
// Transport errors leave the outcome ambiguous. An unrelated peer, including
// a newer build, never authorizes replacement or rollback.
func ObserveLiveRecovery(ctx context.Context, conn *remote.Conn, key remote.LiveHandoverKey) (remote.LiveHandoverResult, error) {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	var result remote.LiveHandoverResult
	peer := conn.Peer()
	if peer.Identity != key.Source.Identity || !peer.Has(remote.CapabilityLiveHandover) {
		return result, errors.New("live handover peer identity or capability changed")
	}
	reply, err := conn.Call(ctx, remote.Call{Op: remote.OpStatus})
	if err != nil {
		return result, err
	}
	var status remote.Status
	if err := json.Unmarshal(reply.Result, &status); err != nil {
		return result, err
	}
	holder := remote.LiveHandoverSupervisor{Identity: peer.Identity, Instance: peer.Instance,
		Artifact: remote.RelayArtifact{Software: status.Software, Build: status.Build}}
	if status.Instance != peer.Instance || status.Software != peer.Software || !status.HandoverFormat.CompatibleWith(key.Format) ||
		status.Storage == nil || status.Storage.State != remote.StorageOK {
		return result, errors.New("relay readiness or state compatibility could not be verified")
	}
	result, err = liveRecoveryCall(ctx, conn, key, remote.LiveHandoverStatus)
	if err != nil {
		return result, err
	}
	if result.ConfirmsRecovery(key, holder) || result.ConfirmsRollback(key, holder) {
		return result, nil
	}
	if result.Key == key && holder == key.Source {
		switch result.Phase {
		case remote.LiveHandoverPrepared, remote.LiveHandoverReleased, remote.LiveHandoverCancelled,
			remote.LiveHandoverExpired, remote.LiveHandoverBlocked:
			return result, nil
		}
	}
	return result, fmt.Errorf("live handover phase %q does not match the serving relay", result.Phase)
}

// ConfirmLiveRecovery retires the reservation only after a fresh readiness
// observation. If its response is lost, observe the same attempt again.
func ConfirmLiveRecovery(ctx context.Context, conn *remote.Conn, key remote.LiveHandoverKey) (remote.LiveHandoverResult, error) {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	result, err := ObserveLiveRecovery(ctx, conn, key)
	if err != nil || result.Acknowledged {
		return result, err
	}
	if result.Phase != remote.LiveHandoverRecovered && result.Phase != remote.LiveHandoverRolledBack {
		return result, fmt.Errorf("live handover is %s; no recovered relay to confirm", result.Phase)
	}
	ack, err := liveRecoveryCall(ctx, conn, key, remote.LiveHandoverConfirm)
	if err == nil && (!ack.Acknowledged || ack.Key != key || ack.Phase != result.Phase ||
		ack.Holder == nil || result.Holder == nil || *ack.Holder != *result.Holder) {
		err = errors.New("relay returned a different recovery acknowledgement")
	}
	return ack, err
}

func liveRecoveryCall(ctx context.Context, conn *remote.Conn, key remote.LiveHandoverKey, action remote.LiveHandoverAction) (remote.LiveHandoverResult, error) {
	return callLiveHandover(ctx, conn, remote.LiveHandoverArgs{Action: action, Key: key})
}

func callLiveHandover(ctx context.Context, conn *remote.Conn, args remote.LiveHandoverArgs) (remote.LiveHandoverResult, error) {
	var result remote.LiveHandoverResult
	raw, err := json.Marshal(args)
	if err != nil {
		return result, err
	}
	reply, err := conn.Call(ctx, remote.Call{Op: remote.OpLiveHandover, Args: raw})
	if err != nil {
		return result, err
	}
	err = json.Unmarshal(reply.Result, &result)
	return result, err
}

func (s *Session) upgrade(state UpgradeState, reason UpgradeReason) {
	s.UpgradeState, s.UpgradeReason = state, reason
	s.UpgradePending = state != UpgradeReady
}

func (s *Session) settleLive(ctx context.Context, key remote.LiveHandoverKey) {
	observed, err := ObserveLiveRecovery(ctx, s.Conn, key)
	if err == nil && observed.Phase == remote.LiveHandoverPrepared {
		// The reservation belongs to another connection. Keep that controller in
		// charge. The supervisor fences commands until it cancels or releases.
		s.upgrade(UpgradeUpdating, UpgradeBusy)
		return
	}
	if err == nil {
		switch observed.Phase {
		case remote.LiveHandoverCancelled, remote.LiveHandoverExpired, remote.LiveHandoverBlocked:
			s.upgrade(UpgradeDeferred, UpgradeBusy)
			return
		}
		observed, err = ConfirmLiveRecovery(ctx, s.Conn, key)
	}
	switch {
	case err != nil:
		s.upgrade(UpgradeRecoveryRequired, UpgradeRecovery)
	case observed.Phase == remote.LiveHandoverRolledBack:
		s.upgrade(UpgradeRestored, UpgradeRecovery)
	default:
		s.upgrade(UpgradeReady, "")
	}
}

func (s *Session) replaceLive(ctx context.Context, progress func(Stage), attach func() error, retryFailed bool) error {
	peer := s.Conn.Peer()
	source := remote.RelayArtifact{Software: s.Status.Software, Build: s.Status.Build}
	target := remote.RelayArtifact{Software: remote.RelaySoftwarePrefix + s.Version, Build: s.SHA256}
	format := remote.LiveHandoverFormatV1
	if peer.Instance != s.Status.Instance || peer.Software != s.Status.Software ||
		remote.CheckLiveHandoverCompatibility(true, source, target, s.Status.HandoverFormat, format) != nil {
		s.upgrade(UpgradeDeferred, UpgradeIncompatible)
		return nil
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		s.Conn.Close()
		return err
	}
	key := remote.LiveHandoverKey{Attempt: hex.EncodeToString(nonce[:]), Format: format, Target: target,
		Source: remote.LiveHandoverSupervisor{Identity: peer.Identity, Instance: peer.Instance, Artifact: source}}
	progress(StageUpdating)
	deadline := time.Now().Add(time.Minute)
	work, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	prepared, err := callLiveHandover(work, s.Conn, remote.LiveHandoverArgs{
		Action: remote.LiveHandoverPrepare, Key: key, Deadline: &deadline, RetryFailed: retryFailed,
	})
	var refusal *remote.Error
	if errors.As(err, &refusal) && refusal.Outcome == remote.NotApplied {
		switch refusal.Code {
		case remote.CodeHandoverRetry:
			s.upgrade(UpgradeRestored, UpgradeRecovery)
		case remote.CodeHandoverFormat, remote.CodeHandoverIdentity, remote.CodeUnsupportedOp:
			s.upgrade(UpgradeDeferred, UpgradeIncompatible)
		default:
			s.upgrade(UpgradeDeferred, UpgradeBusy)
		}
		return nil
	}
	if err == nil && prepared.Key == key && prepared.Phase == remote.LiveHandoverPrepared {
		// A definitive release refusal lets the owning connection end its
		// preparation and keep serving without a transport change.
		_, err := liveRecoveryCall(work, s.Conn, key, remote.LiveHandoverRelease)
		if errors.As(err, &refusal) && refusal.Outcome == remote.NotApplied {
			cancelled, cancelErr := liveRecoveryCall(work, s.Conn, key, remote.LiveHandoverCancel)
			if cancelErr == nil && cancelled.Key == key && (cancelled.Phase == remote.LiveHandoverCancelled || cancelled.Phase == remote.LiveHandoverExpired) {
				reason := UpgradeBusy
				if refusal.Code == remote.CodeHandoverFormat || refusal.Code == remote.CodeHandoverIdentity {
					reason = UpgradeIncompatible
				}
				s.upgrade(UpgradeDeferred, reason)
				return nil
			}
		}
		// Reattach after release, including when its receipt was lost.
		// The journal and serving instance resolve the exact attempt.
	}
	s.Conn.Close() // also cancels a preparation that never released
	if err := attach(); err != nil {
		return err
	}
	if s.Status.LiveHandover != nil && s.Status.LiveHandover.Key != key {
		// A different controller took over after we detached. Observe its
		// reservation but never act on it as if it belonged to this attempt.
		s.upgrade(UpgradeUpdating, UpgradeBusy)
	} else if s.Status.LiveHandover != nil || s.Status.Instance != key.Source.Instance {
		s.settleLive(ctx, key)
	} else {
		s.upgrade(UpgradeDeferred, UpgradeUnconfirmed)
	}
	return nil
}
