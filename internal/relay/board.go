package relay

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

// The agents' way to the board. Each run gets a bdd command of its own, first in
// its PATH: a script that starts this program as "lunar-relay bdd" with the run's
// directory, where a file private to the user has the run's token. That client
// (Bdd) passes the command to the supervisor over BoardSocket, and the supervisor
// asks a controller to run it (remote.OpBoard). No board is kept here, only what
// boardsync.go keeps for a run that has no controller, and a run whose token is
// right may still be refused by the controller.
//
// On the socket each side sends frames of package remote, JSON in them:
//
//	client      boardHello    which run, and its token
//	supervisor  boardAnswer   empty to go on, or an Error
//	client      BoardArgs
//	supervisor  boardAnswer   a Result, an Error, or Input to ask for stdin
//
// The client keeps the connection open while it waits: closing it cancels the
// command. Until it has sent BoardArgs nothing can have been done. After Input
// nothing was done either, and it asks again, on a new connection, with its stdin.
//
// All agents of a machine are the same user, so one can read another's token. The
// token is therefore not enough: the client must also belong to the run, by what
// the kernel says of the process that connected (lineage). A process cannot give
// itself another parent, or enter the session of another terminal. This does not
// hold against a program that takes control of the other agent's processes or of
// the supervisor, as with a debugger or through their tmux server: one user's
// processes cannot be protected from each other in that. What the user trusts with
// the board is the account as a whole.

const (
	boardProtocol = 1
	// maxBoardHello is the most bytes taken from a client before its token is
	// checked.
	maxBoardHello = 4 << 10
	// boardClients bounds the connected clients, boardRunning the commands under
	// way, below the calls a connection takes, and boardPerRun those of one run.
	boardClients = 64
	boardRunning = 12
	boardPerRun  = 4
	// boardReadTimeout bounds the reading of what a client sends.
	boardReadTimeout = 15 * time.Second
	// boardCallTimeout bounds a command, which the controller ends sooner.
	boardCallTimeout = 90 * time.Second
)

// boardWait is how long a command waits for a controller, or a supervisor, to
// attach. It is a variable for tests.
var boardWait = 15 * time.Second

// secret is a text that does not show when it is printed.
type secret string

func (secret) String() string   { return "[redacted]" }
func (secret) GoString() string { return "[redacted]" }

// boardSession is a run's file.
type boardSession struct {
	Socket     string `json:"socket"`
	Run        string `json:"run"`
	Generation uint64 `json:"generation"`
	Token      secret `json:"token"`
}

type boardHello struct {
	Version int    `json:"version"`
	Run     string `json:"run"`
	Token   secret `json:"token"`
}

type boardAnswer struct {
	Result *remote.BoardResult `json:"result,omitempty"`
	Error  string              `json:"error,omitempty"`
	Input  bool                `json:"input,omitempty"`
	// Notice is for stderr, beside the answer.
	Notice string `json:"notice,omitempty"`
}

const (
	sessionFile = "session.json"
	bddCommand  = "bdd"
	// notHere stands where a bdd that is not Lunar's looks for its database. Any
	// file there keeps it from going on to look in the directories above, where
	// it would find a repository's tracker; this one is no database.
	notHere = "The board of this session is on another computer. Use the bdd command that $LUNAR_BDD names.\n"
)

