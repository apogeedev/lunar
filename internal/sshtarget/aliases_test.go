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
	expect(t, home, "alpha", "beta", "gamma", "eta", "theta", "iota", "kappa", "user@good", "xn--bcher-kva.example", "bücher.example")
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
