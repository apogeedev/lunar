package launch

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

type continuationHost struct {
	RemoteHost
	manager *runs.Manager
	where   board.RemoteLaunch
	probe   remote.ContinuationArgs
	problem error
	missing bool
	model   string
}

func (h *continuationHost) Prepare(_ context.Context, _ board.TargetID) (board.RemoteLaunch, error) {
	return h.where, h.problem
}

func (h *continuationHost) CheckContinuation(_ context.Context, _ board.RemoteLaunch, args remote.ContinuationArgs) error {
	h.probe = args
	if h.missing && args.Start == string(runs.StartNative) {
		return remote.Errorf(remote.CodeNoSession, remote.NotApplied, "the original session is missing")
	}
	return nil
}

func (h *continuationHost) CheckLaunch(_ context.Context, _ board.RemoteLaunch, _, model, _ string) (string, error) {
	h.model = model
	return h.where.Dir, nil
}

func (h *continuationHost) CheckHandoffLaunch(ctx context.Context, where board.RemoteLaunch, runtime, model, effort string) (string, error) {
	return h.CheckLaunch(ctx, where, runtime, model, effort)
}

func (h *continuationHost) ContinuationCatalog(_ context.Context, _ board.RemoteLaunch) (remote.Readiness, error) {
	return remote.Readiness{Runtimes: []remote.RuntimeStatus{{ID: "opencode", Models: remote.RuntimeModels{
		State: remote.ModelsReady, Items: []remote.RuntimeModel{{ID: "ssh/model"}},
	}}}}, nil
}

func (h *continuationHost) Confirm(ctx context.Context, id string) (runs.Run, error) {
	return h.manager.Run(ctx, id)
}

