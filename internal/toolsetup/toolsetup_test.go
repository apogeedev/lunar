package toolsetup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runtimes"
)

// host is a fake machine. Its search path has only its own programs, with those
// of the system that the scripts need, so that nothing real is ever changed.
type host struct {
	t    *testing.T
	dir  string
	opts Options
}

const (
	ubuntu = "ID=ubuntu\nID_LIKE=debian\nPRETTY_NAME=\"Ubuntu 24.04 LTS\"\nVERSION_ID=\"24.04\"\n"
	fedora = "ID=fedora\nPRETTY_NAME=\"Fedora Linux 43\"\nVERSION_ID=43\n"
	// curl writes the script of the runtime in the address, and notes the call.
	curl = `echo "curl $*" >> "$HOME/log"
while [ $# -gt 1 ]; do [ "$1" = -o ] && out=$2; shift; done
case $1 in *claude*) f=claude;; *chatgpt*) f=codex;; *opencode*) f=opencode;; esac
cat "$HOME/scripts/$f" > "$out"`
)

// transaction is what apt-get -s says of tmux on an Ubuntu without it.
const transaction = `NOTE: This is only a simulation!
Reading package lists...
The following NEW packages will be installed:
  libevent-core-2.1-7t64 tmux
0 upgraded, 2 newly installed, 0 to remove and 0 not upgraded.
Inst libevent-core-2.1-7t64 (2.1.12-stable-9ubuntu2 Ubuntu:24.04/noble [arm64])
Inst tmux (3.4-1build1 Ubuntu:24.04/noble [arm64])
Conf libevent-core-2.1-7t64 (2.1.12-stable-9ubuntu2 Ubuntu:24.04/noble [arm64])
Conf tmux (3.4-1build1 Ubuntu:24.04/noble [arm64])
`

// apt sets the package lists, or with a directory "fresh/" those of an update.
func (h *host) apt(dir, candidate, transaction string) {
	h.file(dir+"candidate", candidate+"\n")
	h.file(dir+"transaction", transaction)
}

