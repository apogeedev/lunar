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
// set, and after Quit, a click only shows the window.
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
	if !C.lunarNotificationsSupported() {
		return notify.Unsupported, nil
	}
	return ask(ctx, func(h C.uintptr_t) { C.lunarNotificationPermission(h) })
}

func (n notifier) Request(ctx context.Context) (notify.Permission, error) {
	if !C.lunarNotificationsSupported() {
		return notify.Unsupported, nil
	}
	return ask(ctx, func(h C.uintptr_t) { C.lunarRequestNotifications(h) })
}

func (n notifier) Deliver(ctx context.Context, notice notify.Notice) error {
	if !C.lunarNotificationsSupported() {
		return errors.New("notifications are unsupported")
	}
	strs := []*C.char{C.CString(notice.ID), C.CString(notice.Title), C.CString(notice.Body), C.CString(notice.CardID), C.CString(notice.RunID)}
	defer func() {
		for _, s := range strs {
			C.free(unsafe.Pointer(s))
		}
	}()
	_, err := ask(ctx, func(h C.uintptr_t) { C.lunarDeliverNotification(strs[0], strs[1], strs[2], strs[3], strs[4], h) })
	return err
}

// WithdrawNotifications removes from the system the notifications whose card
// begins with prefix, and makes a later click on one that is gone do nothing.
func (h *Host) WithdrawNotifications(prefix string) {
	cs := C.CString(prefix)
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

//export lunarNotificationClicked
func lunarNotificationClicked(card, run *C.char) {
	if c := hostClicks.Load(); c != nil {
		c.click(C.GoString(card), C.GoString(run))
	}
}

// openTarget has the page open run of card, or the card's conversation without
// a run. errNotReady says to try again.
func (h *Host) openTarget(ctx context.Context, card, run string) error {
	args, err := json.Marshal([]any{card, run})
	if err != nil {
		return err
	}
	err = h.callPageWith(ctx, "open", string(args), true)
	if err != nil && err.Error() == "lunar:not-ready" {
		return errNotReady
	}
	return err
}
