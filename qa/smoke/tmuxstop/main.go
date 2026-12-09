// Command tmuxstop ends the tmux server of one socket for the smoke scripts,
// which share its directory with others: tmuxstop [-tmux path] <socket>. It
// tells a server by the arguments it was started with, read whole from the
// kernel, which node cannot do. It exits 1, saying why, if a server of the
// socket was not seen to end. See internal/tmuxtest.StopSocket.
package main

import (
	"flag"
	"fmt"
	"os"

	"lunar/internal/tmuxtest"
)

func main() {
	bin := flag.String("tmux", "", "the tmux to run kill-server with (default: the one on PATH)")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: tmuxstop [-tmux path] <socket>")
		os.Exit(2)
	}
	if err := tmuxtest.StopSocket(flag.Arg(0), *bin); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
