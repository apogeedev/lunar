package sshtarget

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// tree writes files under a fresh home and returns the home.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	home := t.TempDir()
	for name, body := range files {
		path := filepath.Join(home, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home
}

func expect(t *testing.T, home string, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	got := Aliases(home)
	if !slices.Equal(got, want) {
		t.Errorf("Aliases = %q, want %q", got, want)
	}
}

func TestAliasesAbsentConfig(t *testing.T) {
	expect(t, t.TempDir())
	expect(t, "")
	expect(t, "relative/home")
	if got := Aliases(filepath.Join(t.TempDir(), "missing")); got == nil {
		t.Error("Aliases returned nil, want an empty list")
	}
}

func TestAliasesLiteralOnlyInOrder(t *testing.T) {
	home := tree(t, map[string]string{".ssh/config": `
# A comment: Host commented
Host alpha beta
    HostName 10.0.0.1
    User someone
    IdentityFile ~/.ssh/secret_key
    ProxyCommand ssh -W %h:%p jump

Host *.example.com *
    User wild
Host gamma !delta ep?ilon
Host alpha
Match host zeta exec "touch /tmp/pwned"
    User matched
  host=eta
HOST	theta # trailing comment
Host "quoted name" "iota" 'kappa'
Host lambda\ mu
Host -oProxyCommand=x user@good bad;rm $(x)
Host xn--bcher-kva.example bücher.example
`})
	expect(t, home, "alpha", "beta", "gamma", "eta", "theta", "iota", "kappa", "xn--bcher-kva.example", "bücher.example")
}

func TestAliasesNeverExposeConfigValues(t *testing.T) {
	home := tree(t, map[string]string{".ssh/config": "Host box\n  HostName secret-host.internal\n  IdentityFile ~/.ssh/id_secret\n  User secret-user\n"})
	got := strings.Join(Aliases(home), " ")
	for _, s := range []string{"secret", "id_", "internal"} {
		if strings.Contains(got, s) {
			t.Errorf("aliases %q expose %q", got, s)
		}
	}
}

func TestAliasesWildcardOnly(t *testing.T) {
	home := tree(t, map[string]string{".ssh/config": "Host *\n  ServerAliveInterval 30\nHost *.lan ?? !x\nMatch all\n"})
	expect(t, home)
}

func TestAliasesIncludes(t *testing.T) {
	home := tree(t, map[string]string{
		".ssh/config": `Host first
Include config.d/*
Include ~/elsewhere/extra.conf /nonexistent/file ~other/conf
Host last
`,
		".ssh/config.d/10-work":       "Host work\nInclude nested/inner.conf\n",
		".ssh/config.d/20-home":       "Host home-box first\n",
		".ssh/config.d/.hidden":       "Host hidden\n",
		".ssh/config.d/subdir/x.conf": "Host not-a-file-match\n",
		// Relative to ~/.ssh, not to the including file's folder.
		".ssh/nested/inner.conf":          "Host inner\n",
		".ssh/config.d/nested/inner.conf": "Host wrong-base\n",
		"elsewhere/extra.conf":            "Host extra\n",
	})
	expect(t, home, "first", "work", "inner", "home-box", "extra", "last")
}

func TestAliasesIncludeGlobInSubdirectory(t *testing.T) {
	home := tree(t, map[string]string{
		".ssh/config":         "Include hosts/*/config\n",
		".ssh/hosts/a/config": "Host a\n",
		".ssh/hosts/b/config": "Host b\n",
	})
	expect(t, home, "a", "b")
}

func TestAliasesCycles(t *testing.T) {
	home := tree(t, map[string]string{
		".ssh/config": "Host top\nInclude config\nInclude a\n",
		".ssh/a":      "Host a\nInclude b\n",
		".ssh/b":      "Host b\nInclude a\nInclude config\nInclude *\n",
	})
	expect(t, home, "top", "a", "b")

	// A link to the configuration is the same file.
	if err := os.Symlink(filepath.Join(home, ".ssh/config"), filepath.Join(home, ".ssh/link")); err != nil {
		t.Fatal(err)
	}
	expect(t, home, "top", "a", "b")
}

func TestAliasesDepthBound(t *testing.T) {
	files := map[string]string{".ssh/config": "Include d0\n"}
	for i := range 40 {
		files[fmt.Sprintf(".ssh/d%d", i)] = fmt.Sprintf("Host h%d\nInclude d%d\n", i, i+1)
	}
	got := Aliases(tree(t, files))
	if len(got) != MaxDepth {
		t.Errorf("depth: got %d aliases, want %d", len(got), MaxDepth)
	}
}

func TestAliasesSizeBounds(t *testing.T) {
	var many strings.Builder
	for i := range MaxAliases + 50 {
		fmt.Fprintf(&many, "Host h%d\n", i)
	}
	if got := Aliases(tree(t, map[string]string{".ssh/config": many.String()})); len(got) != MaxAliases {
		t.Errorf("got %d aliases, want %d", len(got), MaxAliases)
	}

	long := "Host " + strings.Repeat("x", MaxLineBytes) + "\nHost after-long\n"
	expect(t, tree(t, map[string]string{".ssh/config": long}), "after-long")

	// Past MaxFileBytes a file is not read.
	big := "Host early\n" + strings.Repeat("#\n", MaxFileBytes/2) + "Host late\n"
	expect(t, tree(t, map[string]string{".ssh/config": big}), "early")

	// A host name too long for a destination is not suggested.
	expect(t, tree(t, map[string]string{".ssh/config": "Host " + strings.Repeat("a", MaxDestinationBytes+1) + " ok\n"}), "ok")
}

func TestAliasesInaccessible(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permissions are not enforced")
	}
	home := tree(t, map[string]string{
		".ssh/config":  "Host a\nInclude locked locked-dir/* dir\nHost b\n",
		".ssh/locked":  "Host hidden\n",
		".ssh/dir/x":   "Host in-dir\n",
		".ssh/other/y": "Host y\n",
	})
	if err := os.Chmod(filepath.Join(home, ".ssh/locked"), 0); err != nil {
		t.Fatal(err)
	}
	expect(t, home, "a", "b")

	if err := os.Chmod(filepath.Join(home, ".ssh/config"), 0); err != nil {
		t.Fatal(err)
	}
	expect(t, home)
}

