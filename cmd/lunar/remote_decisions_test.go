package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

// The decisions of these tests are made as the page makes them, on a real relay
// with a scripted agent in a real pane.

// decider is a client whose page has a session.
type decider struct {
	*client
	token string
	run   string
}

func decide(c *client, run runs.Run) *decider {
	c.l.t.Helper()
	var session struct{ Token string }
	if err := json.Unmarshal(ask(c.application, "GET", "/api/session", "", "").Body.Bytes(), &session); err != nil {
		c.l.t.Fatal(err)
	}
	return &decider{client: c, token: session.Token, run: run.ID}
}

// post makes a request about the run and returns its status and error code.
func (d *decider) post(path string, body any) (int, string) {
	d.l.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		d.l.t.Fatal(err)
	}
	rec := ask(d.application, "POST", "/api/runs/"+d.run+"/"+path, d.token, string(raw))
	var out struct{ Error string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		d.l.t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
	}
	return rec.Code, out.Error
}

func (d *decider) want(code string, path string, body any) {
	d.l.t.Helper()
	status, got := d.post(path, body)
	if got != code || (code == "") != (status == http.StatusOK) {
		d.l.t.Fatalf("%s %v: %d %q, want %q", path, body, status, got, code)
	}
}

func (d *decider) view() launch.View {
	d.l.t.Helper()
	rec := ask(d.application, "GET", "/api/runs/"+d.run+"/interaction", d.token, "")
	var v launch.View
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || rec.Code != http.StatusOK {
		d.l.t.Fatalf("interaction: %d %s", rec.Code, rec.Body)
	}
	return v
}

func (d *decider) until(what string, ok func(v launch.View) bool) (v launch.View) {
	d.l.t.Helper()
	d.wait(what, func() bool { v = d.view(); return ok(v) })
	return v
}

// request waits until the run can be answered, and returns the request.
func (d *decider) request() launch.RequestState {
	d.l.t.Helper()
	return *d.until("a request", func(v launch.View) bool { return v.Request != nil }).Request
}

func (d *decider) trust() launch.TrustRequest {
	d.l.t.Helper()
	return *d.until("folder trust", func(v launch.View) bool { return v.Trust != nil }).Trust
}

func (d *decider) signal(sig syscall.Signal) {
	d.l.t.Helper()
	pids := d.l.agents()
	if len(pids) != 1 {
		d.l.t.Fatalf("agents %v", pids)
	}
	if err := syscall.Kill(pids[0], sig); err != nil {
		d.l.t.Fatal(err)
	}
}

// resolved are the payloads of the resolved events, and whether a key reached a
// screen that nothing may be written to.
func (d *decider) resolved() (out []string) {
	d.l.t.Helper()
	events, err := d.Runs.Events(d.l.t.Context(), d.run, runs.Page{Limit: runs.MaxPage})
	if err != nil {
		d.l.t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Kind == runs.EventResolved {
			out = append(out, string(ev.Payload))
		}
		if strings.Contains(string(ev.Payload), "stray input") {
			d.l.t.Fatal("a key was sent to an unknown screen")
		}
	}
	return out
}

func (d *decider) idle() {
	d.l.t.Helper()
	d.until("an idle run", func(v launch.View) bool { return v.Activity == runs.ActivityIdle })
}

func (l *lab) decisions() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.decided
}

type object = map[string]any

func answerTo(request, outcome string) (string, object) {
	return "requests/" + request, object{"outcome": outcome}
}

// Each kind of prompt reaches the page with all that it asks, and one answer
// reaches the agent.
func TestRemotePromptsAreAnswered(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		answer object
		shown  []string // what the page gets of it
		bad    object   // one that does not fit
		want   string   // in the resolved event
	}{
		"question": {object{"answers": []object{{"selected": []string{"Blue"}}, {"selected": []string{"Small", "Large"}, "text": "or both"}}},
			[]string{"Which color?", "Red", "Like a rose", "Blue", "Which sizes?", `"multiSelect":true`, "Small", "Large"},
			object{"answers": []object{{"selected": []string{"Green"}}, {"selected": []string{"Small"}}}},
			`"answers":[{"selected":["Blue"]},{"selected":["Small","Large"],"text":"or both"}]`},
		"permission": {object{"outcome": "once"}, []string{"Run a command?", "make test", "Allow once", "Reject"},
			object{"outcome": "always"}, `"outcome":"once"`},
		"selection": {object{"outcome": "next"}, []string{"Pick a branch", "main", "next"},
			object{"outcome": "other"}, `"outcome":"next"`},
		"plan": {object{"outcome": "approved"}, []string{`1. Read\n2. Write`, "Approve", "Decline"},
			object{"outcome": "yes"}, `"outcome":"approved"`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newClient(newLab(t))
			d := decide(c, c.launch("k1", "hello fixture:ask="+name))
			asked := d.request()
			for _, text := range test.shown {
				if !strings.Contains(string(asked.Payload), text) {
					t.Errorf("the page does not get %q: %s", text, asked.Payload)
				}
			}
			if v := d.view(); v.Activity != runs.ActivityAttention {
				t.Errorf("activity %s", v.Activity)
			}
			// Not a decision of the user on this request.
			d.want("stale", "requests/other", test.answer)
			d.want("invalid", "requests/"+asked.ID, test.bad)
			if again := d.request(); again.ID != asked.ID || again.Answer != runs.Failed {
				t.Fatalf("after an answer that does not fit: %+v", again)
			}
			d.want("", "requests/"+asked.ID, test.answer)
			d.idle()
			if got := d.resolved(); len(got) != 1 || !strings.Contains(got[0], test.want) {
				t.Fatalf("resolved %q, want %s", got, test.want)
			}
			d.want("stale", "requests/"+asked.ID, test.answer)
		})
	}
}

