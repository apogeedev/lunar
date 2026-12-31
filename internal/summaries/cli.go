package summaries

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const defaultTurnTimeout = 2 * time.Minute

// Summarizer selects a summary model and makes bug report titles.
type Summarizer interface {
	Select(context.Context) (Model, error)
	Title(ctx context.Context, report string) (string, error)
}

var (
	_ Summarizer = Codex{}
	_ Summarizer = Claude{}
)

// runCLI runs the summarizer CLI in its own process group, all of which ends with it. What it
// prints could quote the transcript, so errors leave it out.
func runCLI(ctx context.Context, path, dir string, env, args []string, stdin string, stdout *bytes.Buffer) error {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir, cmd.Env, cmd.Stdin = dir, env, strings.NewReader(stdin)
	if stdout != nil {
		cmd.Stdout = stdout
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 500 * time.Millisecond
	err := cmd.Run()
	if cmd.Process != nil {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
