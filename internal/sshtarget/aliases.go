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
	// maxGlobEntries bounds the directory entries and paths that expanding
	// every Include in all may look at.
	maxGlobEntries = 4096
)

// limits are the bounds of one read; tests shrink them.
type limits struct {
	depth, files, aliases, globMatches int
	fileBytes, totalBytes, globEntries int64
}

var defaultLimits = limits{
	depth:       MaxDepth,
	files:       MaxFiles,
	aliases:     MaxAliases,
	globMatches: maxGlobMatches,
	fileBytes:   MaxFileBytes,
	totalBytes:  MaxTotalBytes,
	globEntries: maxGlobEntries,
}

// Aliases reads home/.ssh/config, and every file it includes, and returns the
// literal Host aliases in the order they first appear, without duplicates.
// Patterns with wildcards, negated patterns and Match conditions are not
// aliases. A missing, unreadable or malformed file contributes nothing and is
// not an error: suggestions are best effort.
func Aliases(home string) []string { return aliases(home, defaultLimits) }

func aliases(home string, lim limits) []string {
	if home == "" || !filepath.IsAbs(home) {
		return []string{}
	}
	r := &reader{
		lim:    lim,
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
	lim          limits
	home, sshDir string
	files        int
	bytes        int64
	globEntries  int64           // directory entries and paths looked at by Include
	seen         map[string]bool // files already read, by resolved path
	known        map[string]bool
	out          []string
}

// full reports whether there is no room for more aliases.
func (r *reader) full() bool { return len(r.out) >= r.lim.aliases }

// noMoreFiles reports whether no other file may be read: either no alias it
// holds could be kept, or the file or byte budget is spent. A file already
// read is still parsed to its end.
func (r *reader) noMoreFiles() bool {
	return r.full() || r.files >= r.lim.files || r.bytes >= r.lim.totalBytes
}

// globFull reports whether Include expansion has used its whole budget.
func (r *reader) globFull() bool { return r.globEntries >= r.lim.globEntries }

// file reads one configuration file. stack holds the resolved paths of the
// files including it, so that a cycle stops instead of recursing.
func (r *reader) file(path string, depth int, stack []string) {
	if depth > r.lim.depth || r.noMoreFiles() {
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
				if !r.add(pattern) {
					return
				}
			}
		case "include":
			for _, arg := range args {
				// Nothing more could be read: do not even expand the rest.
				if depth+1 > r.lim.depth || r.noMoreFiles() || r.globFull() {
					break
				}
				for _, match := range r.expand(arg) {
					if r.noMoreFiles() {
						break
					}
					r.file(match, depth+1, stack)
				}
			}
		}
	}
}

// read returns at most MaxFileBytes of a regular file, and no more than what
// is left of MaxTotalBytes. When the file is longer than that, its last,
// partial line is dropped, so that a cut never invents a shorter Host alias
// or Include argument; a complete file's last line counts even without a
// newline. Anything other than a regular file, such as a directory or a named
// pipe, which would block, is skipped.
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
	limit := min(r.lim.fileBytes, r.lim.totalBytes-r.bytes)
	if limit <= 0 {
		return nil, false
	}
	// One byte more than the limit tells a cut file from one that fits.
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, false
	}
	if int64(len(data)) > limit {
		data = data[:limit]
		r.bytes += limit
		if i := bytes.LastIndexByte(data, '\n'); i >= 0 {
			data = data[:i+1]
		} else {
			data = nil
		}
	} else {
		r.bytes += int64(len(data))
	}
	r.files++
	return data, true
}

// add records pattern if it is a new alias, and reports whether there is room
// for more.
func (r *reader) add(pattern string) bool {
	if len(r.out) >= r.lim.aliases {
		return false
	}
	if isAlias(pattern) && !r.known[pattern] {
		r.known[pattern] = true
		r.out = append(r.out, pattern)
	}
	return len(r.out) < r.lim.aliases
}

// isAlias reports whether a Host pattern names one host literally and is a
// destination Lunar would accept. A Host pattern is matched against the host
// name alone, so one with "@" never matches: picked as a destination it would
// instead mean a user at another host, outside that Host block.
func isAlias(pattern string) bool {
	if strings.ContainsAny(pattern, "*?!@") {
		return false
	}
	return ValidateDestination(pattern) == nil
}

// expand turns an Include argument into the files it names, in the sorted
// order glob(3) gives OpenSSH. A path that is not absolute is relative to
// ~/.ssh, whichever file includes it. Paths are joined as written, never
// cleaned: ".." is left for the system to apply after any symlink before it,
// as OpenSSH does.
func (r *reader) expand(arg string) []string {
	switch {
	case arg == "~":
		arg = r.home
	case strings.HasPrefix(arg, "~/"):
		arg = joinRaw(r.home, arg[2:])
	case strings.HasPrefix(arg, "~"):
		return nil // another user's home is not followed
	case !filepath.IsAbs(arg):
		arg = joinRaw(r.sshDir, arg)
	}
	return r.glob(arg)
}

