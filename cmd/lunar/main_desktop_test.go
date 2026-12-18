//go:build darwin && desktop

package main

import (
	"context"
	"github.com/apogeedev/lunar/internal/fileopen"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
)

func TestDesktopPageHasTheAppsPlatform(t *testing.T) {
	web, err := embeddedWeb()
	if err != nil {
		t.Fatal(err)
	}
	opts := testOptions(t)
	opts.Web = desktopWeb{web}
	app := testApplication(t, t.TempDir(), opts)
	want, err := fs.ReadFile(desktopFiles, "desktop/platform.js")
	if err != nil {
		t.Fatal(err)
	}
	if rec := ask(app, "GET", "/platform.js", "", ""); rec.Code != http.StatusOK || rec.Body.String() != string(want) {
		t.Errorf("platform.js: status %d, body %s", rec.Code, rec.Body)
	}
	if rec := ask(app, "GET", "/board.js", "", ""); rec.Code != http.StatusOK {
		t.Errorf("board.js: status %d", rec.Code)
	}

	browser, err := fs.ReadFile(web, "platform.js")
	if err != nil {
		t.Fatal(err)
	}
	exports := func(src []byte) (names []string) {
		for _, m := range regexp.MustCompile(`(?m)^export (?:async )?\w+ (\w+)`).FindAllSubmatch(src, -1) {
			names = append(names, string(m[1]))
		}
		slices.Sort(names)
		return names
	}
	if a, b := exports(want), exports(browser); len(a) == 0 || !slices.Equal(a, b) {
		t.Errorf("the app's platform.js exports %v, the browser's %v", a, b)
	}
}

// A decoy `open` first on PATH must not get an address: the opener's own
// program does, once and unchanged.
func TestURLsGoToTheSystemOpener(t *testing.T) {
	dir := t.TempDir()
	decoyLog := filepath.Join(dir, "decoy.log")
	script := "#!/bin/sh\necho \"$@\" >> " + decoyLog + "\n"
	if err := os.WriteFile(filepath.Join(dir, "open"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	var got [][]string
	o := &fileopen.Opener{OS: "darwin", Run: func(_ context.Context, args ...string) error {
		got = append(got, args)
		return nil
	}}
	for _, address := range []string{"https://claude.ai/oauth/authorize?x=1", "mailto:a@example.invalid"} {
		got = nil
		if err := systemURLOpener(o)(context.Background(), address); err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || len(got[0]) != 1 || got[0][0] != address {
			t.Errorf("%s: the opener ran %q", address, got)
		}
	}
	if _, err := os.Stat(decoyLog); err == nil {
		t.Error("the open on PATH ran")
	}
}
