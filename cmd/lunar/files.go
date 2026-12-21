package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"slices"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/fileopen"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/deploy"
	"github.com/apogeedev/lunar/internal/runs"
)

// registerFiles opens the local files that Markdown links to, for the app page
// only. The page names the link's target and the run it is from, if any, never a
// folder: the run's own and the registered ones are allowed, and a relative target
// starts from the run's own. A remote run's links name files on its machine, so
// none of them is opened here, not even one under a registered folder.
func registerFiles(mux *http.ServeMux, app appSession, store *board.Store, agents *runs.Manager, opener *fileopen.Opener) {
	mux.HandleFunc("POST /api/files/open", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Target string `json:"target"`
			Run    string `json:"run"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes)).Decode(&in); err != nil {
			writeError(w, board.ErrInvalid)
			return
		}
		var base string
		var roots []string
		if in.Run != "" {
			run, err := agents.Run(r.Context(), in.Run)
			if err != nil {
				writeError(w, err)
				return
			}
			if run.Remote != nil {
				writeError(w, runs.ErrRemote)
				return
			}
			base = run.Cwd
			roots = append(roots, base)
		}
		settings, err := store.Settings(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}
		for _, folder := range settings.Folders {
			if folder.Available {
				roots = append(roots, folder.Path)
			}
		}
		if err := opener.Open(r.Context(), in.Target, base, roots); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
}

// registerRemoteFiles keeps remote text reads separate from local OS opening.
// The current profile supplies both the run and all permitted working roots.
func registerRemoteFiles(mux *http.ServeMux, app appSession, agents *runs.Manager, ssh *sshAccess) {
	mux.HandleFunc("POST /api/files/read", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		var in struct {
			Target string `json:"target"`
			Run    string `json:"run"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
		dec.DisallowUnknownFields()
		if dec.Decode(&in) != nil || remote.ValidID(in.Run) != nil || len(in.Target) > remote.MaxLinkBytes {
			writeError(w, board.ErrInvalid)
			return
		}
		if _, err := fileopen.LinkPaths(in.Target); err != nil {
			writeError(w, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		run, err := agents.Run(ctx, in.Run)
		if err != nil {
			writeError(w, err)
			return
		}
		if run.Remote == nil {
			writeFileReadError(w, remote.CodeFileNotAllowed)
			return
		}
		if ssh == nil {
			writeError(w, launch.ErrRemoteUnavailable)
			return
		}
		text, err := ssh.readRemoteFile(ctx, run, in.Target)
		var refused *remote.Error
		if errors.As(err, &refused) {
			writeFileReadError(w, refused.Code)
		} else if err != nil {
			writeError(w, err)
		} else {
			writeJSON(w, http.StatusOK, text)
		}
	}))
}

func (s *sshAccess) readRemoteFile(ctx context.Context, run runs.Run, target string) (remote.FileText, error) {
	var text remote.FileText
	id, err := run.LaunchIdentity()
	if err != nil || id.Installation != s.installation {
		return text, launch.ErrRemoteChanged
	}
	identity, roots, err := s.fileRoots(ctx, run.Remote.RemoteTarget)
	if err != nil {
		return text, err
	}
	lease := s.manager.AcquireReady(s.key(board.MachineID(id.Machine)), identity)
	if lease == nil {
		return text, launch.ErrRemoteUnavailable
	}
	defer lease.Release()
	caller, err := callerOf(lease.Link())
	if err != nil {
		return text, launch.ErrRemoteRelay
	}
	if conn, ok := caller.(interface{ Peer() remote.Peer }); ok {
		if conn.Peer().Identity != id.Identity {
			return text, launch.ErrRemoteChanged
		}
		if !conn.Peer().Has(remote.CapabilityFileRead) {
			return text, remote.Errorf(remote.CodeFileUnsupported, remote.NotApplied, "the relay does not support file reading")
		}
	}

	args, _ := json.Marshal(remote.FileReadArgs{Target: target, Roots: roots, Launch: id.Operation})
	reply, err := caller.Call(ctx, remote.Call{Op: remote.OpFileRead, Run: &id.RunRef, Args: args})
	if err != nil {
		var refused *remote.Error
		if errors.As(err, &refused) {
			return text, refused
		}
		return text, launch.ErrRemoteUnavailable
	}
	// Forgetting a machine, taking back trust, or removing a root while a read
	// is in flight must discard any answer already on its way.
	current, currentRoots, err := s.fileRoots(ctx, run.Remote.RemoteTarget)
	switch {
	case err != nil:
		return text, err
	case current != identity || !slices.Equal(roots, currentRoots):
		return text, remote.Errorf(remote.CodeFileNotAllowed, remote.NotApplied, "file access changed during the read")
	case reply.Pending || json.Unmarshal(reply.Result, &text) != nil || !path.IsAbs(text.Path) || len(text.Text) > remote.MaxFileBytes:
		return remote.FileText{}, launch.ErrRemoteRelay
	}
	return text, nil
}

func (s *sshAccess) fileRoots(ctx context.Context, from runs.RemoteTarget) (deploy.Remote, []string, error) {
	var none deploy.Remote
	denied := remote.Errorf(remote.CodeFileNotAllowed, remote.NotApplied, "the run's remote directory is not authorized")
	if s.ctx.Err() != nil || ctx.Err() != nil {
		return none, nil, launch.ErrRemoteUnavailable
	}
	m, err := s.machine(ctx, board.MachineID(from.Machine))
	if errors.Is(err, board.ErrMachineNotFound) {
		return none, nil, denied
	}
	if err != nil {
		return none, nil, err
	}
	r, ok, err := s.agreed(m.ID, m.Destination)
	if err != nil {
		return none, nil, err
	}
	if !ok || !r.Trusted() || r.Board.ID != from.Trust {
		return none, nil, denied
	}
	if r.Relay.Remote.ID() != from.Identity {
		return none, nil, launch.ErrRemoteChanged
	}
	var roots []string
	bound := false
	for _, t := range m.Targets {
		bound = bound || string(t.ID) == from.Target && t.Path == from.Cwd
		roots = append(roots, t.Path)
	}
	if !bound {
		return none, nil, denied
	}
	return r.Relay.Remote, roots, nil
}

func writeFileReadError(w http.ResponseWriter, code string) {
	var status int
	switch code {
	case remote.CodeInvalidArgs:
		status, code = http.StatusBadRequest, "invalid"
	case remote.CodeFileNotAllowed, remote.CodeFileInaccessible:
		status = http.StatusForbidden
	case remote.CodeNotFound, remote.CodeStaleGeneration, remote.CodeFileNotFound:
		status, code = http.StatusNotFound, remote.CodeFileNotFound
	case remote.CodeFileNotRegular, remote.CodeFileNotText:
		status = http.StatusUnprocessableEntity
	case remote.CodeFileTooLarge:
		status = http.StatusRequestEntityTooLarge
	case remote.CodeUnsupportedOp, remote.CodeFileUnsupported:
		status, code = http.StatusNotImplemented, remote.CodeFileUnsupported
	case remote.CodeWrongMachine, remote.CodeWrongProfile:
		writeError(w, launch.ErrRemoteChanged)
		return
	default:
		writeError(w, launch.ErrRemoteUnavailable)
		return
	}
	writeJSON(w, status, map[string]string{"error": code})
}
