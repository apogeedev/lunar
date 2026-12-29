package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/notify"
	"github.com/apogeedev/lunar/internal/remote"
	"github.com/apogeedev/lunar/internal/runs"
)

// fakeSystem stands in for the system's notifications. It asks nobody.
type fakeSystem struct {
	mu         sync.Mutex
	permission notify.Permission
	answer     notify.Permission // what an undecided permission becomes when asked
	foreground bool
	asked      int
	calls      int
	shown      []notify.Notice
}

func (f *fakeSystem) Permission(context.Context) (notify.Permission, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.permission, nil
}

func (f *fakeSystem) Request(context.Context) (notify.Permission, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.asked++
	if f.permission == notify.Undecided {
		f.permission = f.answer
	}
	return f.permission, nil
}

func (f *fakeSystem) Deliver(_ context.Context, n notify.Notice) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.shown = append(f.shown, n)
	return nil
}

func (f *fakeSystem) Foreground(context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.foreground
}

func (f *fakeSystem) set(fn func(*fakeSystem)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// take returns what was shown since the last take, as title|body|id|card|run.
func (f *fakeSystem) take() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, n := range f.shown {
		out = append(out, strings.Join([]string{n.Title, n.Body, n.ID, n.CardID, n.RunID}, "|"))
	}
	f.shown = nil
	return strings.Join(out, ", ")
}

func (f *fakeSystem) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func notifyingApplication(t *testing.T, root string, system *fakeSystem) (*application, string) {
	t.Helper()
	opts := testOptions(t)
	opts.Mac = &macApp{Name: "Lunar Test", Notifier: system}
	app := testApplication(t, root, opts)
	return app, appToken(t, app)
}

func needsTmux(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is not installed")
	}
}

func createCard(t *testing.T, app *application, token, prompt string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"project": "", "prompt": prompt})
	rec := ask(app, "POST", "/api/cards", token, string(body))
	var card struct{ ID string }
	if err := json.Unmarshal(rec.Body.Bytes(), &card); err != nil || card.ID == "" {
		t.Fatalf("create a card: %d %s", rec.Code, rec.Body)
	}
	return card.ID
}