func newHost(t *testing.T) *host {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &host{t: t, dir: dir}
	h.file("os-release", ubuntu)
	for _, name := range []string{"sh", "bash", "cat", "mkdir", "chmod", "ln", "rm", "sleep", "tar", "dirname", "env"} {
		for _, d := range []string{"/bin", "/usr/bin"} {
			if _, err := os.Stat(filepath.Join(d, name)); err == nil {
				os.MkdirAll(filepath.Join(dir, "bin"), 0o755)
				os.Symlink(filepath.Join(d, name), filepath.Join(dir, "bin", name))
				break
			}
		}
	}
	h.cli("bin/curl", curl)
	// apt's lists are the files candidate and transaction. An update takes those of
	// the directory fresh, if there is one, and fails, as with one bad source. The
	// file locked is the transaction once apt has its lock, if that is another.
	h.cli("bin/apt-get", `case $1 in -s) cat "$HOME/transaction"; exit;; esac
hook= args=
while [ $# -gt 0 ]; do
	case $2 in
	DPkg::Tools::Options::exec::Version=3) shift 2;;
	DPkg::Pre-Install-Pkgs::=*) hook=${2#*=}; shift 2;;
	*) args="$args $1"; shift;;
	esac
done
set -- $args
echo "apt-get $* [$DEBIAN_FRONTEND]" >> "$HOME/log"
case "$*" in *install*)
	[ -n "$hook" ] || exit 9
	settled="$HOME/transaction"; [ ! -e "$HOME/locked" ] || settled="$HOME/locked"
	{ printf 'VERSION 3\nAPT::Architecture=arm64\n\n'
	while read -r word name rest; do
		old='- - none'
		case $rest in "["*) old=${rest#?}; old="${old%%]*} arm64 same"; rest=${rest#*"] "};; esac
		new=${rest#?}; new=${new%% *}; arch=${rest#*[}; arch=${arch%%]*}
		case $word in
		Inst) echo "$name $old < $new $arch same /var/cache/apt/archives/$name.deb"; echo "$name $old < $new $arch same **CONFIGURE**";;
		Remv) echo "$name $old > - - none **REMOVE**";;
		esac
	done < "$settled"; } | sh -c "$hook" || { echo refused >> "$HOME/log"; exit 100; }
esac
case "$*" in
*update) [ ! -d "$HOME/fresh" ] || for f in candidate transaction; do cat "$HOME/fresh/$f" > "$HOME/$f"; done; exit 100;;
*install*) printf '#!/bin/sh\necho "tmux 3.4"\n' > "$HOME/bin/tmux"; chmod +x "$HOME/bin/tmux";;
esac`)
	h.cli("bin/apt-cache", `printf 'tmux:\n  Installed: (none)\n  Candidate: '; cat "$HOME/candidate"`)
	h.apt("", "3.4-1build1", transaction)
	h.cli("bin/dpkg-query", `case $2 in */bin/tmux) echo "tmux: $2";; */usr/*) echo "claude-code: $2";; *) exit 1;; esac`)
	h.cli("bin/sudo", `echo "sudo $*" >> "$HOME/log"`)
	h.script("claude", `mkdir -p "$HOME/.local/bin" "$HOME/.local/share/claude/versions"
`+put("$HOME/.local/share/claude/versions/2.1.400", "2.1.400")+`
ln -sf "$HOME/.local/share/claude/versions/2.1.400" "$HOME/.local/bin/claude"`)
	h.script("codex", `echo "codex $CODEX_NON_INTERACTIVE $CODEX_INSTALL_DIR" >> "$HOME/log"
d="$HOME/.codex/packages/standalone/releases/x/bin"; mkdir -p "$HOME/.local/bin" "$d"
`+put("$d/codex", "0.180.0")+`
ln -sf "$d/codex" "$HOME/.local/bin/codex"`)
	h.script("opencode", `echo "opencode $*" >> "$HOME/log"; mkdir -p "$HOME/.opencode/bin"
`+put("$HOME/.opencode/bin/opencode", "2.5.1"))
	h.opts = Options{Home: dir, UID: 1000, OSRelease: filepath.Join(dir, "os-release"), timeout: 10 * time.Second,
		Env: []string{"HOME=" + dir, "PATH=" + dir + "/.local/bin:" + dir + "/.opencode/bin:" + dir + "/bin", "CODEX_INSTALL_DIR=/elsewhere"}}
	return h
}

// put is shell that writes a program which tells its version.
func put(file, version string) string {
	return `printf '#!/bin/sh\necho ` + version + `\n' > "` + file + `"; chmod +x "` + file + `"`
}

func (h *host) file(name, text string) {
	h.t.Helper()
	file := filepath.Join(h.dir, name)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(text), 0o755); err != nil {
		h.t.Fatal(err)
	}
}
func (h *host) cli(name, script string) { h.file(name, "#!/bin/sh\n"+script+"\n") }
func (h *host) script(name, script string) {
	h.file("scripts/"+name, "#!/bin/sh\nset -e\n"+script+"\n")
}
func (h *host) link(name, to string) {
	h.t.Helper()
	os.MkdirAll(filepath.Dir(filepath.Join(h.dir, name)), 0o755)
	if err := os.Symlink(filepath.Join(h.dir, to), filepath.Join(h.dir, name)); err != nil {
		h.t.Fatal(err)
	}
}

const (
	codexJS = "node/lib/node_modules/@openai/codex/bin/codex.js"
	// npm goes by its settings unless it is told a prefix, and notes what it
	// installs where.
	npm = `prefix=${npm_config_prefix:-/configured}; [ -z "$NPM_CONFIG_PREFIX" ] || prefix=$NPM_CONFIG_PREFIX
command=$1; for arg; do [ "$last" != --prefix ] || prefix=$arg; last=$arg; done
[ "$command" = prefix ] && { echo "$prefix"; exit; }
echo "npm $prefix $arg" >> "$HOME/log"`
)

// npmCodex is a copy of Codex below the floor, of a Node with its own prefix.
func (h *host) npmCodex() {
	h.cli(codexJS, "echo 0.1.0")
	h.link("node/bin/codex", codexJS)
	h.cli("node/bin/npm", npm)
	h.cli("node/bin/node", "")
	h.opts.Env = append(h.opts.Env, "PATH="+h.dir+"/bin:"+h.dir+"/node/bin")
}