// Folder trust is asked for with the run's own directory there, and consent does
// not carry over to another dialog.
func TestRemoteFolderTrust(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	req := c.request("k1", "hello")
	req.Model = "trust"
	run, err := c.control.LaunchRemote(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	d := decide(c, run)
	first := d.trust()
	if first.Dir != l.work || first.Runtime != "fixture" {
		t.Fatalf("asks for %+v", first)
	}
	live, err := liveRuns(t.Context(), c.Board, c.Runs, c.control)
	if err != nil || len(live) != 1 || live[0].Activity.State != runs.ActivityAttention {
		t.Fatalf("live runs %+v, %v", live, err)
	}
	// The same dialog in the same place, but another one.
	d.signal(syscall.SIGUSR1)
	d.want("stale", "trust", object{"request": first.ID, "decision": "trust"})
	second := *d.until("the other dialog", func(v launch.View) bool { return v.Trust != nil && v.Trust.ID != first.ID }).Trust
	d.want("stale", "trust", object{"request": first.ID, "decision": "cancel"})
	d.want("invalid", "trust", object{"request": second.ID, "decision": "maybe"})
	if len(l.agents()) != 1 {
		t.Fatal("a stale decision ended the run")
	}
	d.want("", "trust", object{"request": second.ID, "decision": "trust"})
	c.wantTranscript(run.ID, "hello", 3)
	d.want("stale", "trust", object{"request": second.ID, "decision": "trust"})
	if v := d.view(); v.Trust != nil {
		t.Fatalf("still asks for %+v", v.Trust)
	}
}

func TestRemoteLaunchCancelled(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	req := c.request("k1", "hello")
	req.Model = "trust"
	run, err := c.control.LaunchRemote(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	d := decide(c, run)
	d.want("", "trust", object{"request": d.trust().ID, "decision": "cancel"})
	c.ended(run.ID, runs.Stopped)
	if left := l.agents(); len(left) != 0 {
		t.Fatalf("agents %v after the launch was cancelled", left)
	}
	if got := c.transcript(run.ID); len(got) != 0 {
		t.Fatalf("the agent was sent something: %q", got)
	}
}

// A dialog that changed under the same run takes no answer meant for the one
// before, and a screen that is not known takes none at all.
func TestRemoteDialogChanges(t *testing.T) {
	t.Parallel()
	c := newClient(newLab(t))
	d := decide(c, c.launch("k1", "hello fixture:ask=permission"))
	first := d.request()

	d.signal(syscall.SIGUSR2)
	time.Sleep(200 * time.Millisecond) // for the screen to be drawn
	path, body := answerTo(first.ID, "once")
	d.want("stale", path, body)
	d.want("stale", "interrupt", object{"request": first.ID})
	if got := d.resolved(); len(got) != 0 {
		t.Fatalf("resolved %q behind an unknown screen", got)
	}

	d.signal(syscall.SIGUSR1)
	time.Sleep(200 * time.Millisecond)
	d.want("stale", path, body)
	d.want("stale", "interrupt", object{"request": first.ID})
	d.until("the other request", func(v launch.View) bool { return v.Request != nil && v.Request.ID != first.ID })
	second := d.request()
	d.want("stale", path, body)
	d.want("", "requests/"+second.ID, object{"outcome": "reject"})
	d.idle()
	if got := d.resolved(); len(got) != 2 || !strings.Contains(got[1], second.ID) || !strings.Contains(got[1], "reject") {
		t.Fatalf("resolved %q", got)
	}
}

// However often an answer is submitted, from however many processes, the agent
// gets one.
func TestRemoteAnswerSubmittedTwice(t *testing.T) {
	t.Parallel()
	c := newClient(newLab(t))
	run := c.launch("k1", "hello fixture:ask=permission")
	d := decide(c, run)
	asked := d.request()
	other := decide(c.beside(), run)
	if got := other.request(); got.ID != asked.ID {
		t.Fatalf("another process shows %+v", got)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	taken := map[string]int{}
	for i := range 6 {
		from := []*decider{d, other}[i%2]
		outcome := []string{"once", "reject"}[i%3%2]
		wg.Go(func() {
			path, body := answerTo(asked.ID, outcome)
			_, code := from.post(path, body)
			mu.Lock()
			defer mu.Unlock()
			taken[code]++
		})
	}
	wg.Wait()
	if taken[""] != 1 || taken["unconfirmed"]+taken["stale"] != 5 {
		t.Fatalf("answers %v", taken)
	}
	d.idle()
	if got := d.resolved(); len(got) != 1 {
		t.Fatalf("resolved %q", got)
	}
	if n := c.l.decisions(); n != 1 {
		t.Fatalf("%d answers were sent", n)
	}
}

// The acknowledgment of an answer that the agent took is lost. It is not sent
// again, and cannot be given again.
func TestRemoteAnswerWithoutAnAcknowledgment(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	d := decide(c, c.launch("k1", "hello fixture:ask=permission fixture:count=60 fixture:every=50ms"))
	asked := d.request()
	l.setHook(remote.OpRespond, func(w *wire, frame []byte) {
		l.mu.Lock()
		w.stall = make(chan struct{})
		stall := w.stall
		l.mu.Unlock()
		w.Conn.Write(frame)
		time.AfterFunc(time.Second, func() { l.setDown(true); close(stall) })
	})
	path, body := answerTo(asked.ID, "once")
	d.want("unconfirmed", path, body)
	v := d.until("the lost connection", func(v launch.View) bool { return v.Run.Disconnected })
	if v.Request != nil || v.Awaiting == nil || v.Awaiting.Answer != runs.Sending {
		t.Fatalf("while away: request %+v, awaiting %+v", v.Request, v.Awaiting)
	}
	d.want("remote_unreachable", path, body)
	l.setDown(false)
	d.idle()
	if got := d.resolved(); len(got) != 1 || !strings.Contains(got[0], "once") {
		t.Fatalf("resolved %q", got)
	}
	if left, err := c.Runs.Decisions(t.Context(), d.run); err != nil || len(left) != 0 || l.decisions() != 0 {
		t.Fatalf("unsettled %+v, %v; %d sent again", left, err, l.decisions())
	}
}

// An answer that never arrived is not sent after a reconnect. The request is still
// there, the user can decide anew, and the first answer cannot arrive late.
func TestRemoteAnswerLostOnItsWay(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	d := decide(c, c.launch("k1", "hello fixture:ask=permission"))
	asked := d.request()
	var lost []byte
	l.setHook(remote.OpRespond, func(_ *wire, frame []byte) { lost = slices.Clone(frame); l.setDown(true) })
	path, body := answerTo(asked.ID, "once")
	d.want("unconfirmed", path, body)
	d.until("the lost connection", func(v launch.View) bool { return v.Run.Disconnected })
	l.setDown(false)
	d.until("the request again", func(v launch.View) bool { return v.Request != nil && v.Request.Answer == runs.Failed })
	if got := d.resolved(); len(got) != 0 || l.decisions() != 0 {
		t.Fatalf("resolved %q, %d sent", got, l.decisions())
	}
	// The lost frame turns up after all. This end does not know the call any more, so
	// the answer to it ends the connection, and another is made.
	l.mu.Lock()
	dials := l.dials
	for w := range l.wires {
		w.Conn.Write([]byte(strings.Replace(string(lost), `"id":"c`, `"id":"L`, 1)))
	}
	l.mu.Unlock()
	d.until("the next connection", func(v launch.View) bool {
		now, _ := l.counts()
		return now > dials && c.connected() && v.Request != nil
	})
	if got := d.resolved(); len(got) != 0 {
		t.Fatalf("a withdrawn answer was taken: %q", got)
	}
	d.want("", "requests/"+asked.ID, object{"outcome": "reject"})
	d.idle()
	if got := d.resolved(); len(got) != 1 || !strings.Contains(got[0], "reject") {
		t.Fatalf("resolved %q", got)
	}
}

// Nothing decided while the machine is out of reach is sent, then or later. The
// request is offered again once it is back, also after a restart of Lunar.
func TestRemoteDecisionsWhileAway(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	run := c.launch("k1", "hello fixture:ask=question")
	d := decide(c, run)
	asked := d.request()
	l.setDown(true)
	v := d.until("the lost connection", func(v launch.View) bool { return v.Run.Disconnected })
	// The page keeps showing it, with what was entered.
	if v.Request != nil || v.Awaiting == nil || v.Awaiting.ID != asked.ID || v.Awaiting.Answer != "" {
		t.Fatalf("while away: request %+v, awaiting %+v", v.Request, v.Awaiting)
	}
	answer := object{"answers": []object{{"selected": []string{"Red"}}, {"selected": []string{"Small"}}}}
	d.want("remote_unreachable", "requests/"+asked.ID, answer)
	d.want("remote_unreachable", "interrupt", object{"request": asked.ID})
	d.want("remote_unreachable", "interrupt", object{"request": asked.ID, "unlessQueued": true})
	d.want("remote_unreachable", "trust", object{"request": "trust-x", "decision": "cancel"})
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	c.open()
	d = decide(c, run)
	l.setDown(false)
	if again := d.request(); again.ID != asked.ID || again.Answer != "" || string(again.Payload) != string(asked.Payload) {
		t.Fatalf("offered again as %+v", again)
	}
	time.Sleep(time.Second)
	if got := d.resolved(); len(got) != 0 || l.decisions() != 0 {
		t.Fatalf("resolved %q, %d sent after the reconnect", got, l.decisions())
	}
	d.want("", "requests/"+asked.ID, answer)
	d.idle()
}

// An interrupt stops the turn that the user saw, or none.
func TestRemoteInterrupt(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	d := decide(c, c.launch("k1", "hello fixture:count=600 fixture:every=100ms"))
	d.until("a working run", func(v launch.View) bool { return v.Activity == runs.ActivityWorking })
	d.want("stale", "interrupt", object{"request": "other"})

	// As from a page that has not seen that an earlier turn is over.
	run := c.run(d.run)
	args, err := json.Marshal(remote.InterruptArgs{Turn: "e1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.remote.Act(t.Context(), run, runs.Decision{Op: remote.OpInterrupt, Args: args}); !errors.Is(err, launch.ErrStale) {
		t.Fatalf("an interrupt of another turn: %v", err)
	}
	if v := d.view(); v.Activity != runs.ActivityWorking {
		t.Fatalf("activity %s", v.Activity)
	}

	// A follow-up that waits comes back first.
	if err := c.control.Send(t.Context(), d.run, launch.Input{ID: "next", Text: "and then"}); err != nil {
		t.Fatal(err)
	}
	d.want("queued", "interrupt", object{"unlessQueued": true})
	if _, err := c.control.Cancel(t.Context(), d.run, "next", "op"); err != nil {
		t.Fatal(err)
	}
	d.want("", "interrupt", object{"unlessQueued": true})
	d.idle()
	d.want("stale", "interrupt", object{})
	if len(l.agents()) != 1 {
		t.Fatal("the interrupt ended the agent")
	}
}

// A request is interrupted only by its own name.
func TestRemoteInterruptAtARequest(t *testing.T) {
	t.Parallel()
	c := newClient(newLab(t))
	d := decide(c, c.launch("k1", "hello fixture:ask=plan"))
	asked := d.request()
	d.want("stale", "interrupt", object{})
	d.want("", "interrupt", object{"request": asked.ID})
	d.idle()
	if got := d.resolved(); len(got) != 1 || !strings.Contains(got[0], "interrupted") {
		t.Fatalf("resolved %q", got)
	}
}

// A run keeps the permission mode of its launch.
func TestRemoteRunKeepsItsPermissionMode(t *testing.T) {
	t.Parallel()
	l := newLab(t)
	c := newClient(l)
	mode := func(m board.PermissionMode) {
		t.Helper()
		if err := c.Board.SetPermissionMode(t.Context(), m); err != nil {
			t.Fatal(err)
		}
	}
	mode(board.ModeYOLO)
	run := c.launch("k1", "hello fixture:ask=permission")
	mode(board.ModeAuto)
	d := decide(c, run)
	d.want("", "requests/"+d.request().ID, object{"outcome": "once"})
	d.idle()
	pids := l.agents()
	out, err := exec.Command("ps", "-ww", "-o", "args=", "-p", strconv.Itoa(pids[0])).Output()
	if got := c.run(run.ID).Mode; got != "yolo" || err != nil || !strings.HasSuffix(strings.TrimSpace(string(out)), " yolo") {
		t.Fatalf("mode %s, agent %s, %v", got, out, err)
	}
}
