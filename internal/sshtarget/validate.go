package sshtarget

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ErrInvalid is wrapped by every validation error, so a caller can treat them
// alike. The more specific errors below say what is wrong.
var ErrInvalid = errors.New("invalid SSH target")

var (
	ErrEmpty       = fmt.Errorf("%w: empty", ErrInvalid)
	ErrTooLong     = fmt.Errorf("%w: too long", ErrInvalid)
	ErrEncoding    = fmt.Errorf("%w: not valid UTF-8", ErrInvalid)
	ErrControl     = fmt.Errorf("%w: control or invisible character", ErrInvalid)
	ErrWhitespace  = fmt.Errorf("%w: whitespace in destination", ErrInvalid)
	ErrFlag        = fmt.Errorf("%w: looks like a command-line option", ErrInvalid)
	ErrShellSyntax = fmt.Errorf("%w: shell or SSH syntax in destination", ErrInvalid)
	ErrMalformed   = fmt.Errorf("%w: not an alias, hostname or user@hostname", ErrInvalid)
	ErrOtherHome   = fmt.Errorf("%w: ~user directories are not supported", ErrInvalid)
)

const (
	// MaxDestinationBytes bounds a destination; hostnames are at most 253.
	MaxDestinationBytes = 255
	// MaxDirBytes and MaxDirElementBytes are Linux's PATH_MAX and NAME_MAX.
	MaxDirBytes        = 4095
	MaxDirElementBytes = 255
)

// destinationForbidden are characters that a shell, ssh's own syntax (ports,
// URIs, % tokens, jump lists) or glob matching would interpret. A destination
// is an alias, a hostname, an IP address or user@hostname, and needs none of
// them; ":" stays allowed for IPv6 addresses.
const destinationForbidden = "`~!#$%^&*()=+[]{}\\|;'\"<>,?/"

// ValidateDestination checks what the user typed as an SSH destination: an
// alias from their configuration, a hostname or user@hostname. It decides
// nothing about where the destination leads; system OpenSSH does that.
func ValidateDestination(s string) error {
	if err := checkText(s, MaxDestinationBytes); err != nil {
		return err
	}
	for _, r := range s {
		if unicode.IsSpace(r) {
			return ErrWhitespace
		}
	}
	if strings.HasPrefix(s, "-") {
		return ErrFlag
	}
	if strings.ContainsAny(s, destinationForbidden) {
		return ErrShellSyntax
	}
	user, host, hasUser := strings.Cut(s, "@")
	if !hasUser {
		host = s
	} else if user == "" || strings.Contains(host, "@") {
		return ErrMalformed
	}
	if host == "" {
		return ErrMalformed
	}
	// ssh would read "user@-o..." as a host, but nothing good starts that way.
	if strings.HasPrefix(host, "-") {
		return ErrFlag
	}
	return nil
}

// DirBase says what a Dir is relative to.
type DirBase string

const (
	// Root means an absolute path.
	Root DirBase = "/"
	// Home means a path under the remote user's home directory.
	Home DirBase = "~"
)

// Dir is a remote working directory, as data: it is never handed to a shell
// or expanded, and the remote side resolves and checks it.
type Dir struct {
	Base DirBase `json:"base"`
	// Rel is the slash-separated path below Base, without a leading or
	// trailing slash and without empty or "." elements; "" is Base itself.
	// ".." stays as typed: only the remote can resolve it through links.
	Rel string `json:"rel"`
}

// String is the canonical spelling: "/a/b", "~" or "~/a/b".
func (d Dir) String() string {
	if d.Rel == "" {
		return string(d.Base)
	}
	if d.Base == Root {
		return "/" + d.Rel
	}
	return "~/" + d.Rel
}

// ParseDir checks a remote directory as typed. It takes an absolute path, "~"
// or "~/rel", or a plain relative path, which is under the remote home.
// Spaces and any other printable characters are part of the name. Nothing is
// expanded: "$HOME" is a directory named "$HOME".
func ParseDir(s string) (Dir, error) {
	if err := checkText(s, MaxDirBytes); err != nil {
		return Dir{}, err
	}
	var d Dir
	switch {
	case strings.HasPrefix(s, "/"):
		d.Base, s = Root, s[1:]
	case s == "~" || strings.HasPrefix(s, "~/"):
		d.Base, s = Home, strings.TrimPrefix(s[1:], "/")
	case strings.HasPrefix(s, "~"):
		return Dir{}, ErrOtherHome
	default:
		d.Base = Home
	}
	var elems []string
	for _, e := range strings.Split(s, "/") {
		if e == "" || e == "." {
			continue
		}
		if len(e) > MaxDirElementBytes {
			return Dir{}, ErrTooLong
		}
		elems = append(elems, e)
	}
	d.Rel = strings.Join(elems, "/")
	return d, nil
}

// checkText refuses empty, overlong, badly encoded text and text with control
// or invisible formatting characters, which could hide what is really there.
func checkText(s string, limit int) error {
	switch {
	case s == "":
		return ErrEmpty
	case len(s) > limit:
		return ErrTooLong
	case !utf8.ValidString(s):
		return ErrEncoding
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == unicode.ReplacementChar ||
			r == '\u2028' || r == '\u2029' || (!unicode.IsPrint(r) && !unicode.IsSpace(r)) {
			return ErrControl
		}
	}
	return nil
}
