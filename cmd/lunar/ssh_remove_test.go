package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/relayassets"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

type uninstallAssets struct {
	labAssets
	digest string
}

func (a uninstallAssets) Artifact(arch string) (relayassets.Artifact, error) {
	artifact, err := a.labAssets.Artifact(arch)
	artifact.SHA256 = a.digest
	return artifact, err
}

func TestSSHForgetAndUninstall(t *testing.T) {
	for _, desktop := range []bool{false, true} {
		t.Run(fmt.Sprintf("desktop=%t", desktop), func(t *testing.T) {
			l := newSSHLab(t)
			program := "#!/bin/sh\n[ \"$1\" = uninstall ] || exit 3\ncat > \"$LAB/uninstall-request\"\ncat \"$LAB/uninstall-answer\"\n"
			digest := fmt.Sprintf("%x", sha256.Sum256([]byte(program)))
			l.assets = uninstallAssets{digest: digest}
			dir := "home/.local/share/lunar-relay/1.0.0-" + digest
			if err := os.MkdirAll(filepath.Join(l.dir, dir), 0o700); err != nil {
				t.Fatal(err)
			}
			l.write(dir+"/lunar-relay", program)
			var p *sshPage
			if desktop {
				p, _ = desktopPage(t, l)
			} else {
				p = browserPage(t, t.TempDir(), l)
			}
			v := p.confirm(p.until(p.add("~/work/app").ID, setupConfirm), `"relay":true,"board":true`)
			path := "/api/ssh/machines/" + string(v.Machine)
			folder := path + "/folders/" + string(v.Target.ID)
			sessions := l.sessions()
			unauthorized := call(p.h, "DELETE", folder, p.binding, "")
			if unauthorized.Code != http.StatusForbidden && unauthorized.Code != http.StatusUnauthorized {
				t.Fatalf("unauthenticated forget: %d", unauthorized.Code)
			}
			p.refused("POST", path+"/uninstall", `{"confirmed":false}`, http.StatusConflict, "confirmation_invalid")
			p.refused("POST", path+"/uninstall", `{"confirmed":true,"token":"stale"}`, http.StatusConflict, "confirmation_invalid")
			p.do("DELETE", folder, "", http.StatusOK, nil)
			m := p.machines()[0]
			if len(m.Targets) != 0 || !m.Consent.Relay.Granted || l.sessions() != sessions {
				t.Fatalf("forget changed relay or used SSH: %+v", m)
			}
			old, _, err := p.app.Board.RemoteTarget(t.Context(), v.Target.ID)
			if err != nil || !old.Removed || old.Path != v.Path {
				t.Fatalf("lost history metadata: %+v, %v", old, err)
			}
			in := fmt.Sprintf(`{"confirmed":true,"token":%q}`, m.UninstallToken)
			l.write("host", "other.example")
			p.refused("POST", path+"/uninstall", in, http.StatusConflict, "identity_changed")
			if l.sessions() != sessions {
				t.Fatal("stale alias contacted another host")
			}
			l.write("host", "one.example")
			l.write("down", "")
			p.refused("POST", path+"/uninstall", in, http.StatusBadGateway, "unreachable")
			l.remove("down")
			for code, want := range map[string]string{"busy": "uninstall_busy", "unsafe": "uninstall_unsafe"} {
				l.write("uninstall-answer", code+"\n")
				p.refused("POST", path+"/uninstall", in, http.StatusConflict, want)
			}
			l.write("uninstall-answer", "")
			p.refused("POST", path+"/uninstall", in, http.StatusConflict, "uninstall_incomplete")
			if m := p.machines()[0]; m.Uninstall != "pending" || m.Consent.Relay.Granted {
				t.Fatalf("uncertain uninstall still grants a relay: %+v", m)
			}
			p.refused("POST", path+"/refresh", "", http.StatusConflict, "relay_consent_required")
			l.write("uninstall-answer", "uninstalled\n")
			p.do("POST", path+"/uninstall", in, http.StatusOK, &m)
			if m.Uninstall != "done" || m.Launch.Allowed || m.Consent.Relay.Granted || m.Consent.Board.Granted {
				t.Fatalf("uninstall left authorization: %+v", m)
			}
			var req struct{ Identity remote.Identity }
			request, err := os.ReadFile(filepath.Join(l.dir, "uninstall-request"))
			if err != nil || json.Unmarshal(request, &req) != nil ||
				req.Identity != (remote.Identity{Installation: p.app.ssh.installation, Machine: string(m.ID)}) {
				t.Fatalf("wrong namespace: %v, %s", err, request)
			}
			sessions = l.sessions()
			p.do("POST", path+"/uninstall", in, http.StatusOK, nil)
			if l.sessions() != sessions || l.installs.Load() != 1 {
				t.Fatal("uninstall reconnected or installed a relay")
			}
		})
	}
}

func TestSSHForgetKeepsOrphanCleanupUntilExplicitAbandonment(t *testing.T) {
	l := newSSHLab(t)
	p := browserPage(t, t.TempDir(), l)
	v := p.confirm(p.until(p.add("~/work/app").ID, setupConfirm), `"relay":true,"board":true`)
	l.write("down", "")
	ctx := t.Context()
	r, err := p.app.Runs.ReserveRemote(ctx, runs.Spec{CardID: "orphan", Runtime: "claude"}, runs.RemoteTarget{
		Installation: p.app.ssh.installation, Machine: string(v.Machine), Target: string(v.Target.ID), Cwd: v.Path,
	}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/ssh/machines/" + string(v.Machine)
	folder := path + "/folders/" + string(v.Target.ID)
	p.refused("DELETE", folder, "", http.StatusConflict, "machine_busy")

	if _, err := p.app.Runs.ObserveRemote(ctx, r.ID, "relay-fixture", remote.RunStatus{
		Run: r.Remote.Ref(r.ID), Operation: r.Remote.Operation, State: remote.RunReady,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.app.Runs.RequestRemoteStop(ctx, r.ID, time.Now(), time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := p.app.Runs.RecordRemoteStop(ctx, r.ID, false, true, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.app.Runs.ResolveRemoteStop(ctx, r.ID, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	p.do("DELETE", folder, "", http.StatusOK, nil)
	p.refused("DELETE", path, "", http.StatusConflict, "orphan_cleanup_pending")
	p.refused("POST", path+"/abandon-cleanup", `{"confirmed":false}`, http.StatusConflict, "confirmation_invalid")
	m := p.machines()[0]
	in := fmt.Sprintf(`{"confirmed":true,"token":%q}`, m.UninstallToken)
	p.refused("POST", path+"/uninstall", in, http.StatusConflict, "uninstall_cleanup_pending")
	run, err := p.app.Runs.Run(ctx, r.ID)
	if err != nil || run.Remote.Stop == nil {
		t.Fatalf("forget lost pending cleanup: %+v, %v", run, err)
	}
	sessions := l.sessions()
	p.do("POST", path+"/abandon-cleanup", `{"confirmed":true}`, http.StatusNoContent, nil)
	run, err = p.app.Runs.Run(ctx, r.ID)
	if err != nil || run.Remote.Stop != nil || run.EndReason != runs.Orphaned || len(p.machines()) != 0 || l.sessions() != sessions {
		t.Fatalf("abandon did more than release local cleanup: %+v, %v", run, err)
	}
}
