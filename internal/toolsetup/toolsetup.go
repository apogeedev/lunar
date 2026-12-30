// Package toolsetup installs and updates what agents need on a relay's Linux
// machine: tmux, Claude Code, Codex and OpenCode. New plans what it would do for
// one tool, which changes nothing, and Run does it.
//
// Only the methods written down here are ever run, on Ubuntu, Debian and systems
// that say they are like them:
//
//   - a runtime that is missing: the vendor's own installer, for this user alone;
//   - a runtime that such an installer put there: the same installer, or the
//     runtime's own updater;
//   - a runtime that npm put there: npm, held to the prefix that the copy is in;
//   - tmux: apt-get, and only if the relay runs as root.
//
// Nothing asks for a password or for more privileges, and nothing owned by
// another package manager is touched. Those plans say what the user can run in a
// terminal instead.
package toolsetup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runtimes"
)

// Tmux is the ID of tmux. The others are those of the runtimes.
const Tmux = "tmux"

// installer is a vendor's install script, as documented on 21 December 2026.
type installer struct {
	url   string
	shell string
	args  []string
	// command is what the vendor documents for a terminal.
	command string
	// bin is where it puts the command, under the home directory.
	bin   string
	needs []string
}

var installers = map[string]installer{
	"claude": {url: "https://claude.ai/install.sh", shell: "bash", bin: ".local/bin/claude",
		command: "curl -fsSL https://claude.ai/install.sh | bash"},
	"codex": {url: "https://chatgpt.com/codex/install.sh", shell: "sh", bin: ".local/bin/codex", needs: []string{"tar"},
		command: "curl -fsSL https://chatgpt.com/codex/install.sh | sh"},
	"opencode": {url: runtimes.OpenCodeInstaller, shell: "bash", bin: ".opencode/bin/opencode", needs: []string{"tar"},
		args:    []string{"--version", openCodeVersion(), "--no-modify-path"},
		command: "curl -fsSL " + runtimes.OpenCodeInstaller + " | bash -s -- --version " + openCodeVersion()},
}

func specOf(id string) (runtimes.Spec, bool) {
	all := runtimes.Registry()
	i := slices.IndexFunc(all, func(s runtimes.Spec) bool { return s.ID == id })
	if i < 0 {
		return runtimes.Spec{}, false
	}
	return all[i], true
}

// openCodeVersion is the one installed: that which the registry was measured with.
func openCodeVersion() string {
	s, _ := specOf("opencode")
	return s.Floor
}

// Known reports whether tool can be planned for.
func Known(tool string) bool {
	_, ok := specOf(tool)
	return ok || tool == Tmux
}

// Options say where to look and act.
type Options struct {
	// Env is the environment of an agent's pane. Its PATH is the search path.
	Env []string
	// EnvUnknown says that the pane's could not be read and Env is this process's.
	// The PATH is the same, so that it will do for a change, but what a runtime
	// says in it need not hold for agents.
	EnvUnknown bool

	Home string
	UID  int
	// InUse reports whether agents run in tmux.
	InUse func() bool

	// OSRelease is the system's description of itself; empty means
	// /etc/os-release. Only tests set it.
	OSRelease string
	// timeout replaces the limit of a probe in tests.
	timeout time.Duration
}

func (o Options) env(name string) string {
	for _, v := range slices.Backward(o.Env) {
		if v, ok := strings.CutPrefix(v, name+"="); ok {
			return v
		}
	}
	return ""
}

// look finds a program on the search path.
func (o Options) look(name string) string {
	for _, dir := range filepath.SplitList(o.env("PATH")) {
		file := filepath.Join(dir, name)
		if fi, err := os.Stat(file); filepath.IsAbs(dir) && err == nil && fi.Mode().IsRegular() && syscall.Access(file, 1) == nil {
			return file
		}
	}
	return ""
}

func (o Options) probe() runtimes.Options {
	p := runtimes.Options{Path: o.env("PATH"), Env: o.Env, Timeout: o.timeout, SkipAuth: true}
	if p.Env == nil {
		p.Env = []string{}
	}
	if p.Path == "" {
		p.Path = "/nonexistent" // not this process's own
	}
	if p.Timeout <= 0 {
		p.Timeout = 10 * time.Second
	}
	return p
}

