package opencode2

import (
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/apogeedev/lunar/internal/launch"
)

func TestForkSnapshotSurvivesRestart(t *testing.T) {
	mux := runMux()
	noRequests(mux)
	mux.HandleFunc("GET /api/session/ses_source", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":{"id":"ses_source"}}`)
	})
	mux.HandleFunc("GET /api/session/ses_source/message", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"msg_source","type":"user","text":"old"}]}`)
	})
	var forks, snapshots atomic.Int32
	mux.HandleFunc("POST /api/session/ses_source/fork", func(w http.ResponseWriter, _ *http.Request) {
		forks.Add(1)
		fmt.Fprint(w, `{"data":{"id":"ses_child"}}`)
	})
	mux.HandleFunc("GET /api/session/ses_child/message", func(w http.ResponseWriter, _ *http.Request) {
		if snapshots.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"msg_inherited","type":"user","text":"old"}]}`)
	})
	a, run := fakeRun(t, mux)
	st, srv, err := a.open(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	st.Fork, st.Session, st.Created = "ses_source", "", false
	if err := a.save(run.ID, st); err != nil {
		t.Fatal(err)
	}
	frame := "server listening on " + srv.base
	seen, err := a.Observe(t.Context(), run, frame, "")
	if err != nil || seen.Phase != launch.Booting || seen.RuntimeSession != "" {
		t.Fatalf("before snapshot: %+v, %v", seen, err)
	}

	for range 2 {
		a = NewAdapter(a.dir)
		stopAdapter(t, a, run)
		seen, err = a.Observe(t.Context(), run, "", "")
		if err != nil || seen.Phase != launch.Composer || seen.RuntimeSession != "ses_child" || len(seen.Records) != 0 {
			t.Fatalf("after restart: %+v, %v", seen, err)
		}
	}
	if forks.Load() != 1 {
		t.Fatalf("made %d forks", forks.Load())
	}
}

func TestForkWithLostResponseIsNotReplayed(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/session/ses_source", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":{"id":"ses_source"}}`)
	})
	mux.HandleFunc("GET /api/session/ses_source/message", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"msg_source","type":"user","text":"old"}]}`)
	})
	var forks atomic.Int32
	mux.HandleFunc("POST /api/session/ses_source/fork", func(w http.ResponseWriter, _ *http.Request) {
		forks.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	})
	a, run := fakeRun(t, mux)
	st, srv, err := a.open(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	st.Fork, st.Session, st.Created = "ses_source", "", false
	if err := a.save(run.ID, st); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		a = NewAdapter(a.dir)
		seen, err := a.Observe(t.Context(), run, "server listening on "+srv.base, "")
		if seen.RuntimeSession != "" || !errors.Is(err, launch.ErrNativeUnavailable) {
			t.Fatalf("unconfirmed fork: %+v, %v", seen, err)
		}
	}
	if forks.Load() != 1 {
		t.Fatalf("attempted %d forks", forks.Load())
	}
}
