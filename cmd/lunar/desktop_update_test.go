package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/apogeedev/lunar/internal/desktop"
	"github.com/apogeedev/lunar/internal/profile"
)

func TestDesktopUpdateChecksJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		wait := make(chan struct{})
		u := updates{inspect: func(context.Context) preparedUpdate { calls.Add(1); <-wait; return preparedUpdate{version: "2.2.10"} }}
		var wg sync.WaitGroup
		results := make([]updateStatus, 8)
		for i := range results {
			wg.Go(func() { results[i] = u.check(context.Background(), Binding{}) })
		}
		synctest.Wait()
		close(wait)
		wg.Wait()
		if calls.Load() != 1 || results[0].Token == "" {
			t.Fatal(calls.Load(), results)
		}
		for _, s := range results {
			if s != results[0] {
				t.Fatal(results)
			}
		}
	})
}

func TestDesktopUpdateRequest(t *testing.T) {
	cat, _ := openCatalog(t)
	offer := preparedUpdate{version: "2.2.10"}
	var gesture bool
	var starts int
	var decisions []bool
	var restart desktop.Restart
	var duringStart func()
	u := updates{
		inspect: func(context.Context) preparedUpdate { return offer },
		gesture: func(context.Context, string) bool { return gesture },
		start: func(context.Context, preparedUpdate) (*installer, string) {
			starts++
			if duringStart != nil {
				duringStart()
			}
			return &installer{finish: func(ok bool) { decisions = append(decisions, ok) }}, ""
		},
		restart: func(r desktop.Restart) { restart = r },
	}
	mux := http.NewServeMux()
	const path = "/api/desktop/update"
	registerUpdates(mux, "session", &macApp{Updates: &u})
	factory := newFake().factory(t)
	c, _ := testCoordinator(t, cat, func(ctx context.Context, b profile.Board, l *profile.Lock) (*boardService, error) {
		svc, err := factory(ctx, b, l)
		if err == nil {
			svc.Handler = mux
		}
		return svc, err
	})
	if err := c.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	extra, err := c.Add(t.Context(), "Second")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := c.Binding()
	send := func(method, body, session, binding string, want int) string {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set(sessionHeader, session)
		r.Header.Set(bindingHeader, binding)
		c.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s status %d want %d: %s", method, w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}
	status := func() string {
		var s updateStatus
		if err := json.Unmarshal([]byte(send("GET", "", "session", c.Token(b), 200)), &s); err != nil || s.State != "ready" {
			t.Fatal(s, err)
		}
		return `{"token":"` + s.Token + `"}`
	}
	post := func(body string, want int) { t.Helper(); send("POST", body, "session", c.Token(b), want) }
	body := status()
	send("POST", body, "session", "", 403)
	send("POST", body, "", c.Token(b), 403)
	post(strings.TrimSuffix(body, "}")+`,"path":"/tmp"}`, 409)
	post(body, 403)
	gesture = true
	post(body, 409)
	body = status()
	offer.hash = "changed"
	post(body, 409)
	if starts != 0 {
		t.Fatal("started without a fresh click")
	}
	body = status()
	duringStart = func() { post(body, 409) }
	post(body, 202)
	post(body, 409)
	if starts != 1 || !restart.Valid() {
		t.Fatal("duplicate or invalid restart")
	}
	if err := c.Select(extra.ID); err != nil {
		t.Fatal(err)
	}
	if restart.Valid() {
		t.Fatal("old generation stayed valid")
	}
	restart.Finish(false)
	post(body, 409)
	b, _ = c.Binding()
	duringStart = nil
	post(status(), 202)
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	if !restart.Valid() {
		t.Fatal("shutdown invalidated valid request")
	}
	for _, board := range c.Status() {
		lock, err := profile.AcquireDesktop(mustGet(t, cat, board.ID).Root)
		if err != nil {
			t.Fatal(err)
		}
		lock.Close()
	}
	restart.Finish(true)
	if len(decisions) != 2 || decisions[0] || !decisions[1] {
		t.Fatal(decisions)
	}
}

func TestDesktopUpdateUnavailable(t *testing.T) {
	for _, mac := range []*macApp{nil, {}} {
		mux := http.NewServeMux()
		registerUpdates(mux, "session", mac)
		for _, method := range []string{"GET", "POST"} {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(method, "/api/desktop/update", nil))
			if w.Code != 404 {
				t.Fatalf("unavailable %s: %d", method, w.Code)
			}
		}
	}
}

func TestDesktopUpdateAbandonedRequest(t *testing.T) {
	for _, reason := range []string{"cancelled", "switched", "lost helper", "permission"} {
		t.Run(reason, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			current := true
			ctx = context.WithValue(ctx, pinKey{}, &pin{current: func() bool { return current }})
			veto := false
			u := updates{
				inspect: func(context.Context) preparedUpdate { return preparedUpdate{version: "2.2.10"} },
				gesture: func(context.Context, string) bool { return true },
				start: func(context.Context, preparedUpdate) (*installer, string) {
					lost := make(chan struct{})
					switch reason {
					case "cancelled":
						cancel()
					case "switched":
						current = false
					case "lost helper":
						close(lost)
					case "permission":
						return nil, "permission"
					}
					return &installer{lost: lost, finish: func(ok bool) { veto = !ok }}, ""
				},
				restart: func(desktop.Restart) { t.Fatal("unexpected restart") },
			}
			s := u.check(ctx, Binding{})
			w := httptest.NewRecorder()
			u.install(w, httptest.NewRequestWithContext(ctx, "POST", "/api/desktop/update", strings.NewReader(`{"token":"`+s.Token+`"}`)))
			if reason == "permission" {
				if w.Code != 503 || !strings.Contains(w.Body.String(), "permission") {
					t.Fatal(w.Body)
				}
			} else if !veto || w.Code != 409 {
				t.Fatal(w.Code, veto)
			}
			if u.busy || u.check(t.Context(), Binding{}).Token == s.Token {
				t.Fatal("offer not consumed")
			}
		})
	}
}
