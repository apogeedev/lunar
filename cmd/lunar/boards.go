package main

import (
	"context"
	"fmt"

	"github.com/apogeedev/lunar/internal/profile"
	"github.com/apogeedev/lunar/internal/runs"
)

// appFactory is the serviceFactory of the Mac app: for each board, its profile
// lock and an application opened on its root with the options options returns
// for it. options is where a host attaches what belongs to one board, such as
// its notification adapter (applicationOptions.Mac.Notifier); it must not return
// the same mutable value for two boards. Boards share only what the host puts
// in the options of all of them, such as the folder chooser.
func appFactory(options func(profile.Board) applicationOptions) serviceFactory {
	return func(ctx context.Context, b profile.Board, held *profile.Lock) (*boardService, error) {
		lock := held
		if lock == nil {
			var err error
			if lock, err = profile.AcquireDesktop(b.Root); err != nil {
				return nil, err
			}
		}
		opts := options(b)
		opts.Profile = b.Name
		app, err := openApplication(ctx, b.Root, opts)
		if err != nil {
			if held == nil {
				lock.Close()
			}
			return nil, err
		}
		return &boardService{Handler: app.Handler, Start: app.Start, Cancel: app.Cancel, Left: app.ssh.LeaveSignIns, Stop: app.Stop,
			Target: app.NotificationTarget, Lock: lock, app: app, Halt: app.Halt, Pause: app.Pause,
			Folders: func(ctx context.Context) ([]string, error) {
				settings, err := app.Board.Settings(ctx)
				if err != nil {
					return nil, err
				}
				paths := make([]string, 0, len(settings.Folders))
				for _, f := range settings.Folders {
					paths = append(paths, f.Path)
				}
				return paths, nil
			},
			OrphanCleanup: func(ctx context.Context) (bool, error) {
				work, err := app.Runs.RemoteWork(ctx)
				if err != nil {
					return false, fmt.Errorf("could not check remote stop requests: %w", ErrBoardBusy)
				}
				var pending bool
				for _, run := range work {
					if run.Live() {
						continue
					}
					if run.Remote == nil || run.Remote.Stop == nil || run.EndReason != runs.Orphaned {
						return false, ErrBoardBusy
					}
					pending = true
				}
				return pending, nil
			},
			Live: func(ctx context.Context) (int, error) {
				live, err := app.Runs.Live(ctx)
				return len(live), err
			}}, nil
	}
}
