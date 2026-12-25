// Command lunar-relay is Lunar's relay on a Linux machine. Lunar runs it over
// SSH as "lunar-relay attach" with the profile installation and machine IDs;
// attach joins the SSH session's stdin and stdout to the long-lived supervisor
// of that profile and machine, starting it first when none is running. The
// supervisor outlives the SSH session. See docs/SSH_RELAY_SUPERVISOR.md.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/readiness"
	"github.com/apogeedev/lunar/internal/relay"
	"github.com/apogeedev/lunar/internal/relay/journal"
	"github.com/apogeedev/lunar/internal/remote"
)

// Version is the relay's version. Release builds set it with
// -ldflags "-X main.Version=<version>"; each version is installed as its own
// immutable binary.
var Version = "dev"

// Exit statuses.
const (
	exitOK = 0
	// exitFailed is any other failure.
	exitFailed = 1
	// exitUsage is a malformed command line.
	exitUsage = 2
	// exitRefused means a relay path is not private to the user, belongs to
	// another identity, or is too long; retrying does not help.
	exitRefused = 3
	// exitStart means no supervisor could be reached in time.
	exitStart    = 4
	exitRecovery = 5
)

// tmpDir is where sockets go when the home directory is too long for them.
const tmpDir = "/tmp"

// adapters gives the runtimes the relay can run, which may keep state in dir.
// Tests replace it.
var adapters = runtimeAdapters

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return exitUsage
	}
	switch args[0] {
	case "attach":
		return attach(args[1:], stdin, stdout, stderr)
	case "uninstall":
		if len(args) == 1 {
			return uninstall(stdin, stdout)
		}
	case "serve":
		return serve(args[1:], stderr)
	case "bdd":
		// The bdd command of a run, through the script the relay gave it.
		if len(args) > 1 {
			return relay.Bdd(args[1], args[2:], stdin, stdout, stderr)
		}
	case "version":
		return version(stdout)
	case "help", "-h", "--help":
		fmt.Fprintln(stdout, usage)
		return exitOK
	}
	fmt.Fprintf(stderr, "lunar-relay: unknown command or missing arguments: %q\n%s\n", args[0], usage)
	return exitUsage
}

const usage = `usage:
  lunar-relay attach --installation ID --machine ID [--hint NAME]
  lunar-relay serve  --installation ID --machine ID [--hint NAME] [--ready-fd N]
  lunar-relay bdd    DIRECTORY [ARGUMENT...]   (run by the bdd command of an agent)
  lunar-relay version`

// common are the flags attach and serve share.
type common struct {
	installation, machine, hint string
	installHome                 string
	idle                        time.Duration
}

func (c *common) register(fs *flag.FlagSet) {
	fs.StringVar(&c.installation, "installation", "", "profile installation ID")
	fs.StringVar(&c.machine, "machine", "", "machine record ID")
	fs.StringVar(&c.hint, "hint", "", "readable profile name as relay.SanitizeHint gives it, for process listings")
	fs.DurationVar(&c.idle, "idle", relay.DefaultIdle, "exit after this long with no controller and no live work")
}

func (c *common) layout() (relay.Layout, error) {
	home, tmp, err := places()
	if err != nil {
		return relay.Layout{}, err
	}
	return relay.NewLayout(remote.Identity{Installation: c.installation, Machine: c.machine}, home, tmp, os.Getuid())
}

func parse(name string, args []string, c *common, stderr io.Writer, more func(*flag.FlagSet)) (relay.Layout, int) {
	fs := flag.NewFlagSet("lunar-relay "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	c.register(fs)
	if more != nil {
		more(fs)
	}
	if err := fs.Parse(args); err != nil {
		return relay.Layout{}, exitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "lunar-relay %s: unexpected argument %q\n", name, fs.Arg(0))
		return relay.Layout{}, exitUsage
	}
	// SSH hands the remote command to a shell as one string, so every
	// argument must already be in a form no shell changes: IDs are checked by
	// the layout, and the hint must be sanitized by the controller.
	if c.hint != relay.SanitizeHint(c.hint) {
		fmt.Fprintf(stderr, "lunar-relay %s: --hint must be lowercase letters, digits and single dashes, at most %d bytes\n", name, relay.MaxHintLen)
		return relay.Layout{}, exitUsage
	}
	if c.idle <= 0 {
		fmt.Fprintf(stderr, "lunar-relay %s: --idle must be positive\n", name)
		return relay.Layout{}, exitUsage
	}
	c.installHome, _ = os.UserHomeDir()
	l, err := c.layout()
	if err != nil {
		fmt.Fprintf(stderr, "lunar-relay %s: %v\n", name, err)
		return relay.Layout{}, statusOf(err)
	}
	return l, exitOK
}

func statusOf(err error) int {
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, relay.ErrUnsafe), errors.Is(err, relay.ErrNamespace), errors.Is(err, relay.ErrPathTooLong):
		return exitRefused
	case errors.Is(err, relay.ErrRecoveryRequired):
		return exitRecovery
	case errors.Is(err, relay.ErrStart):
		return exitStart
	}
	return exitUsage
}

