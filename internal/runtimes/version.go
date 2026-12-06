package runtimes

import (
	"regexp"
	"strconv"
	"strings"
)

// semver is a parsed semantic version. Build metadata is ignored.
type semver struct {
	major, minor, patch uint64
	pre                 []string
}

const (
	numIdent   = `(0|[1-9]\d*)`
	preIdent   = `(?:0|[1-9]\d*|\d*[A-Za-z-][0-9A-Za-z-]*)`
	buildIdent = `[0-9A-Za-z-]+`
)

// semverStrict matches one whole token as SemVer 2.0.0, with an optional
// leading "v" wrapper.
var semverStrict = regexp.MustCompile(`^v?` + numIdent + `\.` + numIdent + `\.` + numIdent +
	`(?:-(` + preIdent + `(?:\.` + preIdent + `)*))?(?:\+` + buildIdent + `(?:\.` + buildIdent + `)*)?$`)

// versionLike marks a token that is clearly meant to be a version, so a
// malformed one is rejected instead of skipped.
var versionLike = regexp.MustCompile(`^v?\d`)

// parseVersion finds the version token in a --version output, accepting
// wrappers such as "codex-cli 0.174.0" or "2.1.337 (Claude Code)". The
// first version-like token must be entirely valid SemVer; otherwise the
// output is unreadable.
func parseVersion(out string) (semver, bool) {
	var tok string
	for _, f := range strings.Fields(out) {
		if versionLike.MatchString(f) {
			tok = f
			break
		}
	}
	m := semverStrict.FindStringSubmatch(tok)
	if m == nil {
		return semver{}, false
	}
	var v semver
	for i, dst := range []*uint64{&v.major, &v.minor, &v.patch} {
		n, err := strconv.ParseUint(m[i+1], 10, 64)
		if err != nil {
			return semver{}, false
		}
		*dst = n
	}
	if m[4] != "" {
		v.pre = strings.Split(m[4], ".")
	}
	return v, true
}

func mustVersion(s string) semver {
	v, ok := parseVersion(s)
	if !ok {
		panic("runtimes: bad version " + s)
	}
	return v
}

func (v semver) String() string {
	s := strconv.FormatUint(v.major, 10) + "." + strconv.FormatUint(v.minor, 10) + "." + strconv.FormatUint(v.patch, 10)
	if len(v.pre) > 0 {
		s += "-" + strings.Join(v.pre, ".")
	}
	return s
}

// compare orders versions by semver precedence: a prerelease sorts before its
// release.
func (v semver) compare(o semver) int {
	for _, p := range [][2]uint64{{v.major, o.major}, {v.minor, o.minor}, {v.patch, o.patch}} {
		if p[0] != p[1] {
			if p[0] < p[1] {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(v.pre) == 0 && len(o.pre) == 0:
		return 0
	case len(v.pre) == 0:
		return 1
	case len(o.pre) == 0:
		return -1
	}
	for i := 0; i < len(v.pre) && i < len(o.pre); i++ {
		if c := comparePre(v.pre[i], o.pre[i]); c != 0 {
			return c
		}
	}
	switch {
	case len(v.pre) < len(o.pre):
		return -1
	case len(v.pre) > len(o.pre):
		return 1
	}
	return 0
}

func comparePre(a, b string) int {
	an, aerr := strconv.ParseUint(a, 10, 64)
	bn, berr := strconv.ParseUint(b, 10, 64)
	switch {
	case aerr == nil && berr == nil:
		if an < bn {
			return -1
		} else if an > bn {
			return 1
		}
		return 0
	case aerr == nil:
		return -1
	case berr == nil:
		return 1
	}
	return strings.Compare(a, b)
}
