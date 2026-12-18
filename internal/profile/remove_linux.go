package profile

import "golang.org/x/sys/unix"

// renameNoReplace renames from, in the directory fromfd, to to in tofd, failing
// with EEXIST if to exists.
func renameNoReplace(fromfd int, from string, tofd int, to string) error {
	return unix.Renameat2(fromfd, from, tofd, to, unix.RENAME_NOREPLACE)
}
