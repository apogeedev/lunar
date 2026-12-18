//go:build darwin && desktop && !production && !fixture

package main

import "github.com/apogeedev/lunar/internal/profile"

// desktopProfile keeps development builds away from the user's boards, with a
// catalog of their own.
func desktopProfile() (name string, layout profile.Layout, err error) {
	layout, err = profile.DefaultLayout(profile.Development)
	return "Lunar Dev", layout, err
}
