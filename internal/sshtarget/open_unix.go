//go:build unix

package sshtarget

import (
	"os"
	"syscall"
)

// openNoBlock opens a file for reading without waiting on a named pipe that
// replaced it after it was checked.
func openNoBlock(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
