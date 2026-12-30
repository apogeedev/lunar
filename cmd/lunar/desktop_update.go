package main

import (
	"context"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/apogeedev/lunar/internal/desktop"
)

type preparedUpdate struct {
	target, keg, version, hash, manual, previous string
	inode                                        uint64
}

type installer struct {
	finish func(bool)
	lost   <-chan struct{}
}

type updateStatus struct {
	State    string `json:"state"`
	Version  string `json:"version,omitempty"`
	Token    string `json:"token,omitempty"`
	Manual   string `json:"manual,omitempty"`
	Previous string `json:"previous,omitempty"`
}

// Shared by all boards. Status readers join a probe, but an install always
// inspects the filesystem anew and consumes the offer even on failure.
type updates struct {
	inspect func(context.Context) preparedUpdate
	gesture func(context.Context, string) bool
	start   func(context.Context, preparedUpdate) (*installer, string)
	restart func(desktop.Restart)

	mu       sync.Mutex
	checking chan struct{}
	busy     bool
	offer    preparedUpdate
	binding  Binding
	status   updateStatus
}

func (u *updates) check(ctx context.Context, b Binding) updateStatus {
	u.mu.Lock()
	if u.busy {
		u.mu.Unlock()
		return updateStatus{State: "pending"}
	}
	if done := u.checking; done != nil {
		u.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return updateStatus{State: "idle"}
		}
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.busy {
			return updateStatus{State: "pending"}
		}
		return u.statusFor(b, u.offer)
	}
	u.checking = make(chan struct{})
	u.mu.Unlock()
	probe, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	offer := u.inspect(probe)
	u.mu.Lock()
	defer u.mu.Unlock()
	close(u.checking)
	u.checking = nil
	return u.statusFor(b, offer)
}

// The probe is app-wide. If a new page joined during activation it gets
// its own token. A late reader cannot move the offer back a generation.
// Caller holds mu.
func (u *updates) statusFor(b Binding, offer preparedUpdate) updateStatus {
	if b.Generation < u.binding.Generation {
		return updateStatus{State: "idle"}
	}
	if u.binding != b || offer != u.offer || u.status.Token == "" {
		u.binding, u.offer = b, offer
		u.status = updateStatus{State: "idle"}
		if offer.version != "" {
			u.status = updateStatus{State: "ready", Token: string(newAppSession()), Version: offer.version, Manual: offer.manual, Previous: offer.previous}
		}
	}
	return u.status
}

func registerUpdates(mux *http.ServeMux, app appSession, mac *macApp) {
	if mac == nil || mac.Updates == nil {
		return
	}
	u := mac.Updates
	mux.HandleFunc("GET /api/desktop/update", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		p := pinOf(r.Context())
		if p == nil {
			writeJSON(w, 403, map[string]string{"error": "binding_required"})
			return
		}
		writeJSON(w, 200, u.check(r.Context(), p.Binding))
	}))
	mux.HandleFunc("POST /api/desktop/update", app.guarded(u.install))
}

func (u *updates) install(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p := pinOf(ctx)
	fail := func(status int, code string) { writeJSON(w, status, map[string]string{"error": code}) }
	if p == nil || p.current == nil {
		fail(403, "binding_required")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256))
	if err != nil || r.URL.RawQuery != "" {
		fail(400, "invalid")
		return
	}
	u.mu.Lock()
	if u.busy || u.checking != nil {
		u.mu.Unlock()
		fail(409, "busy")
		return
	}
	// Match the one compact JSON shape emitted by the adapter. This also
	// rejects duplicate keys, command arguments and trailing data.
	token := u.status.Token
	if token == "" || p.Binding != u.binding || string(body) != `{"token":"`+token+`"}` {
		u.mu.Unlock()
		fail(409, "stale_update")
		return
	}
	offer := u.offer
	u.busy = true
	u.status = updateStatus{}
	u.mu.Unlock()
	release := func() { u.mu.Lock(); u.busy = false; u.mu.Unlock() }
	handedOff := false
	defer func() {
		if !handedOff {
			release()
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if !u.gesture(ctx, token) {
		fail(403, "gesture_required")
		return
	}
	if u.inspect(ctx) != offer || !p.current() || ctx.Err() != nil {
		fail(409, "stale_update")
		return
	}
	child, code := u.start(ctx, offer)
	if code != "" {
		fail(503, code)
		return
	}
	// Leave headroom inside the helper’s 30-second decision window.
	deadline := time.Now().Add(28 * time.Second)
	valid := func() bool {
		select {
		case <-child.lost:
			return false
		default:
			return time.Now().Before(deadline) && p.current()
		}
	}
	if !valid() || ctx.Err() != nil {
		child.finish(false)
		fail(409, "stale_update")
		return
	}
	if !deliverJSON(w, 202, map[string]string{"state": "pending"}) || ctx.Err() != nil {
		child.finish(false)
		return
	}
	handedOff = true
	u.restart(desktop.Restart{Token: token, Valid: valid, Finish: func(ok bool) {
		child.finish(ok)
		if !ok {
			release()
		}
	}})
}
