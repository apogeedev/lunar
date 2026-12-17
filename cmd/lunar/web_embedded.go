//go:build !liveweb || production

package main

import (
	"io/fs"
	"net/http"
	"os"
)

// What the command uses unless told otherwise.
const (
	defaultAddr = "127.0.0.1:7420"
	defaultData = ".lunar" // in the home directory
	dataDefault = "$LUNAR_DATA, else ~/" + defaultData
)

func dataFromEnv() string { return os.Getenv("LUNAR_DATA") }

// pageFiles is the page that this build shows: the one inside it.
func pageFiles() (fs.FS, error) { return embeddedWeb() }

func pageHandler(web fs.FS) http.Handler { return http.FileServerFS(web) }
