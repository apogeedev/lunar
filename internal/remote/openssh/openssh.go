// Package openssh reaches a Linux machine through the installed OpenSSH
// client, for the relay of package remote. It offers two things: a bounded
// probe that reports the machine's platform, home and a working directory, and
// a duplex stream to a fixed remote program, such as a relay to attach to.
//
// System ssh resolves everything about the destination: aliases, ProxyJump,
// identities, the agent and its forwarding, the port and connection sharing
// all come from the user's own configuration, which Lunar neither reads nor
// writes here. Lunar adds only what keeps it non-interactive and
// listener-free:
//
//	-T -x -e none -o BatchMode=yes -o ClearAllForwardings=yes
//
// BatchMode makes every prompt (passwords, passphrases, one-time codes, unknown
// host keys) fail instead of wait; ssh also runs in a new session, without a
// controlling terminal, so it cannot open /dev/tty to ask. Host key checking is
// left as configured: an unknown or changed key is an error to resolve in a
// terminal, never accepted by Lunar. ForwardAgent is neither forced on nor off.
//
// No text the user typed reaches a shell. The destination is validated by
// sshtarget.ValidateDestination and passed after "--". The remote command is a
// constant, or a vector of plain tokens; paths and other values travel on the
// session's stdin and are read as data.
package openssh

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/sshtarget"
)

// Options Lunar adds to every ssh it runs, before the user's configuration is
// consulted: a value given on the command line wins over the config file, and
// these are the only ones given.
var fixedOptions = []string{
	"-T",         // no pseudo-terminal
	"-x",         // no X11 forwarding
	"-e", "none", // no escape character on the data stream
	"-o", "BatchMode=yes", // fail instead of prompting
	"-o", "ClearAllForwardings=yes", // no listeners from the config
}

const (
	// DefaultProbeTimeout bounds a probe from start to answer.
	DefaultProbeTimeout = 30 * time.Second
	// maxPrelude bounds what a login script may print before Lunar's marker.
	maxPrelude = 64 << 10
	// maxProbeOutput bounds a probe's answer after the marker.
	maxProbeOutput = 16 << 10
	// waitDelay bounds the wait for ssh's pipes after it exits, as when a
	// ProxyCommand it started still holds its stderr.
	waitDelay = time.Second
)

// Client runs system ssh. The zero value uses "ssh" from PATH, ssh's own
// configuration file and this process's environment.
type Client struct {
	// Program is the ssh executable, a name looked up on PATH or a path.
	Program string
	// ConfigFile, when set, is passed as -F. Leave it empty to use the
	// user's ~/.ssh/config as ssh itself would.
	ConfigFile string
	// Env is ssh's environment; nil means this process's. SSH_AUTH_SOCK and
	// the rest pass through unchanged; SSH_ASKPASS_REQUIRE is set to never.
	Env []string
	// ProbeTimeout bounds Probe; zero means DefaultProbeTimeout.
	ProbeTimeout time.Duration
}

func (c *Client) program() string {
	if c.Program == "" {
		return "ssh"
	}
	return c.Program
}

// args returns the ssh arguments for running remote on dest. remote is a
// command line for the remote shell and must come from this package's
// constants or quoteless tokens; dest must already be valid.
func (c *Client) args(dest, remote string) []string {
	args := make([]string, 0, len(fixedOptions)+6)
	if c.ConfigFile != "" {
		args = append(args, "-F", c.ConfigFile)
	}
	args = append(args, fixedOptions...)
	args = append(args, "--", dest, remote)
	return args
}

func (c *Client) env() []string {
	env := c.Env
	if env == nil {
		env = os.Environ()
	}
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, "SSH_ASKPASS_REQUIRE=") {
			out = append(out, kv)
		}
	}
	return append(out, "SSH_ASKPASS_REQUIRE=never")
}

// proc is one running ssh.
type proc struct {
	dest   string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *os.File
	stderr *capture

	done    chan struct{} // closed once Wait returned
	waitErr error
	kill    sync.Once
}

func (c *Client) start(dest, remote string) (*proc, error) {
	return c.run(dest, c.args(dest, remote))
}

