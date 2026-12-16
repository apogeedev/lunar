//go:build darwin && desktop && !production && !fixture

package main

import "github.com/apogeedev/lunar/internal/profile"

// desktopProfile keeps development builds away from the user's board.
func desktopProfile() (name, root string, err error) {
	root, err = profile.Root(profile.Development)
	return "Lunar Dev", root, err
}
