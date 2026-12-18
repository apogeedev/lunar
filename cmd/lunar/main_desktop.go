//go:build darwin && desktop

package main

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"os"

	"github.com/apogeedev/lunar/internal/desktop"
	"github.com/apogeedev/lunar/internal/desktopenv"
	"github.com/apogeedev/lunar/internal/fileopen"
	"github.com/apogeedev/lunar/internal/folderpick"
	"github.com/apogeedev/lunar/internal/notify"
	"github.com/apogeedev/lunar/internal/profile"
)

// The Mac app. It takes no arguments, and its data root comes from
// desktopProfile, which each kind of build defines for itself:
//
//	-tags desktop,production   the app, on the user's profile
//	-tags desktop              a development build, on a profile of its own
//	-tags desktop,liveweb      the same, with the page read from the checkout
//	-tags desktop,fixture      scripted agents, on a temporary root
func main() {
	if err := runDesktop(); err != nil {
		fmt.Fprintln(os.Stderr, "lunar:", err)
		desktop.ShowError("Lunar could not start", err.Error())
		os.Exit(1)
	}
}

// runDesktop returns only if the app could not start. Quit exits the process.
func runDesktop() error {
	ignored, err := desktopenv.Setup()
	if err != nil {
		return err
	}
	if ignored > 0 {
		fmt.Fprintf(os.Stderr, "lunar: ignored %d entries of %s that are not absolute paths\n", ignored, desktopenv.OverrideVar)
	}
	name, layout, err := desktopProfile()
	if err != nil {
		return err
	}
	// Files and web addresses both go to the open of macOS, never to one on PATH,
	// which could be any program and would be handed private sign-in links.
	system := fileopen.NewSystem()
	// Does not return if the app already runs on this installation, which then
	// shows its window. The key is the catalog's directory: it does not depend on
	// the board selected, or on any board.
	host, err := desktop.New(desktop.Options{Name: name, Description: "Version " + Version + " (" + buildCommit() + ")", Instance: layout.Dir,
		OpenURL: systemURLOpener(system)})
	if err != nil {
		return err
	}
	web, err := pageFiles()
	if err != nil {
		return err
	}
	catalog, err := profile.Open(layout)
	if err != nil {
		return err
	}
	ctx := context.Background()
	// One chooser for the app: two boards never open two panels.
	picker := folderpick.NewWith(host.ChooseFolder)
	var boards *coordinator
	boards = newCoordinator(coordinatorOptions{Catalog: catalog, Factory: appFactory(func(b profile.Board) applicationOptions {
		return applicationOptions{
			Web: desktopWeb{web}, Picker: picker, Opener: system,
			Mac: &macApp{Name: name, OpenURL: host.OpenURL, Profiles: boards,
				// Each board has its own adapter. Until notifications say which
				// board they are about, only the one in view notifies, as before.
				Notifier: inViewNotifier{host.Notifier(), boards, b.ID}}}
	}), OnRemoved: func(b profile.Board) {
		// What the board told the system is no longer anything: withdraw it, and
		// a click on one that is still shown finds no board to open it in.
		host.WithdrawNotifications(scopeCard(b.ID, ""))
	}})
	if err := boards.Start(ctx); err != nil {
		return err
	}
	if err := registerImport(boards, catalog, layout, picker); err != nil {
		return err
	}
	if err := registerDelete(boards); err != nil {
		return err
	}
	boards.CleanupDetached()
	host.OnNotificationClick(boards.NotificationTarget)
	return host.Run(desktop.Services{
		Handler: boards,
		Cancel:  func() { boards.Cancel(); picker.Close() },
		Stop:    boards.Stop,
	})
}

// inViewNotifier gives the notifications of one board to the system only while
// the window shows that board, and is the place for what tells boards apart.
type inViewNotifier struct {
	notify.Notifier
	boards *coordinator
	id     string
}

func (n inViewNotifier) Deliver(ctx context.Context, notice notify.Notice) error {
	if n.boards.Active() != n.id {
		return nil
	}
	// The card carries the board, so that a click on this notification, even
	// after a switch or the board's deletion, is not read in another board that
	// has a card of the same ID.
	notice.CardID = scopeCard(n.id, notice.CardID)
	return n.Notifier.Deliver(ctx, notice)
}

// systemURLOpener hands a validated address, as the one argument, to the
// opener's program. The address is checked by the desktop host before this.
func systemURLOpener(o *fileopen.Opener) func(ctx context.Context, address string) error {
	return func(ctx context.Context, address string) error { return o.Run(ctx, address) }
}

//go:embed desktop/platform.js
var desktopFiles embed.FS

// desktopWeb is the page with the app's own platform.js in place of the
// browser's.
type desktopWeb struct{ fs.FS }

func (w desktopWeb) Open(name string) (fs.File, error) {
	if name == "platform.js" {
		return desktopFiles.Open("desktop/platform.js")
	}
	return w.FS.Open(name)
}
