package runtimes

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDetectTmux(t *testing.T) {
	for _, tc := range []struct {
		script, version string
		state           VersionState
	}{
		{"echo tmux 3.2", "3.2", VersionSupported},
		{"echo tmux 3.3a", "3.3a", VersionSupported},
		{"echo tmux 3.10", "3.10", VersionSupported},
		{"echo tmux next-3.6", "3.6", VersionSupported},
		{"echo tmux 3.1c", "3.1c", VersionOutdated},
		{"echo tmux 2.9", "2.9", VersionOutdated},
		{"echo tmux master", "", VersionUnknown},
		{"echo tmux 3.4; exit 1", "", VersionUnknown},
	} {
		dir := t.TempDir()
		fake(t, dir, "tmux", tc.script)
		got := DetectTmux(context.Background(), Options{Path: dir, Timeout: 5 * time.Second})
		if got.State != tc.state || got.Version != tc.version || got.Path != filepath.Join(dir, "tmux") {
			t.Errorf("%q: %+v", tc.script, got)
		}
	}
	if got := DetectTmux(context.Background(), Options{Path: t.TempDir()}); got.State != VersionUnavailable {
		t.Errorf("missing: %+v", got)
	}
}

func TestDetectPS(t *testing.T) {
	dir := t.TempDir()
	fake(t, dir, "busybox", "echo \"ps: bad -o argument 'lstart'\" >&2; exit 1")
	for bin, want := range map[string]VersionState{PSPath: VersionSupported, dir + "/busybox": VersionOutdated, dir + "/none": VersionUnavailable} {
		if got := detectPS(context.Background(), bin, Options{}); got.State != want {
			t.Errorf("%s: %+v, want %s", bin, got, want)
		}
	}
}

func TestMissingInterpreter(t *testing.T) {
	dir := t.TempDir()
	fake(t, dir, "node", "")
	for text, want := range map[string]string{
		"#!/bin/sh\n":                      "",
		"#!/usr/bin/env node\n":            "",
		"#!/usr/bin/env -S A=b node --x\n": "",
		"#!/usr/bin/env lunar-none\n":      "lunar-none",
		"#! /opt/lunar-none/node\n":        "node",
		"#!/usr/bin/env \x1b[31mred\n":     "",
		"\x7fELF":                          "",
		"":                                 "",
	} {
		file := filepath.Join(dir, "tool")
		if err := os.WriteFile(file, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := MissingInterpreter(file, dir); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
}
