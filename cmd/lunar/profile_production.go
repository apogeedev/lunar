//go:build darwin && desktop && production && !fixture

package main

import "github.com/apogeedev/lunar/internal/profile"

// desktopProfile is the user's one profile. Nothing can name another.
func desktopProfile() (name, root string, err error) {
	root, err = profile.Root(profile.Production)
	return "Lunar", root, err
}