// giveBdd makes the bdd command of a run and returns env with it. The token is in
// no environment and no command line.
func (l Layout) giveBdd(run runs.Run, env []string) ([]string, error) {
	fail := func(err error) ([]string, error) { return env, fmt.Errorf("prepare the bdd command: %w", err) }
	program, err := os.Executable()
	if err != nil {
		return fail(err)
	}
	dir := filepath.Join(l.Bdd, run.ID)
	bin, none := filepath.Join(dir, "bin"), filepath.Join(dir, "none")
	for _, d := range []string{l.Bdd, dir, bin, none, filepath.Join(none, ".bdd")} {
		if err := privateDir(d, l.UID); err != nil {
			return fail(err)
		}
	}
	ref := refOf(run.ID)
	session, err := json.Marshal(boardSession{Socket: l.BoardSocket, Run: ref.Run, Generation: ref.Generation, Token: secret(rand.Text())})
	if err != nil {
		return fail(err)
	}
	command := filepath.Join(bin, bddCommand)
	script := fmt.Sprintf("#!/bin/sh\nexec %s bdd %s \"$@\"\n", quoted(program), quoted(dir))
	for _, f := range []struct {
		path, text string
		mode       os.FileMode
	}{
		{filepath.Join(none, ".bdd", "bdd.sqlite"), notHere, 0o400},
		{command, script, 0o500},
		{filepath.Join(dir, sessionFile), string(session), 0o600},
	} {
		if err := writeNew(f.path, f.text, f.mode); err != nil {
			return fail(err)
		}
	}
	path := os.Getenv("PATH")
	out := make([]string, 0, len(env)+3)
	for _, v := range env {
		switch name, value, _ := strings.Cut(v, "="); name {
		case "PATH":
			path = value
		case "BDD_WORKSPACE", "LUNAR_BDD":
		default:
			out = append(out, v)
		}
	}
	if path != "" {
		path = string(os.PathListSeparator) + path
	}
	return append(out, "PATH="+bin+path, "LUNAR_BDD="+command, "BDD_WORKSPACE="+none), nil
}

// takeBdd ends what giveBdd gave a run that has ended. The command stays, to say
// so to what the run may have left running.
func (l Layout) takeBdd(runID string) error {
	err := os.Remove(filepath.Join(l.Bdd, runID, sessionFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("end the run's access to the board: %w", err)
	}
	return nil
}

// writeNew writes a file that must not exist.
func writeNew(path, text string, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	return errors.Join(err, f.Close())
}

// quoted makes s one word of a shell.
func quoted(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// readSession reads a run's file.
func readSession(path string, uid int) (s boardSession, err error) {
	f, err := openPrivateFile(path, os.O_RDONLY, uid)
	if err != nil {
		return s, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxBoardHello))
	if err != nil {
		return s, err
	}
	if json.Unmarshal(data, &s) != nil || s.Token == "" {
		return s, errors.New("the session's file is damaged")
	}
	return s, nil
}

// boardServer is the supervisor's side of BoardSocket.
type boardServer struct {
	s       *Supervisor
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	clients chan struct{}
	running chan struct{}

	mu     sync.Mutex
	ln     *net.UnixListener
	ino    uint64
	perRun map[string]chan struct{}

	noting map[string]chan struct{} // held, by run, while its notes are sent or queued
	wake   chan struct{}            // asks for a round of sync now
	stale  map[string]bool          // runs whose copy a command may have outdated
}

func startBoard(s *Supervisor) (*boardServer, error) {
	b := &boardServer{s: s, clients: make(chan struct{}, boardClients), running: make(chan struct{}, boardRunning),
		perRun: map[string]chan struct{}{}, noting: map[string]chan struct{}{}, wake: make(chan struct{}, 1), stale: map[string]bool{}}
	b.ctx, b.cancel = context.WithCancel(context.Background())
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.listen(); err != nil {
		return b, err
	}
	b.wg.Go(b.sync)
	return b, nil
}

// listen binds the socket afresh. b.mu is held.
func (b *boardServer) listen() (err error) {
	ln, ino, err := bind(b.s.opts.Layout.BoardSocket, b.s.opts.Logf)
	if err != nil {
		return err
	}
	b.ln, b.ino = ln, ino
	b.wg.Go(func() { b.accept(ln) })
	return nil
}

// keep listens again when the socket was removed or replaced.
func (b *boardServer) keep() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ino, err := inode(b.s.opts.Layout.BoardSocket); err == nil && ino == b.ino || b.ctx.Err() != nil {
		return
	}
	b.ln.Close()
	if err := b.listen(); err != nil {
		b.s.opts.Logf("listen for bdd commands again: %v", err)
	}
}

// stop cancels the commands under way and waits for them.
func (b *boardServer) stop() {
	b.cancel()
	b.mu.Lock()
	if b.ln != nil {
		b.ln.Close()
		if ino, err := inode(b.s.opts.Layout.BoardSocket); err == nil && ino == b.ino {
			os.Remove(b.s.opts.Layout.BoardSocket)
		}
	}
	b.mu.Unlock()
	b.wg.Wait()
}

