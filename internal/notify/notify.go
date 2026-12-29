// Package notify tells the person, through the system's notifications, when an
// agent needs input or finishes while Lunar is not in front. The Mac app uses it
// in place of the page's browser notifications, whose timers WebKit suspends
// while the window is hidden.
//
// It follows the rules of cmd/lunar/web/notify-model.js: the first read only
// sets the baseline, a failed read changes nothing, and a run notifies when it
// comes to need input, when its turn ends (working to idle) and when it vanishes
// while working. Async questions notify even while Lunar is in front. Each
// switch is off until the person turns it on, and counts only while the system
// allows notifications.
//
// Nothing here is native: the Notifier is, which tests replace.
package notify

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// What a run is doing, as runs.Activity names it.
const (
	Attention = "attention"
	Idle      = "idle"
	Working   = "working"
)

// Run is a live run as one read of them found it.
type Run struct {
	ID, CardID  string
	Activity    string
	QuestionIDs []string
	Remote      *RemoteRun
}

// RemoteRun identifies the launch target and whether its activity is ready to
// compare. Prompt distinguishes successive requests while activity stays at
// attention.
type RemoteRun struct {
	Machine string `json:"machine"`
	Label   string `json:"label"`
	Paused  bool   `json:"paused,omitempty"`
	Prompt  string `json:"prompt,omitempty"`
}

func runKey(id, machine string) string {
	if machine == "" {
		return id
	}
	return "remote:" + machine + ":" + id
}

func (r Run) key() string {
	if r.Remote != nil {
		return runKey(r.ID, r.Remote.Machine)
	}
	return r.ID
}

// Kind is what a notification is about.
type Kind string

const (
	Input  Kind = "input"  // an agent came to need input
	Finish Kind = "finish" // an agent's turn, or whole run, ended
)

// Event is one thing to notify about.
type Event struct {
	Kind           Kind
	RunID, CardID  string
	QuestionID     string
	Machine, Label string
	VerifyEnd      bool
}

// Prefs are the person's two switches.
type Prefs struct{ Input, Finish bool }

func (p Prefs) on(kind Kind) bool { return kind == Input && p.Input || kind == Finish && p.Finish }

// Permission is whether the system shows Lunar's notifications.
type Permission string

const (
	Granted     Permission = "granted"
	Denied      Permission = "denied"
	Undecided   Permission = "default" // never asked; asking shows the system's question
	Unsupported Permission = "unsupported"
)

// Titles are those of the page's notifications.
var Titles = map[Kind]string{Input: "Needs your input", Finish: "Agent finished"}

// Notice is one notification. One with the ID of a shown one replaces it, and
// alerts again.
type Notice struct {
	ID            string // the run's; In makes it the profile's run's
	Title, Body   string
	CardID, RunID string // what a click opens
	// Profile is the stable ID of the board the run is of, and Subtitle its name
	// as the person sees it. Both are empty for a notice of no profile.
	Profile, Subtitle string
}

// In is the notice as one of the profile with this ID and name. Its ID then
// names the profile too, so that the notice of a run replaces only the earlier
// one of the same run of the same profile, never one of a copied board whose
// run has the same ID.
func (n Notice) In(profile, name string) Notice {
	n.Profile, n.Subtitle = profile, name
	n.ID = profile + ":" + n.ID
	return n
}

// Notifier is the system's side.
type Notifier interface {
	// Permission says what the system allows, without asking.
	Permission(ctx context.Context) (Permission, error)
	// Request asks the person, if the system has not been told yet, and returns
	// the answer. Call it only on the person's own action.
	Request(ctx context.Context) (Permission, error)
	Deliver(ctx context.Context, n Notice) error
	// Foreground says whether the person is looking at what this notifier
	// notifies about: Lunar, or in the Mac app the profile shown while Lunar is
	// in front. When unsure it says yes, which costs a notification rather than
	// adding one.
	Foreground(ctx context.Context) bool
}

// Baseline is the runs by ID that the next read is compared with.
type Baseline map[string]Run

// Next is the baseline after a read; nil runs are a failed read, which tells
// nothing and so changes nothing.
func Next(prev Baseline, runs []Run) Baseline {
	if runs == nil {
		return prev
	}
	next := make(Baseline, len(runs))
	for _, run := range runs {
		key := run.key()
		if run.Remote != nil && run.Remote.Paused {
			run.Activity = ""
			if was, ok := prev[key]; ok {
				run = was
			}
		}
		next[key] = run
	}
	return next
}

