package remotehost

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/connmgr"
	"github.com/apogeedev/lunar/internal/runs"
)

func readyForStop(f *fixture) runs.Run {
	f.t.Helper()
	run, err := f.m.ObserveRemote(f.t.Context(), f.run.ID, "relay1", remote.RunStatus{
		Run: f.run.Remote.Ref(f.run.ID), Operation: f.run.Remote.Operation, State: remote.RunReady,
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return run
}

type stopAccess struct {
	Access
	lease func(context.Context, board.MachineID) (*connmgr.Lease, error)
}

func (a stopAccess) Lease(ctx context.Context, id board.MachineID) (*connmgr.Lease, error) {
	return a.lease(ctx, id)
}

func TestStopBudgetIncludesConnectionWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := start(t, func(_ *fixture, call remote.Call) (any, error) {
			if call.Op != remote.OpStop {
				t.Errorf("unexpected call %s", call.Op)
			}
			time.Sleep(175 * time.Millisecond)
			return nil, nil
		})
		run := readyForStop(f)
		access := f.h.cfg.Access
		defer time.Sleep(200 * time.Millisecond) // let the scripted relay return its late reply
		var deadlines []time.Duration
		f.h.cfg.Access = stopAccess{Access: access, lease: func(ctx context.Context, id board.MachineID) (*connmgr.Lease, error) {
			deadline, _ := ctx.Deadline()
			deadlines = append(deadlines, time.Until(deadline))
			time.Sleep(100 * time.Millisecond)
			return access.Lease(ctx, id)
		}}
		started := time.Now()
		pending, err := f.h.End(t.Context(), run)
		var offer *launch.OrphanOffer
		if !errors.As(err, &offer) || !pending.Live() || offer.RunID != run.ID {
			t.Fatalf("stop = %+v, %v", pending, err)
		}
		if got := time.Since(started); got != 400*time.Millisecond {
			t.Fatalf("stop took %s", got)
		}
		if len(deadlines) != 2 || deadlines[0] != 200*time.Millisecond || deadlines[1] != 200*time.Millisecond {
			t.Fatalf("connection budgets %v", deadlines)
		}
		if _, err := f.h.End(t.Context(), run); !errors.As(err, &offer) || len(deadlines) != 2 {
			t.Fatalf("duplicate End = %v, %v", err, deadlines)
		}
	})
}

func TestStopAcknowledgementAndRefusal(t *testing.T) {
	for _, refused := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			f := start(t, func(f *fixture, call remote.Call) (any, error) {
				if call.Op != remote.OpStop || *call.Run != f.run.Remote.Ref(f.run.ID) ||
					call.Operation != remote.BoundStopOperation(f.run.Remote.Operation) {
					t.Errorf("wrong target %+v", call)
				}
				if refused {
					return nil, remote.Errorf(remote.CodeBusy, remote.NotApplied, "busy")
				}
				return nil, nil // journaled while the process is still running
			})
			run := readyForStop(f)
			started := time.Now()
			pending, err := f.h.End(t.Context(), run)
			var refusal *remote.Error
			if refused != errors.As(err, &refusal) || (!refused && err != nil) ||
				!pending.Live() || pending.Remote.Stop.Acknowledged == refused {
				t.Fatalf("stop = %+v, %v", pending.Remote.Stop, err)
			}
			if time.Since(started) >= stopAttempt || f.r.count(remote.OpStop) != 1 {
				t.Fatal("End waited or retried after a relay response")
			}
		})
	}
}

func TestStopReconcilesOnReconnectBeforeStatus(t *testing.T) {
	f := start(t, func(f *fixture, call remote.Call) (any, error) {
		if call.Op == remote.OpStop {
			return nil, remote.Errorf(remote.CodeNotFound, remote.NotApplied, "gone after reboot")
		}
		t.Errorf("called %s before checking for pending cleanup", call.Op)
		return remote.Status{}, nil
	})
	run := readyForStop(f)
	access := f.h.cfg.Access
	var offline atomic.Bool
	offline.Store(true)
	f.h.cfg.Access = stopAccess{Access: access, lease: func(ctx context.Context, id board.MachineID) (*connmgr.Lease, error) {
		if offline.Load() {
			return nil, remote.ErrTransport
		}
		return access.Lease(ctx, id)
	}}
	if _, err := f.h.End(t.Context(), run); !errors.Is(err, launch.ErrRemoteUnavailable) {
		t.Fatal(err)
	}
	if _, err := f.m.ResolveRemoteStop(t.Context(), run.ID, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	offline.Store(false)
	if err := f.h.followMachine(t.Context(), "m1"); err != nil {
		t.Fatal(err)
	}
	lease, err := access.Lease(t.Context(), "m1")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	f.until("orphan confirmed gone", func(run runs.Run) bool {
		return run.EndReason == runs.Orphaned && run.Remote.Stop == nil
	})
}