// step is a program to run, or a script to download and run.
type step struct {
	installer *installer
	argv      []string
	// mayFail lets the next step run whatever this one says.
	mayFail bool
	env     []string
	// replan runs nothing: it goes on only if the plan would still be the same.
	replan bool
	// approved is all that apt-get may do in this step.
	approved []remote.SetupPackage
}

// Plan is a plan with what carries it out.
type Plan struct {
	remote.SetupPlan
	steps []step
}

// New plans for a tool that is Known.
func New(ctx context.Context, tool string, o Options) Plan {
	p := Plan{SetupPlan: remote.SetupPlan{Tool: tool, System: o.system()}}
	if tool == Tmux {
		planTmux(ctx, &p, o)
	} else {
		planRuntime(ctx, &p, o)
	}
	p.Automatic = p.Action != remote.SetupNone && p.Reason == ""
	if !p.Automatic {
		p.steps = nil
	}
	p.Digest = ""
	b, _ := json.Marshal(p.SetupPlan) // strings only
	sum := sha256.Sum256(b)
	p.Digest = hex.EncodeToString(sum[:])
	return p
}

func (o Options) system() remote.SetupSystem {
	file := o.OSRelease
	if file == "" {
		file = "/etc/os-release"
	}
	b, _ := os.ReadFile(file)
	v := map[string]string{}
	for line := range strings.Lines(string(b)) {
		if name, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			v[name] = strings.Trim(value, `"'`)
		}
	}
	s := remote.SetupSystem{ID: text(v["ID"]), Name: text(v["PRETTY_NAME"])}
	if s.Name == "" {
		s.Name = s.ID
	}
	host, _ := os.Hostname()
	s.Host, s.User = text(host), strconv.Itoa(o.UID)
	if u, err := user.LookupId(s.User); err == nil {
		s.User = text(u.Username)
	}
	// The oldest that the runtimes support. A derivative numbers its own way.
	oldest := map[string]float64{"ubuntu": 20.04, "debian": 10}
	if least, ok := oldest[s.ID]; ok {
		n, err := strconv.ParseFloat(v["VERSION_ID"], 64)
		s.Supported = err != nil || n >= least // Debian testing has no number
	} else {
		like := strings.Fields(v["ID_LIKE"])
		s.Supported = slices.Contains(like, "debian") || slices.Contains(like, "ubuntu")
	}
	return s
}

// text is s if it can be shown as it is.
func text(s string) string {
	if len(s) > 128 || strings.ContainsFunc(s, func(r rune) bool { return r < ' ' || r == 0x7f || r == '\uFFFD' }) {
		return ""
	}
	return s
}

func (o Options) sudo(command string) string {
	if o.UID == 0 {
		return command
	}
	return "sudo " + command
}