func TestAliasesNamedPipeDoesNotBlock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no named pipes")
	}
	home := tree(t, map[string]string{".ssh/config": "Host a\nInclude fifo\nHost b\n"})
	if err := syscall.Mkfifo(filepath.Join(home, ".ssh/fifo"), 0o600); err != nil {
		t.Skip(err)
	}
	done := make(chan []string, 1)
	go func() { done <- Aliases(home) }()
	select {
	case got := <-done:
		if !slices.Equal(got, []string{"a", "b"}) {
			t.Errorf("got %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Aliases blocked on a named pipe")
	}
}

func TestAliasesUnicodeAndSpacesInPaths(t *testing.T) {
	home := tree(t, map[string]string{
		".ssh/config":                 "Include \"conf dir/*\" 'données/hôtes'\nInclude conf\\ dir2/x\n",
		".ssh/conf dir/a b":           "Host spaced\n",
		".ssh/données/hôtes":          "Host café.local\n",
		".ssh/conf dir2/x":            "Host escaped\n",
		".ssh/config.d/unused config": "Host unused\n",
	})
	expect(t, home, "spaced", "café.local", "escaped")
}

func TestParseLine(t *testing.T) {
	for _, c := range []struct {
		line    string
		keyword string
		args    []string
	}{
		{"", "", nil},
		{"   # comment", "", nil},
		{"Host a b", "Host", []string{"a", "b"}},
		{"Host=a", "Host", []string{"a"}},
		{"Host = a  b", "Host", []string{"a", "b"}},
		{"\tInclude\t\"x y\" z # c", "Include", []string{"x y", "z"}},
		{"Host a#b", "Host", []string{"a#b"}},
		{"Host 'single quoted' \"dq\"", "Host", []string{"single quoted", "dq"}},
		{"Host \"unbalanced", "", nil},
		{"Host a\\ b c", "Host", []string{"a b", "c"}},
		{"Host", "Host", nil},
	} {
		keyword, args := parseLine(c.line)
		if keyword != c.keyword || !slices.Equal(args, c.args) {
			t.Errorf("parseLine(%q) = %q %q, want %q %q", c.line, keyword, args, c.keyword, c.args)
		}
	}
}