// joinRaw joins dir and name with one separator and, unlike filepath.Join,
// does not clean the result, so that "link/.." still goes through link.
func joinRaw(dir, name string) string {
	if dir == "" || strings.HasSuffix(dir, string(filepath.Separator)) {
		return dir + name
	}
	return dir + string(filepath.Separator) + name
}

// glob is filepath.Glob within the reader's budgets: it stops once the
// pattern has maxGlobMatches matches, or once all Include expansion has looked
// at maxGlobEntries directory entries and paths, instead of listing whatever
// tree it is pointed at. Like glob(3), a wildcard does not match a leading
// dot, and "[!...]" negates a bracket expression. Results are in sorted order.
func (r *reader) glob(pattern string) []string {
	pattern = globToMatch(pattern)
	if _, err := filepath.Match(pattern, ""); err != nil {
		return nil
	}
	var out []string
	r.globInto(pattern, &out)
	return out
}

func (r *reader) globInto(pattern string, out *[]string) {
	if !hasMeta(pattern) {
		if r.charge(1) {
			if _, err := os.Lstat(pattern); err == nil {
				*out = append(*out, pattern)
			}
		}
		return
	}
	dir, file := filepath.Split(pattern)
	dir = cleanGlobPath(dir)
	if !hasMeta(dir[len(filepath.VolumeName(dir)):]) {
		r.globDir(dir, file, out)
		return
	}
	// The directories are expanded first, each to its own budgeted list.
	var dirs []string
	r.globInto(dir, &dirs)
	for _, d := range dirs {
		if len(*out) >= r.lim.globMatches || r.globFull() {
			return
		}
		r.globDir(d, file, out)
	}
}

// globDir appends the names in dir matching pattern, in sorted order. A
// directory with more entries than the budget has left is abandoned whole, so
// that what is returned does not depend on the order the system lists them.
// A literal name, such as ".." after a wildcard directory, is looked up
// rather than listed, as glob(3) does.
func (r *reader) globDir(dir, pattern string, out *[]string) {
	if !hasMeta(pattern) {
		if path := joinRaw(dir, pattern); r.charge(1) {
			if _, err := os.Lstat(path); err == nil {
				*out = append(*out, path)
			}
		}
		return
	}
	left := r.lim.globEntries - r.globEntries
	if left <= 0 {
		return
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		r.charge(1)
		return
	}
	f, err := os.Open(dir)
	if err != nil {
		r.charge(1)
		return
	}
	defer f.Close()
	names, err := f.Readdirnames(int(min(left+1, 1<<30)))
	if len(names) == 0 && err != nil && err != io.EOF {
		r.charge(1)
		return
	}
	if int64(len(names)) > left {
		r.globEntries = r.lim.globEntries
		return
	}
	r.charge(int64(max(len(names), 1)))
	slices.Sort(names)
	for _, name := range names {
		if len(*out) >= r.lim.globMatches {
			return
		}
		if strings.HasPrefix(name, ".") && !strings.HasPrefix(pattern, ".") {
			continue
		}
		if ok, _ := filepath.Match(pattern, name); ok {
			*out = append(*out, joinRaw(dir, name))
		}
	}
}

// charge spends n of the glob budget and reports whether any was left.
func (r *reader) charge(n int64) bool {
	if r.globFull() {
		return false
	}
	r.globEntries += n
	return true
}

// cleanGlobPath is filepath.Glob's: a directory from filepath.Split without
// its trailing separator.
func cleanGlobPath(path string) string {
	vol := filepath.VolumeName(path)
	switch rest := path[len(vol):]; rest {
	case "":
		return path + "."
	case string(filepath.Separator):
		return path
	default:
		return path[:len(path)-1]
	}
}

// globToMatch rewrites the glob(3) negated bracket expression "[!...]" as
// the "[^...]" filepath.Match understands. Escaped characters are kept as
// they are, and a "!" anywhere else in a bracket expression stays literal.
func globToMatch(pattern string) string {
	var b strings.Builder
	inClass := false
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch {
		case c == '\\' && i+1 < len(pattern):
			b.WriteByte(c)
			i++
			c = pattern[i]
		case !inClass && c == '[':
			inClass = true
			b.WriteByte(c)
			if i+1 < len(pattern) && pattern[i+1] == '!' {
				b.WriteByte('^')
				i++
			}
			// A "]" right after the opening bracket is a member, as in glob(3).
			if i+1 < len(pattern) && pattern[i+1] == ']' {
				b.WriteString(`\]`)
				i++
			}
			continue
		case inClass && c == ']':
			inClass = false
		}
		b.WriteByte(c)
	}
	return b.String()
}

func hasMeta(s string) bool { return strings.ContainsAny(s, `*?[\`) }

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
