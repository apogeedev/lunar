package main

import (
	"context"
	"errors"

	"github.com/apogeedev/lunar/internal/notify"
)

// profileNotifier is the notify.Notifier of one board of the Mac app: each board
// has its own, around the app's one system notifier, and its own watcher, with
// its own two switches. Permission is the system's, for the whole app.
//
//   - A board is in front only while the window shows it and the person is
//     looking at Lunar. The other boards are in the background then, and notify
//     as they do while Lunar is hidden.
//   - What it delivers carries the board: its name for the banner, its ID for a
//     click, and an identifier with the ID, so that boards copied from one
//     another, whose runs have the same IDs, never replace each other's. The
//     notice already carries the remote target's name and machine-scoped ID.
//   - A board the coordinator no longer has delivers nothing.
type profileNotifier struct {
	notify.Notifier
	boards *coordinator
	id     string
}

// errNoBoard is a delivery for a board that is gone.
var errNoBoard = errors.New("the profile is gone")

func (n profileNotifier) Foreground(ctx context.Context) bool {
	// Only the board shown can be in front, and asking AppKit takes a turn of
	// the main loop, so that is the first question.
	return n.boards.Active() == n.id && n.Notifier.Foreground(ctx)
}

func (n profileNotifier) Deliver(ctx context.Context, notice notify.Notice) error {
	name, ok := n.boards.BoardName(n.id)
	if !ok {
		return errNoBoard
	}
	return n.Notifier.Deliver(ctx, notice.In(n.id, name))
}
