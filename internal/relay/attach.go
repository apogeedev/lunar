package relay

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// DefaultStartTimeout bounds how long attaching waits for a supervisor.
const DefaultStartTimeout = 15 * time.Second

// errNoSupervisor means nothing listens at the socket: it is absent, or a dead
// supervisor left it.
var errNoSupervisor = errors.New("no relay supervisor is listening")

// ErrStart means no supervisor could be reached in time.
var ErrStart = errors.New("relay supervisor did not start")

// Spawner starts a supervisor process for a layout and reports how that went:
// nil once it listens, ErrLocked when another process holds the lock, and
// any other error when it cannot run.
type Spawner func(ctx context.Context) error

// Connect returns a connection to the supervisor of l, starting one with spawn
// when none is listening. Concurrent callers for one layout all reach the same
// supervisor: the lock lets one start, and the others retry until it listens.
// It refuses a socket whose listener runs as another user.
func Connect(ctx context.Context, l Layout, spawn Spawner) (*net.UnixConn, error) {
	return connect(ctx, l, spawn, func() (*net.UnixConn, error) {
		return dialSupervisor(l.Socket, l.UID)
	})
}

// ConnectAttach uses the local attach protocol when supported. The legacy
// socket stays available so upgrading attach never requires stopping live work.
func ConnectAttach(ctx context.Context, l Layout, spawn Spawner, endpoint string) (*net.UnixConn, error) {
	return connect(ctx, l, spawn, func() (*net.UnixConn, error) {
		c, err := dialSupervisor(l.AttachSocket, l.UID)
		if errors.Is(err, errNoSupervisor) {
			return dialSupervisor(l.Socket, l.UID)
		}
		if err != nil {
			return nil, err
		}
		if !validAgentPath(endpoint) {
			endpoint = ""
		}
		if deadline, ok := ctx.Deadline(); ok {
			c.SetWriteDeadline(deadline)
		}
		if _, err := c.Write(append([]byte{byte(len(endpoint))}, endpoint...)); err != nil {
			c.Close()
			return nil, fmt.Errorf("send local attach environment: %w", err)
		}
		c.SetWriteDeadline(time.Time{})
		return c, nil
	})
}

func connect(ctx context.Context, l Layout, spawn Spawner, dial func() (*net.UnixConn, error)) (*net.UnixConn, error) {
	if err := l.prepareRoot(); err != nil {
		return nil, err
	}
	guard, err := l.lockRoot(false)
	if err != nil {
		return nil, err
	}
	defer guard.Close()
	if err := l.checkRemoving(); err != nil {
		return nil, err
	}
	if err := l.Prepare(); err != nil {
		return nil, err
	}
	if err := l.CheckIdentity(false); err != nil {
		return nil, err
	}
	backoff := 10 * time.Millisecond
	var last error
	for {
		c, err := dial()
		if err == nil {
			return c, nil
		}
		if !errors.Is(err, errNoSupervisor) {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("%w: %w (last: %v)", ErrStart, err, last)
		}
		err = spawn(ctx)
		switch {
		case err == nil:
			continue
		case errors.Is(err, ErrLocked):
			// Another supervisor is starting, or exiting after its socket
			// was removed: wait for it, or for the lock to free.
			last = err
		case errors.Is(err, ErrUnsafe), errors.Is(err, ErrNamespace), errors.Is(err, ErrPathTooLong), errors.Is(err, ErrRecoveryRequired):
			return nil, err
		default:
			last = err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %w (last: %v)", ErrStart, ctx.Err(), last)
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 200*time.Millisecond)
	}
}

// dialSupervisor connects to the socket and checks that its listener runs as
// the user uid.
func dialSupervisor(path string, uid int) (*net.UnixConn, error) {
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("%w: %v", errNoSupervisor, err)
		}
		return nil, fmt.Errorf("connect to relay supervisor: %w", err)
	}
	got, err := peerUID(c)
	if err != nil || got != uid {
		c.Close()
		if err == nil {
			err = &UnsafeError{Path: path, Reason: fmt.Sprintf("is served by uid %d, not %d", got, uid)}
		}
		return nil, err
	}
	return c, nil
}

// Splice copies in to c and c to out until c ends. When in ends, the write
// side of c is closed so the supervisor sees the controller leave; if c has
// not ended shortly after, it is closed.
func Splice(c *net.UnixConn, in io.Reader, out io.Writer) error {
	go func() {
		io.Copy(c, in)
		c.CloseWrite()
		time.AfterFunc(5*time.Second, func() { c.Close() })
	}()
	_, err := io.Copy(out, c)
	c.Close()
	return err
}

// Ready lines a starting supervisor writes to the readiness pipe.
const (
	readyListening = "ready"
	readyLocked    = "locked"
	readyError     = "error"
)

