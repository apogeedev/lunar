package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apogeedev/lunar/internal/remote"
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
