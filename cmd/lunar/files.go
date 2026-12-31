package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/fileopen"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/profiletransfer"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/deploy"
	"github.com/apogeedev/lunar/internal/runs"
)

// registerFiles opens local Markdown links and saved copies for the app page
// only. Links default to the run's own and registered folders. The page can
// explicitly allow an outside file for one request. Relative targets start
// from the run's folder, and remote runs are refused.
func registerFiles(mux *http.ServeMux, app appSession, store *board.Store, agents *runs.Manager, opener *fileopen.Opener) {
	mux.HandleFunc("POST /api/files/open", app.guarded(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Target  string `json:"target"`
			Run     string `json:"run"`
			Outside bool   `json:"outside"`
			Saved   bool   `json:"saved"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes)).Decode(&in); err != nil {
			writeError(w, board.ErrInvalid)
			return
		}
		if in.Saved {
			if in.Run != "" || in.Outside {
				writeError(w, board.ErrInvalid)
				return
			}
			if err := opener.OpenSaved(r.Context(), in.Target); err != nil {
				writeError(w, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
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
		if err := opener.Open(r.Context(), in.Target, base, roots, in.Outside); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
}

const fileChunkTimeout = 10 * time.Second

type remoteFileLink struct {
	Target string `json:"target"`
	Run    string `json:"run"`
}

func registerRemoteFiles(mux *http.ServeMux, app appSession, agents *runs.Manager, ssh *sshAccess, downloads func() (string, error)) {
	for _, action := range []string{"read", "inspect", "download"} {
		mux.HandleFunc("POST /api/files/"+action, app.guarded(func(w http.ResponseWriter, r *http.Request) {
			var in remoteFileLink
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
			dec.DisallowUnknownFields()
			if dec.Decode(&in) != nil || dec.Decode(new(json.RawMessage)) != io.EOF ||
				remote.ValidID(in.Run) != nil || len(in.Target) > remote.MaxLinkBytes {
				writeError(w, board.ErrInvalid)
				return
			}
			if _, err := fileopen.LinkPaths(in.Target); err != nil {
				writeError(w, err)
				return
			}
			file := remoteFileRequest{agents: agents, ssh: ssh, link: in}
			var err error
			switch action {
			case "download":
				err = file.save(w, r, downloads)
			case "inspect":
				var chunk remote.FileDownload
				chunk, err = file.chunk(r.Context(), remote.FileDownloadArgs{Inspect: true})
				if err == nil {
					w.Header().Set("ETag", fileTag(chunk))
					writeJSON(w, http.StatusOK, struct {
						Path    string `json:"path"`
						Size    int64  `json:"size"`
						Outside bool   `json:"outside"`
					}{chunk.Path, chunk.Size, chunk.Outside})
				}
			case "read":
				var result remote.FileText
				ctx, cancel := context.WithTimeout(r.Context(), fileChunkTimeout)
				defer cancel()
				reply, callErr := file.call(ctx, remote.OpFileRead, remote.CapabilityFileRead, nil)
				err = callErr
				if err == nil {
					if json.Unmarshal(reply.Result, &result) != nil || !path.IsAbs(result.Path) || len(result.Text) > remote.MaxFileBytes {
						err = launch.ErrRemoteRelay
					} else {
						writeJSON(w, http.StatusOK, result)
					}
				}
			}
			if err != nil {
				writeRemoteFileError(w, err, action != "read")
			}
		}))
	}
}

type remoteFileRequest struct {
	agents *runs.Manager
	ssh    *sshAccess
	link   remoteFileLink
}

func (f remoteFileRequest) authorizedRun(ctx context.Context) (runs.Run, error) {
	run, err := f.agents.Run(ctx, f.link.Run)
	if err != nil {
		return run, err
	}
	if run.Remote == nil {
		return run, fileRefusal(remote.CodeFileNotAllowed)
	}
	if f.ssh == nil {
		return run, launch.ErrRemoteUnavailable
	}
	return run, nil
}

func (f remoteFileRequest) call(ctx context.Context, op, capability string, download *remote.FileDownloadArgs) (remote.Reply, error) {
	var none remote.Reply
	run, err := f.authorizedRun(ctx)
	if err != nil {
		return none, err
	}
	s := f.ssh
	id, err := run.LaunchIdentity()
	if err != nil || id.Installation != s.installation {
		return none, launch.ErrRemoteChanged
	}
	identity, roots, err := s.fileRoots(ctx, run.Remote.RemoteTarget)
	if err != nil {
		return none, err
	}
	lease := s.manager.AcquireReady(s.key(board.MachineID(id.Machine)), identity)
	if lease == nil {
		return none, launch.ErrRemoteUnavailable
	}
	defer lease.Release()
	caller, err := callerOf(lease.Link())
	if err != nil {
		return none, launch.ErrRemoteRelay
	}
	if conn, ok := caller.(interface{ Peer() remote.Peer }); ok {
		if conn.Peer().Identity != id.Identity {
			return none, launch.ErrRemoteChanged
		}
		if !conn.Peer().Has(capability) {
			return none, fileRefusal(remote.CodeFileUnsupported)
		}
	}

	var args []byte
	if download == nil {
		args, _ = json.Marshal(remote.FileReadArgs{Target: f.link.Target, Roots: roots, Launch: id.Operation})
	} else {
		download.Target, download.Roots, download.Launch = f.link.Target, roots, id.Operation
		args, _ = json.Marshal(download)
	}
	reply, err := caller.Call(ctx, remote.Call{Op: op, Run: &id.RunRef, Args: args})
	if err != nil {
		var refused *remote.Error
		if errors.As(err, &refused) {
			return none, refused
		}
		return none, launch.ErrRemoteUnavailable
	}
	// Discard replies that raced with a change to file access.
	current, currentRoots, err := s.fileRoots(ctx, run.Remote.RemoteTarget)
	switch {
	case err != nil:
		return none, err
	case current != identity || !slices.Equal(roots, currentRoots):
		return none, fileRefusal(remote.CodeFileNotAllowed)
	case reply.Pending:
		return none, launch.ErrRemoteRelay
	}
	return reply, nil
}

func (f remoteFileRequest) chunk(ctx context.Context, args remote.FileDownloadArgs) (remote.FileDownload, error) {
	ctx, cancel := context.WithTimeout(ctx, fileChunkTimeout)
	defer cancel()
	var chunk remote.FileDownload
	reply, err := f.call(ctx, remote.OpFileDownload, remote.CapabilityFileDownload, &args)
	if err != nil {
		return chunk, err
	}
	if json.Unmarshal(reply.Result, &chunk) != nil || !path.IsAbs(chunk.Path) || path.Clean(chunk.Path) != chunk.Path ||
		chunk.Path == "/" || strings.ContainsFunc(chunk.Path, unicode.IsControl) ||
		chunk.Size < args.Offset || chunk.Size > remote.MaxDownloadBytes || chunk.Version == "" {
		return chunk, launch.ErrRemoteRelay
	}
	if args.Version != "" && args.Version != chunk.Version {
		return chunk, fileRefusal(remote.CodeFileChanged)
	}
	n := int64(len(chunk.Data))
	if n > remote.MaxDownloadChunkBytes || n > chunk.Size-args.Offset ||
		(args.Inspect && n != 0) || (!args.Inspect && n == 0 && args.Offset < chunk.Size) {
		return chunk, launch.ErrRemoteRelay
	}
	return chunk, nil
}

// The dialog can bind its click to the path, scope and version it displayed.
func fileTag(file remote.FileDownload) string {
	meta := file
	meta.Data = nil
	raw, _ := json.Marshal(meta)
	return fmt.Sprintf(`"%x"`, sha256.Sum256(raw))
}

func homeDownloads() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Downloads"), nil
}

func (s *sshAccess) trackFileDownload(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	if s.leftBy(ctx) || s.ctx.Err() != nil {
		cancel()
	}
	if s.downloads == nil {
		s.downloads = make(map[context.Context]context.CancelFunc)
	}
	s.downloads[ctx] = cancel
	s.mu.Unlock()
	stop := context.AfterFunc(s.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
		s.mu.Lock()
		delete(s.downloads, ctx)
		s.mu.Unlock()
	}
}

func (f remoteFileRequest) save(w http.ResponseWriter, r *http.Request, downloads func() (string, error)) error {
	ctx := r.Context()
	if f.ssh != nil {
		var done func()
		ctx, done = f.ssh.trackFileDownload(ctx)
		defer done()
	}
	first, err := f.chunk(ctx, remote.FileDownloadArgs{})
	if err != nil {
		return err
	}
	if tag := r.Header.Get("If-Match"); tag != "" && tag != fileTag(first) {
		return fileRefusal(remote.CodeFileChanged)
	}
	dir, err := downloads()
	if err != nil {
		return fileRefusal(downloadDiskError(err))
	}
	tmp, err := os.CreateTemp(dir, ".lunar-download-*")
	if err != nil {
		return fileRefusal(downloadDiskError(err))
	}
	defer func() {
		tmp.Close()
		os.Remove(tmp.Name())
	}()

	w.Header().Set("Content-Type", "application/x-ndjson")
	enc := json.NewEncoder(w)
	flush := http.NewResponseController(w).Flush
	send := func(record any) bool { return enc.Encode(record) == nil && flush() == nil }
	progress := func(received int64) bool {
		return send(struct {
			Received int64 `json:"received"`
			Size     int64 `json:"size"`
		}{received, first.Size})
	}
	if !progress(0) {
		return nil
	}
	err = f.transfer(ctx, tmp, first, progress)
	if err == nil {
		if closeErr := tmp.Close(); closeErr != nil {
			err = fileRefusal(downloadDiskError(closeErr))
		}
	}
	if err == nil {
		// Access can change while flushing the last progress record.
		check, cancel := context.WithTimeout(ctx, fileChunkTimeout)
		run, checkErr := f.authorizedRun(check)
		if checkErr == nil {
			_, _, checkErr = f.ssh.fileRoots(check, run.Remote.RemoteTarget)
		}
		cancel()
		err = checkErr
	}
	if err == nil {
		// Publish under the same lock used to retire a profile's downloads.
		f.ssh.mu.Lock()
		var saved string
		if ctx.Err() == nil && f.ssh.ctx.Err() == nil {
			saved, err = publishDownload(ctx, tmp.Name(), dir, path.Base(first.Path))
		}
		f.ssh.mu.Unlock()
		if saved != "" {
			send(map[string]string{"path": saved})
			return nil
		}
	}
	if ctx.Err() == nil && err != nil && !errors.Is(err, context.Canceled) {
		_, code := remoteFileError(err, true)
		send(map[string]string{"error": code})
	}
	return nil
}

func (f remoteFileRequest) transfer(ctx context.Context, tmp *os.File, first remote.FileDownload, progress func(int64) bool) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	chunk := first
	var received int64
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n, err := tmp.Write(chunk.Data)
		received += int64(n)
		if err != nil {
			return fileRefusal(downloadDiskError(err))
		}
		if received == first.Size {
			if !progress(received) {
				return context.Canceled
			}
			return nil
		}
		args := remote.FileDownloadArgs{Offset: received, Version: first.Version}
		chunk, err = f.nextChunk(ctx, args, ticker.C, func() bool { return progress(received) })
		if err != nil {
			return err
		}
		if chunk.Path != first.Path || chunk.Size != first.Size || chunk.Outside != first.Outside {
			return fileRefusal(remote.CodeFileChanged)
		}
	}
}

// Keep reporting progress while the single outstanding relay call is slow.
func (f remoteFileRequest) nextChunk(ctx context.Context, args remote.FileDownloadArgs, tick <-chan time.Time, progress func() bool) (remote.FileDownload, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		chunk remote.FileDownload
		err   error
	}
	done := make(chan result, 1)
	go func() {
		chunk, err := f.chunk(ctx, args)
		done <- result{chunk, err}
	}()
	for {
		select {
		case reply := <-done:
			return reply.chunk, reply.err
		case <-tick:
			if !progress() {
				cancel()
				<-done
				return remote.FileDownload{}, context.Canceled
			}
		}
	}
}

func publishDownload(ctx context.Context, temp, dir, name string) (string, error) {
	ext := filepath.Ext(name)
	if ext == name {
		ext = ""
	}
	stem := strings.TrimSuffix(name, ext)
	for i := 1; ctx.Err() == nil; i++ {
		candidate := name
		if i > 1 {
			candidate = fmt.Sprintf("%s %d%s", stem, i, ext)
		}
		dest := filepath.Join(dir, candidate)
		err := profiletransfer.RenameNoReplace(temp, dest)
		switch {
		case err == nil:
			return dest, nil
		case !errors.Is(err, os.ErrExist):
			return "", fileRefusal(downloadDiskError(err))
		}
	}
	return "", ctx.Err()
}

func downloadDiskError(err error) string {
	switch {
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return "downloads_full"
	case errors.Is(err, os.ErrPermission), errors.Is(err, syscall.EROFS):
		return "downloads_denied"
	default:
		return "downloads_unavailable"
	}
}

func fileRefusal(code string) *remote.Error {
	return remote.Errorf(code, remote.NotApplied, "file request refused")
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

func writeRemoteFileError(w http.ResponseWriter, err error, download bool) {
	status, code := remoteFileError(err, download)
	if code == "" {
		writeError(w, err)
		return
	}
	writeJSON(w, status, map[string]string{"error": code})
}

func remoteFileError(err error, download bool) (int, string) {
	var refused *remote.Error
	if !errors.As(err, &refused) {
		switch {
		case errors.Is(err, launch.ErrRemoteChanged):
			return http.StatusConflict, "remote_machine_changed"
		case errors.Is(err, launch.ErrRemoteRelay):
			return http.StatusConflict, "remote_relay_unsupported"
		case errors.Is(err, runs.ErrNotFound):
			return http.StatusNotFound, "run_not_found"
		case errors.Is(err, launch.ErrRemoteUnavailable), errors.Is(err, context.DeadlineExceeded):
			return http.StatusServiceUnavailable, "remote_unreachable"
		case download:
			return http.StatusInternalServerError, "download_failed"
		default:
			return 0, ""
		}
	}
	code := refused.Code
	switch code {
	case remote.CodeInvalidArgs:
		return http.StatusBadRequest, "invalid"
	case remote.CodeFileNotAllowed, remote.CodeFileInaccessible, "downloads_denied":
		return http.StatusForbidden, code
	case remote.CodeNotFound, remote.CodeStaleGeneration, remote.CodeFileNotFound:
		return http.StatusNotFound, remote.CodeFileNotFound
	case remote.CodeFileNotRegular, remote.CodeFileNotText:
		return http.StatusUnprocessableEntity, code
	case remote.CodeFileTooLarge:
		return http.StatusRequestEntityTooLarge, code
	case remote.CodeFileChanged:
		return http.StatusConflict, code
	case "downloads_full":
		return http.StatusInsufficientStorage, code
	case "downloads_unavailable":
		return http.StatusInternalServerError, code
	case remote.CodeUnsupportedOp, remote.CodeFileUnsupported:
		if download {
			return http.StatusNotImplemented, "file_download_unsupported"
		}
		return http.StatusNotImplemented, remote.CodeFileUnsupported
	case remote.CodeWrongMachine, remote.CodeWrongProfile:
		return http.StatusConflict, "remote_machine_changed"
	default:
		return http.StatusServiceUnavailable, "remote_unreachable"
	}
}
