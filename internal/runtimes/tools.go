package runtimes

import (
	"bufio"
	"context"
	"io"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// TmuxFloor is the lowest tmux version that agents run in.
const TmuxFloor = "3.2"

// Tool is the state of a program that every agent run needs.
type Tool struct {
	Path    string
	State   VersionState // VersionUnavailable if it is not installed
	Version string
	// TimedOut says why State is unknown.
	TimedOut bool
}

var tmuxVersion = regexp.MustCompile(`^tmux (?:next-)?(\d{1,4})\.(\d{1,4})([a-z]?)\s*$`)

// DetectTmux probes the tmux on the search path. It starts no server and
// contacts none.
func DetectTmux(ctx context.Context, opts Options) Tool {
	if opts.Timeout <= 0 {
		opts.Timeout = defaultTimeout
	}
	if opts.Path == "" {
		opts.Path = os.Getenv("PATH")
	}
	found, err := resolve("tmux", opts.Path)
	if err != nil {
		return Tool{State: VersionUnavailable}
	}
	t := Tool{Path: found, State: VersionUnknown}
	out, err := run(ctx, found, []string{"-V"}, childEnv(opts), opts.Timeout)
	if err != nil {
		t.TimedOut = isTimeout(err)
		return t
	}
	m := tmuxVersion.FindStringSubmatch(out)
	if m == nil {
		return t // such as "tmux master"
	}
	t.Version = m[1] + "." + m[2] + m[3]
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	floor := mustVersion(TmuxFloor + ".0")
	t.State = VersionSupported
	if (semver{major: uint64(major), minor: uint64(minor)}).compare(floor) < 0 {
		t.State = VersionOutdated
	}
	return t
}

// PSPath is the ps by which package runs identifies processes, both in a pane's
// gate and from Lunar. It is the system's own: one earlier on the search path
// need not know when a process started.
const PSPath = "/bin/ps"

// DetectPS probes whether ps can tell when a process started, which that of
// BusyBox cannot. Then its state is VersionOutdated.
func DetectPS(ctx context.Context, opts Options) Tool { return detectPS(ctx, PSPath, opts) }

func detectPS(ctx context.Context, bin string, opts Options) Tool {
	if opts.Timeout <= 0 {
		opts.Timeout = defaultTimeout
	}
	if _, err := os.Stat(bin); err != nil {
		return Tool{State: VersionUnavailable}
	}
	t := Tool{Path: bin, State: VersionSupported}
	out, err := run(ctx, bin, []string{"-o", "lstart=", "-p", strconv.Itoa(os.Getpid())}, append(childEnv(opts), "LC_ALL=C", "TZ=UTC"), opts.Timeout)
	switch {
	case isTimeout(err):
		t.State, t.TimedOut = VersionUnknown, true
	case err != nil || !isStart(out):
		t.State = VersionOutdated
	}
	return t
}

func isStart(out string) bool {
	_, err := time.Parse("Mon Jan _2 15:04:05 2006", strings.TrimSpace(out))
	return err == nil
}

var interpreterName = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,64}$`)

// MissingInterpreter names the interpreter of the script at file if it is not
// there, looking for "#!/usr/bin/env name" on the search path. It is "" for
// anything else, and nothing is run.
func MissingInterpreter(file, searchPath string) string {
	f, err := os.Open(file)
	if err != nil {
		return ""
	}
	defer f.Close()
	line, _ := bufio.NewReader(io.LimitReader(f, 512)).ReadString('\n')
	rest, ok := strings.CutPrefix(line, "#!")
	fields := strings.Fields(rest)
	if !ok || len(fields) == 0 {
		return ""
	}
	name := fields[0]
	missing := func() bool { _, err := os.Stat(name); return os.IsNotExist(err) }
	if path.Base(name) == "env" && !missing() {
		name = ""
		for _, f := range fields[1:] {
			if !strings.HasPrefix(f, "-") && !strings.Contains(f, "=") {
				name = f
				break
			}
		}
		if !strings.Contains(name, "/") {
			missing = func() bool { _, err := resolve(name, searchPath); return err != nil }
		}
	}
	if name == "" || !missing() || !interpreterName.MatchString(path.Base(name)) {
		return ""
	}
	return path.Base(name)
}
