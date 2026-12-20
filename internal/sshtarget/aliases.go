// Package sshtarget suggests SSH host aliases from the local user's OpenSSH
// configuration and validates the destination and remote directory a user
// types for an SSH target.
//
// Everything here is local and read-only: no network I/O, no command from the
// configuration is run, and no file is written. System OpenSSH stays
// authoritative for what a destination resolves to; the aliases are only
// suggestions, and the only thing that leaves this package is the alias names
// themselves, never configuration bodies, keys or other values.
package sshtarget

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Limits on what one read of the configuration may consume. They are far
// beyond any hand-written configuration and only bound a hostile or
// accidental one.
const (
	// MaxDepth is how deep Include may nest, as in OpenSSH.
	MaxDepth = 16
	// MaxFiles bounds the configuration files read in all.
	MaxFiles = 256
	// MaxFileBytes bounds one file; a larger one is read only that far.
	MaxFileBytes = 1 << 20
	// MaxTotalBytes bounds all files together.
	MaxTotalBytes = 8 << 20
	// MaxLineBytes bounds one line; a longer one is skipped.
	MaxLineBytes = 16 << 10
	// MaxAliases bounds the suggestions returned.
	MaxAliases = 1024
	// maxGlobMatches bounds what one Include pattern may expand to.
	maxGlobMatches = 256
)

// Aliases reads home/.ssh/config, and every file it includes, and returns the
// literal Host aliases in the order they first appear, without duplicates.
// Patterns with wildcards, negated patterns and Match conditions are not
// aliases. A missing, unreadable or malformed file contributes nothing and is
// not an error: suggestions are best effort.
func Aliases(home string) []string {
	if home == "" || !filepath.IsAbs(home) {
		return []string{}
	}
	r := &reader{
		home:   home,
		sshDir: filepath.Join(home, ".ssh"),
		seen:   map[string]bool{},
		known:  map[string]bool{},
		out:    []string{},
	}
	r.file(filepath.Join(r.sshDir, "config"), 0, nil)
	return r.out
}

type reader struct {
	home, sshDir string
	files        int
	bytes        int64
	seen         map[string]bool // files already read, by resolved path
	known        map[string]bool
	out          []string
}

func (r *reader) full() bool {
	return len(r.out) >= MaxAliases || r.files >= MaxFiles || r.bytes >= MaxTotalBytes
}

