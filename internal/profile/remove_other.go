//go:build !darwin && !linux

package profile

import "golang.org/x/sys/unix"

// renameNoReplace is not available here: what is to be removed is then kept.
func renameNoReplace(fromfd int, from string, tofd int, to string) error {
	return unix.ENOTSUP
}