func (h *host) log() string {
	b, _ := os.ReadFile(filepath.Join(h.dir, "log"))
	return string(b)
}

func (h *host) plan(tool string) Plan {
	h.t.Helper()
	p := New(context.Background(), tool, h.opts)
	if log := h.log(); log != "" {
		h.t.Fatalf("planning ran something: %s", log)
	}
	return p
}

func (h *host) apply(p Plan) remote.SetupResult {
	h.t.Helper()
	if !p.Automatic {
		h.t.Fatalf("not automatic: %+v", p.SetupPlan)
	}
	err := p.Run(context.Background(), h.opts, nil)
	return p.Result(context.Background(), err, h.opts)
}

func TestInstallRuntimes(t *testing.T) {
	for tool, want := range map[string]struct{ version, log string }{
		"claude":   {"2.1.400", "https://claude.ai/install.sh"},
		"codex":    {"0.180.0", "codex 1 \n"},
		"opencode": {"2.5.1", "opencode --version 2.5.1 --no-modify-path\n"},
	} {
		t.Run(tool, func(t *testing.T) {
			h := newHost(t)
			p := h.plan(tool)
			if p.Action != remote.SetupInstall || p.Method != remote.MethodInstaller || p.Scope != remote.ScopeUser ||
				p.Source == "" || tool == "opencode" && p.Source != "https://opencode.ai/v2/install" || len(p.Commands) != 1 || p.System.Name != "Ubuntu 24.04 LTS" {
				t.Errorf("plan %+v", p.SetupPlan)
			}
			if again := h.plan(tool); again.Digest != p.Digest {
				t.Error("the same plan has another digest")
			}
			r := h.apply(p)
			if r.Outcome != remote.SetupChanged || r.Before != "" || r.After != want.version {
				t.Errorf("result %+v", r)
			}
			if log := h.log(); !strings.Contains(log, want.log) || strings.Contains(log, "sudo") {
				t.Errorf("ran %s", log)
			}
			os.Remove(filepath.Join(h.dir, "log"))
			if h.plan(tool).Digest == p.Digest {
				t.Error("an installed tool has the plan of a missing one")
			}
		})
	}
}

func TestUpdateRuntimes(t *testing.T) {
	h := newHost(t)
	// The vendor's copy, whose updater finds nothing newer.
	h.cli(".local/share/claude/versions/2.1.400", `[ "$1" = update ] && echo "claude update" >> "$HOME/log"; echo 2.1.400`)
	h.link(".local/bin/claude", ".local/share/claude/versions/2.1.400")
	p := h.plan("claude")
	if p.Action != remote.SetupUpdate || p.Method != remote.MethodInstaller || !slices.Equal(p.Commands, []string{"claude update"}) {
		t.Errorf("plan %+v", p.SetupPlan)
	}
	if r := h.apply(p); r.Outcome != remote.SetupCurrent || h.log() != "claude update\n" {
		t.Errorf("result %+v after %s", r, h.log())
	}
	os.Remove(filepath.Join(h.dir, "log"))

	// An npm copy below the floor, with a node of its own, which an update leaves so.
	h.npmCodex()
	p = h.plan("codex")
	if p.Method != remote.MethodNPM || p.Package != "@openai/codex" || p.Version != "0.1.0" {
		t.Errorf("plan %+v", p.SetupPlan)
	}
	if r := h.apply(p); r.Outcome != remote.SetupStillOutdated || h.log() != "npm "+h.dir+"/node @openai/codex@latest\n" {
		t.Errorf("result %+v after %s", r, h.log())
	}
	os.Remove(filepath.Join(h.dir, "log"))

	// OpenCode at the version that Lunar installs.
	h.cli("bin/opencode", "echo 2.5.1")
	if p := h.plan("opencode"); p.Action != remote.SetupNone || p.Automatic {
		t.Errorf("plan %+v", p.SetupPlan)
	}
}

