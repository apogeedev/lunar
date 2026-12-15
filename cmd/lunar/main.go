// Command lunar serves the local Lunar Overview from a single executable.
package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/fileopen"
	"github.com/apogeedev/lunar/internal/folderpick"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/runtimes"
	"github.com/apogeedev/lunar/internal/summaries"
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
	data := flags.String("data", os.Getenv("LUNAR_DATA"), "absolute path of the data root, without '?' (default $LUNAR_DATA, else ~/.lunar)")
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
	store, err := board.Open(ctx, root)
	if err != nil {
		return err
	}
	defer store.Close()

	agents, err := runs.Open(ctx, root, runs.Options{})
	if err != nil {
		return err
	}
	defer agents.Close()

	flows := newOnboarding(runtimes.Options{})
	control := launch.New(agents, store, launch.Options{Workspace: root, Adapters: runtimeAdapters(root),
		ValidateTarget: validateTarget(appDetect(runtimes.Options{}), flows)})

	summarizer := summaries.New(agents, summaries.Options{
		Select: summaries.Codex{}.Select, Lock: filepath.Join(root, "runs", "summaries.lock")})

	// Closed before the store, after the server stops taking requests.
	titles := newTitler(store, titleMaker(root))
	defer titles.Close()

	listener, err := listenLoopback(*addr)
	if err != nil {
		flows.Close()
		return err
	}
	// Shutdown releases every child, after the server stops taking requests.
	defer flows.Close()
	picker := folderpick.New()
	defer picker.Close()
	handler, err := newHandler(store, noticeCodex(appDetect(runtimes.Options{}), summarizer.Recheck), flows, runtimes.Options{},
		agents, picker, fileopen.New(), control, summarizer.Opened, titles)
	if err != nil {
		listener.Close()
		return err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}

	// Deferred after agents.Close, so that it stops first.
	supervised := make(chan struct{})
	superviseCtx, stopSupervising := context.WithCancel(ctx)
	go func() {
		defer close(supervised)
		supervise(superviseCtx, agents, stderr)
	}()
	controlled := make(chan struct{})
	go func() {
		defer close(controlled)
		// Often enough that a queued message follows an idle report closely.
		every(superviseCtx, 500*time.Millisecond, "drive runs", control.Tick, stderr)
	}()
	summarized := make(chan struct{})
	go func() {
		defer close(summarized)
		every(superviseCtx, time.Second, "summarize runs", summarizer.Tick, stderr)
	}()
	defer func() {
		stopSupervising()
		<-supervised
		<-controlled
		<-summarized
		control.Wait()
		summarizer.Wait()
		summarizer.Close()
	}()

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

// supervise reconciles the runs with tmux until ctx is cancelled. It starts
// with the runs left by an earlier process, and leaves tmux running when it
// stops.
func supervise(ctx context.Context, agents *runs.Manager, stderr io.Writer) {
	every(ctx, 2*time.Second, "reconcile runs", agents.Reconcile, stderr)
}

// every runs fn now and then at each interval until ctx is cancelled.
func every(ctx context.Context, interval time.Duration, name string, fn func(context.Context) error, stderr io.Writer) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	last := ""
	for {
		err := fn(ctx)
		// A lasting failure is reported once.
		if err != nil && ctx.Err() == nil && err.Error() != last {
			fmt.Fprintf(stderr, "lunar: %s: %v\n", name, err)
		}
		last = ""
		if err != nil {
			last = err.Error()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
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

// appDetect is the runtime detection the app serves: the common row, with the
// no-turn model probe for signed-in runtimes that support it.
func appDetect(opts runtimes.Options) func(context.Context) runtimes.Snapshot {
	opts.ProbeModels = true
	return func(ctx context.Context) runtimes.Snapshot { return runtimes.Detect(ctx, opts) }
}

// noticeCodex wraps detect to call changed whenever Codex is found in another
// state than the last time, as after signing in or an update.
func noticeCodex(detect func(context.Context) runtimes.Snapshot, changed func()) func(context.Context) runtimes.Snapshot {
	type state struct {
		path    string
		version string
		auth    runtimes.AuthState
	}
	var mu sync.Mutex
	var last state
	return func(ctx context.Context) runtimes.Snapshot {
		snap := detect(ctx)
		for _, row := range snap.Runtimes {
			if row.ID != "codex" {
				continue
			}
			now := state{row.Install.Path, row.Version.Value, row.Auth.State}
			mu.Lock()
			if now != last {
				last = now
				changed()
			}
			mu.Unlock()
		}
		return snap
	}
}
