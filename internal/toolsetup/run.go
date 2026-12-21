package toolsetup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runtimes"
)

const (
	// Timeout bounds a whole change.
	Timeout = 15 * time.Minute
	// stopGrace is how long a program that is told to stop has to do so. dpkg
	// should not be killed in the middle.
	stopGrace = 10 * time.Second
	// maxScript bounds an installer's script.
	maxScript = 4 << 20
)

// ErrPlanChanged means that the plan would no longer be the same, and that the
// tool was not touched.
var ErrPlanChanged = errors.New("the plan has changed")

// Run carries out an automatic plan. started is told the process group of each
// program. When ctx ends the program is stopped, with all that it started.
//
// No program gets a terminal or input, so that none can ask for a password, and
// what they print is not kept.
func (p Plan) Run(ctx context.Context, o Options, started func(pgid int)) error {
	if !p.Automatic || len(p.steps) == 0 {
		return errors.New("the plan is not one to run")
	}
	for _, s := range p.steps {
		var err error
		if s.replan {
			if New(ctx, p.Tool, o).Digest != p.Digest {
				err = ErrPlanChanged
			}
		} else if s.installer != nil {
			err = o.install(ctx, *s.installer, started)
		} else if s.approved != nil {
			err = o.apt(ctx, s, started)
		} else {
			err = o.exec(ctx, s.argv, s.env, started)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !s.mayFail {
			return err
		}
	}
	return nil
}

// install downloads the whole script before any of it runs.
func (o Options) install(ctx context.Context, in installer, started func(int)) error {
	dir, err := os.MkdirTemp("", "lunar-setup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "install.sh")
	if err := o.exec(ctx, []string{o.look("curl"), "-fsSL", "--proto", "=https", "--proto-redir", "=https",
		"--connect-timeout", "20", "--max-time", "120", "-o", file, in.url}, nil, started); err != nil {
		return fmt.Errorf("download %s: %w", in.url, err)
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	script, err := io.ReadAll(io.LimitReader(f, maxScript+1))
	f.Close()
	// Such as a page that says the service is not available here.
	if err != nil || len(script) > maxScript || !bytes.HasPrefix(script, []byte("#!")) {
		return fmt.Errorf("%s is not a script", in.url)
	}
	return o.exec(ctx, append([]string{o.look(in.shell), file}, in.args...), []string{"CODEX_NON_INTERACTIVE=1"}, started)
}

// aptCheck is run by apt-get, which has its lock and has settled what to do by
// then, and has not started dpkg. It gives apt-get no leave unless that is exactly
// what was approved. apt.conf(5) has the format, under DPkg::Pre-Install-Pkgs.
const aptCheck = `no() { : > '%[1]s/refused'; exit 1; }
all='|%[2]s'
left=$all
IFS= read -r line && [ "$line" = 'VERSION 3' ] || no
while IFS= read -r line && [ -n "$line" ]; do :; done # its settings
while read -r name before a b c version arch d action; do
	change="|$name $before $version $arch|"
	case $action in
	/*)
		case $left in *"$change"*) ;; *) no ;; esac
		left="${left%%%%"$change"*}|${left#*"$change"}" ;;
	'**CONFIGURE**')
		case $all in *"$change"*) ;; *) no ;; esac ;;
	*) no ;;
	esac
done
[ "$left" = '|' ] || no
`

// apt runs apt-get so that it changes the approved packages or none.
func (o Options) apt(ctx context.Context, s step, started func(int)) error {
	dir, err := os.MkdirTemp("", "lunar-setup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if strings.Contains(dir, "'") {
		return errors.New("the temporary directory has a quote in its name")
	}
	// The packages have only characters that simulated allows.
	var approved strings.Builder
	for _, c := range s.approved {
		name, _, _ := strings.Cut(c.Name, ":") // of another architecture
		before := c.Before
		if before == "" {
			before = "-"
		}
		fmt.Fprintf(&approved, "%s %s %s %s|", name, before, c.Version, c.Arch)
	}
	file := filepath.Join(dir, "check")
	if err := os.WriteFile(file, fmt.Appendf(nil, aptCheck, dir, approved.String()), 0o600); err != nil {
		return err
	}
	// The format is chosen for the first word of the command. With exec it is for
	// this one alone.
	argv := append([]string{s.argv[0], "-o", "DPkg::Tools::Options::exec::Version=3",
		"-o", "DPkg::Pre-Install-Pkgs::=exec sh '" + file + "'"}, s.argv[1:]...)
	err = o.exec(ctx, argv, s.env, started)
	if _, refused := os.Stat(filepath.Join(dir, "refused")); err != nil && refused == nil {
		return ErrPlanChanged
	}
	return err
}

// childEnv leaves out what would redirect an installer or npm from what the user was
// shown, or ask for a password in a window.
func (o Options) childEnv(more []string) []string {
	env := slices.DeleteFunc(slices.Clone(o.Env), func(v string) bool {
		name, _, _ := strings.Cut(v, "=")
		return strings.HasPrefix(name, "CODEX_INSTALL") || name == "CODEX_RELEASE" || name == "CODEX_NON_INTERACTIVE" ||
			name == "VERSION" || name == "SUDO_ASKPASS" || name == "SSH_ASKPASS" || name == "HOME" ||
			strings.EqualFold(strings.ReplaceAll(name, "-", "_"), "npm_config_prefix")
	})
	return append(append(env, "HOME="+o.Home), more...)
}

func (o Options) exec(ctx context.Context, argv, env []string, started func(int)) error {
	if argv[0] == "" {
		return exec.ErrNotFound
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env, cmd.Dir = o.childEnv(env), o.Home
	// A session of its own has no terminal. It is also a process group.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	group := cmd.Process.Pid
	if started != nil {
		started(group)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		syscall.Kill(-group, syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(stopGrace):
			syscall.Kill(-group, syscall.SIGKILL)
			<-done
		}
		err = ctx.Err()
	}
	// Whatever it left behind.
	syscall.Kill(-group, syscall.SIGKILL)
	return err
}

// Result looks at what agents would get now, in the environment of o, after Run
// returned err.
func (p Plan) Result(ctx context.Context, err error, o Options) remote.SetupResult {
	r := remote.SetupResult{Before: p.Version}
	var state runtimes.VersionState
	unknown := o.EnvUnknown && p.Tool != Tmux // which needs only the PATH
	if unknown {
		// What it says here need not be what agents get.
	} else if p.Tool == Tmux {
		t := runtimes.DetectTmux(ctx, o.probe())
		state, r.Path, r.After = t.State, t.Path, t.Version
	} else {
		probe := o.probe()
		probe.Only = []string{p.Tool}
		row := runtimes.Detect(ctx, probe).Runtimes[0]
		state, r.Path, r.After = row.Version.State, row.Install.Path, row.Version.Value
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		r.Outcome = remote.SetupTimeout
	case errors.Is(err, context.Canceled):
		r.Outcome = remote.SetupInterrupted
	case errors.Is(err, ErrPlanChanged):
		r.Outcome = remote.SetupPlanChanged
	case err != nil:
		r.Outcome = remote.SetupFailed
	case unknown:
		r.Outcome = remote.SetupUnverified
	case r.Path == "":
		r.Outcome = remote.SetupNotFound
	case state == runtimes.VersionOutdated:
		r.Outcome = remote.SetupStillOutdated
	case state != runtimes.VersionSupported:
		r.Outcome = remote.SetupUnverified // it does not say its version, or not in time
	case r.Path == p.Path && r.After == p.Version:
		r.Outcome = remote.SetupCurrent
	default:
		r.Outcome = remote.SetupChanged
	}
	return r
}
