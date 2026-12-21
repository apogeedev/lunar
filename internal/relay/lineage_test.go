package relay

import (
	"bufio"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestLineage(t *testing.T) {
	// A session leader, a shell under it, and what that shell leaves behind.
	cmd := exec.Command("/bin/sh", "-c", `/bin/sh -c 'sleep 30 & echo $!; echo $$; read x'; echo gone; read y`)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cmd.Wait() })
	lines := bufio.NewScanner(out)
	next := func() string { lines.Scan(); return lines.Text() }
	left, err := strconv.Atoi(next())
	if err != nil {
		t.Fatal(err)
	}
	shell, err := strconv.Atoi(next())
	if err != nil {
		t.Fatal(err)
	}
	line, err := lineage(left)
	if err != nil || line[0] != left {
		t.Fatalf("%v, %v", line, err)
	}
	for _, pid := range []int{shell, cmd.Process.Pid, os.Getpid()} {
		if !slices.Contains(line, pid) {
			t.Errorf("%v lacks %d", line, pid)
		}
	}
	in.Write([]byte("\n"))
	if got := next(); got != "gone" {
		t.Fatal(got)
	}
	var orphan []int
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if orphan, err = lineage(left); err == nil && !slices.Contains(orphan, shell) {
			break
		}
	}
	if err != nil || slices.Contains(orphan, shell) || slices.Contains(orphan, os.Getpid()) || !slices.Contains(orphan, cmd.Process.Pid) {
		t.Fatalf("of an orphan: %v, %v", orphan, err)
	}
	for _, pid := range []int{0, 1} {
		if line, err := lineage(pid); err == nil {
			t.Errorf("%d has %v", pid, line)
		}
	}
}

func TestPeerLineage(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "lrl")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "s"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	mine, err := net.Dial("unix", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer mine.Close()
	c, err := ln.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if line, err := peerLineage(c); err != nil || line[0] != os.Getpid() || slices.Contains(line, 1) {
		t.Fatalf("%v, %v; this is %d", line, err, os.Getpid())
	}
}
