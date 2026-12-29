// Package desktopenv gives a desktop Lunar the executable search path that a
// terminal would have given it. An app opened from Finder inherits only the
// system directories, which hold none of tmux, the agent CLIs or the
// interpreters they need.
//
// The search path is, with the first mention of a directory winning:
//
//  1. the directories of $LUNAR_TOOL_PATH, in order;
//  2. the login shell's $PATH when started without TERM;
//  3. the inherited $PATH, in its own order;
//  4. the usual install directories: ~/.local/bin, ~/.opencode/bin, ~/.bun/bin,
//     /opt/homebrew/bin and /usr/local/bin;
//  5. the system directories: /usr/bin, /bin, /usr/sbin and /sbin.
//
// Missing install directories go just before the first system directory in the
// combined shell and inherited paths. A path set up by the user keeps its order.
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
// Shell startup files can contribute to PATH. Directories are not required to
// exist, and nothing else in the app's environment changes.
package desktopenv

import (
	"bufio"
	"context"
	"crypto/rand"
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
)

// OverrideVar names the variable listing directories to search first.
const OverrideVar = "LUNAR_TOOL_PATH"

var (
	userDirs     = []string{".local/bin", ".opencode/bin", ".bun/bin"} // under the home directory
	sharedDirs   = []string{"/opt/homebrew/bin", "/usr/local/bin"}
	systemDirs   = []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"}
	shellTimeout = 5 * time.Second
)

// Setup sets this process's PATH to the effective search path. Lunar looks up
// executables on it and its child processes inherit it, so one call covers both.
// The desktop host calls it once, before it starts anything else; the browser
// CLI does not call it and keeps the PATH of its terminal.
//
// ignored counts the entries of $LUNAR_TOOL_PATH that were not absolute. If
// the shell lookup fails, warning is a fixed message safe for the host to log.
func Setup() (ignored int, warning string, err error) {
	home, inherited := os.Getenv("HOME"), os.Getenv("PATH")
	if os.Getenv("TERM") == "" {
		var shellPath string
		shellPath, warning = loginShellPath(os.Getenv("SHELL"), home)
		if warning == "" {
			inherited = shellPath + ":" + inherited
		}
	}
	path, ignored := SearchPath(os.Getenv(OverrideVar), inherited, home)
	if err := os.Setenv("PATH", path); err != nil {
		return ignored, warning, fmt.Errorf("set the tool search path: %w", err)
	}
	return ignored, warning, nil
}

func loginShellPath(shell, home string) (path, warning string) {
	if shell == "" {
		shell = "/bin/zsh"
	}
	base := filepath.Base(shell)
	if !filepath.IsAbs(shell) || (base != "zsh" && base != "bash" && base != "fish") {
		return "", "unsupported login shell"
	}
	if !filepath.IsAbs(home) {
		return "", "no absolute home directory for login shell"
	}

	ctx, cancel := context.WithTimeout(context.Background(), shellTimeout)
	defer cancel()
	marker := "LUNAR_" + rand.Text()
	start, end := marker+"_START", marker+"_END"
	command := "/usr/bin/printf '\\n%s\\n' '" + start + "' && /usr/bin/printenv PATH && /usr/bin/printf '%s\\n' '" + end + "'"
	cmd := exec.CommandContext(ctx, shell, "-l", "-i", "-c", command)
	cmd.Dir = home
	cmd.Env = append(os.Environ(), "TERM=dumb", "LUNAR_RESOLVING_ENVIRONMENT=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}

	// Use our own pipe so Wait can reap the shell without waiting for EOF
	// from background jobs that inherited stdout.
	reader, writer, err := os.Pipe()
	if err != nil {
		return "", "could not read login shell output"
	}
	defer reader.Close()
	defer writer.Close()
	deadline, _ := ctx.Deadline()
	if err := reader.SetReadDeadline(deadline); err != nil {
		return "", "could not limit login shell output wait"
	}
	cmd.Stdout = writer
	if err := cmd.Start(); err != nil {
		return "", "could not start login shell"
	}
	writer.Close()
	path, readErr := readShellPath(reader, start, end)
	reader.Close()
	if readErr != nil {
		// Kill before Wait can reap the leader, including if only its
		// background jobs were still holding the pipe open at the deadline.
		_ = cmd.Cancel()
	}
	waitErr := cmd.Wait()
	if errors.Is(readErr, os.ErrDeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "", "login shell timed out"
	}
	if readErr != nil {
		return "", "login shell did not return a complete PATH"
	}
	if waitErr != nil {
		return "", "login shell did not exit successfully"
	}
	return path, ""
}

func readShellPath(reader io.Reader, start, end string) (string, error) {
	const outputLimit = 1 << 20
	lines := bufio.NewReader(io.LimitReader(reader, outputLimit))
	var path strings.Builder
	started := false
	for {
		line, err := lines.ReadString('\n')
		if err != nil {
			return "", err
		}
		if !started {
			started = line == start+"\n"
			continue
		}
		if line == end+"\n" {
			value := strings.TrimSuffix(path.String(), "\n")
			if path.Len() == 0 || strings.ContainsRune(value, 0) {
				return "", errors.New("invalid shell path")
			}
			return value, nil
		}
		path.WriteString(line)
	}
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
