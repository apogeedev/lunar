package openssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/apogeedev/lunar/internal/sshtarget"
)

// probeCommand is the only command a probe runs, the same every time. The
// login shell runs it as one line, so it holds no newline, quote, "!" or
// backslash that sh, bash, zsh, fish or csh would read differently; /bin/sh
// then runs the script. Its input comes on stdin, one value per line: a
// marker nonce, the directory's base ("/", "~" or empty for none) and the
// directory below it. They are read as data with read -r and only ever
// expanded inside double quotes. Each answer line is printed with printf %s,
// which, unlike echo, leaves backslashes alone.
const probeCommand = `exec /bin/sh -c '` +
	`unset CDPATH; p() { printf %s "$1"; echo; }; ` +
	`IFS= read -r n || exit 97; IFS= read -r b || exit 97; IFS= read -r r || exit 97; ` +
	`p "lunar-probe-$n"; p "os $(uname -s)"; p "arch $(uname -m)"; p "home $HOME"; ` +
	`case $b in /) d="/$r";; "~") d="$HOME/$r";; *) d=;; esac; ` +
	`if [ -z "$b" ]; then p "dir none"; ` +
	`elif [ -d "$d" ]; then if c=$(cd -P -- "$d" 2>/dev/null && pwd -P); then p "dir ok $c"; else p "dir denied"; fi; ` +
	`elif [ -e "$d" ]; then p "dir notdir"; else p "dir missing"; fi; ` +
	`p "end $n"'`

// Platform is what a probe found on the machine.
type Platform struct {
	// OS and Machine are what uname -s and uname -m report.
	OS      string
	Machine string
	// Arch is the Go architecture of a supported machine, "amd64" or "arm64",
	// and empty for any other.
	Arch string
	// Home is the remote user's home directory.
	Home string
	// Dir is the working directory asked about, or nil.
	Dir *Dir
}

// DirState is what a probe found at a working directory.
type DirState string

const (
	DirOK DirState = "ok"
	// DirMissing is no entry at the path, or one in a directory that cannot
	// be searched.
	DirMissing DirState = "missing"
	DirNotDir  DirState = "not_dir"
	// DirDenied is a directory Lunar's user cannot enter.
	DirDenied DirState = "denied"
)

// Dir is a probed working directory.
type Dir struct {
	Requested sshtarget.Dir
	State     DirState
	// Path is the canonical absolute path, with links resolved, when State
	// is DirOK.
	Path string
}

// GoArch maps a Linux machine name, as uname -m reports it, to the Go
// architecture of the relay that runs there; "" means none does.
func GoArch(machine string) string {
	switch machine {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	}
	return ""
}

// Probe connects to dest once and reports its platform and home directory, and
// what is at dir when dir is not nil. A machine other than Linux on x86-64 or
// ARM64 is returned with ErrUnsupportedPlatform. Connection failures are an
// *Error; cancelling ctx stops ssh and everything it started, and returns the
// context's error.
func (c *Client) Probe(ctx context.Context, dest string, dir *sshtarget.Dir) (Platform, error) {
	if err := validDestination(dest); err != nil {
		return Platform{}, err
	}
	base, rel := "", ""
	if dir != nil {
		if again, err := sshtarget.ParseDir(dir.String()); err != nil || again != *dir {
			if err == nil {
				err = fmt.Errorf("%w: not in canonical form", sshtarget.ErrInvalid)
			}
			return Platform{}, fmt.Errorf("remote directory: %w", err)
		}
		base, rel = string(dir.Base), dir.Rel
	}
	timeout := c.ProbeTimeout
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	p, err := c.start(dest, probeCommand)
	if err != nil {
		return Platform{}, err
	}
	defer p.stop()
	nonce := newNonce()
	go func() {
		// A failed write shows as ssh failing; nothing to report here.
		_, _ = io.WriteString(p.stdin, nonce+"\n"+base+"\n"+rel+"\n")
		_ = p.stdin.Close()
	}()

	var out []byte
	var readErr error
	read := make(chan struct{})
	go func() {
		defer close(read)
		var rest []byte
		rest, readErr = readPast(p.stdout, []byte("lunar-probe-"+nonce+"\n"))
		if readErr != nil {
			return
		}
		more, err := io.ReadAll(io.LimitReader(p.stdout, maxProbeOutput+1))
		out = append(rest, more...)
		if err != nil {
			readErr = err
		} else if len(out) > maxProbeOutput {
			readErr = errors.New("the probe's answer is too long")
		}
		// Let ssh finish writing whatever else it has.
		_, _ = io.Copy(io.Discard, p.stdout)
	}()
	if err := p.await(ctx, read); err != nil {
		return Platform{}, err
	}
	if errors.Is(readErr, errPrelude) {
		p.stop()
	}
	if err := p.await(ctx, p.done); err != nil {
		return Platform{}, err
	}
	if readErr != nil || p.exitCode() != 0 {
		what := "no answer from the probe"
		if errors.Is(readErr, errPrelude) {
			what = readErr.Error()
		}
		return Platform{}, p.failure(what)
	}
	plat, err := parseProbe(string(out), nonce, dir)
	if err != nil {
		return Platform{}, newError(dest, ErrRemote, err.Error(), nil)
	}
	if plat.OS != "Linux" || plat.Arch == "" {
		return plat, newError(dest, ErrUnsupportedPlatform, fmt.Sprintf("it reports %s on %s", plat.OS, plat.Machine), nil)
	}
	return plat, nil
}

// parseProbe reads the answer after the marker line.
func parseProbe(out, nonce string, dir *sshtarget.Dir) (Platform, error) {
	lines := strings.Split(out, "\n")
	want := []string{"os ", "arch ", "home ", "dir ", "end "}
	if len(lines) < len(want) {
		return Platform{}, errors.New("the probe's answer is incomplete")
	}
	var v [5]string
	for i, prefix := range want {
		value, ok := strings.CutPrefix(lines[i], prefix)
		if !ok {
			return Platform{}, fmt.Errorf("the probe's answer is malformed at line %d", i+2)
		}
		v[i] = value
	}
	if v[4] != nonce {
		return Platform{}, errors.New("the probe's answer is malformed at its end")
	}
	if rest := strings.Join(lines[len(want):], "\n"); strings.TrimSpace(rest) != "" {
		return Platform{}, errors.New("the probe's answer has extra lines")
	}
	plat := Platform{OS: v[0], Machine: v[1], Arch: GoArch(v[1]), Home: v[2]}
	if plat.OS == "Linux" && !strings.HasPrefix(plat.Home, "/") {
		return plat, errors.New("the remote home directory is not an absolute path")
	}
	state, path, _ := strings.Cut(v[3], " ")
	switch {
	case dir == nil && v[3] == "none":
	case dir != nil && state == "ok" && strings.HasPrefix(path, "/"):
		plat.Dir = &Dir{Requested: *dir, State: DirOK, Path: path}
	case dir != nil && path == "" && (state == "missing" || state == "denied"):
		plat.Dir = &Dir{Requested: *dir, State: DirState(state)}
	case dir != nil && v[3] == "notdir":
		plat.Dir = &Dir{Requested: *dir, State: DirNotDir}
	default:
		return plat, errors.New("the probe's answer about the directory is malformed")
	}
	return plat, nil
}
