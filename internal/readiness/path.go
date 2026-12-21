package readiness

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/apogeedev/lunar/internal/desktopenv"
)

var (
	// userDirs are where installers put a user's own commands, under the home
	// directory.
	userDirs = []string{".local/bin", "bin", ".opencode/bin", ".bun/bin", ".npm-global/bin", ".local/share/pnpm",
		".volta/bin", ".local/share/mise/shims", ".asdf/shims"}
	sharedDirs = []string{"/home/linuxbrew/.linuxbrew/bin"}
	// Unlike on a Mac, /usr/local is the system's here: a login shell looks in
	// the user's own directories first.
	systemDirs = []string{"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin", "/snap/bin"}
)

// SearchPath is where a relay looks for tools and runtimes, given the PATH that
// SSH gave it. That is not the one of the user's terminal, as sshd runs no login
// shell for a command, and neither does Lunar: it adds the directories that
// installers use, before the system's. Directories that the inherited path has
// keep their place, and those of the override, $LUNAR_TOOL_PATH, come first.
//
// Node versions installed by nvm are listed too, newest first, as they are now.
func SearchPath(override, inherited, home string) string {
	var install []string
	if filepath.IsAbs(home) {
		for _, dir := range userDirs {
			install = append(install, filepath.Join(home, dir))
		}
		install = append(install, nvmDirs(filepath.Join(home, ".nvm/versions/node"))...)
	}
	path, _ := desktopenv.Compose(override, inherited, append(install, sharedDirs...), systemDirs)
	return path
}

// maxNode bounds the Node versions listed.
const maxNode = 16

func nvmDirs(root string) []string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	type version struct {
		name string
		n    [3]int
	}
	var all []version
	for _, e := range entries {
		v := version{name: e.Name()}
		parts := strings.Split(strings.TrimPrefix(v.name, "v"), ".")
		ok := strings.HasPrefix(v.name, "v") && len(parts) == 3
		for i := 0; ok && i < 3; i++ {
			v.n[i], err = strconv.Atoi(parts[i])
			ok = err == nil
		}
		if ok {
			all = append(all, v)
		}
	}
	slices.SortFunc(all, func(a, b version) int {
		return cmp.Or(cmp.Compare(b.n[0], a.n[0]), cmp.Compare(b.n[1], a.n[1]), cmp.Compare(b.n[2], a.n[2]))
	})
	var dirs []string
	for _, v := range all[:min(len(all), maxNode)] {
		dirs = append(dirs, filepath.Join(root, v.name, "bin"))
	}
	return dirs
}

// Environment returns a function that sets this process's PATH to SearchPath, by
// what is installed when it is called. The relay calls it when it starts, and
// before each check and launch, so that both find the same.
func Environment() func() {
	inherited := os.Getenv("PATH")
	return func() {
		// It fails only for a NUL, which no environment can hold.
		_ = os.Setenv("PATH", SearchPath(os.Getenv(desktopenv.OverrideVar), inherited, os.Getenv("HOME")))
	}
}
