//go:build !unix

package sshtarget

import "os"

func openNoBlock(path string) (*os.File, error) { return os.Open(path) }