// A Host pattern with "@" is never an alias: as a destination it means a user
// at another host, outside its Host block. Typed by hand it stays valid.
func TestAliasesSkipUserAtHostPatterns(t *testing.T) {
	home := tree(t, map[string]string{".ssh/config": "Host lab user@other\n  HostName expected.invalid\nHost @x y@\n"})
	expect(t, home, "lab")
	if err := ValidateDestination("user@other"); err != nil {
		t.Errorf("ValidateDestination(user@other) = %v, want nil", err)
	}
}

func TestAliasesCapOnOneHostLine(t *testing.T) {
	var line strings.Builder
	line.WriteString("Host")
	for i := range MaxAliases + 1 {
		fmt.Fprintf(&line, " h%d", i)
	}
	got := Aliases(tree(t, map[string]string{".ssh/config": line.String() + "\nHost after\n"}))
	if len(got) != MaxAliases || got[0] != "h0" || got[MaxAliases-1] != fmt.Sprintf("h%d", MaxAliases-1) {
		t.Errorf("got %d aliases (%q ... %q), want h0 ... h%d", len(got), got[0], got[len(got)-1], MaxAliases-1)
	}
}

func withLimits(f func(*limits)) limits {
	l := defaultLimits
	f(&l)
	return l
}

func newReader(home string, lim limits) *reader {
	return &reader{lim: lim, home: home, sshDir: filepath.Join(home, ".ssh"), seen: map[string]bool{}, known: map[string]bool{}, out: []string{}}
}

// A byte budget that ends inside a line drops that line instead of reading a
// shorter alias or Include argument from it.
func TestAliasesCutDropsPartialLastLine(t *testing.T) {
	const body = "Host keep\nHost build-east\n"
	home := tree(t, map[string]string{".ssh/config": body})
	cut := int64(strings.Index(body, "build-east") + len("build"))
	for _, lim := range []limits{
		withLimits(func(l *limits) { l.fileBytes = cut }),
		withLimits(func(l *limits) { l.totalBytes = cut }),
	} {
		if got := aliases(home, lim); !slices.Equal(got, []string{"keep"}) {
			t.Errorf("cut after %q: got %q, want [keep]", body[:cut], got)
		}
	}
	// A cut with no complete line yields nothing.
	if got := aliases(home, withLimits(func(l *limits) { l.fileBytes = 6 })); len(got) != 0 {
		t.Errorf("cut inside the first line: got %q", got)
	}

	// An Include argument cut short is not followed either.
	inc := tree(t, map[string]string{
		".ssh/config":            "Include extra.d/conf-long\n",
		".ssh/extra.d/conf":      "Host wrong\n",
		".ssh/extra.d/conf-long": "Host right\n",
	})
	if got := aliases(inc, withLimits(func(l *limits) { l.fileBytes = int64(len("Include extra.d/conf")) })); len(got) != 0 {
		t.Errorf("cut Include: got %q", got)
	}

	// At exactly the budget, a complete file's last line counts with or
	// without its newline.
	for _, body := range []string{"Host a\nHost last\n", "Host a\nHost last"} {
		home := tree(t, map[string]string{".ssh/config": body})
		n := int64(len(body))
		for _, lim := range []limits{
			withLimits(func(l *limits) { l.fileBytes = n }),
			withLimits(func(l *limits) { l.totalBytes = n }),
		} {
			if got := aliases(home, lim); !slices.Equal(got, []string{"a", "last"}) {
				t.Errorf("%q at its own size: got %q", body, got)
			}
		}
	}

	// The second file is cut by what the first left of the shared budget.
	two := tree(t, map[string]string{
		".ssh/config": "Include second\n",
		".ssh/second": "Host one\nHost build-east\n",
	})
	total := int64(len("Include second\n") + len("Host one\nHost build"))
	if got := aliases(two, withLimits(func(l *limits) { l.totalBytes = total })); !slices.Equal(got, []string{"one"}) {
		t.Errorf("shared budget cut: got %q, want [one]", got)
	}
}