func TestLeftToTheUser(t *testing.T) {
	old := "echo 0.0.1"
	for _, tc := range []struct {
		name, tool string
		setup      func(h *host)
		reason     string
		method     string
		commands   string
	}{
		{"another system", "claude", func(h *host) { h.file("os-release", fedora) }, remote.SetupUnsupportedSystem, remote.MethodInstaller, "curl -fsSL https://claude.ai/install.sh | bash"},
		{"another system's tmux", "tmux", func(h *host) { h.file("os-release", fedora) }, remote.SetupUnsupportedSystem, remote.MethodUnknown, ""},
		{"an old Ubuntu", "codex", func(h *host) { h.file("os-release", strings.ReplaceAll(ubuntu, "24.04", "18.04")) }, remote.SetupUnsupportedSystem, remote.MethodInstaller, "curl -fsSL https://chatgpt.com/codex/install.sh | sh"},
		{"no curl", "codex", func(h *host) { os.Remove(h.dir + "/bin/curl") }, remote.SetupMissingProgram, remote.MethodInstaller,
			"sudo apt-get update;sudo apt-get install ca-certificates curl;curl -fsSL https://chatgpt.com/codex/install.sh | sh"},
		{"tmux without root", "tmux", func(*host) {}, remote.SetupNeedsRoot, remote.MethodAPT, "sudo apt-get update;sudo apt-get install tmux"},
		{"an old release's tmux", "tmux", func(h *host) { h.cli("bin/apt-cache", "echo '  Candidate: 3.1c-1+deb11u1'") }, remote.SetupReleaseTooOld, remote.MethodAPT, ""},
		{"a tmux built by hand", "tmux", func(h *host) { h.cli(".local/bin/tmux", "echo tmux 3.1"); h.cli("bin/dpkg-query", "exit 1") }, remote.SetupOtherOwner, remote.MethodUnknown, ""},
		{"a Debian package", "claude", func(h *host) { h.cli("usr/claude", old); h.link("bin/claude", "usr/claude") }, remote.SetupOtherOwner, remote.MethodAPT,
			"sudo apt-get update;sudo apt-get install --only-upgrade claude-code"},
		{"Homebrew", "codex", func(h *host) {
			h.cli("brew/Cellar/codex/1/bin/codex", old)
			h.link("bin/codex", "brew/Cellar/codex/1/bin/codex")
		}, remote.SetupOtherOwner, remote.MethodBrew, "brew upgrade codex"},
		{"pnpm", "claude", func(h *host) { h.cli("share/pnpm/claude", old); h.link("bin/claude", "share/pnpm/claude") }, remote.SetupOtherOwner, remote.MethodPNPM, "pnpm add -g @anthropic-ai/claude-code@latest"},
		{"Volta", "codex", func(h *host) { h.cli(".volta/bin/codex", old); h.link("bin/codex", ".volta/bin/codex") }, remote.SetupOtherOwner, remote.MethodManager, ""},
		{"by hand", "claude", func(h *host) { h.cli("bin/claude", old) }, remote.SetupOtherOwner, remote.MethodUnknown, ""},
		{"npm without node", "claude", func(h *host) {
			h.cli("n/lib/node_modules/@anthropic-ai/claude-code/cli.js", old)
			h.link("bin/claude", "n/lib/node_modules/@anthropic-ai/claude-code/cli.js")
		}, remote.SetupMissingProgram, remote.MethodNPM, "npm install -g --prefix HOME/n @anthropic-ai/claude-code@latest"},
		{"a file in the way", "claude", func(h *host) { h.file(".local/bin/claude", "notes"); os.Chmod(h.dir+"/.local/bin/claude", 0o600) }, remote.SetupPathTaken, remote.MethodInstaller, ""},
		{"another's directory", "claude", func(h *host) {
			if os.Getuid() == 0 {
				h.t.Skip("root can write anywhere")
			}
			os.MkdirAll(h.dir+"/.local/bin", 0o755)
			os.Chmod(h.dir+"/.local/bin", 0o555)
			h.t.Cleanup(func() { os.Chmod(h.dir+"/.local/bin", 0o755) })
		}, remote.SetupNoPermission, remote.MethodInstaller, ""},
		{"another's npm prefix", "claude", func(h *host) {
			if os.Getuid() == 0 {
				h.t.Skip("root can write anywhere")
			}
			h.cli("n/lib/node_modules/@anthropic-ai/claude-code/cli.js", old)
			h.link("n/bin/claude", "n/lib/node_modules/@anthropic-ai/claude-code/cli.js")
			h.cli("n/bin/npm", "")
			h.cli("n/bin/node", "")
			h.opts.Env = append(h.opts.Env, "PATH="+h.dir+"/bin:"+h.dir+"/n/bin")
			os.Chmod(h.dir+"/n/lib/node_modules", 0o555)
			h.t.Cleanup(func() { os.Chmod(h.dir+"/n/lib/node_modules", 0o755) })
		}, remote.SetupNoPermission, remote.MethodNPM, "npm install -g --prefix HOME/n @anthropic-ai/claude-code@latest"},
		{"npm that ignores the prefix", "codex", func(h *host) {
			h.npmCodex()
			h.cli("node/bin/npm", `echo /elsewhere`)
		}, remote.SetupOtherOwner, remote.MethodNPM, "npm install -g --prefix HOME/node @openai/codex@latest"},
		{"npm that fails", "codex", func(h *host) {
			h.npmCodex()
			h.cli("node/bin/npm", `exit 1`)
		}, remote.SetupOtherOwner, remote.MethodNPM, "npm install -g --prefix HOME/node @openai/codex@latest"},
		{"another npm package's command", "codex", func(h *host) {
			h.npmCodex()
			h.cli("node/lib/node_modules/codex-fork/cli.js", old)
			os.Remove(h.dir + "/node/bin/codex")
			h.link("node/bin/codex", "node/lib/node_modules/codex-fork/cli.js")
		}, remote.SetupOtherOwner, remote.MethodNPM, ""},
		{"OpenCode 1", "opencode", func(h *host) {
			h.cli(".opencode/bin/opencode", "echo 1.19.6")
		}, remote.SetupOpenCodeMajor, "", ""},
		{"OpenCode of npm", "opencode", func(h *host) {
			h.cli("n o/lib/node_modules/@opencode/cli/bin/opencode", "echo 2.5.0")
			h.link("bin/opencode", "n o/lib/node_modules/@opencode/cli/bin/opencode")
		}, remote.SetupOtherOwner, remote.MethodNPM, "npm install -g --prefix 'HOME/n o' --allow-scripts=@opencode/cli @opencode/cli@2.5.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t)
			tc.setup(h)
			p := h.plan(tc.tool)
			if p.Automatic || p.Reason != tc.reason || p.Method != tc.method || strings.Join(p.Commands, ";") != strings.ReplaceAll(tc.commands, "HOME", h.dir) {
				t.Errorf("plan %+v", p.SetupPlan)
			}
			if p.Run(context.Background(), h.opts, nil) == nil || h.log() != "" {
				t.Errorf("it was run: %s", h.log())
			}
		})
	}
}

