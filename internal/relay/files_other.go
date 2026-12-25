//go:build !linux

package relay

import (
	"context"

	"github.com/apogeedev/lunar/internal/remote"
)

func (c *session) readFile(context.Context, remote.Call) (remote.Reply, error) {
	return remote.Reply{}, remote.Errorf(remote.CodeUnsupportedOp, remote.NotApplied, "file reading requires Linux")
}

func (c *session) downloadFile(context.Context, remote.Call) (remote.Reply, error) {
	return remote.Reply{}, remote.Errorf(remote.CodeUnsupportedOp, remote.NotApplied, "file downloading requires Linux")
}
