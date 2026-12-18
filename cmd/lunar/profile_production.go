//go:build darwin && desktop && production && !fixture

package main

import "github.com/apogeedev/lunar/internal/profile"

// desktopProfile is the catalog of the user's boards. Nothing can name another.
func desktopProfile() (name string, layout profile.Layout, err error) {
	layout, err = profile.DefaultLayout(profile.Production)
	return "Lunar", layout, err
}