func TestTmuxAsRoot(t *testing.T) {
	h := newHost(t)
	h.opts.UID = 0
	p := h.plan(Tmux)
	if p.Scope != remote.ScopeSystem || p.Package != "tmux" || p.Target != "3.4-1build1" ||
		p.Commands[1] != "apt-get install --no-remove --no-install-recommends tmux=3.4-1build1" || !slices.Equal(p.Packages, []remote.SetupPackage{
		{Name: "libevent-core-2.1-7t64", Version: "2.1.12-stable-9ubuntu2", Arch: "arm64"}, {Name: "tmux", Version: "3.4-1build1", Arch: "arm64"}}) {
		t.Errorf("plan %+v", p.SetupPlan)
	}
	// apt-get update fails, as with one bad source, and the installation goes on.
	if r := h.apply(p); r.Outcome != remote.SetupChanged || r.After != "3.4" {
		t.Errorf("result %+v", r)
	}
	want := "apt-get -q update [noninteractive]\n" +
		"apt-get -q -y --no-remove --no-install-recommends -o DPkg::Lock::Timeout=60 install tmux=3.4-1build1 [noninteractive]\n"
	if h.log() != want {
		t.Errorf("ran %s", h.log())
	}
	os.Remove(filepath.Join(h.dir, "log"))
	if p := h.plan(Tmux); p.Action != remote.SetupNone {
		t.Errorf("current: %+v", p.SetupPlan)
	}
	h.cli("bin/tmux", "echo tmux 3.0a")
	h.opts.InUse = func() bool { return true }
	if p := h.plan(Tmux); p.Action != remote.SetupUpdate || p.Reason != remote.SetupInUse {
		t.Errorf("in use: %+v", p.SetupPlan)
	}
}

