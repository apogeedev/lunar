package runtimes

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

type (
	// InstallState says whether Lunar resolves the executable.
	InstallState string
	// VersionState says whether the version meets the floor.
	VersionState string
	// AuthState says whether the CLI holds credentials.
	AuthState string
	// ModelsState says whether the model catalog was read.
	ModelsState string
)

const (
	Installed    InstallState = "installed"
	NotInstalled InstallState = "missing"

	VersionSupported   VersionState = "supported"
	VersionOutdated    VersionState = "outdated"
	VersionUnknown     VersionState = "unknown"
	VersionUnavailable VersionState = "unavailable" // not installed

	AuthSignedIn  AuthState = "signed_in"
	AuthSignedOut AuthState = "signed_out"
	AuthUnknown   AuthState = "unknown" // not probed, or an unrecognized answer
	AuthFailed    AuthState = "failed"  // the probe failed without an auth answer
	AuthTimeout   AuthState = "timeout" // the probe outlived its deadline

	ModelsNotProbed ModelsState = "not_probed"
	ModelsReady     ModelsState = "ready"
	ModelsFailed    ModelsState = "failed" // probe ran but gave no catalog; sign-in is unaffected
)

// Row is the independent status of one CLI.
type Row struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Executable string `json:"executable"`
	Install    struct {
		State InstallState `json:"state"`
		Path  string       `json:"path,omitempty"`
	} `json:"install"`
	Version struct {
		State VersionState `json:"state"`
		Value string       `json:"value,omitempty"`
		Floor string       `json:"floor"`
		// TimedOut says why State is unknown.
		TimedOut bool `json:"-"`
	} `json:"version"`
	Auth struct {
		State AuthState `json:"state"`
		// ExpiresAt is the CLI's reported login expiry, when it reports one.
		ExpiresAt string `json:"expiresAt,omitempty"`
		// Method is "chatgpt", "apikey" or empty when signed out or unknown.
		Method string `json:"method,omitempty"`
	} `json:"auth"`
	Models struct {
		State ModelsState `json:"state"`
		// Profile names the profile the catalog came from: "isolated" means a
		// neutral directory with no user, project or local settings, so it may
		// differ from the profile agents will actually run with.
		Profile string  `json:"profile,omitempty"`
		Items   []Model `json:"items,omitempty"`
		// TimedOut says why State is failed.
		TimedOut bool `json:"-"`
	} `json:"models"`
}

// Snapshot is the runtime status Settings shows, one row per registry entry.
type Snapshot struct {
	Runtimes []Row `json:"runtimes"`
}

// Options controls a probe. The zero value probes the process environment.
type Options struct {
	// Path is the search path; empty means $PATH of this process.
	Path string
	// Env replaces the child environment base; nil means os.Environ().
	// PATH is always set to the effective search path.
	Env []string
	// Timeout bounds each child process; zero means 5 seconds.
	Timeout time.Duration
	// SkipAuth omits the sign-in probes, leaving auth unknown. Preflights use
	// it so they never touch credential storage.
	SkipAuth bool
	// ProbeModels reads the model catalog of signed-in runtimes that support
	// it. It never sends a user turn.
	ProbeModels bool
	// Only restricts the probe to these runtime IDs; empty probes all.
	Only []string
}

const (
	defaultTimeout = 5 * time.Second
	maxOutput      = 64 << 10
)

// Detect probes every registry entry concurrently and returns all rows, in
// registry order, even when some probes fail or hang.
func Detect(ctx context.Context, opts Options) Snapshot {
	if opts.Timeout <= 0 {
		opts.Timeout = defaultTimeout
	}
	if opts.Path == "" {
		opts.Path = os.Getenv("PATH")
	}
	specs := Registry()
	if len(opts.Only) > 0 {
		var keep []Spec
		for _, sp := range specs {
			if slices.Contains(opts.Only, sp.ID) {
				keep = append(keep, sp)
			}
		}
		specs = keep
	}
	snap := Snapshot{Runtimes: make([]Row, len(specs))}
	var wg sync.WaitGroup
	for i, spec := range specs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			snap.Runtimes[i] = detectOne(ctx, spec, opts)
		}()
	}
	wg.Wait()
	return snap
}

