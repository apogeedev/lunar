//go:build darwin && desktop

package main

import (
	"io/fs"
	"net/http"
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