var (
	candidate   = regexp.MustCompile(`(?m)^\s*Candidate: ((?:\d+:)?(\d{1,4})\.(\d{1,4})[A-Za-z0-9.+~-]{0,64})\s*$`)
	packageName = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]{0,99}$`)
	// What apt-get -s says it would do, such as
	//	Inst tmux [3.3a-3] (3.4-1 Debian:13/stable [amd64])
	simulated = regexp.MustCompile(`^Inst ([a-z0-9][a-z0-9+.:-]{0,99}) (?:\[([A-Za-z0-9.+~:-]{1,99})\] )?\(([A-Za-z0-9.+~:-]{1,99}) [^()\[\]]*\[([a-z0-9-]{1,30})\]\)`)
)

func planTmux(ctx context.Context, p *Plan, o Options) {
	found := runtimes.DetectTmux(ctx, o.probe())
	p.Name, p.Floor, p.Path, p.Version = "tmux", runtimes.TmuxFloor, found.Path, found.Version
	p.Action = remote.SetupInstall
	switch found.State {
	case runtimes.VersionUnavailable:
	case runtimes.VersionOutdated:
		p.Action = remote.SetupUpdate
	default:
		p.Action = remote.SetupNone
		return
	}
	p.Package, p.Scope, p.Method = "tmux", remote.ScopeSystem, remote.MethodAPT
	apt := o.look("apt-get")
	if !p.System.Supported || apt == "" {
		p.Reason, p.Method = remote.SetupUnsupportedSystem, remote.MethodUnknown
		return
	}
	if p.Path != "" && o.debPackage(ctx, p.Path) != "tmux" {
		p.Reason, p.Method = remote.SetupOtherOwner, remote.MethodUnknown
		return
	}
	if out, err := o.output(ctx, "apt-cache", "policy", "tmux"); err == nil {
		// None is known before the first apt-get update.
		if m := candidate.FindStringSubmatch(out); m != nil {
			p.Target = m[1]
			if older(m[2], m[3], runtimes.TmuxFloor) {
				p.Reason = remote.SetupReleaseTooOld
				return
			}
		}
	}
	p.Commands = []string{o.sudo("apt-get update"), o.sudo("apt-get install tmux")}
	switch {
	case o.UID != 0:
		p.Reason = remote.SetupNeedsRoot
		return
	case p.Action == remote.SetupUpdate && o.InUse != nil && o.InUse():
		p.Reason = remote.SetupInUse
		return
	case p.Target == "":
		p.Reason = remote.SetupPackagesUnknown
		return
	}
	install := []string{"-y", "--no-remove", "--no-install-recommends", "-o", "DPkg::Lock::Timeout=60", "install", "tmux=" + p.Target}
	approved, others := o.simulate(ctx, p.Target, install)
	if approved == nil {
		p.Reason = remote.SetupPackagesUnknown
		return
	}
	p.Packages = approved
	if others {
		p.Reason = remote.SetupOtherPackages
		return
	}
	p.Commands[1] = "apt-get install --no-remove --no-install-recommends tmux=" + p.Target
	// The hook of needrestart would restart services that have nothing to do with
	// this.
	env := []string{"DEBIAN_FRONTEND=noninteractive", "NEEDRESTART_SUSPEND=1", "APT_LISTCHANGES_FRONTEND=none"}
	p.steps = []step{
		// Fails if any of the user's own sources does.
		{argv: []string{apt, "-q", "update"}, mayFail: true, env: env},
		// The lists may now have another version, or other dependencies, than the
		// user agreed to.
		{replan: true},
		// The simulation held no lock, so apt-get is also held to its packages.
		{argv: append([]string{apt, "-q"}, install...), env: env, approved: approved},
	}
}

// simulate asks apt-get what it would do to install tmux at version target. The
// result is nil unless all of that is understood. others is true if it includes
// more than tmux and packages that are not there yet.
func (o Options) simulate(ctx context.Context, target string, install []string) (all []remote.SetupPackage, others bool) {
	out, err := o.output(ctx, "apt-get", append([]string{"-s"}, install...)...)
	if err != nil {
		return nil, false
	}
	found, named := false, map[string]bool{}
	for line := range strings.Lines(out) {
		word, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch word {
		case "Inst":
			m := simulated.FindStringSubmatch(line)
			if m == nil {
				return nil, false
			}
			all, named[m[1]] = append(all, remote.SetupPackage{Name: m[1], Version: m[3], Arch: m[4], Before: m[2]}), true
			if m[1] == "tmux" {
				found = m[3] == target
			} else if m[2] != "" {
				others = true
			}
		case "Conf":
			// One that an earlier run of apt left half installed.
			if name, _, _ := strings.Cut(rest, " "); !named[name] {
				return nil, false
			}
		case "Remv", "Purg":
			return nil, false
		}
	}
	if !found {
		return nil, false
	}
	return all, others
}

func older(major, minor, floor string) bool {
	a, b, _ := strings.Cut(floor, ".")
	n := func(s string) int { i, _ := strconv.Atoi(s); return i }
	return n(major) < n(a) || n(major) == n(a) && n(minor) < n(b)
}

func planRuntime(ctx context.Context, p *Plan, o Options) {
	spec, _ := specOf(p.Tool)
	probe := o.probe()
	probe.Only = []string{p.Tool}
	row := runtimes.Detect(ctx, probe).Runtimes[0]
	p.Name, p.Floor, p.Path, p.Version = spec.Name, spec.Floor, row.Install.Path, row.Version.Value
	in := installers[p.Tool]
	useInstaller := func() {
		p.Method, p.Scope, p.Source, p.Package = remote.MethodInstaller, remote.ScopeUser, in.url, spec.Name
		p.Commands = []string{in.command}
		p.steps = []step{{installer: &in}}
		if p.Tool == "opencode" {
			p.Target = openCodeVersion()
		}
		o.need(p, append([]string{"curl", in.shell}, in.needs...)...)
	}
	if row.Install.State != runtimes.Installed {
		p.Action = remote.SetupInstall
		useInstaller()
		target := filepath.Join(o.Home, in.bin)
		switch fi, err := os.Lstat(target); {
		case p.Reason != "":
		case !o.canCreate(filepath.Dir(target)):
			p.Reason, p.Commands = remote.SetupNoPermission, nil
		case err == nil && fi.Mode()&os.ModeSymlink == 0:
			p.Reason, p.Commands = remote.SetupPathTaken, nil
		}
		return
	}

	p.Action = remote.SetupUpdate
	if p.Tool == "opencode" && runtimes.OpenCodeLegacy(p.Version) {
		p.Reason = remote.SetupOpenCodeMajor
		return
	}
	if p.Tool == "opencode" && row.Version.State == runtimes.VersionUnknown {
		p.Reason = remote.SetupOtherOwner
		return
	}
	if p.Tool == "opencode" && row.Version.State == runtimes.VersionSupported {
		p.Action = remote.SetupNone // Lunar installs no later one
		return
	}
	p.Method, p.Scope = o.owner(p.Tool, p.Path), remote.ScopeUser
	update := step{argv: append([]string{p.Path}, spec.UpdateArgs...)}
	switch p.Method {
	case remote.MethodInstaller:
		if p.Tool == "claude" {
			p.Package, p.Commands, p.steps = spec.Name, []string{"claude update"}, []step{update}
			o.need(p)
			return
		}
		useInstaller()
	case remote.MethodNPM, remote.MethodPNPM, remote.MethodBun, remote.MethodBrew:
		p.Package = runtimes.PackageFor(p.Tool, runtimes.Channel(p.Method), p.Path)
		version := "@latest"
		pnpm, bun := "pnpm add -g ", "bun add -g "
		if p.Tool == "opencode" {
			version = "@" + openCodeVersion()
			pnpm += "--allow-build=@opencode/cli "
			bun += "--trust "
		}
		if p.Method == remote.MethodNPM {
			o.planNPM(ctx, p, p.Package+version, len(spec.UpdateArgs) > 0)
			return
		}
		p.Reason = remote.SetupOtherOwner
		p.Commands = []string{map[string]string{
			remote.MethodPNPM: pnpm + p.Package + version,
			remote.MethodBun:  bun + p.Package + version, remote.MethodBrew: "brew upgrade " + p.Package}[p.Method]}
	default:
		p.Reason = remote.SetupOtherOwner
		if p.Method != remote.MethodUnknown {
			return
		}
		if name := o.debPackage(ctx, p.Path); name != "" {
			p.Method, p.Package, p.Scope = remote.MethodAPT, name, remote.ScopeSystem
			p.Commands = []string{o.sudo("apt-get update"), o.sudo("apt-get install --only-upgrade " + name)}
		}
	}
}

// planNPM updates the copy that was found. npm's settings may name another
// prefix, where the runtime's own updater would install a second copy, so npm is
// run with the prefix that this copy is in.
func (o Options) planNPM(ctx context.Context, p *Plan, pkg string, automatic bool) {
	prefix := npmPrefix(p.Path, p.Package)
	if prefix == "" {
		p.Reason = remote.SetupOtherOwner // and no command is known to be for this copy
		return
	}
	p.Prefix = prefix
	if home, err := filepath.EvalSymlinks(o.Home); err != nil || !strings.HasPrefix(prefix, home+"/") {
		p.Scope = remote.ScopeSystem // others may use it too
	}
	args := []string{"install", "-g", "--prefix", prefix}
	if p.Tool == "opencode" {
		args = append(args, runtimes.OpenCodeNPMAllowScripts)
	}
	args = append(args, pkg)
	display := slices.Clone(args)
	display[3] = quoted(prefix)
	p.Commands = []string{"npm " + strings.Join(display, " ")}
	if !automatic {
		p.Reason = remote.SetupOtherOwner
		return
	}
	// npm of the same Node, if there are several.
	env := []string{"PATH=" + prefix + "/bin:" + o.env("PATH"), "npm_config_prefix=" + prefix}
	o.Env = o.childEnv(env)
	if o.need(p, "npm", "node"); p.Reason != "" {
		return
	}
	if !ownsGlobal(prefix, p.Package) {
		p.Reason = remote.SetupNoPermission
		return
	}
	// Something else called npm, as of a version manager, may go its own way.
	out, err := o.output(ctx, "npm", "prefix", "-g", "--prefix", prefix, "--logs-max=0", "--no-update-notifier")
	if err != nil || strings.TrimSpace(out) != prefix {
		p.Reason = remote.SetupOtherOwner
		return
	}
	p.steps = []step{{argv: append([]string{o.look("npm")}, args...), env: env}}
}

// quoted is s as one word of a shell.
func quoted(s string) string {
	if regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`).MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// need leaves the plan to the user if the system is not supported or lacks one
