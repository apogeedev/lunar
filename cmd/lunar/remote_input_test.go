package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

func (c *client) send(run runs.Run, id, replaces, text string) {
	c.l.t.Helper()
	if err := c.control.Send(c.l.t.Context(), run.ID, launch.Input{ID: id, Replaces: replaces, Text: text}); err != nil {
		c.l.t.Fatal(err)
	}
}

func (c *client) queue(run runs.Run) runs.Input {
	c.l.t.Helper()
	in, err := c.Runs.Input(context.Background(), run.ID, runs.Queue)
	if err != nil || in == nil {
		c.l.t.Fatalf("queue %+v, %v", in, err)
	}
	return *in
}

// said are the messages the agent got, in order, as its transcript has them.
func (c *client) said(run runs.Run) (out []string) {
	for _, line := range c.transcript(run.ID) {
		if text, ok := strings.CutPrefix(line, "user   "); ok {
			out = append(out, text)
		}
	}
	return out
}

// answered waits until the follow-up id was delivered and its turn is over, and
// checks that the agent got want and nothing else.
func (c *client) answered(run runs.Run, id string, want ...string) {
	c.l.t.Helper()
	c.wait("the delivery of "+id, func() bool { in := c.queue(run); return in.ID == id && in.State == runs.Delivered })
	c.wait("the turns to end", func() bool {
		idle := 0
		for _, line := range c.transcript(run.ID) {
			if line == "idle" {
				idle++
			}
		}
		return idle == len(want)
	})
	time.Sleep(1500 * time.Millisecond) // for a duplicate to show
	if got := c.said(run); !slices.Equal(got, want) {
		c.l.t.Fatalf("the agent got %q, want %q", got, want)
	}
	in := c.queue(run)
	if in.AckSeq == nil {
		c.l.t.Fatalf("no acknowledgment: %+v", in)
	}
	before := *in.AckSeq - 1
	events, err := c.Runs.Events(context.Background(), run.ID, runs.Page{After: &before, Limit: 1})
	if err != nil || len(events) != 1 || !strings.Contains(string(events[0].Payload), want[len(want)-1]) {
		c.l.t.Fatalf("acknowledged by %+v, %v", events, err)
	}
}

// Whatever happens to a follow-up on its way, also with a restart of Lunar before
// its fate is known, the agent gets it once.
func TestRemoteFollowUpWithoutAnAnswer(t *testing.T) {
	t.Parallel()
	drops := map[string]func(l *lab, w *wire, frame []byte){
		"before it arrives": func(l *lab, w *wire, _ []byte) { l.setDown(true) },
		// The relay takes it and types it, and no word of that comes back.
		"after typing": func(l *lab, w *wire, frame []byte) {
			l.mu.Lock()
			w.stall = make(chan struct{})
			stall := w.stall
			l.mu.Unlock()
			w.Conn.Write(frame)
			time.Sleep(time.Second)
			l.setDown(true)
			close(stall)
		},
		// The connection goes as the call does, so it may or may not arrive.
		"as it arrives": func(l *lab, w *wire, frame []byte) { w.Conn.Write(frame); l.setDown(true) },
	}
	for name, drop := range drops {
		for _, restart := range []bool{false, true} {
			t.Run(name+map[bool]string{true: ", restart"}[restart], func(t *testing.T) {
				t.Parallel()
				l := newLab(t)
				c := newClient(l)
				run := c.launch("k1", "hello")
				c.wantTranscript(run.ID, "hello", 3)
				dropped := make(chan struct{})
				l.setHook(remote.OpInput, func(w *wire, frame []byte) { drop(l, w, frame); close(dropped) })
				c.send(run, "q1", "", "go on")
				<-dropped
				if in := c.queue(run); in.State != runs.Sending {
					t.Fatalf("on its way: %+v", in)
				}
				if err := c.control.Send(t.Context(), run.ID, launch.Input{ID: "q2", Replaces: "q1", Text: "other"}); !errors.Is(err, runs.ErrConflict) {
					t.Fatalf("replaced on its way: %v", err)
				}
				if restart {
					if err := c.Stop(); err != nil {
						t.Fatal(err)
					}
					c.open()
				}
				l.setDown(false)
				c.answered(run, "q1", "hello", "go on")
				c.send(run, "q3", "", "and on")
				c.answered(run, "q3", "hello", "go on", "and on")
			})
		}
	}
}

// Follow-ups are taken, edited and withdrawn while the machine is away, by either
// of two processes. What is left is delivered once it is back and the agent idle.
func TestRemoteFollowUpsWhileAway(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	other := c.beside()
	first := "hello fixture:count=60 fixture:every=50ms"
	run := c.launch("k1", first)
	c.waitLines(run.ID, 5)
	l.setDown(true)
	c.wait("a disconnected run", func() bool { return c.run(run.ID).Disconnected })

	c.send(run, "q1", "", "one")
	other.send(run, "q2", "q1", "two")
	if err := c.control.Send(t.Context(), run.ID, launch.Input{ID: "q3", Replaces: "q1", Text: "three"}); !errors.Is(err, runs.ErrConflict) {
		t.Fatalf("replaced what another process had: %v", err)
	}
	if in, err := c.control.Cancel(t.Context(), run.ID, "q2", "x1"); err != nil || in.Text != "two" {
		t.Fatalf("withdrew %+v, %v", in, err)
	}
	if _, err := other.control.Cancel(t.Context(), run.ID, "q2", "x2"); !errors.Is(err, runs.ErrConflict) {
		t.Fatalf("withdrew it twice: %v", err)
	}
	other.send(run, "q4", "", "four")
	// The process that follows the runs quits; the other one takes over.
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	l.setDown(false)
	other.answered(run, "q4", first, "four")
	if lines := other.transcript(run.ID); slices.Index(lines, "idle") > slices.Index(lines, "user   four") {
		t.Fatalf("written into a turn: %q", lines)
	}
}

// Ending a run that cannot be reached gives up its follow-up, which is kept for the
// user and not sent when the machine is back.
func TestRemoteEndWhileAwaySupersedesTheFollowUp(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	run := c.launch("k1", "hello")
	c.wantTranscript(run.ID, "hello", 3)
	l.setDown(true)
	c.wait("a disconnected run", func() bool { return c.run(run.ID).Disconnected })
	c.send(run, "q1", "", "go on")
	if _, err := c.control.End(t.Context(), run.ID); !errors.Is(err, launch.ErrRemoteUnavailable) {
		t.Fatalf("end while away: %v", err)
	}
	l.setDown(false)
	c.wait("the run to be back", func() bool { return !c.run(run.ID).Disconnected })
	time.Sleep(2500 * time.Millisecond) // a few polls
	if in := c.queue(run); in.State != runs.Failed || in.Text != "go on" || len(c.said(run)) != 1 {
		t.Fatalf("queue %+v, the agent got %q", in, c.said(run))
	}
	if _, err := c.control.End(t.Context(), run.ID); err != nil {
		t.Fatal(err)
	}
	c.ended(run.ID, runs.Stopped)
}
