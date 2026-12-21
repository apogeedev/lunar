// Package desktopenv gives a desktop Lunar the executable search path that a
// terminal would have given it. An app opened from Finder inherits only the
// system directories, which hold none of tmux, the agent CLIs or the
// interpreters they need.
//
// The search path is, with the first mention of a directory winning:
//
//  1. the directories of $LUNAR_TOOL_PATH, in order;
//  2. the inherited $PATH, in its own order;
//  3. the usual install directories: ~/.local/bin, ~/.opencode/bin, ~/.bun/bin,
//     /opt/homebrew/bin and /usr/local/bin;
//  4. the system directories: /usr/bin, /bin, /usr/sbin and /sbin.
//
// Install directories the inherited path lacks go just before its first system
// directory. So an app opened from Finder prefers an installed tool to the
// system's, as a terminal does, while a path set up by the user keeps its order.
//
// LUNAR_TOOL_PATH is for installs anywhere else, such as a version manager's. It
// is a colon-separated list of absolute directories; "~" and variables are not
// expanded. Name the directory that holds the tool and, for a script, the one
// that holds its interpreter. An app opened from Finder sees the variable once
// it is set for the login session, which lasts until logging out:
//
//	launchctl setenv LUNAR_TOOL_PATH "/path/to/node/bin"
//
// A link to the tool and its interpreter in ~/.local/bin does the same for good.
//
// No shell is run and no shell startup file is read, directories are not
// required to exist, and nothing else in the environment changes.
package desktopenv

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// OverrideVar names the variable listing directories to search first.
const OverrideVar = "LUNAR_TOOL_PATH"

var (
	userDirs   = []string{".local/bin", ".opencode/bin", ".bun/bin"} // under the home directory
	sharedDirs = []string{"/opt/homebrew/bin", "/usr/local/bin"}
	systemDirs = []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"}
)

// Setup sets this process's PATH to the effective search path. Lunar looks up
// executables on it and its child processes inherit it, so one call covers both.
// The desktop host calls it once, before it starts anything else; the browser
// CLI does not call it and keeps the PATH of its terminal.
//
// ignored counts the entries of $LUNAR_TOOL_PATH that were not absolute, for the
// host to mention. Tools that are still missing are not an error: the board
// works without them and shows them as not installed.
func Setup() (ignored int, err error) {
	path, ignored := SearchPath(os.Getenv(OverrideVar), os.Getenv("PATH"), os.Getenv("HOME"))
	if err := os.Setenv("PATH", path); err != nil {
		return ignored, fmt.Errorf("set the tool search path: %w", err)
	}
	return ignored, nil
}

// SearchPath composes the effective search path from an override and an
// inherited path, both colon-separated, and the home directory. Empty and
// relative entries are dropped, as they would search the current directory;
// ignored counts those of the override. A home that is not absolute adds nothing.
func SearchPath(override, inherited, home string) (path string, ignored int) {
	var install []string
	if filepath.IsAbs(home) {
		for _, dir := range userDirs {
			install = append(install, filepath.Join(home, dir))
		}
	}
	return Compose(override, inherited, append(install, sharedDirs...), systemDirs)
}

// Compose is SearchPath for other lists of install and system directories.
func Compose(override, inherited string, install, system []string) (path string, ignored int) {
	first, ignored := absolute(override)
	rest, _ := absolute(inherited)

	// Those the user already placed stay where they are.
	install = slices.DeleteFunc(slices.Clone(install), func(dir string) bool { return slices.Contains(rest, dir) })

	at := slices.IndexFunc(rest, func(dir string) bool { return slices.Contains(system, dir) })
	if at < 0 {
		at = len(rest)
	}
	var dirs []string
	for _, dir := range slices.Concat(first, rest[:at], install, rest[at:], system) {
		if !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	return strings.Join(dirs, string(filepath.ListSeparator)), ignored
}

// absolute splits a path list into its absolute directories, cleaned. ignored
// counts the others, except that an empty list has none.
func absolute(list string) (dirs []string, ignored int) {
	for _, dir := range filepath.SplitList(list) {
		if !filepath.IsAbs(dir) {
			ignored++
			continue
		}
		dirs = append(dirs, filepath.Clean(dir))
	}
	return dirs, ignored
}