// Include expansion looks at a bounded number of directory entries, keeps
// sorted order within that, and stops expanding once a budget is spent.
func TestAliasesIncludeGlobIsBounded(t *testing.T) {
	files := map[string]string{
		".ssh/config": "Include many/* many/*/x\nInclude after\nHost last\n",
		".ssh/after":  "Host after\n",
	}
	want := []string{}
	for i := range 40 {
		files[fmt.Sprintf(".ssh/many/f%02d", i)] = fmt.Sprintf("Host f%02d\n", i)
		want = append(want, fmt.Sprintf("f%02d", i))
	}
	home := tree(t, files)

	// Plenty of budget: everything, in order.
	expect(t, home, append(slices.Clone(want), "after", "last")...)

	// Matches per pattern are capped, in sorted order.
	got := aliases(home, withLimits(func(l *limits) { l.globMatches = 5 }))
	if !slices.Equal(got, append(slices.Clone(want[:5]), "after", "last")) {
		t.Errorf("globMatches=5: got %q", got)
	}

	// A directory bigger than the entry budget is not listed at all, and the
	// later Include is not expanded once the budget is spent; Host lines
	// still count.
	r := newReader(home, withLimits(func(l *limits) { l.globEntries = 10 }))
	r.file(filepath.Join(home, ".ssh/config"), 0, nil)
	if !slices.Equal(r.out, []string{"last"}) {
		t.Errorf("globEntries=10: got %q, want [last]", r.out)
	}
	if r.globEntries > 10 {
		t.Errorf("looked at %d entries, budget 10", r.globEntries)
	}

	// The budget bounds what a tree under wildcard directories costs.
	deep := map[string]string{".ssh/config": "Include tree/*/*/*\nHost end\n"}
	for i := range 8 {
		for j := range 8 {
			deep[fmt.Sprintf(".ssh/tree/d%d/e%d/x", i, j)] = fmt.Sprintf("Host x%d%d\n", i, j)
		}
	}
	// 8 + 64 entries list both directory levels; what is left reaches only
	// the first files, in order.
	r = newReader(tree(t, deep), withLimits(func(l *limits) { l.globEntries = 100 }))
	r.file(filepath.Join(r.sshDir, "config"), 0, nil)
	if r.globEntries > 100 || len(r.out) < 2 || len(r.out) > 1+100-72 || r.out[0] != "x00" || r.out[len(r.out)-1] != "end" {
		t.Errorf("deep tree: looked at %d entries, got %q", r.globEntries, r.out)
	} else if hosts := r.out[:len(r.out)-1]; !slices.IsSorted(hosts) {
		t.Errorf("deep tree: order %q", hosts)
	}
}

// Matches of a pattern with a wildcard directory are ordered as complete
// paths, byte-wise, as glob(3) sorts them for OpenSSH: "a-/config" comes
// before "a/config" because '-' sorts before '/', although directory "a"
// sorts before "a-".
func TestAliasesIncludeOrdersCompletePaths(t *testing.T) {
	expect(t, tree(t, map[string]string{
		".ssh/config":          "Include conf/*/config\n",
		".ssh/conf/a/config":   "Host from-a\n",
		".ssh/conf/a-/config":  "Host from-a-dash\n",
		".ssh/conf/a.b/config": "Host from-a-dot\n",
		".ssh/conf/b/config":   "Host from-b\n",
	}), "from-a-dash", "from-a-dot", "from-a", "from-b")
}

