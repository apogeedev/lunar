package relay

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/apogeedev/lunar/internal/onboarding"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/signin"
)

// signIns are the sign-ins under way on this machine. Each has a controller of
// its own, as the environment of the CLIs is read anew for each. Nothing of them
// is logged or journaled, and errors have fixed texts, as arguments may hold
// secrets.
type signIns struct {
	silence time.Duration

	mu     sync.Mutex
	closed bool
	flows  map[string]*signIn // by the controller's ID, also ended ones
	active map[string]*signIn // by runtime
}

type signIn struct {
	owner   *session
	runtime string
	ctx     context.Context
	cancel  context.CancelFunc
	quiet   *time.Timer   // cancels when nothing was asked for a while
	gone    chan struct{} // closed when no process is left

	// Set under signIns.mu once it has begun.
	ctrl *onboarding.Controller
	flow onboarding.Started
}

func newSignIns() *signIns {
	return &signIns{silence: remote.SignInSilence, flows: map[string]*signIn{}, active: map[string]*signIn{}}
}

var (
	errSignInArgs  = remote.Errorf(remote.CodeInvalidArgs, remote.NotApplied, "not a sign-in")
	errSignInGone  = remote.Errorf(remote.CodeNotFound, remote.NotApplied, "no such sign-in on this connection")
	errSignInBusy  = remote.Errorf(remote.CodeBusy, remote.NotApplied, "a sign-in of this runtime is under way")
	errSignInInput = remote.Errorf(remote.CodeNotExpecting, remote.NotApplied, "the sign-in does not ask for that")
	errSignInEnded = remote.Errorf(remote.CodeCancelled, remote.NotApplied, "cancelled")
)

// signIn serves the operations of remote.CapabilitySignIn.
func (c *session) signIn(ctx context.Context, call remote.Call) (remote.Reply, error) {
	select {
	case <-c.ready:
	case <-ctx.Done():
		return remote.Reply{}, ctx.Err()
	}
	if call.Op == remote.OpSignInStart {
		var args remote.SignInArgs
		if json.Unmarshal(call.Args, &args) != nil || remote.ValidID(args.Flow) != nil || !onboarding.HeadlessAction(args.Runtime, args.Action) {
			return remote.Reply{}, errSignInArgs
		}
		return c.startSignIn(ctx, args)
	}
	var in remote.SignInInput // has the fields of all others
	if json.Unmarshal(call.Args, &in) != nil {
		return remote.Reply{}, errSignInArgs
	}
	all := c.s.signIns
	all.mu.Lock()
	f := all.flows[in.Flow]
	if f == nil || f.owner != c {
		all.mu.Unlock()
		return remote.Reply{}, errSignInGone
	}
	ctrl, flow := f.ctrl, f.flow
	all.mu.Unlock()

	if call.Op == remote.OpSignInCancel {
		f.cancel()
		select {
		case <-f.gone:
			return remote.Reply{}, nil
		case <-ctx.Done():
			return remote.Reply{}, ctx.Err()
		}
	}
	if ctrl == nil {
		return remote.Reply{}, errSignInInput // its start is not answered yet
	}
	f.quiet.Reset(all.silence)
	if call.Op == remote.OpSignInStatus {
		st, err := ctrl.Status(flow.Flow)
		if err != nil {
			return remote.Reply{}, errSignInGone
		}
		return marshalReply(signInOf(st))
	}
	var err error
	if in.Question != "" {
		err = ctrl.Answer(flow.Flow, flow.Nonce, in.Question, in.Value)
	} else {
		err = ctrl.Input(flow.Flow, flow.Nonce, in.Value)
	}
	if err != nil {
		return remote.Reply{}, errSignInInput
	}
	return remote.Reply{}, nil
}

func (c *session) startSignIn(ctx context.Context, args remote.SignInArgs) (remote.Reply, error) {
	all := c.s.signIns
	f := &signIn{owner: c, runtime: args.Runtime, gone: make(chan struct{})}
	all.mu.Lock()
	// One that is over only has to be cleared away.
	for old := all.active[args.Runtime]; old != nil && old.over(); old = all.active[args.Runtime] {
		all.mu.Unlock()
		select {
		case <-old.gone:
		case <-ctx.Done():
			return remote.Reply{}, errSignInEnded
		}
		all.mu.Lock()
	}
	switch {
	case ctx.Err() != nil:
		all.mu.Unlock()
		return remote.Reply{}, errSignInEnded
	case all.flows[args.Flow] != nil:
		all.mu.Unlock()
		return remote.Reply{}, errSignInArgs
	case all.closed || all.active[args.Runtime] != nil:
		all.mu.Unlock()
		return remote.Reply{}, errSignInBusy
	}
	for id, old := range all.flows {
		// Whoever starts another has seen how the last one ended.
		if old.runtime == args.Runtime {
			delete(all.flows, id)
		}
	}
	f.ctx, f.cancel = context.WithCancel(context.Background())
	f.quiet = time.AfterFunc(remote.ReadinessTimeout, f.cancel) // until it has begun
	all.flows[args.Flow], all.active[args.Runtime] = f, f
	all.mu.Unlock()

	// Before the start is answered, giving up on the call cancels it too.
	stop := context.AfterFunc(ctx, f.cancel)
	go func() {
		select {
		case <-c.conn.Done():
			f.cancel()
		case <-f.gone:
		}
	}()
	st, err := c.begin(f, args)
	stop()
	if err != nil {
		all.release(args.Flow, f, true)
		return remote.Reply{}, err
	}
	return marshalReply(signInOf(st))
}

