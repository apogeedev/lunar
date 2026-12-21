package relay

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/apogeedev/lunar/internal/remote"
)

// setupHome is a home on a fake Ubuntu whose curl gives an installer of Claude
// Code that waits for the file "go". Nothing else of this computer that could
// change it is on the PATH.
func setupHome(t *testing.T) (string, Options) {
	t.Helper()
	h := home(t)
	write := func(name, text string) {
		t.Helper()
		file := filepath.Join(h, name)
		must(t, os.MkdirAll(filepath.Dir(file), 0o755))
		must(t, os.WriteFile(file, []byte(text), 0o755))
	}
	for _, name := range []string{"sh", "bash", "cat", "mkdir", "chmod", "sleep", "tmux"} {
		file, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		must(t, os.MkdirAll(filepath.Join(h, "bin"), 0o755))
		must(t, os.Symlink(file, filepath.Join(h, "bin", name)))
	}
	write("os-release", "ID=debian\nPRETTY_NAME=\"Debian 13\"\nVERSION_ID=\"13\"\n")
	write("claude", "#!/bin/sh\ncase $1 in --version) echo 2.1.400;; auth) echo '{\"loggedIn\":false}'; exit 1;; esac\n")
	write("installer", `#!/bin/sh
echo run >> "$HOME/runs"
while [ ! -e "$HOME/go" ]; do sleep 0.05; done
mkdir -p "$HOME/.local/bin"
cat "$HOME/claude" > "$HOME/.local/bin/claude"
chmod +x "$HOME/.local/bin/claude"
`)
	write("bin/curl", `#!/bin/sh
while [ $# -gt 1 ]; do [ "$1" = -o ] && out=$2; shift; done
cat "$HOME/installer" > "$out"
`)
	t.Setenv("HOME", h)
	t.Setenv("PATH", h+"/.local/bin:"+h+"/bin")
	return h, Options{osRelease: filepath.Join(h, "os-release"), Logf: t.Logf, LiveWork: func() bool { return false }}
}

func runsOf(h string) int {
	b, _ := os.ReadFile(filepath.Join(h, "runs"))
	return strings.Count(string(b), "\n")
}

func applyCall(t *testing.T, op string, p remote.SetupPlan) remote.Call {
	t.Helper()
	raw, err := json.Marshal(remote.SetupApplyArgs{Tool: p.Tool, Digest: p.Digest})
	must(t, err)
	return remote.Call{Op: remote.OpSetupApply, Operation: op, Args: raw}
}

func settled(t *testing.T, c remote.Caller, op string) remote.SetupResult {
	t.Helper()
	raw, _ := json.Marshal(remote.OperationArgs{Operation: op})
	var out remote.SetupResult
	eventually(t, "the change to end", func() bool {
		r, err := c.Call(context.Background(), remote.Call{Op: remote.OpOperation, Args: raw})
		must(t, err)
		return !r.Pending && json.Unmarshal(r.Result, &out) == nil
	})
	return out
}

