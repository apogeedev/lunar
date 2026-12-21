package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/apogeedev/lunar/internal/relay"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/remote/openssh"
)

func uninstall(in io.Reader, out io.Writer) int {
	var req struct {
		Identity          remote.Identity
		Digest, Home, UID string
	}
	if err := json.NewDecoder(io.LimitReader(in, 8192)).Decode(&req); err != nil {
		fmt.Fprintln(out, "unsafe")
		return exitRefused
	}
	home, homeErr := os.UserHomeDir()
	node, nodeErr := os.Hostname()
	var machine string
	for _, path := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		if data, err := os.ReadFile(path); err == nil {
			machine, _, _ = strings.Cut(string(data), "\n")
			if machine != "" {
				break
			}
		}
	}
	if homeErr != nil || nodeErr != nil || home != req.Home || fmt.Sprint(os.Getuid()) != req.UID ||
		openssh.HostDigest(machine, node) != req.Digest {
		fmt.Fprintln(out, "identity_changed")
		return exitRefused
	}

	layout, err := (&common{installation: req.Identity.Installation, machine: req.Identity.Machine}).layout()
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		err = relay.Uninstall(ctx, layout)
	}
	var refusal *remote.Error
	switch {
	case err == nil:
		fmt.Fprintln(out, "uninstalled")
		return exitOK
	case errors.Is(err, relay.ErrUnsafe), errors.Is(err, relay.ErrNamespace), errors.Is(err, relay.ErrPathTooLong):
		fmt.Fprintln(out, "unsafe")
	case errors.Is(err, relay.ErrUninstallBusy), errors.As(err, &refusal) && refusal.Code == remote.CodeBusy:
		fmt.Fprintln(out, "busy")
	case errors.As(err, &refusal) && refusal.Code == remote.CodeUnsupportedOp:
		fmt.Fprintln(out, "unavailable")
	default:
		fmt.Fprintln(out, "incomplete")
	}
	return exitRefused
}