// TestTmuxAfterRefresh has apt-get update find other packages than those that the
// user agreed to.
func TestTmuxAfterRefresh(t *testing.T) {
	newer := strings.ReplaceAll(transaction, "3.4-1build1", "3.5-1")
	for name, fresh := range map[string][2]string{
		"a newer candidate":    {"3.5-1", newer},
		"a newer dependency":   {"3.4-1build1", strings.ReplaceAll(transaction, "9ubuntu2", "9ubuntu3")},
		"another architecture": {"3.4-1build1", strings.Replace(transaction, "[arm64]", "[all]", 1)},
		"another dependency":   {"3.4-1build1", "Inst libutempter0 (1.2.1-3build1 Ubuntu:24.04/noble [arm64])\n" + transaction},
		"an upgrade of others": {"3.4-1build1", "Inst libc6 [2.39-0ubuntu8] (2.39-0ubuntu9 Ubuntu:24.04/noble [arm64])\n" + transaction},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			h.opts.UID = 0
			h.apt("fresh/", fresh[0], fresh[1])
			p := h.plan(Tmux)
			r := h.apply(p)
			if r.Outcome != remote.SetupPlanChanged || r.After != "" || h.log() != "apt-get -q update [noninteractive]\n" {
				t.Errorf("result %+v after %s", r, h.log())
			}
			os.Remove(filepath.Join(h.dir, "log"))
			if h.plan(Tmux).Digest == p.Digest {
				t.Error("the new plan has the digest of the old one")
			}
		})
	}
	// Lists that say the same go on, whatever else is in them.
	h := newHost(t)
	h.opts.UID = 0
	h.apt("fresh/", "3.4-1build1", "Building dependency tree...\n"+transaction)
	if r := h.apply(h.plan(Tmux)); r.Outcome != remote.SetupChanged {
		t.Errorf("unchanged: %+v", r)
	}
}

// TestTmuxUnderLock has the packages change after the last simulation, which holds
// no lock, and before apt-get has its own and settles what to do.
func TestTmuxUnderLock(t *testing.T) {
	const libc = "(2.39-0ubuntu9 Ubuntu:24.04/noble [arm64])\n"
	for name, tc := range map[string]struct{ planned, locked string }{
		"a new dependency":      {transaction, "Inst libutempter0 " + libc + transaction},
		"an upgrade of another": {transaction, "Inst libc6 [2.39-0ubuntu8] " + libc + transaction},
		"a removal":             {transaction, "Remv screen [4.9.1-1]\n" + transaction},
		"a newer dependency":    {transaction, strings.ReplaceAll(transaction, "9ubuntu2", "9ubuntu3")},
		"another architecture":  {transaction, strings.ReplaceAll(transaction, "arm64", "armhf")},
		"one installed by now":  {transaction, strings.Replace(transaction, "libevent-core-2.1-7t64 (", "libevent-core-2.1-7t64 [2.1.11] (", 1)},
		"fewer packages":        {transaction, "Inst tmux (3.4-1build1 Ubuntu:24.04/noble [arm64])\n"},
		"the same twice":        {transaction, transaction + transaction},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			h.opts.UID = 0
			h.apt("", "3.4-1build1", tc.planned)
			h.file("locked", tc.locked)
			if r := h.apply(h.plan(Tmux)); r.Outcome != remote.SetupPlanChanged || r.After != "" || !strings.HasSuffix(h.log(), "\nrefused\n") {
				t.Errorf("result %+v after %s", r, h.log())
			}
		})
	}
	// apt-get may have another order.
	h := newHost(t)
	h.opts.UID = 0
	h.file("locked", "Inst tmux (3.4-1build1 Ubuntu:24.04/noble [arm64])\nInst libevent-core-2.1-7t64 (2.1.12-stable-9ubuntu2 Ubuntu:24.04/noble [arm64])\n")
	if r := h.apply(h.plan(Tmux)); r.Outcome != remote.SetupChanged {
		t.Errorf("another order: %+v after %s", r, h.log())
	}
}