func TestSetupOnce(t *testing.T) {
	h, opts := setupHome(t)
	opts.Layout = layout(t, idA, h)
	s, _ := running(t, opts)
	opts.Layout = layout(t, idB, h)
	running(t, opts)
	ctx := t.Context()
	conn, other := controller(t, layout(t, idA, h)), controller(t, opts.Layout)
	if !conn.Peer().Has(remote.CapabilitySetup) {
		t.Fatal("the capability is not advertised")
	}
	plan, err := remote.PlanSetup(ctx, conn, "claude")
	must(t, err)
	if !plan.Automatic || plan.Action != remote.SetupInstall || plan.System.Name != "Debian 13" || runsOf(h) != 0 {
		t.Fatalf("plan %+v after %d runs", plan, runsOf(h))
	}

	// What was not agreed to, or is no change at all, is not made.
	stale := plan
	stale.Digest = strings.Repeat("0", 64)
	_, err = conn.Call(ctx, applyCall(t, "op-stale", stale))
	refused(t, err, remote.CodePlanChanged, remote.NotApplied)
	_, err = conn.Call(ctx, applyCall(t, "op-tool", remote.SetupPlan{Tool: "sh"}))
	refused(t, err, remote.CodeInvalidArgs, remote.NotApplied)
	_, err = conn.Call(ctx, applyCall(t, "", plan))
	refused(t, err, remote.CodeInvalidArgs, remote.NotApplied)
	if _, err := remote.PlanSetup(ctx, conn, "curl"); err == nil {
		t.Error("planned for a tool that Lunar does not need")
	}

	// The connection is lost while the installer works.
	call := applyCall(t, "op-1", plan)
	go conn.Call(context.Background(), call)
	eventually(t, "the installer", func() bool { return runsOf(h) == 1 })
	conn.Close()
	waitFor(t, "the controller to leave", func() bool { return s.attached() == 0 })
	if !s.liveWork() {
		t.Error("an idle relay would exit in the middle")
	}
	conn = controller(t, layout(t, idA, h))
	_, err = conn.Call(ctx, remote.Call{Op: remote.OpHandover})
	refused(t, err, remote.CodeBusy, remote.NotApplied)

	// Neither this profile's relay nor another's starts it a second time.
	_, err = conn.Call(ctx, applyCall(t, "op-2", plan))
	refused(t, err, remote.CodeBusy, remote.NotApplied)
	_, err = other.Call(ctx, applyCall(t, "op-1", plan))
	refused(t, err, remote.CodeBusy, remote.NotApplied)

	must(t, os.WriteFile(filepath.Join(h, "go"), nil, 0o600))
	want := remote.SetupResult{Outcome: remote.SetupChanged, After: "2.1.400", Path: filepath.Join(h, ".local/bin/claude")}
	if got := settled(t, conn, "op-1"); got != want {
		t.Errorf("result %+v", got)
	}
	// Asked again, it answers and does nothing.
	r, err := conn.Call(ctx, call)
	var again remote.SetupResult
	if must(t, err); json.Unmarshal(r.Result, &again) != nil || again != want {
		t.Errorf("repeated: %s", r.Result)
	}
	_, err = conn.Call(ctx, applyCall(t, "op-3", plan))
	refused(t, err, remote.CodePlanChanged, remote.NotApplied)
	if n := runsOf(h); n != 1 {
		t.Errorf("the installer ran %d times", n)
	}
	found, err := remote.CheckReadiness(ctx, conn, "claude")
	must(t, err)
	if c := found.Runtimes[0]; c.State != remote.StateSignedOut || c.Version != "2.1.400" {
		t.Errorf("agents would get %+v", c)
	}
	waitFor(t, "the work to end", func() bool { return !s.liveWork() })
}

func TestSetupInterrupted(t *testing.T) {
	h, opts := setupHome(t)
	l := layout(t, idA, h)
	opts.Layout = l
	s, err := Start(opts)
	must(t, err)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	conn := controller(t, l)
	plan, err := remote.PlanSetup(ctx, conn, "claude")
	must(t, err)
	go conn.Call(context.Background(), applyCall(t, "op-1", plan))
	eventually(t, "the installer", func() bool { return runsOf(h) == 1 })
	b, err := os.ReadFile(filepath.Join(l.Root, "setup-claude.lock"))
	must(t, err)
	group, err := strconv.Atoi(strings.TrimSpace(string(b)))
	must(t, err)
	stop()
	<-done
	eventually(t, "the installer to be stopped", func() bool { return errors.Is(syscall.Kill(-group, 0), syscall.ESRCH) })

	// A relay that was killed also leaves an operation that never ended.
	s, err = Start(opts)
	must(t, err)
	j, err := s.Journal()
	must(t, err)
	if _, _, err := j.Begin(t.Context(), applyCall(t, "op-2", plan)); err != nil {
		t.Fatal(err)
	}
	ctx, stop = context.WithCancel(context.Background())
	stop()
	s.Run(ctx)

	running(t, opts)
	conn = controller(t, l)
	for _, op := range []string{"op-1", "op-2"} {
		if got := settled(t, conn, op); got.Outcome != remote.SetupInterrupted {
			t.Errorf("%s: %+v", op, got)
		}
	}
	if n := runsOf(h); n != 1 {
		t.Errorf("an interrupted change was taken up again: %d runs", n)
	}

	// Its installer may outlive a relay that was killed.
	orphan := exec.Command("/bin/sleep", "60")
	orphan.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	must(t, orphan.Start())
	lock := filepath.Join(l.Root, "setup-claude.lock")
	must(t, os.WriteFile(lock, []byte(strconv.Itoa(orphan.Process.Pid)+"\n"), 0o600))
	_, err = conn.Call(t.Context(), applyCall(t, "op-3", plan))
	refused(t, err, remote.CodeBusy, remote.NotApplied)
	orphan.Process.Kill()
	orphan.Wait()

	// The user tries again, with the same plan as nothing was installed.
	must(t, os.WriteFile(filepath.Join(h, "go"), nil, 0o600))
	_, err = conn.Call(t.Context(), applyCall(t, "op-3", plan))
	must(t, err)
	if got := settled(t, conn, "op-3"); got.Outcome != remote.SetupChanged {
		t.Errorf("tried again: %+v", got)
	}
}

