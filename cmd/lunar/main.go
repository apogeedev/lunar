// Command lunar serves the local Lunar Overview from a single executable.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/apogeedev/lunar/internal/profile"
	"github.com/apogeedev/lunar/internal/relayassets"
)

// run serves the Overview until ctx is cancelled.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("lunar", flag.ContinueOnError)
	flags.SetOutput(stderr)
	addr := flags.String("addr", defaultAddr, "loopback listen address (port 0 picks a free port)")
	data := flags.String("data", dataFromEnv(), "absolute path of the data root, without '?' (default "+dataDefault+")")
	checkRelay := flags.Bool("check-relay", false, "check the Linux relays that this build carries for SSH machines, print them and exit")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if *checkRelay {
		return printRelays(stdout)
	}

	root, err := dataRoot(*data)
	if err != nil {
		return err
	}
	// Shared with other commands, but not with the Mac app.
	lock, err := profile.AcquireCLI(root)
	if err != nil {
		return err
	}
	defer lock.Close() // last, after the stores
	app, err := openApplication(ctx, root, applicationOptions{Log: stderr})
	if err != nil {
		return err
	}
	// After the server stops taking requests.
	defer app.Stop()

	listener, err := listenLoopback(*addr)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: app.Handler, ReadHeaderTimeout: 5 * time.Second}
	app.Start(ctx)

	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	fmt.Fprintf(stdout, "Lunar Overview http://%s/\n", listener.Addr())

	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		// Connections still busy after the grace period are dropped.
		return server.Close()
	}
	return nil
}

// printRelays checks the relays completely. It needs no board.
func printRelays(stdout io.Writer) error {
	bundle, err := relayassets.Load(Version)
	if err != nil {
		return err
	}
	if err := bundle.Verify(); err != nil {
		return err
	}
	m := bundle.Manifest
	fmt.Fprintf(stdout, "Linux relays %s, protocol %d to %d, from %s\n", m.Version, m.Protocol.Min, m.Protocol.Max, bundle.Source)
	for _, a := range m.Artifacts {
		fmt.Fprintf(stdout, "%s  %s  %d bytes\n", a.SHA256, a.Target, a.Size)
	}
	return nil
}

// dataRoot resolves the product data root. It never depends on the current
// directory, so explicit values must be absolute.
func dataRoot(explicit string) (string, error) {
	if explicit == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("locate data root: %w", err)
		}
		explicit = filepath.Join(home, defaultData)
	}
	if !filepath.IsAbs(explicit) {
		return "", fmt.Errorf("data root %q must be an absolute path", explicit)
	}
	return filepath.Clean(explicit), nil
}

// listenLoopback listens on addr, refusing anything reachable off this machine.
func listenLoopback(addr string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("invalid address %q: %w", addr, err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, fmt.Errorf("address %q is not a loopback IP such as 127.0.0.1", addr)
	}
	return net.Listen("tcp", addr)
}