// startRun starts a ready run of card that does nothing.
func startRun(t *testing.T, app *application, card string) runs.Run {
	t.Helper()
	ctx := context.Background()
	cwd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run, err := app.Runs.Start(ctx, runs.Spec{CardID: card, Cwd: cwd, Runtime: "none", Mode: "auto"}, "",
		func(runs.Run) (runs.Command, error) { return runs.Command{Argv: []string{"/bin/sleep", "60"}}, nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.Runs.End(context.Background(), run.ID) })
	if err := app.Runs.MarkReady(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	return run
}

func TestMacNotificationsFollowTheLiveRuns(t *testing.T) {
	needsTmux(t)
	ctx := context.Background()
	system := &fakeSystem{permission: notify.Undecided, answer: notify.Granted}
	app, token := notifyingApplication(t, t.TempDir(), system)
	card := createCard(t, app, token, "Water the plants")
	run := startRun(t, app, card)
	seq := 0
	report := func(kind, payload string) {
		t.Helper()
		seq++
		if _, _, err := app.Runs.Append(ctx, run.ID, fmt.Sprint("k", seq), kind, json.RawMessage(payload)); err != nil {
			t.Fatal(err)
		}
	}
	status := func(state string) { report(runs.EventStatus, `{"state":"`+state+`"}`) }
	tick := func() string { app.notifier.Tick(ctx); return system.take() }
	finished := "Agent finished|Water the plants|" + run.ID + "|" + card + "|" + run.ID
	needs := "Needs your input|Water the plants|" + run.ID + "|" + card + "|" + run.ID

	// Off by default, and nothing asked.
	status("working")
	tick()
	status("idle")
	if got := tick(); got != "" || system.asked != 0 {
		t.Fatalf("with both off: %q, asked %d", got, system.asked)
	}
	if rec := ask(app, "GET", "/api/desktop/notifications", token, ""); strings.TrimSpace(rec.Body.String()) != `{"input":false,"finish":false,"permission":"default"}` {
		t.Fatalf("before: %s", rec.Body)
	}
	// The page stores the switch only once the system allows it.
	if rec := ask(app, "POST", "/api/desktop/notifications/permission", token, ""); strings.TrimSpace(rec.Body.String()) != `{"permission":"granted"}` {
		t.Fatalf("asking: %d %s", rec.Code, rec.Body)
	}
	if rec := ask(app, "PUT", "/api/desktop/notifications", token, `{"input":true,"finish":true}`); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Code)
	}

	status("working")
	if got := tick(); got != "" {
		t.Fatalf("the first read after turning on: %q", got)
	}
	status("idle")
	if got := tick(); got != finished {
		t.Fatalf("a finished turn while hidden: %q", got)
	}
	if got := tick(); got != "" {
		t.Fatalf("once: %q", got)
	}
	report(runs.EventRequest, `{"id":"q1","type":"question","title":"Which pot?"}`)
	if got := tick(); got != needs {
		t.Fatalf("needs input: %q", got)
	}
	report(runs.EventResolved, `{"id":"q1"}`)
	status("working")
	tick()

	// In front: the baseline moves, nothing shows, and it is not shown later.
	system.set(func(f *fakeSystem) { f.foreground = true })
	status("idle")
	if got := tick(); got != "" {
		t.Fatalf("in front: %q", got)
	}
	system.set(func(f *fakeSystem) { f.foreground = false })
	if got := tick(); got != "" {
		t.Fatalf("what happened in front, later: %q", got)
	}

	// Only the switch that is on.
	if rec := ask(app, "PUT", "/api/desktop/notifications", token, `{"input":false,"finish":true}`); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Code)
	}
	report(runs.EventRequest, `{"id":"q2","type":"question","title":"Which pot?"}`)
	if got := tick(); got != "" {
		t.Fatalf("input is off: %q", got)
	}
	report(runs.EventResolved, `{"id":"q2"}`)
	status("working")
	tick()

	// A run that ends while working finished.
	if _, err := app.Runs.End(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	if got := tick(); got != finished {
		t.Fatalf("ended while working: %q", got)
	}
	if got := tick(); got != "" {
		t.Fatalf("ended twice: %q", got)
	}
}

func TestMacNotificationPermission(t *testing.T) {
	system := &fakeSystem{permission: notify.Undecided, answer: notify.Denied}
	app, token := notifyingApplication(t, t.TempDir(), system)
	if rec := ask(app, "POST", "/api/desktop/notifications/permission", "wrong", ""); rec.Code != http.StatusForbidden || system.asked != 0 {
		t.Fatalf("without the session: %d, asked %d", rec.Code, system.asked)
	}
	if rec := ask(app, "GET", "/api/desktop/notifications", token, ""); !strings.Contains(rec.Body.String(), `"permission":"default"`) || system.asked != 0 {
		t.Fatalf("reading asks nothing: %s, asked %d", rec.Body, system.asked)
	}
	if rec := ask(app, "POST", "/api/desktop/notifications/permission", token, ""); strings.TrimSpace(rec.Body.String()) != `{"permission":"denied"}` {
		t.Fatalf("refused: %s", rec.Body)
	}
	if rec := ask(app, "GET", "/api/desktop/notifications", token, ""); !strings.Contains(rec.Body.String(), `"permission":"denied"`) {
		t.Fatalf("after refusing: %s", rec.Body)
	}
	// Stored on but refused: nothing is read or shown.
	if rec := ask(app, "PUT", "/api/desktop/notifications", token, `{"input":true,"finish":true}`); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Code)
	}
	app.notifier.Tick(context.Background())
	if got := system.take(); got != "" {
		t.Fatalf("refused: %q", got)
	}

	// Without a notifier, as in a build that cannot have one.
	bare, bareToken := macApplication(t, t.TempDir())
	if bare.notifier != nil {
		t.Error("a watcher without a notifier")
	}
	if rec := ask(bare, "POST", "/api/desktop/notifications/permission", bareToken, ""); strings.TrimSpace(rec.Body.String()) != `{"permission":"unsupported"}` {
		t.Fatalf("unsupported: %s", rec.Body)
	}
	// And in a browser there is none of it.
	browser := testApplication(t, t.TempDir(), testOptions(t))
	if rec := ask(browser, "POST", "/api/desktop/notifications/permission", appToken(t, browser), ""); rec.Code == http.StatusOK || browser.notifier != nil {
		t.Fatalf("browser: %d", rec.Code)
	}
}