// The match cap applies to complete paths, not to the directories traversed
// on the way: many intermediate directories with one sole match still load
// it, and the cap keeps the first matches in sorted order.
func TestAliasesIncludeCapAppliesToCompletePaths(t *testing.T) {
	files := map[string]string{".ssh/config": "Include conf/*/config\n"}
	for i := range 257 {
		files[fmt.Sprintf(".ssh/conf/%03d/keep", i)] = ""
	}
	files[".ssh/conf/256/config"] = "Host final-only\n"
	home := tree(t, files)
	expect(t, home, "final-only")

	// With the cap below the number of complete matches, the lexically first
	// ones are kept, whatever order the directories were walked in.
	capped := tree(t, map[string]string{
		".ssh/config":         "Include conf/*/config\n",
		".ssh/conf/a/config":  "Host from-a\n",
		".ssh/conf/a-/config": "Host from-a-dash\n",
		".ssh/conf/b/config":  "Host from-b\n",
	})
	got := aliases(capped, withLimits(func(l *limits) { l.globMatches = 2 }))
	if want := []string{"from-a-dash", "from-a"}; !slices.Equal(got, want) {
		t.Errorf("globMatches=2: got %q, want %q", got, want)
	}
}

// Once the shared file budget is spent, later Include arguments are not
// expanded at all.
func TestAliasesIncludeStopsWhenFull(t *testing.T) {
	home := tree(t, map[string]string{
		".ssh/config": "Include a b c\n",
		".ssh/a":      "Host a\n",
		".ssh/b":      "Host b\n",
		".ssh/c":      "Host c\n",
	})
	r := newReader(home, withLimits(func(l *limits) { l.files = 2 }))
	r.file(filepath.Join(home, ".ssh/config"), 0, nil)
	if !slices.Equal(r.out, []string{"a"}) {
		t.Errorf("got %q, want [a]", r.out)
	}
	if r.globEntries != 1 {
		t.Errorf("expanded %d Include paths, want 1", r.globEntries)
	}
}

