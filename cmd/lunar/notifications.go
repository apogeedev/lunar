package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/notify"
	"github.com/apogeedev/lunar/internal/runs"
)

// notifyEvery is how often the Mac app reads the live runs for its
// notifications: as often as the page reads them while it is in view.
var notifyEvery = 2 * time.Second

// notifications is the Mac app's watcher of the live runs, which notifies
// through mac.Notifier with the preferences of the desktop state. Nil without
// either.
func (a *application) notifications(mac *macApp) *notify.Watcher {
	if mac == nil || mac.Notifier == nil || a.State == nil {
		return nil
	}
	return &notify.Watcher{
		Read: func(ctx context.Context) ([]notify.Run, error) {
			live, err := liveRuns(ctx, a.Runs, a.control)
			if err != nil {
				return nil, err
			}
			out := make([]notify.Run, len(live))
			for i, run := range live {
				out[i] = notify.Run{ID: run.ID, CardID: run.CardID, Activity: run.Activity.State}
			}
			return out, nil
		},
		Prefs: func(ctx context.Context) (notify.Prefs, error) {
			prefs, err := a.State.Notifications(ctx)
			return notify.Prefs{Input: prefs.Input, Finish: prefs.Finish}, err
		},
		Title: func(ctx context.Context, cardID string) string {
			card, err := a.Board.Card(ctx, cardID)
			if err != nil || card.Title == "" {
				return cardID
			}
			return card.Title
		},
		Notifier: mac.Notifier,
		Log:      func(err error) { fmt.Fprintln(a.log, "lunar: notifications:", err) },
	}
}

// NotificationTarget is what a click on the notification about run of card
// opens: that run, the card's conversation if the run is no longer the card's, or
// nothing (ok false) if the card is gone. It reads the stores, so call it before
// Stop.
func (a *application) NotificationTarget(ctx context.Context, card, run string) (string, string, bool) {
	if card == "" {
		return "", "", false
	}
	if _, err := a.Board.Card(ctx, card); err != nil {
		if !errors.Is(err, board.ErrCardNotFound) {
			fmt.Fprintln(a.log, "lunar: open a notification:", err)
		}
		return "", "", false
	}
	if run == "" {
		return card, "", true
	}
	if _, err := a.Runs.CardRun(ctx, card, run); err != nil {
		if !errors.Is(err, runs.ErrNotFound) {
			fmt.Fprintln(a.log, "lunar: open a notification:", err)
		}
		return card, "", true
	}
	return card, run, true
}
