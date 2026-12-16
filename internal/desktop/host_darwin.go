//go:build darwin && desktop

package desktop

/*
#cgo CFLAGS: -x objective-c
#cgo LDFLAGS: -framework Cocoa -framework WebKit
#include <stdlib.h>
#include "native_darwin.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/application"
)

const (
	hookTimeout  = 5 * time.Second
	requestGrace = 2 * time.Second // as the command line gives its connections
)

// Options describe the app.
type Options struct {
	Name        string // in the menu bar and the window title
	Description string // in the About panel
	// OpenURL hands a web or mail address to the system's app for it. It gets
	// only those that have passed the checks of links.go.
	OpenURL func(ctx context.Context, address string) error
}

// Host is the app and its one window. Create it first, so that services can be
// built on it, then open the services and pass them to Run:
//
//	host, err := desktop.New(desktop.Options{Name: "Lunar"})
//	// open the services, which may use host.App and host.Window
//	err = host.Run(handler, stop)
//
// App and Window are for native features: dialogs, notifications, menus, window
// events. Nothing native exists until Run. The page cannot call Wails; what it
// may ask of the host is a route of the handler.
type Host struct {
	App    *application.App
	Window *application.WebviewWindow

	gate     *gate
	links    *links
	onQuit   []func(context.Context)
	stop     func() error
	quitOnce sync.Once
	quit     chan struct{} // closed when shut down
}

// New prepares the app and its window without showing anything.
func New(opts Options) (*Host, error) {
	// Builds without the "production" tag would load the page from there.
	os.Unsetenv("FRONTEND_DEVSERVER_URL")
	if !C.lunarInstallNavigationGuard() {
		return nil, errors.New("cannot restrict the window to Lunar's own page")
	}
	C.lunarInstallQuitGuard()
	h := &Host{gate: newGate(), quit: make(chan struct{}), links: &links{run: opts.OpenURL, warn: warn}}
	windowLinks.Store(h.links)
	h.App = application.New(application.Options{
		Name:         opts.Name,
		Description:  opts.Description,
		Logger:       slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
		ErrorHandler: h.failed,
		ShouldQuit:   func() bool { h.shutDown(); return true },
		Assets: application.AssetOptions{
			Handler: http.NotFoundHandler(),
			// In place of what Wails serves, not only of its assets.
			Middleware: func(http.Handler) http.Handler { return h.gate },
		},
		Mac: application.MacOptions{
			// Closing destroys the window, and nothing would bring it back.
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
	})
	// The default menu has a Help item that loads the Wails site in the window.
	menu := h.App.NewMenu()
	menu.AddRole(application.AppMenu)
	menu.AddRole(application.EditMenu)
	menu.AddRole(application.WindowMenu)
	h.App.Menu.SetApplicationMenu(menu)
	h.Window = h.App.Window.NewWithOptions(application.WebviewWindowOptions{
		Title: opts.Name, URL: "/", Width: 1280, Height: 820, MinWidth: 720, MinHeight: 480,
	})
	return h, nil
}

// OnQuit adds fn to what runs on Quit, in the order added, while requests are
// still answered. The page still runs scripts then, unless closing the window
// was what quit the app. fn runs off the main thread and may wait for it. Its
// context ends after a few seconds, and it must return then. Call OnQuit before
// Run.
func (h *Host) OnQuit(fn func(context.Context)) { h.onQuit = append(h.onQuit, fn) }

// Run shows the window on handler, and must be called from main on the main
// goroutine. On any Quit, be it from the menu, the Dock, a signal or logging
// out, it runs the OnQuit functions, ends the requests, calls stop once and
// exits the process without returning. If the app cannot start, it does the same
// but returns the error.
func (h *Host) Run(handler http.Handler, stop func() error) error {
	h.stop = stop
	h.gate.open(handler)
	err := h.App.Run()
	h.shutDown()
	return err
}

// shutDown does all there is to do before the process exits, and waits for it.
// Later and concurrent calls only wait.
func (h *Host) shutDown() {
	h.quitOnce.Do(func() {
		go func() {
			defer close(h.quit)
			ctx, cancel := context.WithTimeout(context.Background(), hookTimeout)
			defer cancel()
			for _, fn := range h.onQuit {
				fn(ctx)
			}
			h.gate.close(requestGrace)
			if h.stop == nil {
				return
			}
			if err := h.stop(); err != nil {
				fmt.Fprintln(os.Stderr, "lunar: stop:", err)
			}
		}()
	})
	if !C.lunarIsMainThread() {
		<-h.quit
		return
	}
	// WebKit takes responses on this thread, so blocking it would leave the
	// requests that are being answered stuck.
	for {
		select {
		case <-h.quit:
			return
		default:
			C.lunarTurnMainLoop(0.05)
		}
	}
}

// failed receives the errors of Wails, which exits right after a fatal one.
func (h *Host) failed(err error) {
	fmt.Fprintln(os.Stderr, "lunar:", err)
	var fatal *application.FatalError
	if errors.As(err, &fatal) {
		h.shutDown()
		ShowError("Lunar has to quit", fatal.Unwrap().Error())
	}
}

func warn(err error) { fmt.Fprintln(os.Stderr, "lunar:", err) }

// ShowError shows an error in a dialog and waits until it is dismissed. It works
// before and without New.
func ShowError(title, message string) {
	t, m := C.CString(title), C.CString(message)
	defer C.free(unsafe.Pointer(t))
	defer C.free(unsafe.Pointer(m))
	C.lunarShowError(t, m)
}

// OpenURL opens a web or mail address outside the app. Its errors do not contain
// the address.
func (h *Host) OpenURL(ctx context.Context, address string) error { return h.links.open(ctx, address) }

// windowLinks is the Host's, for the window's delegate.
var windowLinks atomic.Pointer[links]

//export lunarDecideNavigation
func lunarDecideNavigation(address, origin *C.char, fromMain, toMain, toNew, clicked C.bool) C.bool {
	l := windowLinks.Load()
	return C.bool(l != nil && l.decide(navigation{
		url: C.GoString(address), origin: C.GoString(origin),
		fromMain: bool(fromMain), toMain: bool(toMain), toNew: bool(toNew), clicked: bool(clicked),
	}))
}
