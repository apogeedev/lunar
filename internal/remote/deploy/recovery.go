package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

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
	var result remote.LiveHandoverResult
	raw, err := json.Marshal(remote.LiveHandoverArgs{Action: action, Key: key})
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