func detectOne(ctx context.Context, spec Spec, opts Options) Row {
	row := Row{ID: spec.ID, Name: spec.Name, Executable: spec.Executable}
	row.Version.Floor = spec.Floor
	row.Version.State = VersionUnavailable
	row.Auth.State = AuthUnknown
	row.Models.State = ModelsNotProbed

	path, err := resolve(spec.Executable, opts.Path)
	if err != nil {
		row.Install.State = NotInstalled
		return row
	}
	row.Install.State = Installed
	row.Install.Path = path

	env := childEnv(opts)
	// Version and auth are independent probes; run them together.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		out, err := run(ctx, path, spec.VersionArgs, env, opts.Timeout)
		if err != nil {
			row.Version.State = VersionUnknown // failed or hung probe
			row.Version.TimedOut = isTimeout(err)
			return
		}
		row.Version.State, row.Version.Value = judge(out, spec.Floor)
	}()
	if !opts.SkipAuth && spec.parseAuth != nil {
		out, err := run(ctx, path, spec.AuthArgs, env, opts.Timeout)
		if isTimeout(err) {
			row.Auth.State = AuthTimeout
		} else {
			out = strings.TrimSpace(out)
			// Parse first: signed-out answers can arrive on a nonzero exit.
			row.Auth.State = spec.parseAuth(out, err == nil)
			if err != nil && row.Auth.State == AuthUnknown {
				row.Auth.State = AuthFailed
			}
			if spec.parseExpiry != nil {
				row.Auth.ExpiresAt = spec.parseExpiry(out)
			}
			if row.Auth.State == AuthSignedIn && spec.parseMethod != nil {
				row.Auth.Method = spec.parseMethod(out)
			}
		}
	}
	wg.Wait()
	if opts.ProbeModels && spec.probeModels && row.Auth.State == AuthSignedIn && row.Version.State == VersionSupported {
		models, err := ProbeClaudeModels(ctx, path, env, opts.Timeout)
		if err != nil {
			row.Models.State = ModelsFailed
			row.Models.TimedOut = isTimeout(err)
		} else {
			row.Models.State, row.Models.Items, row.Models.Profile = ModelsReady, models, ProfileIsolated
		}
	}
	return row
}

// judge compares a --version output with the floor. A version equal to the
// floor is supported; a prerelease of the floor is below it.
func judge(out, floor string) (VersionState, string) {
	v, ok := parseVersion(out)
	if !ok {
		return VersionUnknown, ""
	}
	if v.compare(mustVersion(floor)) < 0 {
		return VersionOutdated, v.String()
	}
	return VersionSupported, v.String()
}

// resolve finds name on the given search path, as an exec would.
func resolve(name, path string) (string, error) {
	for _, dir := range filepath.SplitList(path) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue // never resolve against the current directory
		}
		candidate := filepath.Join(dir, name)
		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() && syscall.Access(candidate, 1) == nil { // X_OK for this user
			return candidate, nil
		}
	}
	return "", exec.ErrNotFound
}

func childEnv(opts Options) []string {
	base := opts.Env
	if base == nil {
		base = os.Environ()
	}
	env := make([]string, 0, len(base)+1)
	for _, kv := range base {
		if !strings.HasPrefix(kv, "PATH=") {
			env = append(env, kv)
		}
	}
	return append(env, "PATH="+opts.Path)
}

type timeoutError struct{}

func (*timeoutError) Error() string { return "probe timed out" }

func isTimeout(err error) bool {
	var t *timeoutError
	return errors.As(err, &t)
}

// run executes a probe with a deadline. The child gets its own process group
// so a hanging probe and anything it spawned are killed together.
func run(ctx context.Context, path string, args, env []string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = env
	cmd.Dir = os.TempDir()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 500 * time.Millisecond
	var buf limitedBuffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	// A wrapper may exit while a descendant still holds the output pipes;
	// the group outlives it, so always reap the whole group.
	if cmd.Process != nil {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if ctx.Err() != nil {
		return "", &timeoutError{}
	}
	return buf.String(), err
}

// limitedBuffer keeps only the first maxOutput bytes.
type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := maxOutput - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
