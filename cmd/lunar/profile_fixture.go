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

func desktopProfile() (name, root string, err error) {
	root, err = profile.DisposableRoot(os.Getenv(desktopRootEnv))
	if err != nil {
		return "", "", fmt.Errorf("%s: %w", desktopRootEnv, err)
	}
	// WebKit keeps the page's storage under the home directory, named after the
	// executable. HOME stays, as the agents need theirs.
	home := filepath.Join(root, "webkit")
	if err := os.MkdirAll(home, 0o700); err != nil {
		return "", "", err
	}
	if err := os.Setenv("CFFIXED_USER_HOME", home); err != nil {
		return "", "", err
	}
	return "Lunar Fixture", root, nil
}