func (b *boardServer) accept(ln *net.UnixListener) {
	for {
		c, err := ln.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			b.s.opts.Logf("accept a bdd command: %v", err)
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if uid, err := peerUID(c); err != nil || uid != b.s.opts.Layout.UID {
			b.s.opts.Logf("refused a bdd command from uid %d: %v", uid, err)
			c.Close()
			continue
		}
		select {
		case b.clients <- struct{}{}:
			b.wg.Go(func() {
				defer func() { c.Close(); <-b.clients }()
				b.handle(c)
			})
		default:
			c.Close() // the client says that nothing was done
		}
	}
}

func (b *boardServer) handle(c *net.UnixConn) {
	// Looked up before anything is read. A client could otherwise connect, leave
	// the connection to another process, and wait for its PID to be used again.
	from, fromErr := peerLineage(c)
	ctx, cancel := context.WithCancel(b.ctx)
	defer cancel()
	defer context.AfterFunc(ctx, func() { c.Close() })()
	r, w := remote.NewFrameReader(c, maxBoardHello), remote.NewFrameWriter(c, remote.MaxFrameLimit)
	receive := func(v any) bool {
		c.SetReadDeadline(time.Now().Add(boardReadTimeout))
		raw, err := r.Read()
		return err == nil && json.Unmarshal(raw, v) == nil
	}
	answer := func(a boardAnswer) bool {
		raw, err := json.Marshal(a)
		if err == nil {
			c.SetWriteDeadline(time.Now().Add(boardCallTimeout))
			err = w.Write(raw)
		}
		return err == nil
	}
	var hello boardHello
	if !receive(&hello) {
		return
	}
	if hello.Version != boardProtocol {
		answer(boardAnswer{Error: "the relay was replaced by one that does not serve this command" + nothingDone})
		return
	}
	if fromErr != nil {
		b.s.opts.Logf("identify the process of a bdd command: %v", fromErr)
	}
	if err := b.admit(ctx, hello, from); err != nil {
		b.s.opts.Logf("refused a bdd command: %v", err)
		answer(boardAnswer{Error: err.Error() + nothingDone})
		return
	}
	for _, slots := range []chan struct{}{b.slotsOf(hello.Run), b.running} {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		case <-ctx.Done():
			return
		}
	}
	answer(boardAnswer{})
	r.SetMax(remote.MaxFrameLimit)
	var args remote.BoardArgs
	if !receive(&args) {
		return
	}
	go func() {
		// The client sends no more. When it leaves, the command is cancelled.
		c.SetReadDeadline(time.Time{})
		r.Read()
		cancel()
	}()
	b.answerCommand(ctx, refOf(hello.Run), args, answer)
}

func (b *boardServer) answerCommand(ctx context.Context, run remote.RunRef, args remote.BoardArgs, answer func(boardAnswer) bool) {
	if !b.s.admitLiveWork() {
		answer(boardAnswer{Error: errHandingOver.Message + nothingDone + ". Try again later"})
		return
	}
	defer b.s.leaveLiveWork()
	a := b.serve(ctx, run, args)
	var told []string
	if !a.Input {
		a.Notice, told = b.notice(ctx, run)
	}
	if answer(a) {
		b.forget(told)
	}
}

func (b *boardServer) slotsOf(run string) chan struct{} { return b.channel(b.perRun, run, boardPerRun) }

func (b *boardServer) channel(of map[string]chan struct{}, run string, size int) chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if of[run] == nil {
		of[run] = make(chan struct{}, size)
	}
	return of[run]
}

// admit checks that a client, a process of lineage from, speaks for a run that
// has not ended, and is part of it.
func (b *boardServer) admit(ctx context.Context, hello boardHello, from []int) error {
	unknown := errors.New("this session has no access to Lunar's board, or no longer")
	if remote.ValidID(hello.Run) != nil {
		return unknown
	}
	l := b.s.opts.Layout
	own, err := readSession(filepath.Join(l.Bdd, hello.Run, sessionFile), l.UID)
	if err != nil || own.Run != hello.Run || subtle.ConstantTimeCompare([]byte(own.Token), []byte(hello.Token)) != 1 {
		return unknown
	}
	if err := b.s.agents.ready(); err != nil {
		return errors.New("the relay cannot read its sessions")
	}
	run, err := b.s.agents.runs.Run(ctx, hello.Run)
	switch {
	case err != nil && !errors.Is(err, runs.ErrNotFound):
		return errors.New("the relay cannot read its sessions")
	case err != nil || !run.Live():
		return unknown
	}
	worker, err := b.s.agents.runs.WorkerPID(ctx, hello.Run)
	if err != nil && !errors.Is(err, runs.ErrNotFound) {
		b.s.opts.Logf("identify the process of run %s: %v", hello.Run, err)
	}
	if err != nil || !slices.Contains(from, worker) {
		return errors.New("this command was not started from the session it belongs to")
	}
	return nil
}

