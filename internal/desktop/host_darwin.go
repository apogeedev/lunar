//go:build darwin && desktop

package desktop

/*
#cgo CFLAGS: -x objective-c
#cgo LDFLAGS: -framework Cocoa -framework WebKit -framework UserNotifications
#include <stdlib.h>
#include "native_darwin.h"
*/
import "C"

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/cgo"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

// Options describe the app.
type Options struct {
	Name        string // in the menu bar and the window title
	Description string // in the About panel
	// Instance names the installation: one app per value runs at a time, and a
	// second launch shows the first one's window. It must not depend on which
	// board is selected, so use the application directory of the catalog.
	Instance string
	// OpenURL hands a web or mail address to the system's app for it. It gets
	// only those that have passed the checks of links.go.
	OpenURL func(ctx context.Context, address string) error
}

// Host is the app and its one window. Create it first, so that services can be
// built on it, then open the services and pass them to Run:
//
//	host, err := desktop.New(desktop.Options{Name: "Lunar", Instance: dir})
//	// open the services, which may use host.App and host.Window
//	err = host.Run(desktop.Services{Handler: handler, Stop: stop})
//
// App and Window are for native features: dialogs, notifications, menus, window
// events. Nothing native exists until Run. The page cannot call Wails; what it
// may ask of the host is a route of the handler.
//
// Closing the window only hides it: the page keeps its route and its drafts, and
// the services go on. Activate brings it back. Quitting is what stops them.
type Host struct {
	App    *application.App
	Window *application.WebviewWindow

	gate     *gate
	links    *links
	quit     *quit
	restart  *restartAttempt // main thread, only inside the initiating terminate call
	quitting bool
	clicks   *clicks     // on notifications
	signaled atomic.Bool // asked to quit by a signal, so nobody may be there to answer

	mu        sync.Mutex
	hideLater bool // hide once out of full screen
}

// Services are what the window shows and what Quit ends.
type Services struct {
	Handler http.Handler
	// Cancel ends what waits for the person, such as an open dialog or a sign-in,
	// so that the requests waiting for it end too. Optional.
	Cancel func()
	// Stop closes everything, once no request is left, and releases the data root
	// last.
	Stop func() error
}

// New prepares the app and its window without showing anything. If an app
// already runs for the same Instance, New makes that one show its window and exits
// the process, so call it before opening or locking anything.
func New(opts Options) (*Host, error) {
	// Builds without the "production" tag would load the page from there.
	os.Unsetenv("FRONTEND_DEVSERVER_URL")
	if !C.lunarInstallNavigationGuard() {
		return nil, errors.New("cannot restrict the window to Lunar's own page")
	}
	C.lunarInstallQuitGuard()
	h := newHost(opts)
	windowLinks.Store(h.links)
	hostClicks.Store(h.clicks)
	if !HiddenFixture {
		C.lunarInstallNotificationDelegate()
	}
	h.App = application.New(application.Options{
		Mac:          application.MacOptions{ActivationPolicy: activationPolicy()},
		Name:         opts.Name,
		Description:  opts.Description,
		Logger:       slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
		ErrorHandler: h.failed,
		ShouldQuit:   h.shouldQuit,
		Assets: application.AssetOptions{
			Handler: http.NotFoundHandler(),
			// In place of what Wails serves, not only of its assets.
			Middleware: func(http.Handler) http.Handler { return h.gate },
		},
		// Named after the installation, so every kind of build and every fixture has its own.
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID:               InstanceID(opts.Instance),
			OnSecondInstanceLaunch: func(application.SecondInstanceData) { h.Activate() },
		},
		// Its handler quits from the main dispatch queue, which would then stand
		// still during the shutdown.
		DisableDefaultSignalHandler: true,
	})
	h.App.Menu.SetApplicationMenu(h.menu(opts.Name))
	h.Window = h.App.Window.NewWithOptions(application.WebviewWindowOptions{
		Hidden: HiddenFixture, Title: opts.Name, URL: "/", Width: 1280, Height: 820, MinWidth: 720, MinHeight: 480,
	})
	h.Window.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		e.Cancel() // or Wails destroys the window and its page
		h.hide()
	})
	h.Window.OnWindowEvent(events.Mac.WindowDidExitFullScreen, func(*application.WindowEvent) {
		h.mu.Lock()
		hide := h.hideLater
		h.hideLater = false
		h.mu.Unlock()
		if hide {
			h.Window.Hide()
		}
	})
	// A click on the Dock icon, or opening the app again.
	h.App.Event.OnApplicationEvent(events.Mac.ApplicationShouldHandleReopen, func(e *application.ApplicationEvent) {
		if !e.Context().HasVisibleWindows() {
			h.Activate()
		}
	})
	h.App.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		h.quitOnSignals()
		h.clicks.start()
	})
	return h, nil
}

