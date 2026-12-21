package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/codexrpc"
	"github.com/apogeedev/lunar/internal/onboarding"
	"github.com/apogeedev/lunar/internal/runtimes"
	"github.com/apogeedev/lunar/internal/signin"
)

const sessionHeader = "X-Lunar-Session"

// newOnboarding builds the flow controller that probes the real runtimes.
func newOnboarding(opts runtimes.Options) *onboarding.Controller {
	return onboarding.New(signin.Options(opts))
}

// appSession is the random token of this process's app page.
type appSession string

func newAppSession() appSession {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	return appSession(hex.EncodeToString(raw))
}

// guarded serves h only to requests carrying the token.
func (s appSession) guarded(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(sessionHeader)), []byte(s)) != 1 {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "no_session"})
			return
		}
		h(w, r)
	}
}

// registerOnboarding binds the onboarding API to the local app session: GET
// /api/session hands the page a random token for this process, and every
// onboarding call must echo it in a header a foreign page cannot set without
// a preflight this server never grants. Each flow additionally has its own
// nonce, so a second tab cannot drive another tab's attempt.
func registerOnboarding(mux *http.ServeMux, app appSession, flows *onboarding.Controller, opts runtimes.Options, mac *macApp) {
	guarded := app.guarded
	decode := func(w http.ResponseWriter, r *http.Request, v any) bool {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes)).Decode(v); err != nil {
			writeError(w, board.ErrInvalid)
			return false
		}
		return true
	}

	mux.HandleFunc("GET /api/session", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"token": string(app)})
	})
	// A user-triggered update of one explicitly named runtime. The answer is
	// the whitelisted state, fixed guidance and the re-probed row.
	mux.HandleFunc("POST /api/runtimes/{runtime}/update", guarded(func(w http.ResponseWriter, r *http.Request) {
		res, err := updateRuntime(r.Context(), r.PathValue("runtime"), opts, flows)
		if err != nil {
			writeError(w, err)
			return
		}
		if res.State == runtimes.UpdateUnsupported {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		writeJSON(w, http.StatusOK, res)
	}))
	mux.HandleFunc("POST /api/onboarding/{runtime}/start", guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Action string `json:"action"`
		}
		if r.ContentLength != 0 && !decode(w, r, &in) {
			return
		}
		st, err := flows.Start(r.Context(), r.PathValue("runtime"), in.Action)
		if err != nil {
			writeError(w, err)
			return
		}
		// The caller only learns the flow ID and nonce from this response; if
		// it cannot be delivered, nobody can cancel the flow, so release it.
		if r.Context().Err() != nil || !deliverJSON(w, http.StatusCreated, st) {
			_ = flows.Cancel(st.Flow, st.Nonce)
		}
	}))
	// Detailed provider-aware sign-in state and provider-scoped models.
	mux.HandleFunc("GET /api/runtimes/{runtime}/signin", guarded(func(w http.ResponseWriter, r *http.Request) {
		st, err := flows.Inspect(r.Context(), r.PathValue("runtime"))
		// A check that ran out of time is its own outcome, not a failed one.
		if errors.Is(err, context.DeadlineExceeded) {
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "timeout"})
			return
		}
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, st)
	}))
	mux.HandleFunc("GET /api/onboarding/runtimes/{runtime}/models", guarded(func(w http.ResponseWriter, r *http.Request) {
		models, err := flows.Models(r.Context(), r.PathValue("runtime"))
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "models_unavailable"})
			return
		}
		if models == nil {
			models = []codexrpc.Model{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"models": models})
	}))
	mux.HandleFunc("GET /api/onboarding/flows/{flow}", guarded(func(w http.ResponseWriter, r *http.Request) {
		st, err := flows.Status(r.PathValue("flow"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, st)
	}))
	mux.HandleFunc("POST /api/onboarding/flows/{flow}/input", guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Nonce    string `json:"nonce"`
			Question string `json:"question"`
			Value    string `json:"value"`
		}
		if !decode(w, r, &in) {
			return
		}
		flow := r.PathValue("flow")
		var err error
		if in.Question != "" {
			err = flows.Answer(flow, in.Nonce, in.Question, in.Value)
		} else {
			err = flows.Input(flow, in.Nonce, in.Value)
		}
		if err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	if mac != nil {
		// The app's window cannot open the provider's page as a browser does. The
		// request names the flow only: what opens is the link that the flow has
		// published.
		mux.HandleFunc("POST /api/onboarding/flows/{flow}/open", guarded(func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Nonce string `json:"nonce"`
			}
			if !decode(w, r, &in) {
				return
			}
			page, err := flows.Page(r.PathValue("flow"), in.Nonce)
			if err != nil {
				writeError(w, err)
				return
			}
			openSignInPage(w, r, mac, page)
		}))
	}
	mux.HandleFunc("POST /api/onboarding/flows/{flow}/cancel", guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Nonce string `json:"nonce"`
		}
		if !decode(w, r, &in) {
			return
		}
		if err := flows.Cancel(r.PathValue("flow"), in.Nonce); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
}