const (
	nothingDone    = "; nothing was done"
	outcomeUnknown = "; whether the command took effect is unknown, so check before repeating it"
)

// errOffline means that no controller was connected, so that nothing was asked.
var errOffline = errors.New("Lunar is not connected to this machine now")

// ask calls the controller attached last that has the capability, and waits a
// while for one. The call is sent once at most: again only if it certainly never
// left.
func (b *boardServer) ask(ctx context.Context, capability string, call remote.Call, wait, timeout time.Duration) (remote.Reply, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for deadline := time.Now().Add(wait); ; {
		conn := b.s.controllerWith(capability)
		if conn == nil {
			if !time.Now().Before(deadline) {
				return remote.Reply{}, errOffline
			}
			select {
			case <-ctx.Done():
				return remote.Reply{}, ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}
		reply, err := conn.Call(ctx, call)
		var refused *remote.Error
		if err == nil || errors.As(err, &refused) || errors.Is(err, remote.ErrOutcomeUnknown) ||
			errors.Is(err, remote.ErrFrameTooLarge) || ctx.Err() != nil {
			return reply, err
		}
		// The connection had ended before the call left. Wait for the next one.
		select {
		case <-conn.Done():
		case <-ctx.Done():
		}
	}
}

// call has a controller run the command, once at most. lost means that the answer
// says no more than that Lunar could not be asked, or did not answer.
func (b *boardServer) call(ctx context.Context, run remote.RunRef, args remote.BoardArgs, wait, timeout time.Duration, writes bool) (a boardAnswer, lost bool) {
	raw, err := json.Marshal(args)
	if err != nil {
		return boardAnswer{Error: err.Error() + nothingDone}, false
	}
	reply, err := b.ask(ctx, remote.CapabilityBoard,
		remote.Call{Op: remote.OpBoard, Operation: "bdd-" + rand.Text(), Run: &run, Args: raw}, wait, timeout)
	var refused *remote.Error
	switch {
	case err == nil:
		result := readBoardResult(reply)
		if result == nil {
			if writes {
				b.s.unconfirmedBoardWrite()
			}
			return boardAnswer{Error: "Lunar gave no readable answer" + outcomeUnknown}, false
		}
		return boardAnswer{Result: result}, false
	case errors.As(err, &refused):
		if writes && refused.Outcome != remote.NotApplied {
			b.s.unconfirmedBoardWrite()
		}
		if refused.Code == remote.CodeInputNeeded && refused.Outcome == remote.NotApplied && args.Stdin == nil {
			return boardAnswer{Input: true}, false
		}
		if refused.Code == remote.CodeNotAuthorized {
			b.revoked(run)
		}
		end := outcomeUnknown
		if refused.Outcome == remote.NotApplied {
			end = nothingDone
		}
		return boardAnswer{Error: clip(refused.Message) + end}, refused.Code == remote.CodeClosing
	case errors.Is(err, remote.ErrOutcomeUnknown):
		if writes {
			b.s.unconfirmedBoardWrite()
		}
		return boardAnswer{Error: "the connection to Lunar was lost" + outcomeUnknown}, true
	case errors.Is(err, remote.ErrFrameTooLarge):
		return boardAnswer{Error: "the command is too large for this connection" + nothingDone}, false
	case errors.Is(err, errOffline):
		return boardAnswer{Error: err.Error() + nothingDone + ". Try again later"}, true
	}
	return boardAnswer{Error: "Lunar did not take the command in time" + nothingDone}, true
}

// readBoardResult returns a command result only after the controller settles it.
func readBoardResult(reply remote.Reply) *remote.BoardResult {
	var result *remote.BoardResult
	if reply.Pending || json.Unmarshal(reply.Result, &result) != nil {
		return nil
	}
	return result
}

// controllerWith is the controller attached last that has a capability, or nil.
func (s *Supervisor) controllerWith(capability string) *remote.Conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	var latest *remote.Conn
	for c, n := range s.conns {
		if c.Err() == nil && c.Peer().Has(capability) && (latest == nil || n > s.conns[latest]) {
			latest = c
		}
	}
	return latest
}

