// Command tmuxstop ends the tmux server of one socket for the smoke scripts,
// which share its directory with others: tmuxstop <socket>. It tells a server
// by the arguments it was started with, read whole from the kernel, which node
// cannot do, and signals it; it never connects to the socket, whose path may
// lead to another server. It exits 1, saying why, if a server of the
// socket was not seen to end. See internal/tmuxtest.StopSocket.
package main

import (
	"fmt"
	"os"

	"github.com/apogeedev/lunar/internal/tmuxtest"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: tmuxstop <socket>")
		os.Exit(2)
	}
	if err := tmuxtest.StopSocket(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