// TestNPMPrefix updates the copy that agents run, whatever prefix npm's settings
// name.
func TestNPMPrefix(t *testing.T) {
	h := newHost(t)
	h.npmCodex()
	h.opts.Env = append(h.opts.Env, "npm_config_prefix="+h.dir+"/other", "NPM_CONFIG_PREFIX="+h.dir+"/other")
	p := h.plan("codex")
	if !p.Automatic || p.Prefix != h.dir+"/node" || p.Scope != remote.ScopeUser ||
		!slices.Equal(p.Commands, []string{"npm install -g --prefix " + h.dir + "/node @openai/codex@latest"}) {
		t.Errorf("plan %+v", p.SetupPlan)
	}
	h.cli("fresh.js", "echo 0.180.0")
	h.cli("node/bin/npm", npm+`
cat "$HOME/fresh.js" > "$prefix/lib/node_modules/@openai/codex/bin/codex.js"`)
	if r := h.apply(p); r.Outcome != remote.SetupChanged || r.After != "0.180.0" || h.log() != "npm "+h.dir+"/node @openai/codex@latest\n" {
		t.Errorf("result %+v after %s", r, h.log())
	}

	// A prefix that is not this user's own.
	h = newHost(t)
	h.npmCodex()
	h.opts.Home = filepath.Join(h.dir, "home")
	os.Mkdir(h.opts.Home, 0o755)
	if p := h.plan("codex"); p.Scope != remote.ScopeSystem {
		t.Errorf("a shared prefix: %+v", p.SetupPlan)
	}
}

// TestTmuxTransactions leaves to the user what is not only tmux and packages that
// are new, or is not understood.
func TestTmuxTransactions(t *testing.T) {
	for _, tc := range []struct{ name, candidate, transaction, reason string }{
		{"upgrades another", "3.4-1build1", "Inst libc6 [2.39-0ubuntu8] (2.39-0ubuntu9 Ubuntu:24.04/noble [arm64]) []\n" + transaction, remote.SetupOtherPackages},
		{"removes another", "3.4-1build1", "Remv screen [4.9.1-1]\n" + transaction, remote.SetupPackagesUnknown},
		{"configures another", "3.4-1build1", transaction + "Conf nginx (1.24.0-2 Ubuntu:24.04/noble [arm64])\n", remote.SetupPackagesUnknown},
		{"another version", "3.4-1build1", strings.ReplaceAll(transaction, "3.4-1build1", "3.5-1"), remote.SetupPackagesUnknown},
		{"without tmux", "3.4-1build1", "0 upgraded\n", remote.SetupPackagesUnknown},
		{"not understood", "3.4-1build1", "Inst libc6\n" + transaction, remote.SetupPackagesUnknown},
		{"no lists yet", "(none)", "", remote.SetupPackagesUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t)
			h.opts.UID = 0
			h.apt("", tc.candidate, tc.transaction)
			p := h.plan(Tmux)
			if p.Automatic || p.Reason != tc.reason || !slices.Equal(p.Commands, []string{"apt-get update", "apt-get install tmux"}) {
				t.Errorf("plan %+v", p.SetupPlan)
			}
			if p.Run(context.Background(), h.opts, nil) == nil || h.log() != "" {
				t.Errorf("it was run: %s", h.log())
			}
		})
	}

	// An update of tmux itself, with an epoch.
	h := newHost(t)
	h.opts.UID = 0
	h.cli("bin/tmux", "echo tmux 3.0a")
	h.apt("", "1:3.4-1", "Inst tmux [3.0a-2] (1:3.4-1 Debian:13/stable [amd64])\nConf tmux (1:3.4-1 Debian:13/stable [amd64])\n")
	p := h.plan(Tmux)
	if !p.Automatic || p.Action != remote.SetupUpdate || !slices.Equal(p.Packages, []remote.SetupPackage{{Name: "tmux", Version: "1:3.4-1", Arch: "amd64", Before: "3.0a-2"}}) {
		t.Errorf("update: %+v", p.SetupPlan)
	}
	if r := h.apply(p); r.Outcome != remote.SetupChanged || !strings.Contains(h.log(), " install tmux=1:3.4-1 ") {
		t.Errorf("result %+v after %s", r, h.log())
	}
}