// ReportReady writes a starting supervisor's outcome to its readiness pipe w,
// for SpawnProcess to read: listening when err is nil, locked for ErrLocked,
// and otherwise the error. It closes w.
func ReportReady(w io.WriteCloser, err error) {
	line := readyListening
	switch {
	case errors.Is(err, ErrLocked):
		line = readyLocked
	case errors.Is(err, ErrUnsafe):
		line = readyError + " unsafe " + oneLine(err.Error())
	case errors.Is(err, ErrNamespace):
		line = readyError + " namespace " + oneLine(err.Error())
	case errors.Is(err, ErrPathTooLong):
		line = readyError + " path " + oneLine(err.Error())
	case errors.Is(err, ErrRecoveryRequired):
		line = readyError + " recovery " + oneLine(err.Error())
	case err != nil:
		line = readyError + " other " + oneLine(err.Error())
	}
	io.WriteString(w, line+"\n")
	w.Close()
}

func oneLine(s string) string { return strings.ReplaceAll(s, "\n", " ") }

// Process describes how to start a supervisor process.
type Process struct {
	// Path is the executable: the relay's own, immutable, versioned binary.
	Path string
	// Args are its arguments, Args[0] included; they reach the process as
	// they are, without a shell. Args[0] is the name it shows in a process
	// listing.
	Args []string
	Env  []string
	// Files are inherited starting at descriptor 4, after the readiness pipe.
	Files []*os.File
	// Log receives the process's output; nil discards it.
	Log *os.File
}

// SpawnProcess returns a Spawner that runs p in a session of its own, with
// stdin from /dev/null, so that it outlives the attaching process and its SSH
// session. The process is passed the write end of a pipe as file descriptor
// 3, on which it reports with ReportReady.
func SpawnProcess(p Process) Spawner {
	return func(ctx context.Context) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		r, w, err := os.Pipe()
		if err != nil {
			return err
		}
		defer r.Close()
		stop := context.AfterFunc(ctx, func() { r.Close() })
		defer stop()
		cmd := &exec.Cmd{
			Path:        p.Path,
			Args:        p.Args,
			Env:         p.Env,
			ExtraFiles:  append([]*os.File{w}, p.Files...),
			SysProcAttr: &syscall.SysProcAttr{Setsid: true},
		}
		if p.Log != nil {
			cmd.Stdout, cmd.Stderr = p.Log, p.Log
		}
		err = cmd.Start()
		w.Close()
		if err != nil {
			return fmt.Errorf("start relay supervisor: %w", err)
		}
		// Reap it if it exits while this process still runs; once this
		// process ends, init does.
		go cmd.Wait()
		if d, ok := ctx.Deadline(); ok {
			r.SetReadDeadline(d)
		}
		line, err := bufio.NewReader(io.LimitReader(r, 4096)).ReadString('\n')
		if err != nil {
			return fmt.Errorf("relay supervisor did not report: %w", err)
		}
		return parseReady(strings.TrimSuffix(line, "\n"))
	}
}

func parseReady(line string) error {
	switch line {
	case readyListening:
		return nil
	case readyLocked:
		return ErrLocked
	}
	rest, ok := strings.CutPrefix(line, readyError+" ")
	if !ok {
		return fmt.Errorf("relay supervisor reported %q", line)
	}
	kind, msg, _ := strings.Cut(rest, " ")
	switch kind {
	case "unsafe":
		return fmt.Errorf("%w: %s", ErrUnsafe, msg)
	case "namespace":
		return fmt.Errorf("%w: %s", ErrNamespace, msg)
	case "path":
		return fmt.Errorf("%w: %s", ErrPathTooLong, msg)
	case "recovery":
		return fmt.Errorf("%w: %s", ErrRecoveryRequired, msg)
	}
	return errors.New("relay supervisor: " + msg)
}

// maxLog is the size past which a relay's log is moved aside before a
// supervisor starts.
const maxLog = 1 << 20

// OpenLog opens l's log for appending, mode 0600, first moving a log past
// 1 MiB aside to relay.log.1. A log that is not a regular file of l.UID is
// an UnsafeError, returned at once rather than waited on.
func (l Layout) OpenLog() (*os.File, error) {
	if fi, err := os.Lstat(l.Log); err == nil && fi.Mode().IsRegular() && fi.Size() > maxLog {
		os.Rename(l.Log, l.Log+".1")
	}
	f, err := openPrivateFile(l.Log, os.O_WRONLY|os.O_APPEND|os.O_CREATE, l.UID)
	if err != nil {
		if errors.Is(err, ErrUnsafe) {
			return nil, err
		}
		return nil, fmt.Errorf("open relay log: %w", err)
	}
	return f, nil
}
