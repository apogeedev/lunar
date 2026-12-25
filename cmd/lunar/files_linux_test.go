package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
	"golang.org/x/sys/unix"
)

func TestRemoteFileRead(t *testing.T) {
	l := newLab(t)
	c := newClient(l)
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	otherRoot := filepath.Join(l.home, "another working folder")
	foreignRoot := filepath.Join(l.home, "other host folder")
	check(os.Mkdir(otherRoot, 0o755))
	check(os.Mkdir(foreignRoot, 0o755))
	machine, err := c.ssh.machine(ctx, c.machine)
	check(err)
	other, err := c.Board.AddRemoteTarget(ctx, machine.Destination, otherRoot)
	check(err)
	_, err = c.Board.AddRemoteTarget(ctx, "other-host", foreignRoot)
	check(err)

	name := "文 draft.md"
	doc := filepath.Join(l.work, name)
	otherFile := filepath.Join(otherRoot, "notes")
	foreignFile := filepath.Join(foreignRoot, "notes")
	check(os.WriteFile(doc, []byte("one\ntwo 世界\n<script>\n"), 0o644))
	check(os.WriteFile(doc+":42", []byte("literal name"), 0o644))
	check(os.WriteFile(otherFile, []byte("another root"), 0o644))
	check(os.WriteFile(foreignFile, []byte("wrong host"), 0o644))
	check(os.WriteFile(filepath.Join(l.work, "binary"), []byte{'a', 0, 'b'}, 0o644))
	check(os.WriteFile(filepath.Join(l.work, "large"), []byte(strings.Repeat("x", remote.MaxFileBytes+1)), 0o644))
	check(os.WriteFile(filepath.Join(l.work, "limit"), []byte(strings.Repeat("x", remote.MaxFileBytes)), 0o644))
	check(os.WriteFile(filepath.Join(l.work, "private"), []byte("private"), 0))
	check(os.Symlink(foreignFile, filepath.Join(l.work, "escape")))
	check(os.Symlink("../"+filepath.Base(foreignRoot), filepath.Join(l.work, "escape-dir")))
	check(os.Symlink(name, filepath.Join(l.work, "internal")))
	check(unix.Mkfifo(filepath.Join(l.work, "pipe"), 0o644))
	if _, err := c.Board.AddFolder(ctx, l.work); err != nil {
		t.Fatal(err)
	}
	run := c.launch("remote-files", "fixture:stay")
	p := newSSHPage(t, c.Handler, "", c.application)
	body := func(target string) string {
		raw, _ := json.Marshal(map[string]string{"run": run.ID, "target": target})
		return string(raw)
	}
	const endpoint = "/api/files/read"
	rec := call(p.h, "POST", endpoint, p.binding, body(doc))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "no_session") {
		t.Fatalf("unguarded read: %d %s", rec.Code, rec.Body)
	}
	contents := "one\ntwo 世界\n<script>\n"
	for _, tc := range []struct{ link, display, text string }{
		{doc, doc, contents},
		{"./" + name + ":2:1", doc, contents},
		{"%E6%96%87%20draft.md#L2C1", doc, contents},
		{name + ":42", doc + ":42", "literal name"},
		{otherFile + ":3", otherFile, "another root"},
		{"internal", filepath.Join(l.work, "internal"), contents},
		{"limit", filepath.Join(l.work, "limit"), strings.Repeat("x", remote.MaxFileBytes)},
	} {
		t.Run(tc.link, func(t *testing.T) {
			var got remote.FileText
			p.do("POST", endpoint, body(tc.link), http.StatusOK, &got)
			if got.Path != tc.display || got.Text != tc.text {
				t.Fatalf("file result path %q and %d bytes", got.Path, len(got.Text))
			}
		})
	}
	for _, tc := range []struct {
		link   string
		status int
		code   string
	}{
		{foreignFile, 403, remote.CodeFileNotAllowed},
		{"../" + filepath.Base(otherRoot) + "/notes", 403, remote.CodeFileNotAllowed},
		{"%2e%2e/notes", 403, remote.CodeFileNotAllowed},
		{"escape", 403, remote.CodeFileNotAllowed},
		{"escape-dir/notes", 403, remote.CodeFileNotAllowed},
		{"pipe", 422, remote.CodeFileNotRegular},
		{l.work, 422, remote.CodeFileNotRegular},
		{"binary", 422, remote.CodeFileNotText},
		{"large", 413, remote.CodeFileTooLarge},
		{"missing", 404, remote.CodeFileNotFound},
	} {
		p.refused("POST", endpoint, body(tc.link), tc.status, tc.code)
	}
	if os.Getuid() != 0 {
		p.refused("POST", endpoint, body("private"), 403, remote.CodeFileInaccessible)
	}
	p.refused("POST", "/api/files/open", body(doc), 409, "remote_run")
	lease, err := c.ssh.Lease(ctx, c.machine)
	check(err)
	defer lease.Release()
	caller, err := callerOf(lease.Link())
	check(err)
	for _, tc := range []struct {
		launch     string
		generation uint64
		code       string
	}{
		{"wrong-launch", run.Remote.Generation, remote.CodeNotFound},
		{run.Remote.Operation, run.Remote.Generation + 1, remote.CodeStaleGeneration},
	} {
		args, _ := json.Marshal(remote.FileReadArgs{Target: name, Launch: tc.launch, Roots: []string{l.work}})
		ref := remote.RunRef{Run: run.ID, Generation: tc.generation}
		_, err := caller.Call(ctx, remote.Call{Op: remote.OpFileRead, Run: &ref, Args: args})
		var refused *remote.Error
		if !errors.As(err, &refused) || refused.Code != tc.code {
			t.Fatalf("file.read with %+v and launch %q: %v", ref, tc.launch, err)
		}
	}

	another := newClient(l)
	otherPage := newSSHPage(t, another.Handler, "", another.application)
	otherPage.refused("POST", endpoint, body(doc), 404, "run_not_found")

	check(c.Board.RemoveRemoteTarget(ctx, other.ID))
	p.refused("POST", endpoint, body(otherFile), 403, remote.CodeFileNotAllowed)
	// The registered root itself must still be a canonical directory on Linux.
	moved := l.work + "-moved"
	check(os.Rename(l.work, moved))
	check(os.Symlink(moved, l.work))
	p.refused("POST", endpoint, body(doc), 403, remote.CodeFileNotAllowed)
	check(os.Remove(l.work))
	check(os.Rename(moved, l.work))

	l.setDown(true)
	c.wait("offline", func() bool { return !c.connected() })
	p.refused("POST", endpoint, body(doc), 503, "remote_unreachable")
	l.setDown(false)
	c.wait("online", c.connected)
	_, err = c.ssh.RevokeTrust(ctx, c.machine)
	check(err)
	p.refused("POST", endpoint, body(doc), 403, remote.CodeFileNotAllowed)
	check(c.Board.RemoveRemoteMachine(ctx, c.machine))
	p.refused("POST", endpoint, body(doc), 403, remote.CodeFileNotAllowed)
}

