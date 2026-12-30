// Package desktop shows Lunar in a native macOS window. It is the only package
// that imports Wails, and all of it but the request gate in this file is built
// only for macOS with the "desktop" build tag.
package desktop

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// The page's origin is wails://localhost. WebKit hands its requests to this
// process directly, so no port is open.
const (
	originScheme = "wails"
	originHost   = "localhost"
)

// allowedNavigation reports whether the window may load address: only the page
// itself. Its routes are fragments, so every other path is refused too.
func allowedNavigation(address string) bool {
	u, err := url.Parse(address)
	return err == nil && u.Scheme == originScheme && u.Host == originHost && u.User == nil && (u.Path == "" || u.Path == "/")
}

// gate passes the window's requests on to the board, from open until close.
type gate struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu     sync.Mutex // orders active.Add and close
	next   http.Handler
	active sync.WaitGroup
}

func newGate() *gate {
	g := &gate{}
	g.ctx, g.cancel = context.WithCancel(context.Background())
	return g
}

// open starts passing requests on to next.
func (g *gate) open(next http.Handler) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.next = next
}

// close refuses further requests, gives those under way the grace period, then
// cancels the rest and gives them as long again to return. Only an unforced drain succeeds.
func (g *gate) close(grace time.Duration) bool {
	g.mu.Lock()
	g.next = nil
	g.mu.Unlock()
	idle := make(chan struct{})
	go func() { g.active.Wait(); close(idle) }()
	defer g.cancel()
	for attempt := range 2 {
		select {
		case <-idle:
			return attempt == 0
		case <-time.After(grace):
			g.cancel()
		}
	}
	return false
}

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Other hosts and ports of the scheme reach this process as well, but are
	// other origins.
	if r.Host != originHost {
		http.Error(w, "forbidden host", http.StatusForbidden)
		return
	}
	// Wails answers these itself, with control over windows, the clipboard and
	// more. The page uses none of it.
	if r.URL.Path == "/wails" || strings.HasPrefix(r.URL.Path, "/wails/") {
		http.NotFound(w, r)
		return
	}
	g.mu.Lock()
	next := g.next
	if next != nil {
		g.active.Add(1)
	}
	g.mu.Unlock()
	if next == nil {
		http.Error(w, "shutting down", http.StatusServiceUnavailable)
		return
	}
	defer g.active.Done()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(g.ctx, cancel)()
	next.ServeHTTP(&response{w, ctx}, r.WithContext(ctx))
}

// response fails the writes of a request that was cancelled, as a closed
// connection would. Wails drops them and reports success.
type response struct {
	http.ResponseWriter
	ctx context.Context
}

func (w *response) Write(b []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.ResponseWriter.Write(b)
}

func (w *response) FlushError() error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}