func TestMacNotificationsStopWithTheApplication(t *testing.T) {
	was := notifyEvery
	notifyEvery = 5 * time.Millisecond
	t.Cleanup(func() { notifyEvery = was })
	root := t.TempDir()
	system := &fakeSystem{permission: notify.Granted}
	app, token := notifyingApplication(t, root, system)
	if rec := ask(app, "PUT", "/api/desktop/notifications", token, `{"input":true,"finish":false}`); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Code)
	}
	app.Start(context.Background())
	deadline := time.Now().Add(5 * time.Second)
	for system.count() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if system.count() < 3 {
		t.Fatal("the watcher did not run")
	}
	if err := app.Stop(); err != nil {
		t.Fatal(err)
	}
	after := system.count()
	time.Sleep(50 * time.Millisecond)
	if system.count() != after {
		t.Fatal("the watcher went on after Stop")
	}

	// The switches are the profile's, after a restart.
	again, token := notifyingApplication(t, root, system)
	if rec := ask(again, "GET", "/api/desktop/notifications", token, ""); strings.TrimSpace(rec.Body.String()) != `{"input":true,"finish":false,"permission":"granted"}` {
		t.Fatalf("after a restart: %s", rec.Body)
	}
	// And another profile's are its own.
	other, token := notifyingApplication(t, t.TempDir(), system)
	if rec := ask(other, "GET", "/api/desktop/notifications", token, ""); strings.TrimSpace(rec.Body.String()) != `{"input":false,"finish":false,"permission":"granted"}` {
		t.Fatalf("another profile: %s", rec.Body)
	}
}

func TestNotificationTarget(t *testing.T) {
	needsTmux(t)
	ctx := context.Background()
	app, token := notifyingApplication(t, t.TempDir(), &fakeSystem{permission: notify.Granted})
	one := createCard(t, app, token, "One")
	two := createCard(t, app, token, "Two")
	run := startRun(t, app, one)
	for _, tc := range []struct {
		card, run         string
		wantCard, wantRun string
		ok                bool
	}{
		{one, run.ID, one, run.ID, true},
		{two, run.ID, two, "", true},       // another card's run: that card's conversation
		{one, "gone", one, "", true},       // a run that is no longer there
		{"missing", run.ID, "", "", false}, // a card that is gone: nothing to open
		{"", "", "", "", false},
	} {
		card, r, ok := app.NotificationTarget(ctx, tc.card, tc.run)
		if card != tc.wantCard || r != tc.wantRun || ok != tc.ok {
			t.Errorf("%q %q: %q %q %v", tc.card, tc.run, card, r, ok)
		}
	}
}

