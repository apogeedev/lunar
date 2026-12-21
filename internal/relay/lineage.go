package relay

import (
	"errors"
	"fmt"
	"net"
	"slices"

	"golang.org/x/sys/unix"
)

// maxLineage bounds the ancestors looked at.
const maxLineage = 1024

// peerLineage is the lineage of the process that connected c.
func peerLineage(c *net.UnixConn) ([]int, error) {
	pid, err := peerPID(c)
	if err != nil {
		return nil, err
	}
	return lineage(pid)
}

// lineage lists the process pid, its ancestors, and the leaders of their terminal
// sessions. With the sessions, a command that was left in the background by a shell
// that has exited still belongs to the pane it came from. A process that left both
// behind belongs to none.
func lineage(pid int) ([]int, error) {
	if pid <= 1 {
		return nil, errors.New("the process cannot be seen from here")
	}
	var line []int
	add := func(pid int) {
		if pid > 1 && !slices.Contains(line, pid) {
			line = append(line, pid)
		}
	}
	for range maxLineage {
		if pid <= 1 {
			return line, nil
		}
		add(pid)
		if sid, err := unix.Getsid(pid); err == nil {
			add(sid)
		}
		parent, err := parentPID(pid)
		if err != nil {
			// It has just exited. What was found so far holds.
			return line, nil
		}
		pid = parent
	}
	return nil, fmt.Errorf("process %d has over %d ancestors", pid, maxLineage)
}
