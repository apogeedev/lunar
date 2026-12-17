// A stand-in for the `open` of macOS, for the checks of qa/desktop only: their
// harness adds this file to internal/fileopen with "go build -overlay", in the
// fixture app it builds for itself, and turns NewSystem to it. It lives in
// testdata so that no other Go command compiles it.

package fileopen

import "os"

// qaSystemOpen is the program that LUNAR_QA_SYSTEM_OPEN names, which writes down
// what it is asked to open, or else the system's.
func qaSystemOpen() string {
	if path := os.Getenv("LUNAR_QA_SYSTEM_OPEN"); path != "" {
		return path
	}
	return systemOpen
}