// TestUnknownEnvironment does not take what a runtime says in this process's
// environment for what agents get.
func TestUnknownEnvironment(t *testing.T) {
	h := newHost(t)
	h.opts.EnvUnknown = true
	if r := h.apply(h.plan("claude")); r != (remote.SetupResult{Outcome: remote.SetupUnverified}) {
		t.Errorf("result %+v", r)
	}
	h = newHost(t)
	h.opts.EnvUnknown = true
	h.file("scripts/claude", "#!/bin/sh\nexit 3\n")
	if r := h.apply(h.plan("claude")); r.Outcome != remote.SetupFailed {
		t.Errorf("a failed installer: %+v", r)
	}
}

// TestInconclusiveVersion keeps that the installer ended well if what it installed
// does not tell its version.
func TestInconclusiveVersion(t *testing.T) {
	for name, says := range map[string]string{"not understood": "echo soon", "fails": "exit 3", "takes too long": "sleep 30"} {
		t.Run(name, func(t *testing.T) {
			for _, end := range []struct{ script, outcome string }{{"", remote.SetupUnverified}, {"exit 3", remote.SetupFailed}} {
				h := newHost(t)
				h.opts.timeout = time.Second
				h.cli("odd", says)
				h.script("claude", `mkdir -p "$HOME/.local/bin"; cat "$HOME/odd" > "$HOME/.local/bin/claude"; chmod +x "$HOME/.local/bin/claude"
`+end.script)
				if r := h.apply(h.plan("claude")); r.Outcome != end.outcome || r.Path != h.dir+"/.local/bin/claude" || r.After != "" {
					t.Errorf("result %+v", r)
				}
			}
		})
	}
}

func TestFailures(t *testing.T) {
	for _, tc := range []struct{ name, script, outcome string }{
		{"fails", "#!/bin/sh\nexit 3\n", remote.SetupFailed},
		{"is a web page", "<html>not here</html>\n", remote.SetupFailed},
		{"installs elsewhere", "#!/bin/sh\nexit 0\n", remote.SetupNotFound},
		{"has a terminal", "#!/bin/sh\nif (: < /dev/tty) 2>/dev/null || read -r x; then exit 0; fi\nexit 4\n", remote.SetupFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHost(t)
			h.file("scripts/claude", tc.script)
			if r := h.apply(h.plan("claude")); r.Outcome != tc.outcome {
				t.Errorf("result %+v", r)
			}
		})
	}
}

// TestStopped ends an installer with all that it started.
func TestStopped(t *testing.T) {
	h := newHost(t)
	h.script("claude", `sleep 60 & echo started > "$HOME/started"; wait`)
	p := h.plan("claude")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	group := 0
	go func() {
		for i := 0; i < 1000; i++ {
			if _, err := os.Stat(filepath.Join(h.dir, "started")); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	err := p.Run(ctx, h.opts, func(pgid int) { group = pgid })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run: %v", err)
	}
	if r := p.Result(context.Background(), err, h.opts); r.Outcome != remote.SetupInterrupted {
		t.Errorf("result %+v", r)
	}
	for i := 0; syscall.Kill(-group, 0) == nil; i++ {
		if i > 200 {
			t.Fatal("something still runs")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if r := p.Result(context.Background(), context.DeadlineExceeded, h.opts); r.Outcome != remote.SetupTimeout {
		t.Errorf("timed out: %+v", r)
	}
}

func TestEveryRuntimeHasAnInstaller(t *testing.T) {
	for _, s := range runtimes.Registry() {
		if in, ok := installers[s.ID]; !ok || !strings.HasPrefix(in.url, "https://") {
			t.Errorf("%s: %+v", s.ID, in)
		}
	}
	if Known("curl") || Known("") || !Known(Tmux) {
		t.Error("the wrong tools are known")
	}
}
