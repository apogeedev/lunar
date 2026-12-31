package fileopen

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// tree makes files under a new directory, whose path has no symlinks. A name
// ending in a slash is a directory.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(name, "/") {
			err = os.MkdirAll(path, 0o755)
		} else {
			err = os.WriteFile(path, []byte(content), 0o755)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// open returns the arguments that opening target, with no base, would give `open`.
func open(t *testing.T, target string, roots ...string) ([]string, error) {
	t.Helper()
	return openFrom(t, "", target, roots...)
}

func openFrom(t *testing.T, base, target string, roots ...string) ([]string, error) {
	t.Helper()
	return openWithOutside(t, base, target, roots, false)
}

func openWithOutside(t *testing.T, base, target string, roots []string, outside bool) ([]string, error) {
	t.Helper()
	var got []string
	o := Opener{OS: "darwin", Run: func(ctx context.Context, args ...string) error {
		if _, bounded := ctx.Deadline(); !bounded {
			t.Error("open runs without a time limit")
		}
		if got != nil {
			t.Error("open runs twice")
		}
		got = args
		return nil
	}}
	err := o.Open(context.Background(), target, base, roots, outside)
	return got, err
}

func TestOpenOutside(t *testing.T) {
	dir := tree(t, map[string]string{
		"run/": "", "outside.md": "", "run.command": "#!/bin/sh", "tool": "\xcf\xfa\x00",
		"App.app/": "", "folder/": "",
	})
	for name, want := range map[string][]string{
		"outside.md":  {filepath.Join(dir, "outside.md")},
		"run.command": {"-t", filepath.Join(dir, "run.command")},
		"tool":        {"-R", filepath.Join(dir, "tool")},
		"App.app":     {"-R", filepath.Join(dir, "App.app")},
		"folder":      {"-R", filepath.Join(dir, "folder")},
	} {
		target := filepath.Join(dir, name)
		roots := []string{filepath.Join(dir, "run")}
		if got, err := openWithOutside(t, "", target, roots, true); err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: ran %q, %v; want %q", name, got, err, want)
		}
		if got, err := open(t, target, roots...); !errors.Is(err, ErrNotAllowed) || got != nil {
			t.Errorf("%s without override: ran %q, %v", name, got, err)
		}
	}
}

func TestOpenSaved(t *testing.T) {
	dir := tree(t, map[string]string{
		"Downloads/a%20b.pdf": "", "Downloads/notes:12": "text",
		"Downloads/missing copy.pdf": "", "Downloads/recording 2.wav": "WAVE\x00",
	})
	downloads := filepath.Join(dir, "Downloads")
	if err := os.Symlink(downloads, filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(downloads, "a%20b.pdf"), filepath.Join(downloads, "link.pdf")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		want []string
		err  error
	}{
		{downloads + "/a%20b.pdf", []string{downloads + "/a%20b.pdf"}, nil},
		{downloads + "/notes:12", []string{"-t", downloads + "/notes:12"}, nil},
		{downloads + "/recording 2.wav", []string{"-R", downloads + "/recording 2.wav"}, nil},
		{dir + "/alias/a%20b.pdf", []string{dir + "/alias/a%20b.pdf"}, nil},
		{downloads + "/missing%20copy.pdf", nil, ErrNotFound},
		{downloads + "/a%20b.pdf:12", nil, ErrNotFound},
		{downloads + "/link.pdf", nil, ErrNotFound},
		{downloads, nil, ErrNotFound},
		{"a%20b.pdf", nil, ErrInvalid},
		{downloads + "/bad\x00.pdf", nil, ErrInvalid},
	} {
		t.Run(tc.path, func(t *testing.T) {
			var got []string
			o := Opener{OS: "darwin", Run: func(ctx context.Context, args ...string) error {
				if _, bounded := ctx.Deadline(); !bounded {
					t.Error("open runs without a time limit")
				}
				if got != nil {
					t.Error("open runs twice")
				}
				got = args
				return nil
			}}
			err := o.OpenSaved(t.Context(), tc.path)
			if !errors.Is(err, tc.err) || !slices.Equal(got, tc.want) {
				t.Errorf("ran %q, %v; want %q, %v", got, err, tc.want, tc.err)
			}
		})
	}
}

