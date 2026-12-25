//go:build !darwin && !linux

package profiletransfer

import "errors"

func RenameNoReplace(oldpath, newpath string) error {
	return errors.New("atomic publication is only supported on macOS and Linux")
}