func newHost(opts Options) *Host {
	h := &Host{gate: newGate(), quit: newQuit(), links: &links{run: opts.OpenURL, warn: warn}}
	h.clicks = newClicks(h.Activate, h.openTarget, warn)
	if HiddenFixture {
		h.links.run = func(context.Context, string) error { return fixtureDenied("open URL") }
	}
	h.quit.saves = []func(context.Context) error{func(ctx context.Context) error { return h.callPage(ctx, "save") }}
	h.quit.drain = func() bool { return h.gate.close(requestGrace) }
	h.quit.report = func(err error) {
		fmt.Fprintln(os.Stderr, "lunar:", err)
		if HiddenFixture {
			fixtureDenied("shutdown failed")
		}
	}
	return h
}

// menu is the menu bar. The menus of Wails have items that do nothing on macOS,
// a Help that loads its own site in the window, and a Delete on the bare
// Backspace key.
func (h *Host) menu(name string) *application.Menu {
	bar := application.NewMenu()
	if HiddenFixture {
		// Wails installs its default native commands when given a nil menu.
		return bar
	}

	app := bar.AddSubmenu(name)
	app.AddRole(application.About)
	app.AddSeparator()
	app.Add("Settings…").SetAccelerator("CmdOrCtrl+,").OnClick(h.command("settings"))
	app.AddSeparator()
	app.AddRole(application.ServicesMenu)
	app.AddSeparator()
	app.AddRole(application.Hide)
	app.AddRole(application.HideOthers)
	app.AddRole(application.ShowAll)
	app.AddSeparator()
	app.AddRole(application.Quit)

	bar.AddSubmenu("File").AddRole(application.CloseWindow)

	edit := bar.AddSubmenu("Edit")
	edit.AddRole(application.Undo)
	edit.AddRole(application.Redo)
	edit.AddSeparator()
	edit.AddRole(application.Cut)
	edit.AddRole(application.Copy)
	edit.AddRole(application.Paste)
	edit.AddRole(application.Delete)
	edit.FindByRole(application.Delete).RemoveAccelerator()
	edit.AddRole(application.SelectAll)
	edit.AddSeparator()
	edit.AddRole(application.SpeechMenu)

	history := bar.AddSubmenu("History")
	history.Add("Back").SetAccelerator("CmdOrCtrl+[").OnClick(h.command("back"))
	history.Add("Forward").SetAccelerator("CmdOrCtrl+]").OnClick(h.command("forward"))

	addDevelopMenu(h, bar)

	window := bar.AddSubmenu("Window")
	window.AddRole(application.Minimise)
	window.AddRole(application.Zoom)
	window.AddRole(application.ToggleFullscreen)
	window.AddSeparator()
	window.AddRole(application.BringAllToFront)
	return bar
}

// command is a menu action that the page carries out, in view.
func (h *Host) command(name string) func(*application.Context) {
	return func(*application.Context) {
		if HiddenFixture {
			fixtureDenied("menu command")
			return
		}
		h.Activate()
		ctx, cancel := context.WithTimeout(context.Background(), saveTimeout)
		defer cancel()
		if err := h.callPage(ctx, name); err != nil {
			fmt.Fprintf(os.Stderr, "lunar: %s: %v\n", name, err)
		}
	}
}

// Activate shows the window, where the person left it, and brings the app to the
// front. It works on any goroutine and whether the window is hidden, minimized or
// in view already, but only once Run has started the app.
func (h *Host) Activate() {
	if HiddenFixture {
		fixtureDenied("activate")
		return
	}
	h.mu.Lock()
	h.hideLater = false
	h.mu.Unlock()
	// App.Show crashes on any other thread.
	application.InvokeSync(func() {
		h.App.Show()
		h.Window.Show()
		h.Window.UnMinimise()
		h.Window.Focus()
	})
}

// hide takes the window off the screen. A window hidden in full screen would
// leave its empty space behind, so it leaves that first.
func (h *Host) hide() {
	if !h.Window.IsFullscreen() {
		h.Window.Hide()
		return
	}
	h.mu.Lock()
	h.hideLater = true
	h.mu.Unlock()
	h.Window.UnFullscreen()
}

