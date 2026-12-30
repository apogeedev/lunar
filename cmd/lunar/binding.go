package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// # Page bindings
//
// In the Mac app, one origin serves whichever board is shown, and the board
// shown can change while a page has requests, timers or a session renewal
// pending. So every page is bound, when the coordinator serves it, to the board
// and the activation generation it was served for, and says so in the
// X-Lunar-Binding header of every /api/ request. The binding is a capability
// the coordinator signs with a secret of this process; it holds no path and no
// directory.
//
// The generation counts the changes of the board shown. A page of generation 3
// is refused once the board shown has changed, also when it is changed back:
// A, B, A is three generations, and the page of the first has no claim on the
// last.
//
//	No header                      403 {"error":"binding_required"}
//	Not signed by this process     403 {"error":"binding_invalid"}
//	Not the board and generation
//	shown now                      409 {"error":"stale_profile"}
//	Board in maintenance, quitting 503 {"error":"maintenance" | "shutting_down"}
//
// All of these are answered before the request reaches any handler, and none is
// no_session, which the page renews its session token on, and then repeats the
// request once: a stale_profile request is never repeated. An accepted request
// holds a lease on its own board until it ends, so a switch neither stops it nor
// lets its answer be taken for another board's.
//
// The page gets its binding in the <meta name="lunar-binding"> of index.html,
// which the coordinator adds as it serves it, so that the page and its binding
// come from the same look at the board shown. A browser has none, and sends no
// header. Anything that calls the API of the app itself, such as the QA driver,
// reads that element of the page it works in; see docs/MACOS_APP.md.
const (
	bindingHeader  = "X-Lunar-Binding"
	bindingMeta    = "lunar-binding"
	profileMeta    = "lunar-profile"
	generationMeta = "lunar-generation"
)

// Binding is what a page is bound to.
type Binding struct {
	Board      string
	Generation uint64
}

func (c *coordinator) sign(payload string) string {
	m := hmac.New(sha256.New, c.secret[:])
	m.Write([]byte(payload))
	return hex.EncodeToString(m.Sum(nil))
}

// token is the capability of b.
func (c *coordinator) token(b Binding) string {
	payload := strconv.FormatUint(b.Generation, 10) + "." + b.Board
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + c.sign(payload)
}

// parse reads a capability this process signed.
func (c *coordinator) parse(token string) (Binding, bool) {
	enc, mac, ok := strings.Cut(token, ".")
	if !ok {
		return Binding{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return Binding{}, false
	}
	payload := string(raw)
	if !hmac.Equal([]byte(mac), []byte(c.sign(payload))) {
		return Binding{}, false
	}
	gen, board, ok := strings.Cut(payload, ".")
	n, err := strconv.ParseUint(gen, 10, 64)
	if !ok || err != nil || board == "" {
		return Binding{}, false
	}
	return Binding{Board: board, Generation: n}, true
}

// Binding is the board and generation shown now, as a page served now gets it.
func (c *coordinator) Binding() (Binding, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.viewLocked()
	if s == nil {
		return Binding{}, false
	}
	return Binding{Board: s.board.ID, Generation: c.gen}, true
}

// Token is the capability of b, as the page gets it.
func (c *coordinator) Token(b Binding) string { return c.token(b) }

// pin is what the coordinator knows of a request it has accepted.
type pin struct {
	Binding Binding
	Lease   *Lease
	current func() bool
}

type pinKey struct{}

func pinOf(ctx context.Context) *pin {
	p, _ := ctx.Value(pinKey{}).(*pin)
	return p
}

// needsBinding says whether the request is one of the API, or could change
// something: anything but the page's own files.
func needsBinding(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/api" {
		return true
	}
	return r.Method != http.MethodGet && r.Method != http.MethodHead
}

// ServeHTTP serves the page of the board shown, with its binding, and the API
// calls of pages from the board they are bound to, under a lease.
func (c *coordinator) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if needsBinding(r) {
		c.serveBound(w, r)
		return
	}
	c.mu.Lock()
	s := c.viewLocked()
	var l *Lease
	var err error
	var b Binding
	if s != nil {
		if l, err = c.leaseLocked(s); err == nil {
			b = Binding{Board: s.board.ID, Generation: c.gen}
		}
	}
	c.mu.Unlock()
	if l == nil {
		c.unavailable(w, err)
		return
	}
	defer l.Release()
	if r.URL.Path == "/" || r.URL.Path == "/index.html" {
		serveWithBinding(w, r, l.Service.Handler, c.token(b), b.Board, b.Generation)
		return
	}
	l.Service.Handler.ServeHTTP(w, r)
}

func (c *coordinator) serveBound(w http.ResponseWriter, r *http.Request) {
	token := r.Header.Get(bindingHeader)
	if token == "" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "binding_required"})
		return
	}
	b, ok := c.parse(token)
	if !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "binding_invalid"})
		return
	}
	c.mu.Lock()
	s := c.viewLocked()
	if s == nil || s.board.ID != b.Board || c.gen != b.Generation {
		c.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "stale_profile"})
		return
	}
	l, err := c.leaseLocked(s)
	c.mu.Unlock()
	if err != nil {
		code := "unavailable"
		switch {
		case errors.Is(err, ErrClosing):
			code = "shutting_down"
		case errors.Is(err, ErrQuiesced):
			code = "maintenance"
		}
		w.Header().Set("Retry-After", "2")
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": code})
		return
	}
	defer l.Release()
	ctx := context.WithValue(r.Context(), pinKey{}, &pin{Binding: b, Lease: l, current: func() bool {
		// Stop removes services. Check the generation without selecting a
		// replacement for the stopped board.
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.gen == b.Generation && c.shown == b.Board && !c.incomplete
	}})
	l.Service.Handler.ServeHTTP(w, r.WithContext(ctx))
}

// serveWithBinding serves the page with the binding in its head.
func serveWithBinding(w http.ResponseWriter, r *http.Request, h http.Handler, token, board string, gen uint64) {
	rec := &pageRecorder{header: http.Header{}, status: http.StatusOK}
	h.ServeHTTP(rec, r)
	body := rec.body.Bytes()
	if rec.status == http.StatusOK {
		meta := fmt.Sprintf("<meta name=%q content=%q>\n  <meta name=%q content=%q>\n  <meta name=%q content=%q>",
			bindingMeta, token, profileMeta, board, generationMeta, strconv.FormatUint(gen, 10))
		if i := bytes.Index(body, []byte("<head>")); i >= 0 {
			i += len("<head>")
			body = append(append(append([]byte{}, body[:i]...), "\n  "+meta...), body[i:]...)
		}
	}
	for k, v := range rec.header {
		w.Header()[k] = v
	}
	w.Header().Del("Content-Length")
	w.WriteHeader(rec.status)
	if r.Method != http.MethodHead {
		w.Write(body)
	}
}

type pageRecorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (p *pageRecorder) Header() http.Header         { return p.header }
func (p *pageRecorder) WriteHeader(status int)      { p.status = status }
func (p *pageRecorder) Write(b []byte) (int, error) { return p.body.Write(b) }