func (c *Client) run(dest string, args []string) (*proc, error) {
	cmd := exec.Command(c.program(), args...)
	cmd.Env = c.env()
	// A new session: no controlling terminal to prompt on, and one process
	// group holding ssh and whatever it starts, such as a ProxyCommand.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = waitDelay
	p := &proc{dest: dest, cmd: cmd, stderr: &capture{}, done: make(chan struct{})}
	cmd.Stderr = p.stderr
	var err error
	if p.stdin, err = cmd.StdinPipe(); err != nil {
		return nil, err
	}
	// Not cmd.StdoutPipe, which Wait closes: the last output would be lost when
	// ssh exits before it is read.
	stdout, w, err := os.Pipe()
	if err != nil {
		p.stdin.Close()
		return nil, err
	}
	p.stdout, cmd.Stdout = stdout, w
	err = cmd.Start()
	w.Close()
	if err != nil {
		p.stdin.Close()
		stdout.Close()
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return nil, newError(dest, ErrSSHMissing, "", err)
		}
		return nil, fmt.Errorf("start ssh: %w", err)
	}
	go func() {
		p.waitErr = cmd.Wait()
		// Anything ssh left behind in its session goes with it.
		p.killGroup()
		// A process that left the session may still hold the pipe open.
		_ = p.stdout.SetReadDeadline(time.Now().Add(waitDelay))
		close(p.done)
	}()
	return p, nil
}

// killGroup kills ssh and everything in its session that stayed there. A
// connection-sharing master that ssh detaches into its own session is the
// user's and stays.
func (p *proc) killGroup() {
	p.kill.Do(func() { _ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL) })
}

// stop kills ssh, waits for it and closes its output.
func (p *proc) stop() {
	p.killGroup()
	<-p.done
	_ = p.stdout.Close()
}

// exitCode is ssh's exit status, or -1 if it did not exit normally.
func (p *proc) exitCode() int {
	if p.cmd.ProcessState == nil {
		return -1
	}
	return p.cmd.ProcessState.ExitCode()
}

// failure explains why ssh ended without the expected answer. Exit status 255
// is ssh's own failure; its diagnostics are then on stderr. Any other status is
// the remote command's.
func (p *proc) failure(what string) error {
	<-p.done
	if p.exitCode() == 255 {
		kind, line := classify(p.stderr.Text())
		return newError(p.dest, kind, line, p.waitErr)
	}
	detail := what
	if code := p.exitCode(); code >= 0 {
		detail = fmt.Sprintf("%s (remote exit status %d)", what, code)
	}
	return newError(p.dest, ErrRemote, detail, p.waitErr)
}

// await stops ssh when ctx ends before ready does, and turns that into an
// error. A deadline is a timeout; a cancellation is returned as itself.
func (p *proc) await(ctx context.Context, ready <-chan struct{}) error {
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
	}
	p.stop()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return newError(p.dest, ErrTimeout, "", ctx.Err())
	}
	return fmt.Errorf("ssh %s: %w", p.dest, ctx.Err())
}

// newNonce returns a random marker part that no login script can print by
// chance.
func newNonce() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// readPast reads r until it has seen marker, which login scripts may precede
// with output of their own, and returns what came after it in the same read.
func readPast(r io.Reader, marker []byte) (rest []byte, err error) {
	buf := make([]byte, 0, 4096)
	chunk := make([]byte, 4096)
	for {
		n, err := r.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if i := bytes.Index(buf, marker); i > maxPrelude {
			return nil, errPrelude
		} else if i >= 0 {
			return buf[i+len(marker):], nil
		}
		if len(buf) > maxPrelude+len(marker) {
			return nil, errPrelude
		}
		if err != nil {
			return nil, err
		}
	}
}

var errPrelude = errors.New("the remote shell printed too much before Lunar's command started")

// capture keeps the beginning and the end of ssh's stderr, where its
// diagnostics are, within a fixed size.
type capture struct {
	mu   sync.Mutex
	head []byte
	tail []byte
	cut  bool
}

const captureHalf = 16 << 10

func (c *capture) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(b)
	if room := captureHalf - len(c.head); room > 0 {
		take := min(room, len(b))
		c.head = append(c.head, b[:take]...)
		b = b[take:]
	}
	if len(b) > 0 {
		c.tail = append(c.tail, b...)
		if over := len(c.tail) - captureHalf; over > 0 {
			c.tail = append(c.tail[:0], c.tail[over:]...)
			c.cut = true
		}
	}
	return n, nil
}

// Text is what was kept; a cut between head and tail starts a new line.
func (c *capture) Text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cut {
		return string(c.head) + "\n" + string(c.tail)
	}
	return string(c.head) + string(c.tail)
}

// validDestination checks dest as sshtarget does and reports it as this
// package's error.
func validDestination(dest string) error {
	if err := sshtarget.ValidateDestination(dest); err != nil {
		return fmt.Errorf("ssh destination: %w", err)
	}
	return nil
}
