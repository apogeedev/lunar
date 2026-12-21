package relay

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/relay/journal"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/toolsetup"
)

// setups are the changes to the machine's tools that this process makes. Each is
// an operation of the journal. One that an earlier process left there was
// interrupted: it is never taken up again without the user.
type setups struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	stopped bool
	ours    map[string]bool // operations of this process that are not finished
	settled bool            // those of earlier ones are
}

func newSetups() *setups {
	u := &setups{ours: map[string]bool{}}
	u.ctx, u.cancel = context.WithCancel(context.Background())
	return u
}

func (u *setups) busy() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.ours) > 0
}

// stop interrupts what is at work and records that.
func (u *setups) stop() {
	u.mu.Lock()
	u.stopped = true
	u.mu.Unlock()
	u.cancel()
	u.wg.Wait()
}

// settleSetups records, once, that what earlier processes left was interrupted.
func (s *Supervisor) settleSetups(ctx context.Context) error {
	u := s.setups
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.settled {
		return nil
	}
	j, err := s.Journal()
	if err != nil {
		return err
	}
	calls, err := j.Pending(ctx)
	if err != nil {
		return err
	}
	for _, call := range calls {
		if call.Op != remote.OpSetupApply || u.ours[call.Operation] {
			continue
		}
		reply, err := marshalReply(remote.SetupResult{Outcome: remote.SetupInterrupted})
		if err != nil {
			return err
		}
		if err := j.Finish(ctx, call.Operation, reply, nil); err != nil {
			return err
		}
	}
	u.settled = true
	return nil
}

// setupOptions are what plans go by now: the environment that a pane would get.
func (s *Supervisor) setupOptions(ctx context.Context) toolsetup.Options {
	s.opts.Environment()
	env, err := runs.PaneEnv(ctx, s.opts.Layout.TmuxSocket)
	unknown := false
	if err != nil {
		env = runs.OwnEnv() // the PATH is the same
		// As for readiness. Without tmux there is no other environment.
		if !errors.Is(err, runs.ErrNoTmux) {
			s.opts.Logf("setup: %v", err)
			unknown = true
		}
	}
	// <home>/.local/state/lunar-relay
	home := filepath.Dir(filepath.Dir(filepath.Dir(s.opts.Layout.Root)))
	uid := s.opts.Layout.UID
	if s.opts.setupRoot {
		uid = 0
	}
	return toolsetup.Options{Env: s.agentEnv(env), EnvUnknown: unknown, Home: home, UID: uid, OSRelease: s.opts.osRelease,
		InUse: func() bool { return TmuxLive(s.opts.Layout.TmuxSocket) }}
}

// setupPlan serves remote.OpSetupPlan.
func (s *Supervisor) setupPlan(ctx context.Context, call remote.Call) (remote.Reply, error) {
	var args remote.SetupPlanArgs
	if err := json.Unmarshal(call.Args, &args); err != nil || !toolsetup.Known(args.Tool) {
		return remote.Reply{}, failure(remote.CodeInvalidArgs, remote.NotApplied, errors.New("no such tool"))
	}
	select {
	case s.checks <- struct{}{}:
		defer func() { <-s.checks }()
	case <-ctx.Done():
		return remote.Reply{}, ctx.Err()
	}
	return marshalReply(toolsetup.New(ctx, args.Tool, s.setupOptions(ctx)).SetupPlan)
}

// setupApply serves remote.OpSetupApply. The change goes on when the connection
// is gone.
func (s *Supervisor) setupApply(ctx context.Context, call remote.Call, admitted bool) (remote.Reply, error) {
	var args remote.SetupApplyArgs
	if remote.ValidID(call.Operation) != nil || json.Unmarshal(call.Args, &args) != nil || !toolsetup.Known(args.Tool) {
		// As for a launch, this says nothing of an operation begun before.
		return s.setupRecorded(ctx, call, failure(remote.CodeInvalidArgs, remote.NotApplied, errors.New("not a change that this relay makes")))
	}
	if !admitted {
		return s.setupRecorded(ctx, call, errHandingOver)
	}
	if err := s.settleSetups(ctx); err != nil {
		return remote.Reply{}, failure(remote.CodeStorage, remote.Unknown, err)
	}
	j, err := s.Journal()
	if err != nil {
		return remote.Reply{}, failure(remote.CodeStorage, remote.Unknown, err)
	}
	u, work := s.setups, context.WithoutCancel(ctx)
	u.mu.Lock()
	if u.stopped {
		u.mu.Unlock()
		return s.setupRecorded(ctx, call, failure(remote.CodeBusy, remote.NotApplied, errors.New("the relay supervisor is stopping")))
	}
	reply, begun, err := j.Begin(work, call)
	if !begun {
		u.mu.Unlock()
		var own *remote.Error
		switch {
		case err == nil || errors.As(err, &own):
			return reply, err
		case errors.Is(err, journal.ErrReused):
			return remote.Reply{}, reused(err)
		}
		return s.setupRecorded(ctx, call, failure(remote.CodeStorage, remote.NotApplied, err))
	}
	u.ours[call.Operation] = true
	u.wg.Add(1)
	u.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer u.wg.Done()
		defer close(done)
		reply, refused := s.change(u.ctx, args)
		for {
			err := j.Finish(work, call.Operation, reply, refused)
			if err == nil {
				break
			}
			s.opts.Logf("record a change of %s: %v", args.Tool, err)
			select {
			case <-time.After(time.Second):
				continue
			case <-u.ctx.Done(): // the next process finds it interrupted
			}
			break
		}
		u.mu.Lock()
		delete(u.ours, call.Operation)
		u.mu.Unlock()
	}()
	late := time.NewTimer(answerWithin)
	defer late.Stop()
	select {
	case <-done:
	case <-late.C:
	case <-ctx.Done():
	}
	if reply, err = j.Operation(work, call.Operation); errors.Is(err, journal.ErrStorage) {
		return remote.Reply{}, failure(remote.CodeStorage, remote.Unknown, err)
	}
	return reply, err
}