func TestAllowedFolders(t *testing.T) {
	dir := tree(t, map[string]string{
		"project/a.md": "", "project/..notes.md": "", "project-old/a.md": "", "outside.md": "", "other/b.md": "",
	})
	project := filepath.Join(dir, "project")
	for link, to := range map[string]string{
		"project/out.md": "outside.md", "project/up": ".", "project/in.md": "project/a.md", "alias": "project",
	} {
		if err := os.Symlink(filepath.Join(dir, to), filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		target, want string // want is empty for a refusal
	}{
		{"/project/a.md", "project/a.md"},
		{"/project/..notes.md", "project/..notes.md"},
		{"/project/in.md", "project/a.md"},
		{"/alias/a.md", "project/a.md"},
		{"/other/b.md", "other/b.md"},
		{"/project/../outside.md", ""},
		{"/project/%2e%2e/outside.md", ""},
		{"/project/out.md", ""},
		{"/project/out.md:3", ""},
		{"/project/up/outside.md", ""},
		{"/project-old/a.md", ""},
		{"/outside.md", ""},
		{"", ""},
	} {
		// The second root is given by a symlink, the others hold nothing.
		got, err := open(t, dir+tc.target, filepath.Join(dir, "gone"), "", ".", filepath.Join(dir, "alias"), filepath.Join(dir, "other"))
		if tc.want == "" {
			if !errors.Is(err, ErrNotAllowed) || got != nil {
				t.Errorf("%s: ran %q, %v", tc.target, got, err)
			}
		} else if err != nil || !slices.Equal(got, []string{filepath.Join(dir, tc.want)}) {
			t.Errorf("%s: ran %q, %v", tc.target, got, err)
		}
	}
	if got, err := open(t, filepath.Join(project, "a.md")); !errors.Is(err, ErrNotAllowed) || got != nil {
		t.Errorf("no folders: ran %q, %v", got, err)
	}
}

func TestReadingsOfATarget(t *testing.T) {
	dir := tree(t, map[string]string{
		"a.md": "", "b.md": "", "b.md:12": "", "my file.md": "", "c d.md": "", "c%20d.md": "", "100%.md": "", "e.md#L1": "",
	})
	for target, want := range map[string]string{
		"a.md": "a.md", "a.md:12": "a.md", "a.md:12:3": "a.md", "a.md#L12": "a.md", "a.md#L12C3": "a.md",
		"b.md:12": "b.md:12", "b.md:13": "b.md", "b.md%3A12": "b.md:12", // as written before without a line
		"my file.md": "my file.md", "my%20file.md": "my file.md", "my%20file.md:12": "my file.md",
		"c%20d.md": "c%20d.md", "c%20d.md:4": "c%20d.md", // as written before decoded
		"100%.md": "100%.md", "100%.md:2": "100%.md",
		"e.md%23L1": "e.md#L1",
	} {
		got, err := open(t, filepath.Join(dir, target), dir)
		if err != nil || len(got) == 0 || got[len(got)-1] != filepath.Join(dir, want) {
			t.Errorf("%s: ran %q, %v", target, got, err)
		}
	}
	for _, target := range []string{"missing.md", "missing.md:12", "a.md:x", "a.md:1:2:3", "a.md#12", "a.md/b.md", "a.md%00"} {
		if got, err := open(t, filepath.Join(dir, target), dir); !errors.Is(err, ErrNotFound) || got != nil {
			t.Errorf("%s: ran %q, %v", target, got, err)
		}
	}
	for _, target := range []string{"", "a.md", "./a.md", "/" + dir + "/a.md", "file://" + dir + "/a.md", dir + "/a.md\x00", dir + "/\xff"} {
		if got, err := open(t, target, dir); !errors.Is(err, ErrInvalid) || got != nil {
			t.Errorf("%q: ran %q, %v", target, got, err)
		}
	}
}

func TestRelativeTargets(t *testing.T) {
	dir := tree(t, map[string]string{
		"my%20run:1/a.md": "", "my%20run:1/docs/b c.md": "", "my%20run:1/main.go": "", "my run/a.md": "",
		"shared/d.md": "", "shared/sub/": "", "outside.md": "", "my%20run:1/outside.md": "",
	})
	base := filepath.Join(dir, "my%20run:1") // which is never decoded, nor loses a line
	for link, to := range map[string]string{"out.md": "outside.md", "sub": "shared/sub", "up": "."} {
		if err := os.Symlink(filepath.Join(dir, to), filepath.Join(base, link)); err != nil {
			t.Fatal(err)
		}
	}
	shared := filepath.Join(dir, "shared")
	for target, want := range map[string]string{
		"a.md": "my%20run:1/a.md", "./a.md": "my%20run:1/a.md", "a.md:12": "my%20run:1/a.md", "a.md#L12C3": "my%20run:1/a.md",
		"docs/../a.md": "my%20run:1/a.md", "docs/b c.md": "my%20run:1/docs/b c.md", "./docs/b%20c.md:3": "my%20run:1/docs/b c.md",
		"main.go:12:3": "my%20run:1/main.go", "../my%20run:1/a.md": "my%20run:1/a.md",
		"../shared/d.md": "shared/d.md", "sub/../d.md": "shared/d.md", // ".." is taken from where a symlink leads
	} {
		got, err := openFrom(t, base, target, base, shared)
		if err != nil || len(got) == 0 || got[len(got)-1] != filepath.Join(dir, want) {
			t.Errorf("%s: ran %q, %v", target, got, err)
		}
	}
	for target, want := range map[string]error{
		"../outside.md": ErrNotAllowed, "docs/../../outside.md:3": ErrNotAllowed, "..": ErrNotAllowed,
		"%2e%2e/outside.md": ErrNotAllowed, "..%2Foutside.md": ErrNotAllowed,
		"out.md": ErrNotAllowed, "up/outside.md": ErrNotAllowed, "sub/../../outside.md": ErrNotAllowed,
		"missing.md": ErrNotFound, "%2Fetc": ErrNotFound, "": ErrInvalid, "a.md\x00": ErrInvalid, "//a.md": ErrInvalid,
	} {
		if got, err := openFrom(t, base, target, base, shared); !errors.Is(err, want) || got != nil {
			t.Errorf("%q: ran %q, %v; want %v", target, got, err, want)
		}
	}
	// The process's own directory never stands in for a base.
	t.Chdir(base)
	for _, from := range []string{"", ".", "docs"} {
		for _, target := range []string{"a.md", "./a.md", "../my%20run:1/a.md"} {
			if got, err := openFrom(t, from, target, base); !errors.Is(err, ErrInvalid) || got != nil {
				t.Errorf("%q from %q: ran %q, %v", target, from, got, err)
			}
		}
	}
	if got, err := openFrom(t, shared, filepath.Join(base, "a.md"), base); err != nil || !slices.Equal(got, []string{filepath.Join(base, "a.md")}) {
		t.Errorf("absolute target with a base: ran %q, %v", got, err)
	}
}

func TestHowFilesOpen(t *testing.T) {
	late := strings.Repeat("x", sniffSize)
	dir := tree(t, map[string]string{
		"a.md": "", "a.PDF": "%PDF\x00", "a.jpeg": "\x00", "folder.md/": "",
		"a.go": "package a", "run.sh": "#!/bin/sh", "run.command": "#!/bin/sh", "a.html": "<p>", "a.svg": "<svg>", "Makefile": "", "late.bin": late + "\x00",
		"tool": "\xcf\xfa\x00", "early.txt.bin": late[1:] + "\x00", "App.app/Contents/Info.plist": "",
	})
	if err := os.Symlink(filepath.Join(dir, "run.command"), filepath.Join(dir, "notes.md")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	for how, names := range map[string][]string{
		"":   {"a.md", "a.PDF", "a.jpeg"},
		"-t": {"a.go", "run.sh", "run.command", "a.html", "a.svg", "Makefile", "late.bin"},
		"-R": {"tool", "early.txt.bin", "App.app", "folder.md", "pipe", ""},
	} {
		for _, name := range names {
			path := filepath.Join(dir, name)
			want := []string{how, path}
			if how == "" {
				want = want[1:]
			}
			if got, err := open(t, path, dir); err != nil || !slices.Equal(got, want) {
				t.Errorf("%q: ran %q, %v; want %q", name, got, err, want)
			}
		}
	}
	// The file itself decides, not the name of a link to it.
	if got, err := open(t, filepath.Join(dir, "notes.md"), dir); err != nil || !slices.Equal(got, []string{"-t", filepath.Join(dir, "run.command")}) {
		t.Errorf("link to a script: ran %q, %v", got, err)
	}
}

func TestOtherSystemsRunNothing(t *testing.T) {
	dir := tree(t, map[string]string{"a.md": ""})
	o := Opener{OS: "linux", Run: func(context.Context, ...string) error {
		t.Error("ran open")
		return nil
	}}
	if err := o.Open(context.Background(), filepath.Join(dir, "a.md"), "", []string{dir}, false); !errors.Is(err, ErrUnsupported) {
		t.Errorf("linux: %v", err)
	}
}

func TestRun(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if err := runner("open")(context.Background(), "/a"); !errors.Is(err, ErrUnsupported) {
		t.Errorf("no open: %v", err)
	}
	record := filepath.Join(t.TempDir(), "args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + record + "'\n[ \"$1\" = -t ] || { echo 'no app' >&2; exit 1; }\n"
	if err := os.WriteFile(filepath.Join(bin, "open"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := runner("open")(context.Background(), "-t", "/a b;$(c)"); err != nil {
		t.Error(err)
	}
	if got, err := os.ReadFile(record); err != nil || string(got) != "-t\n/a b;$(c)\n" {
		t.Errorf("arguments %q, %v", got, err)
	}
	if err := runner("open")(context.Background(), "/a"); err == nil || !strings.Contains(err.Error(), "no app") {
		t.Errorf("failure: %v", err)
	}
}

// Only its usage message is asked for, which opens nothing.
func TestSystemOpenIgnoresPath(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("needs the open of macOS")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "open"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if err := New().Run(context.Background(), "-h"); err != nil {
		t.Errorf("open on PATH: %v", err)
	}
	if err := NewSystem().Run(context.Background(), "-h"); err == nil || !strings.Contains(err.Error(), "Usage: open") {
		t.Errorf("open of macOS: %v", err)
	}
}

func TestUnicodeAndUnreadablePaths(t *testing.T) {
	dir := tree(t, map[string]string{
		"Über uns 日本 🌙/a b.md": "", "Über uns 日本 🌙/run é.sh": "#!/bin/sh", "shut/a.md": "", "secret.go": "package a",
	})
	base := filepath.Join(dir, "Über uns 日本 🌙")
	for target, want := range map[string][]string{
		"a%20b.md:3":                  {filepath.Join(base, "a b.md")},
		"run é.sh#L2":                 {"-t", filepath.Join(base, "run é.sh")},
		filepath.Join(base, "a b.md"): {filepath.Join(base, "a b.md")},
	} {
		if got, err := openFrom(t, base, target, base); err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: ran %q, %v; want %q", target, got, err, want)
		}
	}
	if os.Geteuid() == 0 {
		return // root reads everything
	}
	for _, name := range []string{"shut", "secret.go"} {
		path := filepath.Join(dir, name)
		if err := os.Chmod(path, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(path, 0o755) })
	}
	for _, target := range []string{"shut/a.md", "secret.go"} {
		if got, err := open(t, filepath.Join(dir, target), dir); !errors.Is(err, fs.ErrPermission) || got != nil {
			t.Errorf("%s: ran %q, %v", target, got, err)
		}
	}
}
