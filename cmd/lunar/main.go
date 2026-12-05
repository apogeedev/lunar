// Command lunar serves the local Lunar Overview from a single executable.
package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"lunar/internal/board"
)

const defaultAddr = "127.0.0.1:7420"

//go:embed web
var webFiles embed.FS

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "lunar:", err)
		os.Exit(1)
	}
}

// run serves the Overview until ctx is cancelled.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("lunar", flag.ContinueOnError)
	flags.SetOutput(stderr)
	addr := flags.String("addr", defaultAddr, "loopback listen address (port 0 picks a free port)")
	data := flags.String("data", os.Getenv("LUNAR_DATA"), "absolute path of the data root (default $LUNAR_DATA, else ~/.lunar)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}

	root, err := dataRoot(*data)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return fmt.Errorf("create data root: %w", err)
	}
	store, err := board.Open(ctx, root)
	if err != nil {
		return err
	}
	defer store.Close()

	listener, err := listenLoopback(*addr)
	if err != nil {
		return err
	}
	handler, err := newHandler()
	if err != nil {
		listener.Close()
		return err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}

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

// dataRoot resolves the product data root. It never depends on the current
// directory, so explicit values must be absolute.
func dataRoot(explicit string) (string, error) {
	if explicit == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("locate data root: %w", err)
		}
		explicit = filepath.Join(home, ".lunar")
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

// newHandler serves the embedded web assets, with the Overview at "/".
func newHandler() (http.Handler, error) {
	assets, err := fs.Sub(webFiles, "web")
	if err != nil {
		return nil, err
	}
	files := http.FileServerFS(assets)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// Embedded files carry no modification time; avoid stale pages
		// after a rebuild.
		w.Header().Set("Cache-Control", "no-store")
		files.ServeHTTP(w, r)
	}), nil
}
