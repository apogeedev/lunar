package desktop

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

func TestAllowedNavigation(t *testing.T) {
	for address, want := range map[string]bool{
		"wails://localhost":                       true,
		"wails://localhost/":                      true,
		"wails://localhost/#conversation=x":       true,
		"wails://localhost/api/board":             false,
		"wails://localhost:80/":                   false,
		"wails://user@localhost/":                 false,
		"wails://127.0.0.1/":                      false,
		"wails://localhost.example.com/":          false,
		"wails:localhost":                         false,
		"http://localhost/":                       false,
		"https://example.com/#wails://localhost/": false,
		"file:///":                                false,
		"about:blank":                             false,
		"data:text/html,x":                        false,
		"javascript:void(0)":                      false,
		"blob:wails://localhost/1":                false,
		"":                                        false,
		"wails://local host/":                     false,
	} {
		if got := allowedNavigation(address); got != want {
			t.Errorf("allowedNavigation(%q) = %v", address, got)
		}
	}
}

// request is one from the page, as Wails builds it.
func request(ctx context.Context, target string) *http.Request {
	return httptest.NewRequestWithContext(ctx, "GET", target, nil)
}

func TestGateRefuses(t *testing.T) {
	g := newGate()
	status := func(target string) int {
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, request(t.Context(), target))
		return rec.Code
	}
	if got := status("http://localhost/"); got != http.StatusServiceUnavailable {
		t.Errorf("before open: %d", got)
	}
	g.open(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	for target, want := range map[string]int{
		"http://localhost/":              http.StatusTeapot,
		"http://localhost/wailsx":        http.StatusTeapot,
		"http://localhost/wails/runtime": http.StatusNotFound,
		"http://localhost/wails":         http.StatusNotFound,
		"http://localhost:99/":           http.StatusForbidden,
		"http://127.0.0.1/":              http.StatusForbidden,
		"http://example.com/":            http.StatusForbidden,
	} {
		if got := status(target); got != want {
			t.Errorf("%s: %d, want %d", target, got, want)
		}
	}
	g.close(time.Second)
	if got := status("http://localhost/"); got != http.StatusServiceUnavailable {
		t.Errorf("after close: %d", got)
	}
}

func TestGateCloseDrainsThenCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		g.open(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/quick" {
				time.Sleep(time.Second)
				io.WriteString(w, "done")
				return
			}
			<-r.Context().Done()
		}))
		quick, hung := httptest.NewRecorder(), make(chan struct{})
		go g.ServeHTTP(quick, request(t.Context(), "http://localhost/quick"))
		go func() {
			g.ServeHTTP(httptest.NewRecorder(), request(t.Context(), "http://localhost/hung"))
			close(hung)
		}()
		synctest.Wait()
		start := time.Now()
		if g.close(2 * time.Second) {
			t.Fatal("forced drain reported success")
		}
		if took := time.Since(start); took != 2*time.Second {
			t.Errorf("close took %v", took)
		}
		if got := quick.Body.String(); got != "done" {
			t.Errorf("a request within the grace period answered %q", got)
		}
		<-hung
	})
}

// A handler that has to know whether its answer arrived must not be told so
// after the page has gone.
func TestGateFailsWritesOfCancelledRequests(t *testing.T) {
	g := newGate()
	g.open(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, "kept"); err != nil {
			t.Error(err)
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
	}))
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, request(t.Context(), "http://localhost/"))
	if rec.Body.String() != "kept" || !rec.Flushed {
		t.Errorf("body %q, flushed %v", rec.Body, rec.Flushed)
	}

	g.open(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := io.WriteString(w, "lost"); err == nil {
			t.Error("write succeeded")
		}
		if err := http.NewResponseController(w).Flush(); err == nil {
			t.Error("flush succeeded")
		}
	}))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	g.ServeHTTP(httptest.NewRecorder(), request(ctx, "http://localhost/"))
}