// of the programs.
func (o Options) need(p *Plan, programs ...string) {
	if !p.System.Supported {
		p.Reason = remote.SetupUnsupportedSystem
		return
	}
	for _, name := range programs {
		if o.look(name) != "" {
			continue
		}
		p.Reason, p.Missing = remote.SetupMissingProgram, name
		if name == "curl" {
			name = "ca-certificates curl"
		}
		if name != "npm" && name != "node" { // which are rarely the system's
			p.Commands = append([]string{o.sudo("apt-get update"), o.sudo("apt-get install " + name)}, p.Commands...)
		}
		return
	}
}

// owner tells by its location what installed a runtime.
func (o Options) owner(id, path string) string {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return remote.MethodUnknown
	}
	for _, p := range []string{path, real} {
		switch {
		case strings.Contains(p, "/.volta/"), strings.Contains(p, "/mise/"), strings.Contains(p, "/.asdf/"):
			return remote.MethodManager
		case strings.HasPrefix(p, "/snap/"), strings.HasPrefix(p, "/var/lib/snapd/"):
			return remote.MethodSnap
		}
	}
	// The installer replaces only what is where it puts it.
	if path == filepath.Join(o.Home, installers[id].bin) {
		native := map[string]bool{
			"claude":   strings.Contains(real, "/claude/versions/"),
			"codex":    strings.Contains(real, "/packages/standalone/releases/"),
			"opencode": filepath.Base(filepath.Dir(filepath.Dir(real))) == ".opencode",
		}
		if native[id] {
			return remote.MethodInstaller
		}
	}
	if ch := runtimes.ResolveChannel(path); ch != "" {
		return string(ch)
	}
	return remote.MethodUnknown
}