// ".." in an Include path applies after any symlink before it, as the system
// resolves it for OpenSSH, instead of being cleaned away lexically.
func TestAliasesIncludeDotDotAfterSymlink(t *testing.T) {
	home := tree(t, map[string]string{
		".ssh/extra.conf":                 "Host direct\n",
		".ssh/elsewhere/extra.conf":       "Host through-link\n",
		".ssh/elsewhere/nested/keep":      "",
		".ssh/elsewhere/nested/glob.conf": "",
		".ssh/elsewhere/g1.conf":          "Host glob-link\n",
		".ssh/g1.conf":                    "Host glob-direct\n",
	})
	if err := os.Symlink(filepath.Join(home, ".ssh/elsewhere/nested"), filepath.Join(home, ".ssh/link")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ include, want string }{
		{"link/../extra.conf", "through-link"},
		{"~/.ssh/link/../extra.conf", "through-link"},
		{filepath.Join(home, ".ssh") + "/link/../extra.conf", "through-link"},
		{"link/../g*.conf", "glob-link"},
		{"l*/../g*.conf", "glob-link"},
	} {
		if err := os.WriteFile(filepath.Join(home, ".ssh/config"), []byte("Include "+tc.include+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := Aliases(home); !slices.Equal(got, []string{tc.want}) {
			t.Errorf("Include %s: got %q, want [%s]", tc.include, got, tc.want)
		}
	}
}

// glob(3) bracket expressions: "[!...]" negates, "]" first is a member.
func TestAliasesIncludeBracketNegation(t *testing.T) {
	home := tree(t, map[string]string{
		".ssh/config":      "Include conf/[!x]*.conf\nInclude other/[]]*\nInclude other/[!]]*\n",
		".ssh/conf/x.conf": "Host from-x\n",
		".ssh/conf/y.conf": "Host from-y\n",
		".ssh/other/]a":    "Host bracket\n",
		".ssh/other/b":     "Host plain\n",
	})
	expect(t, home, "from-y", "bracket", "plain")
}

// Bracket forms filepath.Match gets wrong: a literal "-" first or last, POSIX
// classes, and "^", which OpenSSH's glob(3) treats as a member, not a
// negation, on both macOS and Linux. Each file has its own alias.
func TestAliasesIncludeBracketClasses(t *testing.T) {
	home := tree(t, map[string]string{
		".ssh/conf/-.conf": "Host dash\n",
		".ssh/conf/1.conf": "Host one\n",
		".ssh/conf/^.conf": "Host caret\n",
		".ssh/conf/x.conf": "Host ex\n",
		".ssh/conf/y.conf": "Host why\n",
	})
	for _, tc := range []struct {
		include string
		want    []string
	}{
		{"[-x].conf", []string{"dash", "ex"}},
		{"[x-].conf", []string{"dash", "ex"}},
		{"[!x-].conf", []string{"one", "caret", "why"}},
		{"[!-x].conf", []string{"one", "caret", "why"}},
		{"[[:alpha:]].conf", []string{"ex", "why"}},
		{"[![:alpha:]].conf", []string{"dash", "one", "caret"}},
		{"[[:digit:]-].conf", []string{"dash", "one"}},
		{"[^y].conf", []string{"caret", "why"}},
		{"[!^].conf", []string{"dash", "one", "ex", "why"}},
		{"[[:foo:]].conf", []string{}},
		{"[[:foo:]-].conf", []string{}},
	} {
		if err := os.WriteFile(filepath.Join(home, ".ssh/config"), []byte("Include conf/"+tc.include+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := Aliases(home); !slices.Equal(got, tc.want) {
			t.Errorf("Include conf/%s: got %q, want %q", tc.include, got, tc.want)
		}
	}
}

// The expected names are what ssh -G reported reading for each Include on
// OpenSSH 10.5p1 (macOS) and 9.2p1/9.6p1 (Debian, Ubuntu) over a directory
// holding exactly these files.
func TestMatchGlobAgreesWithOpenSSH(t *testing.T) {
	names := []string{"!", "-", "[ab", `\`, "]", "^", "a", "ab", "b", "x", "x]", "y", "z", "\u00e9"}
	for _, tc := range []struct {
		pattern string
		want    []string
	}{
		{"[[:alpha:]]", []string{"a", "b", "x", "y", "z"}},
		{"[^y]", []string{"^", "y"}},
		{"[-x]", []string{"-", "x"}},
		{"[x-]", []string{"-", "x"}},
		{"[!x-]", []string{"!", `\`, "]", "^", "a", "b", "y", "z"}},
		{"[ab", []string{"[ab"}},
		{"[[.x.]]", []string{"x]"}},
		{"[[=x=]]", []string{"x]"}},
		{"[[:foo:]]", nil},
		{"[[:foo:]]]", nil},
		{"[[:alpha:]", nil},
		{"[z-a]", nil},
		{`[\]]`, []string{"]"}},
		{`[a\-z]`, []string{"-", "a", "z"}},
		{"[[:alpha:][:digit:]]", []string{"a", "b", "x", "y", "z"}},
		{"[!]]", []string{"!", "-", `\`, "^", "a", "b", "x", "y", "z"}},
		{"[]x]", []string{"]", "x"}},
		{"[[:alpha:]-]", []string{"-", "a", "b", "x", "y", "z"}},
		{"[a-]", []string{"-", "a"}},
		{"[!a-y]", []string{"!", "-", `\`, "]", "^", "z"}},
		{"?", []string{"!", "-", `\`, "]", "^", "a", "b", "x", "y", "z"}},
		{"??", []string{"ab", "x]", "\u00e9"}},
		{"[!", nil},
		{"[]", nil},
		{"[[]", nil},
		{`\[ab`, []string{"[ab"}},
		{"*b", []string{"[ab", "ab", "b"}},
	} {
		var got []string
		if toks, ok := compileGlob(tc.pattern); ok {
			for _, n := range names {
				if matchGlob(toks, n) {
					got = append(got, n)
				}
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %q, want %q", tc.pattern, got, tc.want)
		}
	}
}