// attach connects stdin and stdout to the supervisor. Nothing is written to
// stdout but the supervisor's bytes, so a failure before the handshake is
// reported on stderr and by the exit status.
func attach(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var c common
	var timeout time.Duration
	l, status := parse("attach", args, &c, stderr, func(fs *flag.FlagSet) {
		fs.DurationVar(&timeout, "start-timeout", relay.DefaultStartTimeout, "how long to wait for the supervisor")
	})
	if status != exitOK {
		return status
	}
	fail := func(err error) int {
		fmt.Fprintf(stderr, "lunar-relay attach: %v\n", err)
		if s := statusOf(err); s != exitUsage {
			return s
		}
		return exitFailed
	}
	exe, err := os.Executable()
	if err != nil {
		return fail(fmt.Errorf("find the relay binary: %w", err))
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	spawn := func(ctx context.Context) error {
		err := spawnSupervisor(ctx, l, c, exe, nil, nil)
		if liveSupported() && errors.Is(err, relay.ErrRecoveryRequired) {
			return resumeSupervisor(ctx, l, c)
		}
		return err
	}
	conn, err := relay.ConnectAttach(ctx, l, spawn, os.Getenv("SSH_AUTH_SOCK"))
	if err != nil {
		return fail(err)
	}
	cancel()
	if err := relay.Splice(conn, stdin, stdout); err != nil {
		fmt.Fprintf(stderr, "lunar-relay attach: %v\n", err)
		return exitFailed
	}
	return exitOK
}

// spawnSupervisor passes recovery arguments directly to the verified local
// executable. Only the releasing supervisor supplies an inherited namespace lock.
func spawnSupervisor(ctx context.Context, l relay.Layout, c common, exe string, key *remote.LiveHandoverKey, lock *os.File) error {
	logf, err := l.OpenLog()
	if err != nil {
		return err
	}
	defer logf.Close()
	args := []string{"lunar-relay: " + relay.Name(l.Key, c.hint), "serve",
		"--installation", c.installation, "--machine", c.machine, "--idle", c.idle.String(), "--ready-fd", "3"}
	if c.hint != "" {
		args = append(args, "--hint", c.hint)
	}
	var files []*os.File
	if key != nil {
		raw, err := json.Marshal(key)
		if err != nil {
			return err
		}
		args = append(args, "--recover", string(raw))
		if lock != nil {
			args = append(args, "--handover-lock")
			files = append(files, lock)
		}
	}
	env := slices.DeleteFunc(os.Environ(), func(v string) bool {
		return strings.HasPrefix(v, "SSH_AUTH_SOCK=") || strings.HasPrefix(v, "HOME=")
	})
	env = append(env, "HOME="+c.installHome)
	return relay.SpawnProcess(relay.Process{Path: exe, Args: args, Files: files, Env: env, Log: logf})(ctx)
}

func resumeSupervisor(ctx context.Context, l relay.Layout, c common) error {
	// A failed target may have consumed its startup budget. Follow a changed
	// phase once to give the verified source its own recovery attempt.
	var previous remote.LiveHandoverResult
	for range 2 {
		record, err := relay.InspectLiveRecovery(ctx, l)
		if errors.Is(err, relay.ErrLocked) || errors.Is(err, journal.ErrNotFound) {
			return relay.ErrLocked
		}
		if err != nil {
			return fmt.Errorf("%w: inspect active attempt: %v", relay.ErrRecoveryRequired, err)
		}
		if record.Key == previous.Key && record.Phase == previous.Phase {
			break
		}
		previous = record
		artifact, err := relay.RecoveryArtifact(record)
		if err != nil {
			return err
		}
		exe, err := relay.VerifyLiveArtifact(ctx, c.installHome, l.UID, artifact, record.Key.Format)
		if err != nil {
			return fmt.Errorf("%w: %v", relay.ErrRecoveryRequired, err)
		}
		if err := spawnSupervisor(ctx, l, c, exe, &record.Key, nil); err == nil || errors.Is(err, relay.ErrLocked) {
			return err
		}
	}
	return fmt.Errorf("%w: attempt %s did not restore a serving relay", relay.ErrRecoveryRequired, previous.Key.Attempt)
}

func liveSupported() bool { return runtime.GOOS == "linux" }

// serve runs the supervisor in the foreground until it is idle or signaled.
func serve(args []string, stderr io.Writer) int {
	var c common
	readyFD := -1
	var recovery string
	var inherited bool
	l, status := parse("serve", args, &c, stderr, func(fs *flag.FlagSet) {
		fs.IntVar(&readyFD, "ready-fd", -1, "file descriptor to report readiness on")
		fs.StringVar(&recovery, "recover", "", "internal live recovery binding")
		fs.BoolVar(&inherited, "handover-lock", false, "inherit the supervisor lock on descriptor 4")
	})
	var ready *os.File
	if readyFD >= 0 {
		if readyFD < 3 {
			fmt.Fprintln(stderr, "lunar-relay serve: --ready-fd must be at least 3")
			return exitUsage
		}
		syscall.CloseOnExec(readyFD)
		ready = os.NewFile(uintptr(readyFD), "ready")
	}
	report := func(err error) {
		if ready != nil {
			relay.ReportReady(ready, err)
			ready = nil
		}
	}
	if status != exitOK {
		report(errors.New("invalid arguments"))
		return status
	}
	// The supervisor outlives the session that started it.
	os.Unsetenv("SSH_AUTH_SOCK")
	signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE)
	logger := log.New(stderr, "", log.LstdFlags|log.Lmicroseconds)
	environment := readiness.Environment()
	environment()
	opts := relay.Options{
		Layout:   l,
		Hint:     c.hint,
		Software: software(),
		Build:    sync.OnceValue(buildSum),
		Idle:     c.idle,
		Logf:     logger.Printf,
		Adapters: adapters(l.Runs),

		Environment: environment,
	}
	if liveSupported() && c.installHome != "" && len(opts.Adapters) != 0 && (remote.RelayArtifact{Software: opts.Software, Build: opts.Build()}).Valid() {
		opts.LiveHandover = &relay.LiveHandoverOptions{
			Verify: func(ctx context.Context, key remote.LiveHandoverKey) error {
				if err := relay.VerifyLiveArtifacts(ctx, c.installHome, l.UID, key); err != nil {
					return remote.Errorf(remote.CodeHandoverFormat, remote.NotApplied, "%v", err)
				}
				return nil
			},
			VerifyRecovery: func(ctx context.Context, artifact remote.RelayArtifact, format remote.LiveHandoverFormat) error {
				_, err := relay.VerifyLiveArtifact(ctx, c.installHome, l.UID, artifact, format)
				return err
			},
			StartTarget: func(ctx context.Context, key remote.LiveHandoverKey, lock *os.File) error {
				exe, err := relay.VerifyLiveArtifact(ctx, c.installHome, l.UID, key.Target, key.Format)
				if err != nil {
					return err
				}
				return spawnSupervisor(ctx, l, c, exe, &key, lock)
			},
		}
	}
	var sup *relay.Supervisor
	var err error
	switch {
	case recovery == "" && !inherited:
		sup, err = relay.Start(opts)
	case opts.LiveHandover == nil || inherited && readyFD != 3:
		err = relay.ErrRecoveryRequired
	default:
		var key remote.LiveHandoverKey
		if err = json.Unmarshal([]byte(recovery), &key); err == nil {
			if inherited {
				syscall.CloseOnExec(4)
				sup, err = relay.RecoverLive(context.Background(), opts, key, os.NewFile(4, "handover-lock"))
			} else {
				sup, err = relay.ResumeLive(context.Background(), opts, key)
			}
		}
	}

	report(err)
	if errors.Is(err, relay.ErrLocked) {
		logger.Printf("relay %s: another supervisor is running", l.Key)
		return exitOK
	}
	if err != nil {
		logger.Printf("relay %s: %v", l.Key, err)
		if s := statusOf(err); s != exitUsage {
			return s
		}
		return exitFailed
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := sup.Run(ctx); err != nil {
		logger.Printf("relay %s: %v", l.Key, err)
		return exitFailed
	}
	return exitOK
}

// buildSum is the SHA-256 of this process's executable, by which Lunar tells
// whether the running relay is the one it would install. It is a variable for
// tests.
var buildSum = func() string {
	path := "/proc/self/exe" // the file that was started, also if since replaced
	if runtime.GOOS != "linux" {
		var err error
		if path, err = os.Executable(); err != nil {
			return ""
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func software() string { return "lunar-relay/" + Version }

// Info is what "lunar-relay version" prints, as one JSON object.
type Info struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Commit   string `json:"commit"`
	Protocol struct {
		Min int `json:"min"`
		Max int `json:"max"`
	} `json:"protocol"`
	OS             string                    `json:"os"`
	Arch           string                    `json:"arch"`
	HandoverFormat remote.LiveHandoverFormat `json:"handoverFormat,omitempty"`
	LiveHandover   bool                      `json:"liveHandover,omitempty"`
}

func version(stdout io.Writer) int {
	info := Info{Name: "lunar-relay", Version: Version, Commit: "unknown", OS: runtime.GOOS, Arch: runtime.GOARCH}
	if liveSupported() {
		info.HandoverFormat, info.LiveHandover = remote.LiveHandoverFormatV1, true
	}
	info.Protocol.Min, info.Protocol.Max = remote.MinProtocol, remote.MaxProtocol
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && s.Value != "" {
				info.Commit = s.Value[:min(12, len(s.Value))]
			}
		}
	}
	json.NewEncoder(stdout).Encode(info)
	return exitOK
}