// setupRecorded answers a call that is not begun: refusal, unless it was before.
func (s *Supervisor) setupRecorded(ctx context.Context, call remote.Call, refusal *remote.Error) (remote.Reply, error) {
	if remote.ValidID(call.Operation) != nil {
		return remote.Reply{}, refusal
	}
	j, err := s.Journal()
	if err != nil {
		return remote.Reply{}, failure(remote.CodeStorage, remote.Unknown, err)
	}
	reply, err := j.Answer(ctx, call)
	var own *remote.Error
	switch {
	case err == nil || errors.As(err, &own):
		return reply, err
	case errors.Is(err, journal.ErrReused):
		return remote.Reply{}, reused(err)
	case errors.Is(err, journal.ErrNotFound):
		return remote.Reply{}, refusal
	}
	return remote.Reply{}, failure(remote.CodeStorage, remote.Unknown, err)
}

// change makes the change if it is still what the user agreed to.
func (s *Supervisor) change(ctx context.Context, args remote.SetupApplyArgs) (remote.Reply, *remote.Error) {
	refuse := func(code, why string) (remote.Reply, *remote.Error) {
		return remote.Reply{}, failure(code, remote.NotApplied, errors.New(why))
	}
	// Shared by all relays of this user.
	lock, err := acquireLock(filepath.Join(s.opts.Layout.Root, "setup-"+args.Tool+".lock"), s.opts.Layout.UID)
	if errors.Is(err, ErrLocked) {
		return refuse(remote.CodeBusy, "the tool is being changed already")
	} else if err != nil {
		return remote.Reply{}, failure(remote.CodeFailed, remote.NotApplied, err)
	}
	defer lock.release()
	if orphaned(lock.f) {
		return refuse(remote.CodeBusy, "a program that a relay left is still changing the tool")
	}
	opts := s.setupOptions(ctx)
	plan := toolsetup.New(ctx, args.Tool, opts)
	switch {
	case ctx.Err() != nil:
		return refuse(remote.CodeBusy, "the relay supervisor is stopping")
	case plan.Digest != args.Digest:
		return refuse(remote.CodePlanChanged, "the machine is not as it was when the change was planned")
	case !plan.Automatic:
		return refuse(remote.CodeManual, "the relay cannot make this change")
	}
	s.opts.Logf("%s %s by %s", plan.Action, plan.Tool, plan.Method)
	limited, cancel := context.WithTimeout(ctx, toolsetup.Timeout)
	err = plan.Run(limited, opts, func(pgid int) {
		if err := lock.record(pgid); err != nil {
			s.opts.Logf("record the installer: %v", err)
		}
	})
	cancel()
	lock.f.Truncate(0)
	look, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	result := plan.Result(look, err, s.setupOptions(look))
	s.opts.Logf("%s %s: %s (%v)", plan.Action, plan.Tool, result.Outcome, err)
	reply, err := marshalReply(result)
	if err != nil {
		return remote.Reply{}, failure(remote.CodeFailed, remote.Failed, err)
	}
	return reply, nil
}

// orphaned reports whether the program recorded in the lock file still runs: its
// relay was killed and it was not.
func orphaned(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil || time.Since(fi.ModTime()) > toolsetup.Timeout {
		return false // the number may be another program's by now
	}
	b := make([]byte, 32)
	n, _ := f.ReadAt(b, 0)
	pgid, err := strconv.Atoi(strings.TrimSpace(string(b[:n])))
	return err == nil && pgid > 1 && syscall.Kill(-pgid, 0) == nil
}