// begin starts the CLI and sees to it that it ends.
func (c *session) begin(f *signIn, args remote.SignInArgs) (onboarding.Status, error) {
	s := c.s
	s.opts.Environment()
	env, err := runs.PaneEnv(f.ctx, s.opts.Layout.TmuxSocket)
	switch {
	case f.ctx.Err() != nil:
		return onboarding.Status{}, errSignInEnded
	case errors.Is(err, runs.ErrNoTmux):
		// A server will be started from this environment once there is tmux.
		env = runs.OwnEnv()
	case err != nil:
		// The CLI might store the account where agents do not look.
		return onboarding.Status{}, remote.Errorf(remote.CodeFailed, remote.NotApplied, "the environment of agents cannot be read")
	}
	opts := signin.Headless(s.agentEnv(env))
	opts.Grace = time.Hour // it is dropped with its connection
	ctrl := onboarding.New(opts)
	flow, err := ctrl.Start(f.ctx, args.Runtime, args.Action)
	if err != nil {
		ctrl.Close()
		if f.ctx.Err() != nil {
			return onboarding.Status{}, errSignInEnded
		}
		return onboarding.Status{}, remote.Errorf(remote.CodeFailed, remote.NotApplied, "the sign-in could not be started")
	}
	s.signIns.mu.Lock()
	f.ctrl, f.flow = ctrl, flow
	s.signIns.mu.Unlock()
	f.quiet.Reset(s.signIns.silence)
	go func() {
		select {
		case <-ctrl.Released(flow.Flow):
		case <-f.ctx.Done():
			_ = ctrl.Cancel(flow.Flow, flow.Nonce)
		}
		ctrl.Close() // waits for the processes
		s.signIns.release(args.Flow, f, false)
	}()
	return flow.Status, nil
}

// over reports whether it has ended, though processes may be left. signIns.mu is
// held.
func (f *signIn) over() bool {
	if f.ctx.Err() != nil {
		return true
	}
	if f.ctrl == nil {
		return false
	}
	st, err := f.ctrl.Status(f.flow.Flow)
	return err != nil || st.Done
}

// release lets another sign-in of the runtime start. How this one ended can be
// asked until then, unless forget.
func (all *signIns) release(id string, f *signIn, forget bool) {
	all.mu.Lock()
	defer all.mu.Unlock()
	f.quiet.Stop()
	f.cancel()
	if all.active[f.runtime] == f {
		delete(all.active, f.runtime)
	}
	if forget || f.owner.conn.Err() != nil {
		if all.flows[id] == f {
			delete(all.flows, id)
		}
	}
	close(f.gone)
}

// drop forgets the ended sign-ins of a connection that has ended.
func (all *signIns) drop(c *session) {
	all.mu.Lock()
	defer all.mu.Unlock()
	for id, f := range all.flows {
		if f.owner == c && all.active[f.runtime] != f {
			delete(all.flows, id)
		}
	}
}

// stop cancels all, waits for their processes and refuses later ones.
func (all *signIns) stop() {
	all.mu.Lock()
	all.closed = true
	var wait []*signIn
	for _, f := range all.active {
		f.cancel()
		wait = append(wait, f)
	}
	all.mu.Unlock()
	for _, f := range wait {
		<-f.gone
	}
}

func signInOf(st onboarding.Status) remote.SignIn {
	ev := st.Event
	out := remote.SignIn{Done: st.Done, Event: remote.SignInEvent{Question: ev.Question, Kind: string(ev.Kind), Label: ev.Label,
		Masked: ev.Masked, Detail: ev.Detail, URL: ev.URL, Code: ev.Code, Reason: ev.Reason, Command: ev.Command, Port: ev.Port}}
	for _, ch := range ev.Choices {
		out.Event.Choices = append(out.Event.Choices, remote.SignInChoice(ch))
	}
	return out
}

func (all *signIns) busy() bool {
	all.mu.Lock()
	defer all.mu.Unlock()
	return len(all.active) > 0
}
