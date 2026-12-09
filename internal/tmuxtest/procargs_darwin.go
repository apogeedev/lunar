package tmuxtest

import (
	"bytes"
	"encoding/binary"
	"errors"

	"golang.org/x/sys/unix"
)

// procArgs reads the executable and arguments of process pid from the kernel
// (kern.procargs2), with each argument whole.
func procArgs(pid int) (exe string, argv []string, err error) {
	buf, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return "", nil, err
	}
	// argc, the executable's path, NUL padding, then argc arguments, each
	// ending in NUL, then the environment.
	if len(buf) < 4 {
		return "", nil, errors.New("kern.procargs2: short")
	}
	argc := int(binary.LittleEndian.Uint32(buf))
	rest := buf[4:]
	end := bytes.IndexByte(rest, 0)
	if end < 0 {
		return "", nil, errors.New("kern.procargs2: no executable path")
	}
	exe, rest = string(rest[:end]), bytes.TrimLeft(rest[end:], "\x00")
	for range argc {
		end := bytes.IndexByte(rest, 0)
		if end < 0 {
			return "", nil, errors.New("kern.procargs2: arguments cut short")
		}
		argv, rest = append(argv, string(rest[:end])), rest[end+1:]
	}
	return exe, argv, nil
}