// file reads one configuration file. stack holds the resolved paths of the
// files including it, so that a cycle stops instead of recursing.
func (r *reader) file(path string, depth int, stack []string) {
	if depth > MaxDepth || r.full() {
		return
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || slices.Contains(stack, resolved) || r.seen[resolved] {
		return
	}
	data, ok := r.read(resolved)
	if !ok {
		return
	}
	r.seen[resolved] = true
	stack = append(stack, resolved)
	for line := range lines(data) {
		if r.full() {
			return
		}
		keyword, args := parseLine(line)
		switch strings.ToLower(keyword) {
		case "host":
			for _, pattern := range args {
				r.add(pattern)
			}
		case "include":
			for _, arg := range args {
				for _, match := range r.expand(arg) {
					r.file(match, depth+1, stack)
				}
			}
		}
	}
}

// read returns at most MaxFileBytes of a regular file. Anything else, such as
// a directory or a named pipe, which would block, is skipped.
func (r *reader) read(path string) ([]byte, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	f, err := openNoBlock(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	// Checked again on what was opened, in case the path changed meanwhile.
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	limit := min(int64(MaxFileBytes), MaxTotalBytes-r.bytes)
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, false
	}
	r.files++
	r.bytes += int64(len(data))
	return data, true
}

func (r *reader) add(pattern string) {
	if !isAlias(pattern) || r.known[pattern] {
		return
	}
	r.known[pattern] = true
	r.out = append(r.out, pattern)
}

// isAlias reports whether a Host pattern names one host literally and is a
// destination Lunar would accept.
func isAlias(pattern string) bool {
	if strings.ContainsAny(pattern, "*?!") {
		return false
	}
	return ValidateDestination(pattern) == nil
}

// expand turns an Include argument into the files it names, in the sorted
// order glob(3) gives OpenSSH. A path that is not absolute is relative to
// ~/.ssh, whichever file includes it.
func (r *reader) expand(arg string) []string {
	switch {
	case arg == "~":
		arg = r.home
	case strings.HasPrefix(arg, "~/"):
		arg = filepath.Join(r.home, arg[2:])
	case strings.HasPrefix(arg, "~"):
		return nil // another user's home is not followed
	case !filepath.IsAbs(arg):
		arg = filepath.Join(r.sshDir, arg)
	}
	matches, err := filepath.Glob(arg)
	if err != nil {
		return nil
	}
	// Like glob(3), a wildcard does not match a leading dot.
	if hasMeta(arg) {
		matches = slices.DeleteFunc(matches, func(m string) bool {
			return hiddenByGlob(arg, m)
		})
	}
	if len(matches) > maxGlobMatches {
		matches = matches[:maxGlobMatches]
	}
	return matches
}

func hasMeta(s string) bool { return strings.ContainsAny(s, `*?[\`) }

// hiddenByGlob reports whether match has a name starting with a dot where the
// pattern's element at the same place did not ask for one.
func hiddenByGlob(pattern, match string) bool {
	ps := strings.Split(filepath.ToSlash(pattern), "/")
	ms := strings.Split(filepath.ToSlash(match), "/")
	if len(ps) != len(ms) {
		return false
	}
	for i := range ps {
		if strings.HasPrefix(ms[i], ".") && !strings.HasPrefix(ps[i], ".") && hasMeta(ps[i]) {
			return true
		}
	}
	return false
}

// lines yields each line, without its ending, skipping overlong ones.
func lines(data []byte) func(func(string) bool) {
	return func(yield func(string) bool) {
		for len(data) > 0 {
			line := data
			if i := bytes.IndexByte(data, '\n'); i >= 0 {
				line, data = data[:i], data[i+1:]
			} else {
				data = nil
			}
			if len(line) > MaxLineBytes {
				continue
			}
			if !yield(strings.TrimSuffix(string(line), "\r")) {
				return
			}
		}
	}
}

// parseLine splits a configuration line into its keyword and arguments the way
// OpenSSH does: the keyword ends at whitespace or a single "=", arguments are
// separated by whitespace, may be quoted with double or single quotes, take
// backslash escapes, and an unquoted "#" starting an argument begins a comment.
func parseLine(line string) (string, []string) {
	s := strings.TrimLeft(line, " \t\f\v")
	if s == "" || s[0] == '#' {
		return "", nil
	}
	end := strings.IndexAny(s, " \t\f\v=")
	if end < 0 {
		return s, nil
	}
	keyword, rest := s[:end], strings.TrimLeft(s[end:], " \t\f\v")
	if strings.HasPrefix(rest, "=") {
		rest = rest[1:]
	}
	args, ok := splitArgs(rest)
	if !ok {
		return "", nil // unbalanced quotes: OpenSSH refuses the line
	}
	return keyword, args
}

func splitArgs(s string) ([]string, bool) {
	var args []string
	i := 0
	for {
		for i < len(s) && strings.IndexByte(" \t\f\v", s[i]) >= 0 {
			i++
		}
		if i >= len(s) || s[i] == '#' {
			return args, true
		}
		var arg strings.Builder
		var quote byte
		for ; i < len(s); i++ {
			c := s[i]
			if quote == 0 && strings.IndexByte(" \t\f\v", c) >= 0 {
				break
			}
			switch {
			case c == '\\' && i+1 < len(s) && (s[i+1] == '\\' || s[i+1] == '"' || s[i+1] == '\'' || s[i+1] == ' ' || s[i+1] == '\t' || (quote == 0 && s[i+1] == '#')):
				i++
				arg.WriteByte(s[i])
			case quote != 0 && c == quote:
				quote = 0
			case quote == 0 && (c == '"' || c == '\''):
				quote = c
			default:
				arg.WriteByte(c)
			}
		}
		if quote != 0 {
			return nil, false
		}
		args = append(args, arg.String())
	}
}

// home is a seam for the server: the Lunar server user's home directory.
func home() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return h
}

// UserAliases is Aliases for the user running this process.
func UserAliases() []string { return Aliases(home()) }
