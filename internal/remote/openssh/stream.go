package openssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// Limits on a remote command vector.
const (
	MaxCommandArgs     = 32
	MaxCommandArgBytes = 256
)

// tokenChars may appear in a remote command argument. None of them means
// anything to sh, bash, zsh, fish or csh, so the arguments are joined with
// spaces and need no quoting. "=" may not start one, where zsh expands it.
const tokenChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._/:+=-"

// ErrCommand is a remote command vector that cannot be passed through a
// remote shell without quoting.
var ErrCommand = errors.New("remote command argument must be plain")

// ValidCommand checks a remote command vector: 1 to MaxCommandArgs
// arguments of letters, digits and ._/:+=- only, the first not starting with
// "-" and none with "=". A relative program path is under the remote home.
func ValidCommand(argv []string) error {
	if len(argv) == 0 || len(argv) > MaxCommandArgs {
		return fmt.Errorf("%w: 1 to %d arguments", ErrCommand, MaxCommandArgs)
	}
	for i, a := range argv {
		switch {
		case a == "" || len(a) > MaxCommandArgBytes:
			return fmt.Errorf("%w: argument %d must be 1 to %d bytes", ErrCommand, i, MaxCommandArgBytes)
		case strings.Trim(a, tokenChars) != "":
			return fmt.Errorf("%w: argument %d has a character other than letters, digits and ._/:+=-", ErrCommand, i)
		case a[0] == '=':
			return fmt.Errorf("%w: argument %d starts with =", ErrCommand, i)
		case i == 0 && a[0] == '-':
			return fmt.Errorf("%w: the program starts with -", ErrCommand)
		}
	}
	return nil
}

// streamCommand wraps argv: /bin/sh reads a nonce from stdin, prints it as a
// marker, so Lunar can skip whatever login scripts printed first, and then
// becomes the program with the rest of stdin. read in sh takes stdin one byte
// at a time, so it consumes nothing past the nonce's line.
func streamCommand(argv []string) string {
	return `exec /bin/sh -c '` + scriptStart + `exec "$0" "$@"' ` + strings.Join(argv, " ")
}

const scriptStart = `IFS= read -r n || exit 97; printf %s "lunar-ready-$n"; echo; `

// ErrScript is a script that a login shell would not pass on unchanged.
var ErrScript = errors.New("remote script must be one line without single quotes, backslashes or exclamation marks")

// Stream is a running remote program's stdin and stdout, over ssh. It is an
// io.ReadWriteCloser for remote.Dial. Its stderr is kept, bounded, to explain
// a failure.
type Stream struct {
	p *proc
	r io.Reader

	closeOnce sync.Once
}

// Open runs argv on dest and returns its stdin and stdout once the program has
// started, after any output of the login scripts. ctx bounds only the start: a
// failure to connect is an *Error, and cancelling ctx before the program has
// started stops ssh and returns the context's error. After that, Close ends
// the stream.
func (c *Client) Open(ctx context.Context, dest string, argv []string) (*Stream, error) {
	if err := validDestination(dest); err != nil {
		return nil, err
	}
	if err := ValidCommand(argv); err != nil {
		return nil, err
	}
	return c.open(ctx, dest, streamCommand(argv))
}

// OpenScript is Open for a script that the remote /bin/sh runs. The script must
// be a constant of the program: values belong on the stream, where the script
// reads them as data with read -r. It finds a random word of hex digits, new
// for each call, in $n.
func (c *Client) OpenScript(ctx context.Context, dest, script string) (*Stream, error) {
	if err := validDestination(dest); err != nil {
		return nil, err
	}
	if script == "" || strings.ContainsAny(script, "'\\!\n\r\x00") {
		return nil, ErrScript
	}
	return c.open(ctx, dest, `exec /bin/sh -c '`+scriptStart+script+`'`)
}

func (c *Client) open(ctx context.Context, dest, command string) (*Stream, error) {
	p, err := c.start(dest, command)
	if err != nil {
		return nil, err
	}
	nonce := newNonce()
	go func() { _, _ = io.WriteString(p.stdin, nonce+"\n") }()

	var rest []byte
	var readErr error
	read := make(chan struct{})
	go func() {
		defer close(read)
		rest, readErr = readPast(p.stdout, []byte("lunar-ready-"+nonce+"\n"))
	}()
	if err := p.await(ctx, read); err != nil {
		return nil, err
	}
	if readErr != nil {
		what := "the remote program did not start"
		if errors.Is(readErr, errPrelude) {
			what = readErr.Error()
			p.stop()
		}
		// ssh is ending, or has ended; bound the wait all the same.
		if err := p.await(ctx, p.done); err != nil {
			return nil, err
		}
		return nil, p.failure(what)
	}
	return &Stream{p: p, r: io.MultiReader(bytes.NewReader(rest), p.stdout)}, nil
}

// Read reads the remote program's stdout.
func (s *Stream) Read(b []byte) (int, error) { return s.r.Read(b) }

// Write writes to the remote program's stdin.
func (s *Stream) Write(b []byte) (int, error) { return s.p.stdin.Write(b) }

// CloseWrite closes the remote program's stdin, leaving its stdout to read.
func (s *Stream) CloseWrite() error { return s.p.stdin.Close() }

// Close stops ssh and everything it started, and waits for them. It is safe
// to call more than once and alongside Read and Write.
func (s *Stream) Close() error {
	s.closeOnce.Do(func() {
		_ = s.p.stdin.Close()
		s.p.stop()
	})
	return nil
}

// ExitStatus waits for ssh to exit and returns its exit status, which is the
// remote program's unless ssh itself failed (255). It is -1 after Close ended
// ssh.
func (s *Stream) ExitStatus() int {
	<-s.p.done
	return s.p.exitCode()
}

// Diagnostic waits for ssh to exit and returns the last line on its stderr that
// starts with prefix, without it: what the remote program said, as opposed to
// anything else there, such as a login banner.
func (s *Stream) Diagnostic(prefix string) string {
	<-s.p.done
	lines := strings.Split(s.p.stderr.Text(), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if text, ok := strings.CutPrefix(strings.TrimRight(lines[i], "\r"), prefix); ok {
			if len(text) > maxDetail {
				text = text[:maxDetail] + "…"
			}
			return strings.ToValidUTF8(text, "")
		}
	}
	return ""
}

// Done is closed once ssh has exited.
func (s *Stream) Done() <-chan struct{} { return s.p.done }

// Err waits for ssh to exit and says why it did: nil after the remote program
// exited with status 0, an *Error otherwise. After Close it reports the kill.
func (s *Stream) Err() error {
	<-s.p.done
	if s.p.waitErr == nil {
		return nil
	}
	return s.p.failure("the remote program ended")
}