// openSignInPage has the Mac open a page that a sign-in has published. The log
// does not get the address.
func openSignInPage(w http.ResponseWriter, r *http.Request, mac *macApp, page string) {
	if err := mac.OpenURL(r.Context(), page); err != nil {
		log.Print("lunar: sign-in page: ", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "open_failed"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// registerSSHSignIns serves the sign-ins on SSH machines, which are described in
// docs/SSH_SETUP_API.md. Like those of this computer each has a nonce, so that
// only the page that asked for it can take part.
func registerSSHSignIns(mux *http.ServeMux, app appSession, ssh *sshAccess, mac *macApp,
	decode func(http.ResponseWriter, *http.Request, any) bool, answer func(http.ResponseWriter, int, any, error)) {
	const machine, flow = "/api/ssh/machines/{machine}/runtimes/{runtime}/signin", "/api/ssh/signins/{signin}"
	target := func(r *http.Request) (board.MachineID, string) {
		return board.MachineID(r.PathValue("machine")), r.PathValue("runtime")
	}
	// attempt serves an action that takes only the nonce.
	attempt := func(fn func(w http.ResponseWriter, r *http.Request, id, nonce string)) http.HandlerFunc {
		return app.guarded(func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Nonce string `json:"nonce"`
			}
			if decode(w, r, &in) {
				fn(w, r, r.PathValue("signin"), in.Nonce)
			}
		})
	}
	mux.HandleFunc("GET "+machine, app.guarded(func(w http.ResponseWriter, r *http.Request) {
		id, runtime := target(r)
		v, err := ssh.SignInMethods(r.Context(), id, runtime)
		answer(w, http.StatusOK, v, err)
	}))
	mux.HandleFunc("POST "+machine, app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Action string `json:"action"`
		}
		if !decode(w, r, &in) {
			return
		}
		id, runtime := target(r)
		v, err := ssh.PrepareSignIn(r.Context(), id, runtime, in.Action)
		answer(w, http.StatusCreated, v, err)
	}))
	mux.HandleFunc("GET "+flow, app.guarded(func(w http.ResponseWriter, r *http.Request) {
		v, err := ssh.SignIn(r.PathValue("signin"))
		answer(w, http.StatusOK, v, err)
	}))
	mux.HandleFunc("POST "+flow+"/confirm", attempt(func(w http.ResponseWriter, r *http.Request, id, nonce string) {
		v, err := ssh.ConfirmSignIn(r.Context(), id, nonce)
		answer(w, http.StatusAccepted, v, err)
	}))
	mux.HandleFunc("POST "+flow+"/cancel", attempt(func(w http.ResponseWriter, r *http.Request, id, nonce string) {
		v, err := ssh.CancelSignIn(id, nonce)
		answer(w, http.StatusOK, v, err)
	}))
	mux.HandleFunc("POST "+flow+"/input", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Nonce    string `json:"nonce"`
			Question string `json:"question"`
			Value    string `json:"value"`
		}
		if !decode(w, r, &in) {
			return
		}
		if err := ssh.AnswerSignIn(r.Context(), r.PathValue("signin"), in.Nonce, in.Question, in.Value); err != nil {
			answer(w, 0, nil, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	if mac != nil {
		mux.HandleFunc("POST "+flow+"/open", attempt(func(w http.ResponseWriter, r *http.Request, id, nonce string) {
			page, err := ssh.SignInPage(id, nonce)
			if err != nil {
				answer(w, 0, nil, err)
				return
			}
			openSignInPage(w, r, mac, page)
		}))
	}
}