// Transitions is what happened between prev, a baseline or nil before the first
// read, and next, a read or nil for a failed one, that prefs ask about. Only
// async questions notify in the foreground.
func Transitions(prev Baseline, next []Run, prefs Prefs, background bool) []Event {
	if prev == nil || next == nil {
		return nil
	}
	var found []Event
	add := func(kind Kind, run Run, vanished bool, questionID string) {
		if prefs.on(kind) {
			event := Event{Kind: kind, RunID: run.ID, CardID: run.CardID, QuestionID: questionID}
			if run.Remote != nil {
				event.Machine, event.Label = run.Remote.Machine, run.Remote.Label
				event.VerifyEnd = vanished
			}
			found = append(found, event)
		}
	}
	listed := make(map[string]bool, len(next))
	for _, run := range next {
		key := run.key()
		listed[key] = true
		if run.Remote != nil && run.Remote.Paused {
			continue
		}
		was, known := prev[key]
		newPrompt := run.Remote != nil && was.Remote != nil && run.Remote.Prompt != was.Remote.Prompt
		if background && run.Activity == Attention && (!known || was.Activity != Attention || newPrompt) {
			add(Input, run, false, "")
		}
		for _, id := range run.QuestionIDs {
			if !slices.Contains(was.QuestionIDs, id) {
				add(Input, run, false, id)
			}
		}
		if background && run.Activity == Idle && known && was.Activity == Working {
			add(Finish, run, false, "")
		}
	}
	for key, run := range prev {
		if background && run.Activity == Working && !listed[key] {
			add(Finish, run, true, "")
		}
	}
	return found
}

// Watcher reads the live runs and notifies about them.
type Watcher struct {
	// Read returns the live runs. It is called only while a switch is on and the
	// system allows notifications.
	Read func(ctx context.Context) ([]Run, error)
	// Prefs reads the switches.
	Prefs func(ctx context.Context) (Prefs, error)
	// Title returns what a card's notification says, its title; the card ID if
	// that cannot be read.
	Title func(ctx context.Context, cardID string) string
	// Ended confirms that a vanished remote run really finished.
	Ended    func(ctx context.Context, event Event) (bool, error)
	Notifier Notifier
	// Log receives failures, each lasting one once.
	Log func(error)

	mu       sync.Mutex // one Tick at a time
	baseline Baseline
	last     string
}

// Run ticks now and at each interval until ctx ends, and returns then.
func (w *Watcher) Run(ctx context.Context, interval time.Duration) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		w.Tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Tick reads the runs once and delivers what changed since the last read.
func (w *Watcher) Tick(ctx context.Context) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.report(ctx, w.tick(ctx))
}

func (w *Watcher) tick(ctx context.Context) error {
	prefs, err := w.Prefs(ctx)
	if err != nil {
		return fmt.Errorf("read notification preferences: %w", err)
	}
	if !prefs.Input && !prefs.Finish {
		// What happens while off is never compared with.
		w.baseline = nil
		return nil
	}
	permission, err := w.Notifier.Permission(ctx)
	if err != nil {
		return fmt.Errorf("read notification permission: %w", err)
	}
	if permission != Granted {
		w.baseline = nil
		return nil
	}
	runs, err := w.Read(ctx)
	if err != nil {
		return fmt.Errorf("read live runs: %w", err)
	}
	if runs == nil {
		runs = []Run{}
	}
	found := Transitions(w.baseline, runs, prefs, !w.Notifier.Foreground(ctx))
	w.baseline = Next(w.baseline, runs)
	var errs []error
	for _, event := range found {
		if event.VerifyEnd {
			if w.Ended == nil {
				continue
			}
			ended, err := w.Ended(ctx, event)
			if err != nil {
				errs = append(errs, fmt.Errorf("verify remote run end: %w", err))
			}
			if !ended {
				continue
			}
		}
		body := w.Title(ctx, event.CardID)
		if event.Label != "" {
			body += " · " + event.Label
		}
		id := runKey(event.RunID, event.Machine)
		if event.QuestionID != "" {
			id += ":question:" + event.QuestionID
		}
		if err := w.Notifier.Deliver(ctx, Notice{
			ID: id, Title: Titles[event.Kind], Body: body,
			CardID: event.CardID, RunID: event.RunID,
		}); err != nil {
			errs = append(errs, fmt.Errorf("deliver a notification: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (w *Watcher) report(ctx context.Context, err error) {
	if err == nil || ctx.Err() != nil {
		w.last = ""
		return
	}
	if err.Error() != w.last && w.Log != nil {
		w.Log(err)
	}
	w.last = err.Error()
}
