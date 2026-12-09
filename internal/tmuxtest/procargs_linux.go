package tmuxtest

import (
	"fmt"
	"os"
	"strings"
)

// procArgs reads the executable and arguments of process pid from /proc, with
// each argument whole.
func procArgs(pid int) (exe string, argv []string, err error) {
	exe, err = os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return "", nil, err
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return "", nil, err
	}
	return exe, strings.Split(strings.TrimRight(string(data), "\x00"), "\x00"), nil
}
