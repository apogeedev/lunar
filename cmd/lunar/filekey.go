package main

import (
	"os"
	"syscall"
)

type key struct{ dev, ino uint64 }

// fileKey names the file of fi, as os.SameFile compares them.
func fileKey(fi os.FileInfo) key {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return key{uint64(st.Dev), uint64(st.Ino)}
	}
	return key{}
}
