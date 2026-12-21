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
			if refused {
				pending, err = f.h.End(t.Context(), run)
				if !errors.As(err, &refusal) || refusal.Code != remote.CodeBusy ||
					!pending.Live() || pending.Remote.Stop.Acknowledged || f.r.count(remote.OpStop) != 2 {
					t.Fatalf("End after refusal = %+v, %v", pending.Remote.Stop, err)
				}
			}
		})
	}
}

func TestStopConcurrentDuplicateSharesOffer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := start(t, nil)
		run := readyForStop(f)
		var attempts atomic.Int32
		entered := make(chan struct{})
		f.h.cfg.Access = stopAccess{Access: f.h.cfg.Access, lease: func(ctx context.Context, _ board.MachineID) (*connmgr.Lease, error) {
			if attempts.Add(1) == 1 {
				close(entered)
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		results := make(chan stopDelivery, 2)
		end := func() {
			run, err := f.h.End(t.Context(), run)
			results <- stopDelivery{run: run, err: err}
		}
		started := time.Now()
		go end()
		<-entered
		go end()
		synctest.Wait()
		for range 2 {
			result := <-results
			var offer *launch.OrphanOffer
			if !errors.As(result.err, &offer) || offer.RunID != run.ID ||
				!result.run.Live() || !result.run.Remote.Stop.Offered {
				t.Fatalf("concurrent End = %+v, %v", result.run, result.err)
			}
		}
		if attempts.Load() != 2 || time.Since(started) != 2*stopAttempt {
			t.Fatalf("concurrent End used %d attempts in %s", attempts.Load(), time.Since(started))
		}
	})
}

func TestStopTakesOverExpiredForegroundDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := start(t, func(_ *fixture, call remote.Call) (any, error) {
			if call.Op != remote.OpStop {
				t.Errorf("unexpected call %s", call.Op)
			}
			return nil, nil
		})
		run := readyForStop(f)
		started := time.Now()
		// Simulate a process that persisted the intent but exited before delivery.
		budget := stopAttempts * stopAttempt
		pending, deliver, err := f.m.RequestRemoteStop(t.Context(), run.ID, started, budget)
		if err != nil || !deliver {
			t.Fatalf("reserve stop delivery = %v, %v", deliver, err)
		}
		updated, err := f.h.End(t.Context(), run)
		if err != nil || !updated.Live() || !updated.Remote.Stop.Acknowledged ||
			updated.Remote.Stop.NextAt != pending.Remote.Stop.NextAt ||
			f.r.count(remote.OpStop) != 1 || time.Since(started) != budget {
			t.Fatalf("takeover = %+v, %v after %s", updated.Remote.Stop, err, time.Since(started))
		}
	})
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

func TestStopDueOrphanIgnoresAnotherIdentity(t *testing.T) {
	f := start(t, func(_ *fixture, call remote.Call) (any, error) {
		t.Errorf("replacement relay received %s", call.Op)
		return nil, nil
	})
	ctx := t.Context()
	run := readyForStop(f)
	past := time.Now().Add(-2 * time.Minute)
	if _, _, err := f.m.RequestRemoteStop(ctx, run.ID, past, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.RecordRemoteStop(ctx, run.ID, false, true, time.Time{}); err != nil {
		t.Fatal(err)
	}
	orphan, err := f.m.ResolveRemoteStop(ctx, run.ID, true, past)
	if err != nil {
		t.Fatal(err)
	}
	if !orphan.Remote.Stop.Due(time.Now(), time.Time{}) {
		t.Fatal("orphan cleanup should be due")
	}
	f.access.leads.Store(secondLab)
	if err := f.h.followMachine(ctx, "m1"); err != nil {
		t.Fatal(err)
	}
	lease, err := f.access.Lease(ctx, "m1")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	s := session{h: f.h, machine: "m1", lease: lease, conn: lease.Link().(Link).Relay(),
		displaced: map[string]bool{}, reported: map[string]string{}}
	if _, err := s.pass(ctx, nil); err != nil {
		t.Fatal(err)
	}
	current, err := f.m.Run(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Remote.Stop == nil || *current.Remote.Stop != *orphan.Remote.Stop {
		t.Fatalf("replacement link changed retry from %+v to %+v", orphan.Remote.Stop, current.Remote.Stop)
	}
}

func TestStopConcurrentScheduledRetryAndEnd(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refused bool
	}{
		{"acknowledged", false},
		{"refused", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				entered := make(chan struct{})
				release := make(chan struct{})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var stops int
				f := start(t, func(f *fixture, call remote.Call) (any, error) {
					switch call.Op {
					case remote.OpStop:
						stops++
						if stops == 1 {
							close(entered)
							select {
							case <-release:
							case <-ctx.Done():
							}
						}
						if tc.refused {
							return nil, remote.Errorf(remote.CodeBusy, remote.NotApplied, "busy")
						}
						return nil, nil
					case remote.OpStatus:
						return remote.Status{Instance: "relay1", Runs: []remote.RunStatus{f.status(remote.RunReady)}}, nil
					case remote.OpSubscribe:
						return struct{}{}, nil
					default:
						t.Errorf("unexpected call %s", call.Op)
						return nil, neverArrived
					}
				})
				run := readyForStop(f)
				if _, _, err := f.m.RequestRemoteStop(ctx, run.ID, time.Now().Add(-2*time.Minute), 0); err != nil {
					t.Fatal(err)
				}
				if err := f.h.followMachine(ctx, "m1"); err != nil {
					t.Fatal(err)
				}
				lease, err := f.access.Lease(ctx, "m1")
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Release()
				if err := f.h.Tick(ctx); err != nil {
					t.Fatal(err)
				}
				<-entered
				results := make(chan stopDelivery, 1)
				go func() {
					run, err := f.h.End(ctx, run)
					results <- stopDelivery{run: run, err: err}
				}()
				synctest.Wait()
				close(release)
				result := <-results
				if tc.refused {
					var refusal *remote.Error
					if !errors.As(result.err, &refusal) || refusal.Code != remote.CodeBusy {
						t.Fatalf("End error = %v, want busy", result.err)
					}
				} else if result.err != nil {
					t.Fatal(result.err)
				}
				if result.run.Remote.Stop == nil || result.run.Remote.Stop.Acknowledged == tc.refused {
					t.Fatalf("End stop = %+v", result.run.Remote.Stop)
				}
			})
		})
	}
}