func TestRemoteContinuationKeepsTheOriginalTarget(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	store, err := board.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	card, err := store.CreateCard(ctx, "", "Example", "")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := runs.Open(ctx, root, runs.Options{Tmux: "no-local-tmux"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { manager.Close() }()
	host := &continuationHost{manager: manager, where: board.RemoteLaunch{
		Installation: "original-install", Machine: "original-machine", Identity: "original-user",
		Target: "original-target", Dir: "/lab/work", BoardTrust: "current-trust", PermissionMode: board.ModeAuto,
	}}
	target := runs.RemoteTarget{Installation: string(host.where.Installation), Machine: string(host.where.Machine),
		Identity: host.where.Identity, Target: string(host.where.Target), Cwd: host.where.Dir}
	control := New(manager, store, Options{Remote: host, ValidateTarget: func(context.Context, string, string, string) error {
		t.Fatal("validated a remote runtime against the local catalog")
		return nil
	}})
	source, err := manager.ReserveRemote(ctx, runs.Spec{CardID: card.ID, Runtime: "codex", Model: "original-model", Mode: "auto"},
		target, "source", nil)
	if err != nil {
		t.Fatal(err)
	}
	ev, _, err := manager.Append(ctx, source.ID, "archived-message", "message", json.RawMessage(`{"id":"a","role":"assistant","text":"archived answer"}`))
	if err != nil {
		t.Fatal(err)
	}
	source, err = manager.ObserveRemote(ctx, source.ID, "relay", remote.RunStatus{Run: source.Remote.Ref(source.ID),
		State: remote.RunEnded, Complete: true, Operation: source.Remote.Operation, RuntimeSession: "original-session"})
	if err != nil {
		t.Fatal(err)
	}

	for _, blocked := range []struct {
		err  error
		code string
	}{
		{ErrRemoteUnavailable, "remote_unreachable"},
		{board.ErrTargetNotFound, "target_not_found"},
		{ErrRemoteRelay, "remote_relay_unsupported"},
		{ErrRemoteNotAllowed, "remote_authorization_required"},
	} {
		host.problem = blocked.err
		options, err := control.Resumable(ctx, card.ID, source.ID)
		if err != nil || options.Native || options.RemoteBlocked != blocked.code {
			t.Fatalf("unavailable target: %+v, %v", options, err)
		}
	}
	host.problem = nil

	req := Continuation{CardID: card.ID, SourceID: source.ID, Key: "continue", Mode: runs.StartNative, TargetID: "other-target"}
	if _, err := control.Continue(ctx, req); !errors.Is(err, ErrContinuationTarget) {
		t.Fatalf("cross-target selection: %v", err)
	}
	req.TargetID = host.where.Target
	host.where.Identity = "different-user"
	if _, err := control.Continue(ctx, req); !errors.Is(err, ErrRemoteChanged) {
		t.Fatalf("retargeted SSH alias: %v", err)
	}
	host.where.Identity = target.Identity
	host.where.Dir = "/lab/elsewhere"
	if _, err := control.Continue(ctx, req); !errors.Is(err, ErrRemoteDirectory) {
		t.Fatalf("retargeted directory: %v", err)
	}
	host.where.Dir = target.Cwd
	req.Permission = board.ModeYOLO
	if _, err := control.Continue(ctx, req); !errors.Is(err, ErrModeChanged) {
		t.Fatalf("changed mode: %v", err)
	}
	req.Permission = board.ModeAuto
	host.missing = true
	options, err := control.Resumable(ctx, card.ID, source.ID)
	if err != nil || options.Native || options.NativeReason != remote.CodeNoSession || host.probe.Source.Session != "original-session" {
		t.Fatalf("missing session: %+v, %v, %+v", options, err, host.probe)
	}
	if made, err := control.Continue(ctx, req); err == nil || made.ID != "" {
		t.Fatalf("missing session made a run: %+v, %v", made, err)
	}
	ready, permission, err := control.ContinuationCatalog(ctx, card.ID, source.ID)
	if err != nil || permission != board.ModeAuto || ready.Runtimes[0].Models.Items[0].ID != "ssh/model" {
		t.Fatalf("catalog: %+v, %q, %v", ready, permission, err)
	}

	req.Mode, req.Runtime, req.Model = runs.StartHandoff, "opencode", "ssh/model"
	run, err := control.Continue(ctx, req)
	if err != nil || run.Remote == nil || run.Cwd != "" || !sameRemoteContinuation(run, source) || host.model != req.Model {
		t.Fatalf("handoff: %+v, %v", run, err)
	}
	wire, err := manager.RemoteLaunchWire(ctx, run.ID)
	var args remote.LaunchArgs
	if err != nil || json.Unmarshal([]byte(wire), &args) != nil || args.Prompt != "" || args.Source.Session != "original-session" ||
		!strings.Contains(args.System, "archived answer") || strings.Contains(args.Standing, "archived answer") {
		t.Fatalf("handoff arguments: %+v, %v", args, err)
	}
	if in, err := manager.Input(ctx, run.ID, runs.Kickoff); err != nil || in != nil {
		t.Fatalf("handoff queued a kickoff: %+v, %v", in, err)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	manager, err = runs.Open(ctx, root, runs.Options{Tmux: "no-local-tmux"})
	if err != nil {
		t.Fatal(err)
	}
	host.manager = manager
	host.problem = board.ErrTargetNotFound
	control = New(manager, store, Options{Remote: host})
	if again, err := control.Continue(ctx, req); err != nil || again.ID != run.ID {
		t.Fatalf("duplicate after restart: %q, %v", again.ID, err)
	}
	if saved, err := manager.RemoteLaunchWire(ctx, run.ID); err != nil || saved != wire {
		t.Fatalf("saved launch changed across restart: %v", err)
	}
	chain, err := manager.Ancestry(ctx, card.ID, run.ID)
	if err != nil || len(chain) != 1 || chain[0].Run.ID != source.ID || chain[0].Through != ev.Seq {
		t.Fatalf("offline ancestry: %+v, %v", chain, err)
	}
	if briefing, err := control.Briefing(ctx, card.ID, source.ID, "claude"); err != nil ||
		!strings.Contains(briefing.Text, "archived answer") {
		t.Fatalf("offline briefing: %+v, %v", briefing, err)
	}
}

func sameRemoteContinuation(run, source runs.Run) bool {
	return run.Remote.Installation == source.Remote.Installation && run.Remote.Machine == source.Remote.Machine &&
		run.Remote.Identity == source.Remote.Identity && run.Remote.Target == source.Remote.Target && run.Remote.Cwd == source.Remote.Cwd
}
