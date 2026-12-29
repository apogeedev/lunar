package runs

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func TestActivity(t *testing.T) {
	ctx := context.Background()
	m, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	run, _, err := m.store.reserve(ctx, Spec{CardID: "c", Cwd: filepath.Clean("/"), Runtime: "fixture"}, "", "s", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	add := func(kind, payload string) {
		t.Helper()
		n++
		if _, _, err := m.Append(ctx, run.ID, fmt.Sprint(n), kind, json.RawMessage(payload)); err != nil {
			t.Fatal(err)
		}
	}
	want := func(state string, since, stalled bool) {
		t.Helper()
		got, err := m.Activity(ctx, run)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != state || (got.Since != nil) != since || got.Stalled != stalled {
			t.Errorf("after %d events: %+v, want %s since=%v stalled=%v", n, got, state, since, stalled)
		}
	}
	want(ActivityStarting, false, false)
	// A trust or permission question counts while still starting.
	add("request", `{"id":"trust","type":"selection"}`)
	want(ActivityAttention, false, false)
	add("resolved", `{"id":"trust"}`)
	run.State = Ready
	want(ActivityIdle, false, false)
	add("status", `{"state":"working"}`)
	want(ActivityWorking, true, false)
	add("request", `{"id":"async1","type":"question","async":true}`)
	add("request", `{"id":"async2","type":"question","async":true}`)
	want(ActivityWorking, true, false)
	qs, err := m.Questions(ctx, run.ID)
	if err != nil || len(qs) != 2 || qs[0].Seq >= qs[1].Seq {
		t.Fatalf("async questions: %+v, %v", qs, err)
	}
	if ok, err := m.ClaimAnswer(ctx, run.ID, "async1"); err != nil || !ok {
		t.Fatalf("claim async: %v, %v", ok, err)
	}
	if err := m.NoteAnswer(ctx, run.ID, "async1", []byte(`{"answers":[{"text":"text"}]}`)); err != nil {
		t.Fatal(err)
	}
	if err := m.ExpireAnswers(ctx, run.ID, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if state, _, err := m.Answer(ctx, run.ID, "async1"); err != nil || state != Sending {
		t.Fatalf("async answer expired: %q, %v", state, err)
	}
	if claimed, err := m.ClaimAnswer(ctx, run.ID, "async1"); err != nil || claimed {
		t.Fatalf("repeated async answer claim: %v, %v", claimed, err)
	}
	add("resolved", `{"id":"async1","outcome":"withdrawn"}`)
	if got, err := m.Questions(ctx, run.ID); err != nil || len(got) != 1 || got[0].Seq != qs[1].Seq {
		t.Fatalf("withdrawn question remains open: %+v, %v", got, err)
	}
	// Attention wins over work, also across a temporary id being replaced.
	add("request", `{"id":"tmp","type":"question"}`)
	add("request", `{"id":"q","replaces":"tmp","type":"question"}`)
	want(ActivityAttention, false, false)
	add("resolved", `{"id":"q"}`)
	want(ActivityWorking, true, false)
	// An answer under the temporary id settles the request that replaced it.
	add("request", `{"id":"tmp2","type":"question"}`)
	add("resolved", `{"id":"tmp2"}`)
	add("request", `{"id":"q2","replaces":"tmp2","type":"question"}`)
	want(ActivityWorking, true, false)
	// However many times the id was replaced, and whichever of them was answered.
	add("request", `{"id":"final","replaces":"q2","type":"question"}`)
	want(ActivityWorking, true, false)
	for i, answered := range []string{"a", "b", "c"} {
		prefix := fmt.Sprint("chain", i)
		add("request", fmt.Sprintf(`{"id":"%sa","type":"question"}`, prefix))
		add("request", fmt.Sprintf(`{"id":"%sb","replaces":"%[1]sa","type":"question"}`, prefix))
		add("request", fmt.Sprintf(`{"id":"%sc","replaces":"%[1]sb","type":"question"}`, prefix))
		want(ActivityAttention, false, false)
		add("resolved", fmt.Sprintf(`{"id":"%s%s"}`, prefix, answered))
		want(ActivityWorking, true, false)
	}
	add("status", `{"state":"working","stalled":true}`)
	want(ActivityWorking, true, true)
	add("status", `{"state":"idle","error":"model error"}`)
	want(ActivityIdle, false, false)
	run.Disconnected = true
	want(ActivityDisconnected, false, false)
}

// A status landing during a read must not fail it or mix two stretches.
func TestActivityDuringStatusChanges(t *testing.T) {
	ctx := context.Background()
	m, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	run, _, err := m.store.reserve(ctx, Spec{CardID: "c", Cwd: filepath.Clean("/"), Runtime: "fixture"}, "", "s", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	run.State = Ready
	stop, done := make(chan struct{}), make(chan error, 1)
	var reads atomic.Int64
	go func() {
		// Only working reports are stalled, so a mix of two states shows.
		for i := 0; i < 1000; i++ {
			payload := `{"state":"working","stalled":true}`
			if i%2 == 1 {
				payload = `{"state":"idle"}`
			}
			if _, _, err := m.Append(ctx, run.ID, fmt.Sprint(i), EventStatus, json.RawMessage(payload)); err != nil {
				done <- err
				return
			}
			// Reads still overlap writes, but before the next write one read
			// starts and ends after this one, so both states are read whatever
			// the order the single connection is handed out in.
			for after := reads.Load() + 2; reads.Load() < after; runtime.Gosched() {
				select {
				case <-stop:
					done <- nil
					return
				default:
				}
			}
		}
		done <- nil
	}()
	defer func() {
		close(stop)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	seen := map[string]int{}
	for i := 0; i < 1000; i++ {
		got, err := m.Activity(ctx, run)
		if err != nil {
			t.Fatal(err)
		}
		working := got.State == ActivityWorking
		if !working && got.State != ActivityIdle || (got.Since != nil) != working || got.Stalled != working {
			t.Fatalf("incoherent activity: %+v", got)
		}
		seen[got.State]++
		reads.Add(1)
	}
	if seen[ActivityWorking] == 0 || seen[ActivityIdle] == 0 {
		t.Errorf("did not read through a transition: %v", seen)
	}
}
