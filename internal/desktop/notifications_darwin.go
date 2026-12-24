//go:build darwin && desktop

package desktop

/*
#include <stdlib.h>
#include "native_darwin.h"
*/
import "C"

import (
	"context"
	"encoding/json"
	"errors"
	"runtime/cgo"
	"sync/atomic"
	"unsafe"

	"github.com/apogeedev/lunar/internal/notify"
)

// notifier is the system's notifications, as notify.Notifier. Only an app bundle
// has them; elsewhere they are unsupported.
type notifier struct{ h *Host }

// Notifier is the app's notify.Notifier. Clicks on what it delivers show the
// window and open what OnNotificationClick says, once the page is ready.
func (h *Host) Notifier() notify.Notifier { return notifier{h} }

// OnNotificationClick sets what a click on a notification opens. Until it is
// set, and after Quit, a click only shows the window. What it opens, the page
// opens through lunarHost.notification of desktop/platform.js: in the board it
// shows, or after switching to the target's as a manual switch does.
func (h *Host) OnNotificationClick(target Target) { h.clicks.setTarget(target) }

type answer struct {
	permission notify.Permission
	err        error
}

// ask calls fn with a handle that lunarNotificationAnswered answers, and waits.
func ask(ctx context.Context, fn func(C.uintptr_t)) (notify.Permission, error) {
	ch := make(chan answer, 1) // buffered, as nobody may be waiting any more
	fn(C.uintptr_t(cgo.NewHandle(ch)))
	select {
	case a := <-ch:
		return a.permission, a.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (n notifier) Permission(ctx context.Context) (notify.Permission, error) {
	if HiddenFixture {
		return notify.Unsupported, nil
	}
	if !C.lunarNotificationsSupported() {
		return notify.Unsupported, nil
	}
	return ask(ctx, func(h C.uintptr_t) { C.lunarNotificationPermission(h) })
}

func (n notifier) Request(ctx context.Context) (notify.Permission, error) {
	if HiddenFixture {
		return "", fixtureDenied("request notification permission")
	}
	if !C.lunarNotificationsSupported() {
		return notify.Unsupported, nil
	}
	return ask(ctx, func(h C.uintptr_t) { C.lunarRequestNotifications(h) })
}

func (n notifier) Deliver(ctx context.Context, notice notify.Notice) error {
	if HiddenFixture {
		return fixtureDenied("deliver notification")
	}
	if !C.lunarNotificationsSupported() {
		return errors.New("notifications are unsupported")
	}
	strs := []*C.char{C.CString(notice.ID), C.CString(notice.Title), C.CString(notice.Subtitle), C.CString(notice.Body),
		C.CString(notice.Profile), C.CString(notice.CardID), C.CString(notice.RunID)}
	defer func() {
		for _, s := range strs {
			C.free(unsafe.Pointer(s))
		}
	}()
	_, err := ask(ctx, func(h C.uintptr_t) {
		C.lunarDeliverNotification(strs[0], strs[1], strs[2], strs[3], strs[4], strs[5], strs[6], h)
	})
	return err
}

// WithdrawNotifications removes from the system the notifications, shown or
// pending, of the profile with the ID, and those of no other profile. A click on
// one still shown somewhere finds no profile to open it in.
func (h *Host) WithdrawNotifications(profile string) {
	if HiddenFixture || profile == "" {
		return
	}
	cs := C.CString(profile)
	defer C.free(unsafe.Pointer(cs))
	C.lunarWithdrawNotifications(cs)
}

func (n notifier) Foreground(ctx context.Context) bool {
	ch := make(chan bool, 1)
	C.lunarAskForeground(C.uintptr_t(cgo.NewHandle(ch)))
	select {
	case front := <-ch:
		return front
	case <-ctx.Done():
		return true
	case <-n.h.quit.done:
		return true
	}
}

//export lunarNotificationAnswered
func lunarNotificationAnswered(handle C.uintptr_t, permission C.int, failure *C.char) {
	h := cgo.Handle(handle)
	defer h.Delete()
	var a answer
	switch permission {
	case 1:
		a.permission = notify.Granted
	case 2:
		a.permission = notify.Denied
	default:
		a.permission = notify.Undecided
	}
	if failure != nil {
		a.err = errors.New(C.GoString(failure))
	}
	h.Value().(chan answer) <- a
}

//export lunarForegroundAnswered
func lunarForegroundAnswered(handle C.uintptr_t, front C.bool) {
	h := cgo.Handle(handle)
	defer h.Delete()
	h.Value().(chan bool) <- bool(front)
}

// hostClicks is the Host's, for the notification delegate.
var hostClicks atomic.Pointer[clicks]

// lunarProfileNotificationClicked is a click on a notification that names its
// profile, as the delegate reports it; profile is empty for one that does not.
//
//export lunarProfileNotificationClicked
func lunarProfileNotificationClicked(profile, card, run *C.char) {
	if HiddenFixture {
		fixtureDenied("notification click")
		return
	}
	if c := hostClicks.Load(); c != nil {
		c.click(C.GoString(profile), C.GoString(card), C.GoString(run))
	}
}

// lunarNotificationClicked is a click on a notification without a profile of
// its own: one of an earlier build, whose card may carry the profile's ID in
// front ("<id>:<card>") or no profile at all. Kept for the QA driver too.
//
//export lunarNotificationClicked
func lunarNotificationClicked(card, run *C.char) {
	if HiddenFixture {
		fixtureDenied("notification click")
		return
	}
	if c := hostClicks.Load(); c != nil {
		c.click("", C.GoString(card), C.GoString(run))
	}
}

// openTarget has the page open run of card of profile, or the card's
// conversation without a run, switching to the profile first through the switch
// of profiles.js if the page is of another. errNotReady says to try again: the
// page has not loaded, or is being replaced by a switch.
func (h *Host) openTarget(ctx context.Context, profile, card, run string) error {
	args, err := json.Marshal([]any{profile, card, run})
	if err != nil {
		return err
	}
	err = h.callPageWith(ctx, "notification", string(args), true)
	if err != nil && err.Error() == "lunar:not-ready" {
		return errNotReady
	}
	return err
}
