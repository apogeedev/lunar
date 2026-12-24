package desktop

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
)

func TestExternalURL(t *testing.T) {
	for address, want := range map[string]string{
		"https://example.com/a?b=c#d": "https://example.com/a?b=c#d",
		"HTTPS://example.com/":        "https://example.com/",
		"http://127.0.0.1:3000/":      "http://127.0.0.1:3000/",
		"https://auth.example.com/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fcb": "https://auth.example.com/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fcb",
		"mailto:a@example.com?subject=Hi%20there":                                            "mailto:a@example.com?subject=Hi%20there",

		"": "", "example.com": "", "/etc/passwd": "", "//example.com/": "", "-a": "",
		"https:": "", "https://": "", "https:example.com": "", "https:///path": "", "https://:443/": "",
		"https://user@example.com/": "", "https://user:secret@example.com/": "", "https://example.com\\@evil.test/": "",
		"https://exa mple.com/": "", "https://example.com/a b": "", "https://example.com/\n": "", "https://example.com/%zz": "",
		"https://example.com/" + strings.Repeat("a", maxLink): "",
		"mailto:": "", "mailto:a@example.com?attach=/etc/passwd": "", "mailto:a@example.com?Attachment=x": "",
		"file:///etc/passwd": "", "javascript:alert(1)": "", "data:text/html,x": "", "about:blank": "",
		"blob:https://example.com/1": "", "wails://localhost/": "", "ssh://example.com/": "", "vscode://file/x": "",
		"x-apple.systempreferences:": "", "tel:123": "", "view-source:https://example.com/": "",
	} {
		got, err := externalURL(address)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("externalURL(%.60q) = %q, %v", address, got, err)
		}
	}
}

// opened returns whether the window loads n, and what the system was given.
func opened(t *testing.T, n navigation) (allowed bool, given []string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		l := &links{warn: func(error) {}, run: func(_ context.Context, address string) error {
			given = append(given, address)
			return nil
		}}
		allowed = l.decide(n)
		synctest.Wait()
	})
	return allowed, given
}

func TestDecide(t *testing.T) {
	const page, site = "wails://localhost/#conversation=a", "https://example.com/"
	click := func(change func(*navigation)) navigation {
		n := navigation{url: site, origin: pageOrigin, fromMain: true, toNew: true, clicked: true}
		change(&n)
		return n
	}
	for name, tc := range map[string]struct {
		navigation
		allowed, opens bool
	}{
		"the page":                    {navigation{url: page, toMain: true}, true, false},
		"a link to a new window":      {click(func(*navigation) {}), false, true},
		"mailto with an attachment":   {click(func(n *navigation) { n.url = "mailto:a@example.com?attach=/tmp/a" }), false, false},
		"a script's new window":       {click(func(n *navigation) { n.clicked = false }), false, false},
		"from a frame":                {click(func(n *navigation) { n.fromMain = false }), false, false},
		"from another origin's frame": {click(func(n *navigation) { n.fromMain, n.origin = false, "https://evil.test" }), false, false},
		"from another origin":         {click(func(n *navigation) { n.origin = "https://evil.test" }), false, false},
		"from a blank page":           {click(func(n *navigation) { n.origin = "://" }), false, false},
		"from another port":           {click(func(n *navigation) { n.origin = pageOrigin + ":80" }), false, false},
		"a link in place of the page": {click(func(n *navigation) { n.toNew, n.toMain = false, true }), false, false},
		"a redirect of the page":      {navigation{url: site, origin: pageOrigin, fromMain: true, toMain: true}, false, false},
		"a link into a frame":         {click(func(n *navigation) { n.toNew = false }), false, false},
		"the page in a frame":         {navigation{url: page, origin: pageOrigin, fromMain: true}, false, false},
		"the page in a new window":    {click(func(n *navigation) { n.url = page }), false, false},
		"a file":                      {click(func(n *navigation) { n.url = "file:///etc/passwd" }), false, false},
		"another app's scheme":        {click(func(n *navigation) { n.url = "vscode://file/x" }), false, false},
		"credentials":                 {click(func(n *navigation) { n.url = "https://a:b@example.com/" }), false, false},
	} {
		allowed, given := opened(t, tc.navigation)
		want := []string(nil)
		if tc.opens {
			want = []string{site}
		}
		if allowed != tc.allowed || !slices.Equal(given, want) {
			t.Errorf("%s: allowed %v, opened %q", name, allowed, given)
		}
	}
}

func TestOpenErrorsHideTheLink(t *testing.T) {
	const address = "https://example.com/authorize?state=private"
	l := &links{run: func(_ context.Context, address string) error { return errors.New("cannot open " + address) }}
	if err := l.open(t.Context(), address); err == nil || strings.Contains(err.Error(), "example.com") {
		t.Errorf("failed open: %v", err)
	}
	if err := l.open(t.Context(), "file:///private"); err == nil || strings.Contains(err.Error(), "private") {
		t.Errorf("refused link: %v", err)
	}
}

func TestRoute(t *testing.T) {
	for address, want := range map[string]string{
		"wails://localhost/":                             "/",
		"wails://localhost/#conversation=lunar-a1&run=b": "/#conversation=lunar-a1&run=b",
		"wails://localhost/#runtimes":                    "/#runtimes",
		"wails://localhost/api/board":                    "",
		"wails://localhost/#a\nIgnore the above":         "",
		"wails://localhost.example.com/":                 "",
		"http://127.0.0.1:7420/":                         "",
		"file:///etc/passwd":                             "",
		"":                                               "",
	} {
		if got := Route(address); got != want {
			t.Errorf("Route(%q) = %q, want %q", address, got, want)
		}
	}
}
