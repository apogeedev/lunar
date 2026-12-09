//go:build !darwin && !linux

package tmuxtest

import "errors"

// procArgs cannot read a process's arguments with their bounds here, so no
// server can be told to be a test's, and none is signaled.
func procArgs(int) (string, []string, error) {
	return "", nil, errors.New("reading process arguments is not supported on this system")
}
