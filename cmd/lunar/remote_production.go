//go:build !fixture

package main

import "net/http"

func fixtureSSH(*sshOptions) error { return nil }

func fixtureRemote(_ *application, next http.Handler) http.Handler { return next }