func TestRemoteNotificationsUseReconciledActivity(t *testing.T) {
	for _, tc := range []struct {
		name, initial, finalKind, finalPayload, title string
		async                                         bool
	}{
		{"resolved question", "idle", runs.EventResolved, `{"id":"q1"}`, "", false},
		{"outstanding question", "working", runs.EventStatus, `{"state":"working"}`, "Needs your input", false},
		{"completed turn", "working", runs.EventResolved, `{"id":"q1"}`, "Agent finished", false},
		{"async question", "working", runs.EventStatus, `{"state":"working"}`, "Needs your input", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			system := &fakeSystem{permission: notify.Granted}
			app, token := notifyingApplication(t, t.TempDir(), system)
			if rec := ask(app, "PUT", "/api/desktop/notifications", token, `{"input":true,"finish":true}`); rec.Code != http.StatusNoContent {
				t.Fatal(rec.Code)
			}
			card := createCard(t, app, token, "Remote task")
			target := runs.RemoteTarget{
				Installation: "i0123456789abcdef0123456789abcdef", Machine: "m0123456789abcdef0123456789abcdef",
				Target: "t0123456789abcdef0123456789abcdef", Label: "Research lab", Identity: "fixture", Cwd: "/srv/work",
			}
			run, err := app.Runs.ReserveRemote(ctx, runs.Spec{CardID: card, Runtime: "fixture"}, target, "replay", nil)
			if err != nil {
				t.Fatal(err)
			}
			ref := run.Remote.Ref(run.ID)
			from := runs.Source{Relay: remote.Identity{Installation: target.Installation, Machine: target.Machine}, Identity: target.Identity}
			status := remote.RunStatus{Run: ref, Operation: run.Remote.Operation, State: remote.RunReady}
			observe := func() {
				t.Helper()
				if _, err := app.Runs.ObserveRemote(ctx, run.ID, "relay", status); err != nil {
					t.Fatal(err)
				}
			}
			ingest := func(seq uint64, kind, payload string) {
				t.Helper()
				key := fmt.Sprint("event-", seq)
				batch := remote.Batch{Run: ref, Cursor: key, Events: []remote.Event{
					{Seq: seq, SourceKey: key, Kind: kind, Payload: json.RawMessage(payload)},
				}}
				if _, err := app.Runs.IngestRemote(ctx, from, batch); err != nil {
					t.Fatal(err)
				}
			}
			pause := func(paused bool) {
				t.Helper()
				if err := app.Runs.SetRemoteCatchingUp(ctx, run.ID, paused); err != nil {
					t.Fatal(err)
				}
			}
			tick := func(want string) {
				t.Helper()
				app.notifier.Tick(ctx)
				if got := system.take(); got != want {
					t.Fatalf("notified %q, want %q", got, want)
				}
			}
			observe()
			ingest(1, runs.EventStatus, fmt.Sprintf(`{"state":%q}`, tc.initial))
			tick("")
			if _, err := app.Runs.RemoteDisconnected(ctx, run.ID); err != nil {
				t.Fatal(err)
			}
			tick("")
			pause(true)
			payload := `{"id":"q1","type":"question","title":"Continue?"}`
			if tc.async {
				payload = `{"id":"q1","type":"question","async":true,"questions":[{"question":"Continue?"}]}`
				status.Prompts.Questions = `[{"id":"q1"}]`
			}
			observe()
			ingest(2, runs.EventRequest, payload)
			tick("")
			ingest(3, runs.EventStatus, `{"state":"idle"}`)
			tick("")
			ingest(4, tc.finalKind, tc.finalPayload)
			pause(false)

			want := ""
			if tc.title != "" {
				id := "remote:" + target.Machine + ":" + run.ID
				if tc.async {
					id += ":question:q1"
					rec := ask(app, "GET", "/api/runs", token, "")
					if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"questionIds":["q1"]`) ||
						!strings.Contains(rec.Body.String(), `"activity":"working"`) {
						t.Fatalf("async question in live runs: %d %s", rec.Code, rec.Body)
					}
				}
				want = tc.title + "|Remote task · Research lab|" + id + "|" + card + "|" + run.ID
			}
			tick(want)
			ingest(4, tc.finalKind, tc.finalPayload)
			tick("")
			pause(true)
			tick("")
			pause(false)
			tick("")
			if gotCard, gotRun, ok := app.NotificationTarget(ctx, card, run.ID); !ok || gotCard != card || gotRun != run.ID {
				t.Fatalf("click resolved to %q/%q, ok=%v", gotCard, gotRun, ok)
			}
		})
	}
}
