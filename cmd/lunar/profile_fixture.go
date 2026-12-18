//go:build darwin && desktop && fixture

package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/apogeedev/lunar/internal/profile"
)

// desktopRootEnv names the data root of a fixture build, which must be an
// existing private directory inside a temporary one. Without it the app does not
// start. No other build reads it.
const desktopRootEnv = "LUNAR_DESKTOP_ROOT"

// desktopProfile keeps the board of the fixture, named Default, at exactly
// LUNAR_DESKTOP_ROOT, where the QA harness looks for it. The catalog and any
// further board are in the sandbox beside it, in LUNAR_DESKTOP_ROOT.catalog, and
// the page's storage in LUNAR_DESKTOP_ROOT/webkit: removing the board removes
// neither the catalog nor, from the harness's view, anything but its own data.
func desktopProfile() (name string, layout profile.Layout, err error) {
	layout, err = profile.FixtureLayout(os.Getenv(desktopRootEnv))
	if err != nil {
		return "", profile.Layout{}, fmt.Errorf("%s: %w", desktopRootEnv, err)
	}
	root := layout.Legacy
	// WebKit keeps the page's storage under the home directory, named after the
	// executable. HOME stays, as the agents need theirs.
	home := filepath.Join(root, "webkit")
	if err := os.MkdirAll(home, 0o700); err != nil {
		return "", profile.Layout{}, err
	}
	if err := os.Setenv("CFFIXED_USER_HOME", home); err != nil {
		return "", profile.Layout{}, err
	}
	return "Lunar Fixture", layout, nil
}
