//go:build desktop && (!production || fixture || liveweb)

package main

import "github.com/apogeedev/lunar/internal/desktop"

func desktopUpdates(*desktop.Host) *updates { return nil }