// Exit statuses of Bdd for what is not bdd's own answer, as bdd uses them.
const (
	bddFailed = 1
	bddUsage  = 2
)

// Bdd is the bdd command of the run whose directory is dir. It returns the exit
// status, and prints what bdd printed, where the board is. It starts nothing and
// reads no tracker of this machine.
func Bdd(dir string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fail := func(status int, text string) int {
		fmt.Fprintf(stderr, "bdd: %s\n", text)
		return status
	}
	uid := os.Getuid()
	session, err := readSession(filepath.Join(dir, sessionFile), uid)
	if errors.Is(err, fs.ErrNotExist) {
		return fail(bddFailed, "this session has ended, and its access to Lunar's board with it"+nothingDone)
	} else if err != nil {
		return fail(bddFailed, err.Error()+nothingDone)
	}
	in := remote.BoardArgs{Args: args}
	if err := in.Validate(); err != nil {
		return fail(bddUsage, err.Error()+nothingDone)
	}
	a, err := askBoard(session, uid, in)
	if err == nil && a.Input {
		// Read only when bdd asks for it: an agent's shell may leave stdin open,
		// and reading it could then wait for ever. One byte more than allowed
		// shows that it is too much.
		if in.Stdin, err = io.ReadAll(io.LimitReader(stdin, remote.MaxBoardInput+1)); err != nil {
			return fail(bddFailed, "read the input: "+err.Error()+nothingDone)
		}
		if err := in.Validate(); err != nil {
			return fail(bddUsage, err.Error()+nothingDone)
		}
		a, err = askBoard(session, uid, in)
	}
	if a.Notice != "" {
		defer fmt.Fprint(stderr, a.Notice)
	}
	switch {
	case err != nil:
		return fail(bddFailed, err.Error())
	case a.Error != "":
		return fail(bddFailed, a.Error)
	case a.Result == nil:
		return fail(bddFailed, "Lunar's relay gave no answer"+outcomeUnknown)
	}
	stderr.Write(a.Result.Stderr)
	if _, err := stdout.Write(a.Result.Stdout); err != nil && a.Result.Exit == 0 {
		return bddFailed
	}
	return a.Result.Exit
}

// askBoard has the supervisor run a command. Its error says what became of it.
func askBoard(session boardSession, uid int, in remote.BoardArgs) (a boardAnswer, err error) {
	c, err := dialBoard(session.Socket, uid)
	if err != nil {
		return a, errors.New("Lunar's relay cannot be reached: " + err.Error() + nothingDone)
	}
	defer c.Close()
	r, w := remote.NewFrameReader(c, remote.MaxFrameLimit), remote.NewFrameWriter(c, remote.MaxFrameLimit)
	exchange := func(v any) (a boardAnswer, err error) {
		raw, err := json.Marshal(v)
		if err == nil {
			err = w.Write(raw)
		}
		if err == nil {
			raw, err = r.Read()
		}
		if err == nil {
			err = json.Unmarshal(raw, &a)
		}
		return a, err
	}
	a, err = exchange(boardHello{Version: boardProtocol, Run: session.Run, Token: session.Token})
	if err != nil {
		return a, errors.New("Lunar's relay did not take the command" + nothingDone)
	}
	if a.Error != "" {
		return a, nil
	}
	if a, err = exchange(in); err != nil {
		return a, errors.New("Lunar's relay went away" + outcomeUnknown)
	}
	return a, nil
}

// dialBoard connects to the supervisor, and waits a while for one to start.
func dialBoard(socket string, uid int) (*net.UnixConn, error) {
	for deadline := time.Now().Add(boardWait); ; time.Sleep(100 * time.Millisecond) {
		c, err := dialSupervisor(socket, uid)
		if err == nil || !errors.Is(err, errNoSupervisor) || time.Now().After(deadline) {
			return c, err
		}
	}
}