func TestSetupLeftToTheUser(t *testing.T) {
	h, opts := setupHome(t)
	must(t, os.WriteFile(opts.osRelease, []byte("ID=alpine\n"), 0o600))
	opts.Layout = layout(t, idA, h)
	running(t, opts)
	conn := controller(t, opts.Layout)
	plan, err := remote.PlanSetup(t.Context(), conn, "claude")
	must(t, err)
	if plan.Automatic || plan.Reason != remote.SetupUnsupportedSystem {
		t.Errorf("plan %+v", plan)
	}
	_, err = conn.Call(t.Context(), applyCall(t, "op-1", plan))
	refused(t, err, remote.CodeManual, remote.NotApplied)
	if runsOf(h) != 0 {
		t.Error("the installer ran")
	}
}

// TestSetupEnvironmentUnreadable has a tmux whose environment cannot be read. The
// installer's end is known then, and what agents would get is not.
func TestSetupEnvironmentUnreadable(t *testing.T) {
	h, opts := setupHome(t)
	fake := filepath.Join(h, "bin", "tmux")
	os.Remove(fake)
	must(t, os.WriteFile(fake, []byte("#!/bin/sh\ncase \"$*\" in *-V*) echo tmux 3.4;; *show-*) echo lost server >&2; exit 1;; esac\n"), 0o755))
	must(t, os.WriteFile(filepath.Join(h, "go"), nil, 0o600))
	opts.Layout = layout(t, idA, h)
	running(t, opts)
	conn := controller(t, opts.Layout)
	plan, err := remote.PlanSetup(t.Context(), conn, "claude")
	must(t, err)
	_, err = conn.Call(t.Context(), applyCall(t, "op-1", plan))
	must(t, err)
	if got := settled(t, conn, "op-1"); got != (remote.SetupResult{Outcome: remote.SetupUnverified}) || runsOf(h) != 1 {
		t.Errorf("result %+v after %d runs", got, runsOf(h))
	}
	found, err := remote.CheckReadiness(t.Context(), conn, "claude")
	must(t, err)
	if c := found.Runtimes[0]; c.State != remote.StateUnknown || c.Reason != remote.ReasonEnvironment {
		t.Errorf("readiness %+v", c)
	}
}

// TestSetupPackageArchitecture has a dependency change its architecture alone
// between the plan that the user sees and the one that the relay makes to apply it.
func TestSetupPackageArchitecture(t *testing.T) {
	h, opts := setupHome(t)
	os.Remove(filepath.Join(h, "bin", "tmux"))
	lists := func(arch string) {
		t.Helper()
		must(t, os.WriteFile(filepath.Join(h, "transaction"), []byte("Inst libevent-core-2.1-7 (2.1.12-1 Debian:13/stable ["+arch+"])\n"+
			"Inst tmux (3.5a-3 Debian:13/stable [arm64])\n"), 0o600))
	}
	lists("arm64")
	must(t, os.WriteFile(filepath.Join(h, "bin", "apt-cache"), []byte("#!/bin/sh\necho '  Candidate: 3.5a-3'\n"), 0o755))
	must(t, os.WriteFile(filepath.Join(h, "bin", "apt-get"), []byte("#!/bin/sh\n[ \"$1\" = -s ] && exec cat \"$HOME/transaction\"\necho run >> \"$HOME/runs\"\n"), 0o755))
	opts.Layout, opts.setupRoot = layout(t, idA, h), true
	running(t, opts)
	conn := controller(t, opts.Layout)
	plan, err := remote.PlanSetup(t.Context(), conn, "tmux")
	must(t, err)
	if !plan.Automatic || len(plan.Packages) != 2 || plan.Packages[0].Arch != "arm64" {
		t.Fatalf("plan %+v", plan)
	}
	lists("all")
	_, err = conn.Call(t.Context(), applyCall(t, "op-1", plan))
	refused(t, err, remote.CodePlanChanged, remote.NotApplied)
	if n := runsOf(h); n != 0 {
		t.Errorf("apt-get changed something %d times", n)
	}
	again, err := remote.PlanSetup(t.Context(), conn, "tmux")
	must(t, err)
	if again.Digest == plan.Digest || again.Packages[0].Arch != "all" {
		t.Errorf("new plan %+v", again)
	}
}
