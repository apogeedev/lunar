package runs

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
)

func TestRemoteStopDecisionAndScheduleSurviveRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRemoteFixture(t)
		ctx := t.Context()
		old := f.reserve("card", "original")
		st := remote.RunStatus{State: remote.RunReady, Run: old.Remote.Ref(old.ID), Operation: old.Remote.Operation}
		if _, err := f.m.ObserveRemote(ctx, old.ID, "relay1", st); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		pending, created, err := f.m.RequestRemoteStop(ctx, old.ID, now, 400*time.Millisecond)
		if err != nil || !created || !pending.Live() {
			t.Fatalf("request = %+v, %v, %v", pending, created, err)
		}
		if _, err := f.m.ResolveRemoteStop(ctx, old.ID, true, now); !errors.Is(err, ErrConflict) {
			t.Fatalf("release without offer = %v", err)
		}
		if _, err := f.m.RecordRemoteStop(ctx, old.ID, false, true, time.Time{}); err != nil {
			t.Fatal(err)
		}
		if held, err := f.m.ResolveRemoteStop(ctx, old.ID, false, now); err != nil || !held.Live() || held.Remote.Stop == nil {
			t.Fatalf("decline = %+v, %v", held, err)
		}
		for i := 1; i <= 2; i++ {
			time.Sleep(time.Minute)
			run, claimed, err := f.m.ScheduleRemoteStop(ctx, old.ID, time.Now(), time.Time{})
			if err != nil || !claimed || run.Remote.Stop.NextAt != now.Add(time.Duration(i+1)*time.Minute).UnixMilli() {
				t.Fatalf("live retry %d = %+v, %v", i, run.Remote.Stop, err)
			}
		}
		now = time.Now()
		for range 2 {
			orphan, err := f.m.ResolveRemoteStop(ctx, old.ID, true, now)
			if err != nil || orphan.EndReason != Orphaned || orphan.Remote.Stop == nil ||
				orphan.Remote.Stop.NextAt != now.Add(time.Minute).UnixMilli() {
				t.Fatalf("release = %+v, %v", orphan, err)
			}
		}
		replacement := f.reserve("card", "replacement")
		f.open()
		work, err := f.m.RemoteWork(ctx)
		if err != nil || len(work) != 2 || work[0].ID != old.ID || work[1].ID != replacement.ID {
			t.Fatalf("work after reopening = %+v, %v", work, err)
		}
		want := time.Minute
		// 60s, 90s and 135s, eventually reaching and staying at the cap.
		for range 25 {
			s := work[0].Remote.Stop
			remaining := time.UnixMilli(s.NextAt).Sub(time.Now())
			if remaining != want || s.Due(time.Now().Add(remaining-time.Millisecond), time.Time{}) {
				t.Fatalf("retry interval = %s, want %s", remaining, want)
			}
			time.Sleep(remaining)
			if !s.Due(time.Now(), time.Time{}) {
				t.Fatal("stop did not become due")
			}
			work[0], _, err = f.m.ScheduleRemoteStop(ctx, old.ID, time.Now(), time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			want = min(want*3/2, 24*time.Hour).Truncate(time.Millisecond)
		}
		if !work[0].Remote.Stop.Due(time.Now().Add(time.Second), time.Now().Add(time.Second)) {
			t.Fatal("reconnection did not bypass the retry delay")
		}
		if run, err := f.m.ObserveRemote(ctx, old.ID, "relay2", st); err != nil || run.EndReason != Orphaned {
			t.Fatalf("replayed state = %+v, %v", run, err)
		}
		if _, err := f.m.ConfirmRemoteGone(ctx, old.ID); err != nil {
			t.Fatal(err)
		}
		if run, err := f.m.RecordRemoteStop(ctx, old.ID, true, false, time.Time{}); err != nil ||
			run.EndReason != Orphaned || run.Remote.Stop != nil {
			t.Fatalf("late acknowledgement = %+v, %v", run, err)
		}
		work, err = f.m.RemoteWork(ctx)
		if err != nil || len(work) != 1 || work[0].ID != replacement.ID || work[0].Remote.Stop != nil {
			t.Fatalf("remaining work = %+v, %v", work, err)
		}
	})
}
