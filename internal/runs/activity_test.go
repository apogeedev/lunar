package runs

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
)

func TestActivity(t *testing.T) {
	ctx := context.Background()
	m, err := Open(ctx, t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	run, _, err := m.store.reserve(ctx, Spec{CardID: "c", Cwd: filepath.Clean("/"), Runtime: "fixture"}, "", "s")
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
