package sshtarget

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateDestination(t *testing.T) {
	for _, ok := range []string{
		"box", "build-01", "host.example.com", "user@host.example.com", "deploy_bot@10.0.0.5",
		"lunar-lab-main", "dev@build.example.com", // SSH guide examples
		"::1", "user@fe80::1", "bücher.example", "ユーザー@ホスト", "a",
		strings.Repeat("a", MaxDestinationBytes),
	} {
		if err := ValidateDestination(ok); err != nil {
			t.Errorf("ValidateDestination(%q) = %v, want nil", ok, err)
		}
	}
	for _, c := range []struct {
		in   string
		want error
	}{
		{"", ErrEmpty},
		{strings.Repeat("a", MaxDestinationBytes+1), ErrTooLong},
		{"bad\xffhost", ErrEncoding},
		{"host\x00", ErrControl},
		{"host\nother", ErrControl},
		{"host\x1b[2J", ErrControl},
		{"ho\u202est", ErrControl}, // right-to-left override
		{"ho\u200bst", ErrControl}, // zero-width space
		{"my host", ErrWhitespace},
		{"host\u00a0x", ErrWhitespace},
		{"host\t", ErrControl},
		{"-oProxyCommand=sh", ErrFlag},
		{"-p", ErrFlag},
		{"user@-oProxyCommand", ErrFlag},
		{"host;id", ErrShellSyntax},
		{"$(id)", ErrShellSyntax},
		{"`id`", ErrShellSyntax},
		{"a|b", ErrShellSyntax},
		{"a&b", ErrShellSyntax},
		{"a>b", ErrShellSyntax},
		{"~/x", ErrShellSyntax},
		{"ssh://host", ErrShellSyntax},
		{"host:22/path", ErrShellSyntax},
		{"host*", ErrShellSyntax},
		{"!host", ErrShellSyntax},
		{"h%h", ErrShellSyntax},
		{"a,b", ErrShellSyntax},
		{"'host'", ErrShellSyntax},
		{"@host", ErrMalformed},
		{"user@", ErrMalformed},
		{"a@b@c", ErrMalformed},
	} {
		err := ValidateDestination(c.in)
		if !errors.Is(err, c.want) || !errors.Is(err, ErrInvalid) {
			t.Errorf("ValidateDestination(%q) = %v, want %v", c.in, err, c.want)
		}
	}
}

func TestParseDir(t *testing.T) {
	for _, c := range []struct {
		in, want string
		base     DirBase
	}{
		{"/", "/", Root},
		{"/srv/app", "/srv/app", Root},
		{"~/work/beta folder", "~/work/beta folder", Home},
		{"work/alpha", "~/work/alpha", Home},
		{"//srv//app/./", "/srv/app", Root},
		{"/srv/../etc", "/srv/../etc", Root},
		{"~", "~", Home},
		{"~/", "~", Home},
		{"~/code/my project", "~/code/my project", Home},
		{"code/my project", "~/code/my project", Home},
		{"./code", "~/code", Home},
		{".", "~", Home},
		{"../shared", "~/../shared", Home},
		{"$HOME/x", "~/$HOME/x", Home},
		{"projets/été 2026", "~/projets/été 2026", Home},
		{" leading and trailing ", "~/ leading and trailing ", Home},
		{"-rf", "~/-rf", Home},
		{"a;b `c` $(d)", "~/a;b `c` $(d)", Home},
		{"/x/~/y", "/x/~/y", Root},
	} {
		d, err := ParseDir(c.in)
		if err != nil || d.String() != c.want || d.Base != c.base {
			t.Errorf("ParseDir(%q) = %+v %q, %v; want %q", c.in, d, d.String(), err, c.want)
		}
	}
	for _, c := range []struct {
		in   string
		want error
	}{
		{"", ErrEmpty},
		{"~root/x", ErrOtherHome},
		{"~other", ErrOtherHome},
		{"a\x00b", ErrControl},
		{"a\nb", ErrControl},
		{"a\tb", ErrControl},
		{"a\u202eb", ErrControl},
		{"bad\xff", ErrEncoding},
		{"/" + strings.Repeat("a", MaxDirElementBytes+1), ErrTooLong},
		{"/" + strings.Repeat("a/", MaxDirBytes/2+1), ErrTooLong},
	} {
		_, err := ParseDir(c.in)
		if !errors.Is(err, c.want) || !errors.Is(err, ErrInvalid) {
			t.Errorf("ParseDir(%q) = %v, want %v", c.in, err, c.want)
		}
	}
}