func TestRemoteFileDownload(t *testing.T) {
	l := newLab(t)
	c := newClient(l)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	run := c.launch("remote-download", "fixture:stay")
	dir := t.TempDir()
	mux := http.NewServeMux()
	registerRemoteFiles(mux, "fixture-session", c.Runs, c.ssh, func() (string, error) { return dir, nil })
	body := func(target string) string {
		raw, _ := json.Marshal(remoteFileLink{Target: target, Run: run.ID})
		return string(raw)
	}
	request := func(endpoint, target string) *http.Request {
		r := httptest.NewRequest("POST", "/api/files/"+endpoint, strings.NewReader(body(target)))
		r.Header.Set(sessionHeader, "fixture-session")
		return r
	}
	perform := func(r *http.Request) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		return rec
	}

	data := bytes.Repeat([]byte{0, 255, 17, 131}, remote.MaxDownloadChunkBytes/2)
	outside := filepath.Join(l.home, "audio.wav")
	inside := filepath.Join(l.work, "inside.mp3")
	check(os.WriteFile(outside, data, 0o644))
	check(os.WriteFile(inside, data, 0o644))
	check(os.WriteFile(filepath.Join(dir, "audio.wav"), []byte("existing"), 0o600))
	for _, target := range []string{outside, inside} {
		rec := perform(request("inspect", target))
		var details remote.FileDownload
		check(json.Unmarshal(rec.Body.Bytes(), &details))
		if rec.Code != 200 || details.Outside != (target == outside) || details.Path != target || details.Size != int64(len(data)) {
			t.Fatalf("inspect: %d %s", rec.Code, rec.Body)
		}
		r := request("download", target)
		r.Header.Set("If-Match", rec.Header().Get("ETag"))
		want := filepath.Join(dir, filepath.Base(target))
		if details.Outside {
			want = filepath.Join(dir, "audio 2.wav")
		}
		rec = perform(r)
		wantFinal, _ := json.Marshal(map[string]string{"path": want})
		if rec.Code != 200 || !rec.Flushed || rec.Header().Get("Content-Type") != "application/x-ndjson" ||
			!strings.HasSuffix(rec.Body.String(), string(wantFinal)+"\n") {
			t.Fatalf("download: %d %s", rec.Code, rec.Body)
		}
		got, err := os.ReadFile(want)
		check(err)
		info, err := os.Stat(want)
		check(err)
		if sha256.Sum256(got) != sha256.Sum256(data) || info.Mode().Perm() != 0o600 {
			t.Fatal("saved bytes or permissions differ")
		}
	}
	got, err := os.ReadFile(filepath.Join(dir, "audio.wav"))
	check(err)
	if string(got) != "existing" {
		t.Fatal("original file was overwritten")
	}

	for _, size := range []int{12, remote.MaxFileBytes + 1} {
		text := strings.Repeat("x", size)
		name := fmt.Sprintf("text-%d.txt", size)
		check(os.WriteFile(filepath.Join(l.work, name), []byte(text), 0o644))
		if size <= remote.MaxFileBytes {
			rec := perform(request("read", name))
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), text) {
				t.Fatalf("preview of %s: %d %s", name, rec.Code, rec.Body)
			}
		}
		rec := perform(request("download", name))
		if rec.Code != 200 {
			t.Fatalf("download of %s: %d %s", name, rec.Code, rec.Body)
		}
		got, err := os.ReadFile(filepath.Join(dir, name))
		check(err)
		if string(got) != text {
			t.Fatalf("saved text of %s differs", name)
		}
	}
	inspected := perform(request("inspect", inside))
	check(os.WriteFile(inside, append(bytes.Clone(data), 1), 0o644))
	stale := request("download", inside)
	stale.Header.Set("If-Match", inspected.Header().Get("ETag"))
	if rec := perform(stale); rec.Code != 409 || !strings.Contains(rec.Body.String(), remote.CodeFileChanged) {
		t.Fatalf("file changed after inspection: %d %s", rec.Code, rec.Body)
	}

	large := filepath.Join(l.work, "large.txt")
	f, err := os.Create(large)
	check(err)
	check(f.Truncate(remote.MaxDownloadBytes + 1))
	check(f.Close())
	for _, tc := range []struct {
		action, target, code string
		status               int
	}{
		{"read", outside, remote.CodeFileNotAllowed, 403},
		{"read", inside, remote.CodeFileTooLarge, 413},
		{"inspect", large, remote.CodeFileTooLarge, 413},
		{"download", large, remote.CodeFileTooLarge, 413},
		{"download", "missing", remote.CodeFileNotFound, 404},
	} {
		rec := perform(request(tc.action, tc.target))
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.code) {
			t.Fatalf("%s %s: %d %s", tc.action, tc.target, rec.Code, rec.Body)
		}
	}
	for _, action := range []string{"inspect", "download"} {
		r := request(action, inside)
		r.Header.Del(sessionHeader)
		if rec := perform(r); rec.Code != 403 {
			t.Fatalf("unguarded %s: %d %s", action, rec.Code, rec.Body)
		}
		r = request(action, inside)
		r.Body = io.NopCloser(strings.NewReader(body(inside) + "{}"))
		if rec := perform(r); rec.Code != 400 {
			t.Fatalf("trailing JSON in %s: %d %s", action, rec.Code, rec.Body)
		}
	}
	another := newClient(l)
	page := newSSHPage(t, another.Handler, "", another.application)
	page.refused("POST", "/api/files/inspect", body(inside), 404, "run_not_found")
	page.refused("POST", "/api/files/download", body(inside), 404, "run_not_found")

	otherRun := another.launch("removed-download-target", "fixture:stay")
	check(another.Board.RemoveRemoteTarget(t.Context(), another.target))
	otherBody, _ := json.Marshal(remoteFileLink{Run: otherRun.ID, Target: inside})
	otherPage := newSSHPage(t, another.Handler, "", another.application)
	otherPage.refused("POST", "/api/files/download", string(otherBody), 403, remote.CodeFileNotAllowed)

	_, err = c.Runs.Start(t.Context(), runs.Spec{CardID: "local-file", Cwd: dir, Runtime: "fixture"}, "",
		func(runs.Run) (runs.Command, error) { return runs.Command{}, runs.ErrNoRuntime })
	if !errors.Is(err, runs.ErrNoRuntime) {
		t.Fatalf("record local run: %v", err)
	}
	local, err := c.Runs.Latest(t.Context(), "local-file")
	check(err)
	localBody, _ := json.Marshal(remoteFileLink{Run: local.ID, Target: inside})
	localPage := newSSHPage(t, c.Handler, "", c.application)
	localPage.refused("POST", "/api/files/download", string(localBody), 403, remote.CodeFileNotAllowed)

	for _, tc := range []struct {
		name      string
		interrupt func(context.CancelFunc, string)
		code      string
	}{
		{"close", func(cancel context.CancelFunc, _ string) { cancel() }, ""},
		{"profile switch", func(_ context.CancelFunc, _ string) { c.ssh.LeavePage(1) }, ""},
		{"changed", func(_ context.CancelFunc, target string) { check(os.WriteFile(target, make([]byte, len(data)), 0o644)) }, remote.CodeFileChanged},
		{"disconnected", func(_ context.CancelFunc, _ string) { l.setDown(true) }, "remote_unreachable"},
		{"revoked", func(_ context.CancelFunc, _ string) { _, err := c.ssh.RevokeTrust(t.Context(), c.machine); check(err) }, remote.CodeFileNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := filepath.Join(l.work, "interrupted.wav")
			check(os.WriteFile(target, data, 0o644))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := request("download", target)
			if tc.name == "profile switch" {
				ctx = context.WithValue(ctx, pinKey{}, &pin{Binding: Binding{Generation: 1}})
			}
			rec := &fileProgressRecorder{ResponseRecorder: httptest.NewRecorder(), start: func() {
				tc.interrupt(cancel, target)
			}}
			mux.ServeHTTP(rec, r.WithContext(ctx))
			if !rec.Flushed || tc.code != "" && !strings.Contains(rec.Body.String(), tc.code) ||
				strings.Contains(rec.Body.String(), `"path"`) {
				t.Fatalf("interrupted response: %d %s", rec.Code, rec.Body)
			}
			files, err := os.ReadDir(dir)
			check(err)
			if len(files) != 5 {
				t.Fatalf("partial file or temporary file remains: %v", files)
			}
			if tc.name == "disconnected" {
				l.setDown(false)
				c.wait("online after disconnect", c.connected)
			}
		})
	}
	check(c.Board.RemoveRemoteMachine(t.Context(), c.machine))
	if rec := perform(request("download", inside)); rec.Code != 403 {
		t.Fatalf("removed machine: %d %s", rec.Code, rec.Body)
	}
}

type fileProgressRecorder struct {
	*httptest.ResponseRecorder
	start func()
}

func (r *fileProgressRecorder) Flush() {
	if !r.Flushed {
		r.start()
	}
	r.ResponseRecorder.Flush()
}