// npmPrefix is the prefix of npm that the command at path belongs to as the
// global package pkg, or "".
func npmPrefix(path, pkg string) string {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	prefix, rest, ok := strings.Cut(real, "/lib/node_modules/")
	if !ok || !filepath.IsAbs(prefix) || !strings.HasPrefix(rest, pkg+"/") || !utf8.ValidString(prefix) || strings.ContainsFunc(prefix, unicode.IsControl) ||
		strings.Contains(prefix, ":") { // it goes on a PATH
		return ""
	}
	return prefix
}

// ownsGlobal reports whether this user may replace the npm package pkg of prefix.
func ownsGlobal(prefix, pkg string) bool {
	// npm renames the package's directory within the one it is in.
	modules := prefix + "/lib/node_modules"
	dirs := []string{prefix + "/bin", modules, filepath.Dir(modules + "/" + pkg), modules + "/" + pkg}
	return !slices.ContainsFunc(dirs, func(d string) bool { return syscall.Access(d, 2) != nil })
}

// canCreate reports whether dir can be written, or be made and then written.
func (o Options) canCreate(dir string) bool {
	for {
		fi, err := os.Stat(dir)
		if err == nil {
			return fi.IsDir() && syscall.Access(dir, 2|1) == nil
		}
		if !os.IsNotExist(err) || dir == filepath.Dir(dir) {
			return false
		}
		dir = filepath.Dir(dir)
	}
}

// debPackage is the Debian package that the file at path is of, or "".
func (o Options) debPackage(ctx context.Context, path string) string {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	out, err := o.output(ctx, "dpkg-query", "-S", real)
	if err != nil {
		return ""
	}
	name, _, _ := strings.Cut(out, ":")
	if !packageName.MatchString(name) {
		return ""
	}
	return name
}

// output runs a program that only reads.
func (o Options) output(ctx context.Context, name string, args ...string) (string, error) {
	bin := o.look(name)
	if bin == "" {
		return "", exec.ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, o.probe().Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env, cmd.Dir = append(slices.Clone(o.Env), "LC_ALL=C"), "/"
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err == nil && len(out) > 64<<10 {
		err = errors.New("too much output")
	}
	if err != nil {
		return "", err
	}
	return string(out), nil
}