// OnQuit adds fn to what runs when the app is asked to quit, in the order added,
// after the page has saved what it registered with beforeQuit in platform.js.
// Everything still works then: requests are answered and the page runs. If fn
// fails, the person is told and may go on using the app, so fn must not end
// anything, and it runs again at the next Quit. fn runs off the main thread and
// may wait for it. All of them, the page included, share a few seconds, after
// which their context ends and they count as failed. Call OnQuit before Run.
func (h *Host) OnQuit(fn func(context.Context) error) { h.quit.saves = append(h.quit.saves, fn) }

// ChooseFolder asks for one existing folder in a panel attached to the window. It
// is a folderpick.Choose, for folderpick.NewWith, which lets no two panels open
// at once. Call it off the main thread, after Run.
func (h *Host) ChooseFolder(ctx context.Context) (string, error) {
	if HiddenFixture {
		return "", fixtureDenied("choose folder")
	}
	return folderPanel{show: h.showFolderPanel, dismiss: h.dismissFolderPanel}.choose(ctx)
}

// showFolderPanel waits for the answer, which is empty if the person cancels.
func (h *Host) showFolderPanel() (string, error) {
	return h.App.Dialog.OpenFileWithOptions(&application.OpenFileDialogOptions{
		CanChooseDirectories: true,
		ResolvesAliases:      true,
		Message:              "Choose a folder for Lunar",
		ButtonText:           "Choose",
		Window:               h.Window,
	}).PromptForSingleSelection()
}

func (h *Host) dismissFolderPanel() {
	application.InvokeAsync(func() {
		if window := h.Window.NativeWindow(); window != nil {
			C.lunarDismissFolderPanel(window)
		}
	})
}

// Run shows the window on the services, and must be called from main on the main
// goroutine. On any Quit, be it from the menu, the Dock, a signal or logging
// out, it saves as OnQuit says, which may call the Quit off. Then it calls
// Cancel, ends the requests, calls Stop, all once and for a limited time, and
// exits the process without returning. If the app cannot start, it does the same
// without saving but returns the error.
func (h *Host) Run(s Services) error {
	cancel := s.Cancel
	if cancel == nil {
		cancel = func() {}
	}
	// Clicks on notifications read the stores, which Stop closes.
	h.quit.cancel = func() { h.clicks.close(); cancel() }
	if s.Stop != nil {
		h.quit.stop = s.Stop
	}
	// macOS slows down the timers of an app without a visible window, and with them
	// the delivery of queued messages.
	C.lunarStayAwake()
	h.gate.open(s.Handler)
	err := h.App.Run()
	wait(h.quit.shutDown())
	return err
}

// shouldQuit answers macOS, on the main thread, and has shut down if it agrees.
// terminateOnce keeps it from being asked twice at a time.
func (h *Host) shouldQuit() bool {
	h.quitting = true
	defer func() { h.quitting = false }()
	r := h.restart
	if r != nil && (!r.Valid() || h.signaled.Load()) {
		return false
	}
	var err error
	saved := make(chan struct{})
	go func() {
		defer close(saved)
		if r == nil {
			err = h.quit.save()
			return
		}
		// Require the initiating page to still exist and own this action.
		saves := []func(context.Context) error{r.save}
		err = runSaves(append(saves, h.quit.saves[1:]...))
	}()
	wait(saved)
	if r != nil && (err != nil || !r.Valid() || h.signaled.Load()) {
		return false
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "lunar: save before quitting:", err)
		if HiddenFixture {
			fixtureDenied("save before quitting failed")
		} else if !h.signaled.Load() && !h.quitAnyway(err) {
			h.Activate()
			return false
		}
	}
	wait(h.quit.shutDown())
	if r != nil {
		r.Finish(h.quit.authorized(r.Restart, h.signaled.Load))
	}
	return true
}

// quitAnyway asks whether to lose what could not be saved. A signal meanwhile
// answers yes.
func (h *Host) quitAnyway(err error) bool {
	m := C.CString(err.Error())
	defer C.free(unsafe.Pointer(m))
	return bool(C.lunarAskQuitAnyway(m))
}

func (h *Host) quitOnSignals() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		for range signals {
			h.signaled.Store(true)
			C.lunarQuit()
		}
	}()
}

