//go:build darwin && desktop

package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/apogeedev/lunar/internal/desktop"
	"github.com/apogeedev/lunar/internal/desktopenv"
	"github.com/apogeedev/lunar/internal/fileopen"
	"github.com/apogeedev/lunar/internal/folderpick"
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
	name, root, err := desktopProfile()
	if err != nil {
		return err
	}
	// Files and web addresses both go to the open of macOS, never to one on PATH,
	// which could be any program and would be handed private sign-in links.
	system := fileopen.NewSystem()
	// Does not return if the app already runs on root, which then shows its window.
	host, err := desktop.New(desktop.Options{Name: name, Description: "Version " + Version + " (" + buildCommit() + ")", Root: root,
		OpenURL: systemURLOpener(system)})
	if err != nil {
		return err
	}
	lock, err := profile.AcquireDesktop(root)
	if err != nil {
		return err
	}
	defer lock.Close()
	web, err := pageFiles()
	if err != nil {
		return err
	}
	ctx := context.Background()
	picker := folderpick.NewWith(host.ChooseFolder)
	app, err := openApplication(ctx, root, applicationOptions{
		Web: desktopWeb{web}, Picker: picker, Opener: system,
		Mac: &macApp{Name: name, OpenURL: host.OpenURL, Notifier: host.Notifier()}})
	if err != nil {
		return err
	}
	host.OnNotificationClick(app.NotificationTarget)
	app.Start(ctx)
	return host.Run(desktop.Services{
		Handler: app.Handler,
		Cancel:  func() { app.Cancel(); picker.Close() },
		Stop:    func() error { return errors.Join(app.Stop(), lock.Close()) },
	})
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