// wait returns when done is closed. On the main thread it keeps the run loop
// turning: WebKit takes responses and reports results there, so blocking it would
// leave what is being waited for stuck.
func wait(done <-chan struct{}) {
	if !C.lunarIsMainThread() {
		<-done
		return
	}
	for {
		select {
		case <-done:
			return
		default:
			C.lunarTurnMainLoop(0.05)
		}
	}
}

// callPage runs a function of lunarHost, which desktop/platform.js defines, and
// waits until the promise it returns is settled. A page that has not loaded has
// nothing to do, and that is no error.
func (h *Host) callPage(ctx context.Context, name string) error {
	return h.callPageWith(ctx, name, "[]", false)
}

// callPageWith is callPage with arguments, a JSON array. If required, a page
// without lunarHost fails with "lunar:not-ready".
func (h *Host) callPageWith(ctx context.Context, name, args string, required bool) error {
	answer := make(chan error, 1) // buffered, as nobody may be waiting any more
	handle := cgo.NewHandle(answer)
	n, a := C.CString(name), C.CString(args)
	defer C.free(unsafe.Pointer(n))
	defer C.free(unsafe.Pointer(a))
	C.lunarCallPageWith(n, a, C.bool(required), C.uintptr_t(handle))
	select {
	case err := <-answer:
		return err
	case <-ctx.Done():
		return errors.New("The window did not answer in time.")
	}
}

//export lunarPageAnswered
func lunarPageAnswered(handle C.uintptr_t, failure *C.char) {
	answer := cgo.Handle(handle)
	defer answer.Delete()
	var err error
	if failure != nil {
		err = errors.New(strings.TrimPrefix(C.GoString(failure), "Error: "))
	}
	answer.Value().(chan error) <- err
}

// failed receives the errors of Wails, which exits right after a fatal one.
func (h *Host) failed(err error) {
	fmt.Fprintln(os.Stderr, "lunar:", err)
	var fatal *application.FatalError
	if errors.As(err, &fatal) {
		h.signaled.Store(true)
		wait(h.quit.shutDown())
		ShowError("Lunar has to quit", fatal.Unwrap().Error())
	}
}

func warn(err error) { fmt.Fprintln(os.Stderr, "lunar:", err) }

// ShowError shows an error in a dialog and waits until it is dismissed. It works
// before and without New.
func ShowError(title, message string) {
	if HiddenFixture {
		fixtureDenied(title)
		return
	}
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

func activationPolicy() application.ActivationPolicy {
	if HiddenFixture {
		return application.ActivationPolicyAccessory
	}
	return application.ActivationPolicyRegular
}

func fixtureDenied(action string) error {
	err := fmt.Errorf("hidden fixture: %s", action)
	fmt.Fprintln(os.Stderr, err)
	return err
}

func (h *Host) updatePage(ctx context.Context, name, token string) error {
	args, _ := json.Marshal([]string{token})
	return h.callPageWith(ctx, name, string(args), true)
}

func (h *Host) UpdateGesture(ctx context.Context, token string) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return h.updatePage(ctx, "consumeUpdateClick", token) == nil
}

// Restart waits off the request stack for WebKit to acknowledge the POST.
// A menu Quit can never take ownership of a pending installer.
func (h *Host) Restart(r Restart) {
	finish := r.Finish
	var once sync.Once
	r.Finish = func(ok bool) {
		once.Do(func() {
			finish(ok)
			if !ok {
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					_ = h.updatePage(ctx, "cancelUpdate", r.Token)
				}()
			}
		})
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if h.updatePage(ctx, "updateReceived", r.Token) != nil {
			r.Finish(false)
			return
		}
		run := func() {
			h.terminateForRestart(&restartAttempt{r, func(ctx context.Context) error {
				return h.updatePage(ctx, "saveUpdate", r.Token)
			}}, func() { C.lunarTerminateNow() })
		}
		C.lunarScheduleRestart(C.uintptr_t(cgo.NewHandle(run)))
	}()
}

//export lunarRestartOnMain
func lunarRestartOnMain(handle C.uintptr_t) {
	run := cgo.Handle(handle)
	defer run.Delete()
	run.Value().(func())()
}

type restartAttempt struct {
	Restart
	save func(context.Context) error
}

// AppKit asks shouldQuit synchronously. If it never asks, or refuses, no
// part of the attempt may remain available to a later menu or signal Quit.
func (h *Host) terminateForRestart(r *restartAttempt, terminate func()) {
	defer r.Finish(false)
	if h.quitting || h.signaled.Load() || !r.Valid() {
		return
	}
	h.restart = r
	defer func() { h.restart = nil }()
	terminate()
}
