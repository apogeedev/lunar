package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

// fakeAPI is a run's server holding two sessions of one folder, ses_run (with
// the subagent ses_child) and ses_other.
type fakeAPI struct {
	mu                    sync.Mutex
	permissions, question string
	messages              string
	posts                 []string
	// noFork makes the archived session unknown to the server.
	noFork bool
	// drop loses the response to a reply the server has taken.
	drop bool
}

func (f *fakeAPI) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if _, pass, ok := r.BasicAuth(); !ok || pass == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.URL.Path == "/event" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == "POST" {
		var body json.RawMessage
		json.NewDecoder(r.Body).Decode(&body)
		f.posts = append(f.posts, strings.TrimSpace(r.URL.Path+" "+string(body)))
	}
	if f.drop && r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/reply") {
		panic(http.ErrAbortHandler)
	}
	switch r.URL.Path {
	case "/session":
		fmt.Fprint(w, `{"id":"ses_run"}`)
	case "/session/ses_run":
		fmt.Fprint(w, `{"id":"ses_run"}`)
	case "/session/ses_old/fork":
		if f.noFork {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, `{"id":"ses_run"}`)
	case "/session/ses_child":
		fmt.Fprint(w, `{"id":"ses_child","parentID":"ses_run"}`)
	case "/session/ses_other":
		fmt.Fprint(w, `{"id":"ses_other"}`)
	case "/session/status":
		fmt.Fprint(w, `{}`)
	case "/session/ses_run/message":
		fmt.Fprint(w, or(f.messages, "[]"))
	case "/permission":
		fmt.Fprint(w, or(f.permissions, "[]"))
	case "/question":
		fmt.Fprint(w, or(f.question, "[]"))
	case "/config/providers":
		fmt.Fprint(w, `{"providers":[{"id":"p","models":{"m/x":{"variants":{"high":{}}}}}]}`)
	default:
		fmt.Fprint(w, `true`)
	}
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func fakeRun(t *testing.T, mode string) (*Adapter, *fakeAPI, runs.Run, string) {
	t.Helper()
	api := &fakeAPI{}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	a := NewAdapter(t.TempDir())
	// `opencode export` prints the file "export" beside it.
	a.Path = filepath.Join(t.TempDir(), "opencode")
	if err := os.WriteFile(a.Path, []byte("#!/bin/sh\n[ \"$1\" != export ] || exec /bin/cat \"${0%/*}/export\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stored(t, a, "[]")
	a.port = func() (int, error) { return server.Listener.Addr().(*net.TCPAddr).Port, nil }
	run := runs.Run{ID: "r1", State: runs.Starting,
		Spec: runs.Spec{Runtime: "opencode", Model: "p/m/x", Effort: "high", Mode: mode}}
	command, err := a.Command(context.Background(), launch.Start{Run: run, System: "card context", Standing: "card context"})
	if err != nil {
		t.Fatal(err)
	}
	pass, err := os.ReadFile(command.Argv[4])
	if err != nil || len(pass) == 0 || strings.Contains(strings.Join(append(command.Argv, command.Env...), " "), string(pass)) {
		t.Fatalf("password must live only in its file: %v %v", command, err)
	}
	return a, api, run, "opencode server listening on " + server.URL
}

// stored sets the messages `opencode export` finds.
func stored(t *testing.T, a *Adapter, messages string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(filepath.Dir(a.Path), "export"), []byte(`{"info":{},"messages":`+messages+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

// restarted is the adapter of a Lunar started again.
func restarted(a *Adapter) *Adapter {
	b := NewAdapter(a.dir)
	b.Path = a.Path
	return b
}

func observe(t *testing.T, a *Adapter, run runs.Run, frame, mark string) launch.Observation {
	t.Helper()
	seen, err := a.Observe(context.Background(), run, frame, mark)
	if err != nil {
		t.Fatal(err)
	}
	return seen
}

func payloads(seen launch.Observation) string {
	var b strings.Builder
	for _, r := range seen.Records {
		fmt.Fprintf(&b, "%s %s\n", r.Kind, r.Payload)
	}
	return b.String()
}

const (
	twoPermissions = `[{"id":"per_other","sessionID":"ses_other","permission":"bash","patterns":["rm"],"metadata":{},"always":[]},
		{"id":"per_child","sessionID":"ses_child","permission":"bash","patterns":["ls"],"metadata":{},"always":[]}]`
	oneQuestion = `[{"id":"que_1","sessionID":"ses_run","tool":{"callID":"c1"},"questions":[
		{"question":"Q1","header":"h","multiple":true,"options":[{"label":"A","description":""},{"label":"B","description":""}]},
		{"question":"Q2","header":"h","custom":false,"options":[{"label":"x","description":""}]}]}]`
)

func TestSessionNeedsThisRunsServerLine(t *testing.T) {
	a, api, run, _ := fakeRun(t, "auto")
	seen := observe(t, a, run, "opencode server listening on http://127.0.0.1:1", "")
	if seen.Phase != launch.Booting || len(api.posts) != 0 {
		t.Fatalf("%+v %v", seen, api.posts)
	}
}

func TestOnlyOwnRequestsAndOfferedActions(t *testing.T) {
	a, api, run, frame := fakeRun(t, "auto")
	api.set(func() { api.permissions = twoPermissions })
	seen := observe(t, a, run, frame, "")
	records := payloads(seen)
	if seen.RuntimeSession != "ses_run" || seen.Phase != launch.Selector || seen.SelectorRequestID != "per_child" ||
		strings.Contains(records, "per_other") || strings.Contains(records, `"always"`) {
		t.Fatalf("%+v\n%s", seen, records)
	}
	request := seen.Records[0].Payload
	respond := func(payload json.RawMessage, outcome string) error {
		return a.Respond(context.Background(), run, nil, payload, launch.Answer{Outcome: outcome})
	}
	api.set(func() { api.posts = nil })
	// "always" was not offered, and another session's request is not this run's.
	if err := respond(request, "always"); !errors.Is(err, runs.ErrNotSent) || !errors.Is(err, runs.ErrInvalid) {
		t.Fatal(err)
	}
	other := json.RawMessage(`{"id":"per_other","session":"ses_other","type":"permission","options":[{"id":"once"}]}`)
	if err := respond(other, "once"); !errors.Is(err, launch.ErrStale) || len(api.posts) != 0 {
		t.Fatal(err, api.posts)
	}
	if err := respond(request, "once"); err != nil || len(api.posts) != 1 ||
		api.posts[0] != `/permission/per_child/reply {"reply":"once"}` {
		t.Fatal(err, api.posts)
	}
	api.set(func() { api.permissions = "[]" })
	// A late click after dismissal is stale and sends nothing.
	if err := respond(request, "once"); !errors.Is(err, launch.ErrStale) || len(api.posts) != 1 {
		t.Fatal(err, api.posts)
	}
	next := observe(t, a, run, frame, seen.Cursor)
	if !strings.Contains(payloads(next), `resolved {"id":"per_child","outcome":"once"}`) || next.Phase != launch.Composer {
		t.Fatal(payloads(next))
	}
}

func TestQuestionReplies(t *testing.T) {
	a, api, run, frame := fakeRun(t, "yolo")
	api.set(func() { api.question = oneQuestion })
	seen := observe(t, a, run, frame, "")
	request := seen.Records[0].Payload
	api.set(func() { api.posts = nil })
	respond := func(answers ...launch.Reply) error {
		return a.Respond(context.Background(), run, nil, request, launch.Answer{Answers: answers})
	}
	x := launch.Reply{Selected: []string{"x"}}
	for _, bad := range [][]launch.Reply{
		{x}, {{Selected: []string{"C"}}, x}, {{}, x}, {{Selected: []string{"A"}}, {Text: "custom is off"}},
	} {
		if err := respond(bad...); !errors.Is(err, runs.ErrNotSent) {
			t.Fatal(bad, err)
		}
	}
	if len(api.posts) != 0 {
		t.Fatal(api.posts)
	}
	if err := respond(launch.Reply{Selected: []string{"B", "A"}, Text: "né, A and B"}, x); err != nil {
		t.Fatal(err)
	}
	if want := `/question/que_1/reply {"answers":[["B","A","né, A and B"],["x"]]}`; api.posts[0] != want {
		t.Fatal(api.posts)
	}
}

// YOLO approves what the runtime asks, only in the run's own sessions, and never
// answers a question.
func TestYOLO(t *testing.T) {
	a, api, run, frame := fakeRun(t, "yolo")
	observe(t, a, run, frame, "")
	api.set(func() { api.permissions, api.question, api.posts = twoPermissions, oneQuestion, nil })
	// Reading a run, as ending it does, approves nothing.
	seen := observe(t, a, run, frame, "")
	if len(api.posts) != 0 || strings.Contains(payloads(seen), "per_") {
		t.Fatal(api.posts, payloads(seen))
	}
	if err := a.Drive(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	var replies []string
	for _, p := range api.posts {
		if strings.HasPrefix(p, "/permission/") || strings.HasPrefix(p, "/question/") {
			replies = append(replies, p)
		}
	}
	if len(replies) != 1 || replies[0] != `/permission/per_child/reply {"reply":"once"}` ||
		seen.SelectorRequestID != "que_1" || strings.Contains(payloads(seen), "per_") {
		t.Fatal(replies, payloads(seen))
	}
}

// Records repeat until their cursor comes back, and again after a restart with
// the same source keys, which the store ignores.
func TestRecordsFollowTheCursorAcrossRestart(t *testing.T) {
	a, api, run, frame := fakeRun(t, "auto")
	api.set(func() {
		api.messages = `[{"info":{"id":"msg_u","role":"user","time":{"created":1}},"parts":[{"id":"p0","type":"text","text":"hi"}]},
		{"info":{"id":"msg_a","role":"assistant","time":{"created":2,"completed":3},"error":{"name":"APIError","data":{"message":"quota","responseBody":"secret"}}},"parts":[]}]`
	})
	first := observe(t, a, run, frame, "")
	records := payloads(first)
	if first.Records[0].Accepts != "hi" || !strings.Contains(records, "quota") || strings.Contains(records, "secret") ||
		!strings.Contains(records, `"state":"idle"`) {
		t.Fatal(records)
	}
	if again := observe(t, a, run, frame, ""); len(again.Records) != len(first.Records) {
		t.Fatal("records that were never stored must be offered again", payloads(again))
	} else if after := observe(t, a, run, frame, again.Cursor); len(after.Records) != 0 || after.Cursor != again.Cursor {
		t.Fatal(payloads(after), after.Cursor)
	}
	restarted := NewAdapter(a.dir)
	replay := observe(t, restarted, run, "", first.Cursor)
	if len(replay.Records) != len(first.Records) || replay.Records[0].SourceKey != first.Records[0].SourceKey {
		t.Fatal(payloads(replay))
	}
}

func TestSubmitInterruptAndEnd(t *testing.T) {
	a, api, run, frame := fakeRun(t, "auto")
	ctx := context.Background()
	if err := a.Submit(ctx, run, nil, "too early"); !errors.Is(err, runs.ErrNotSent) {
		t.Fatal(err)
	}
	observe(t, a, run, frame, "")
	api.set(func() { api.posts = nil })
	text := "-n \"multi\"\n  line; $(x)"
	if err := a.Submit(ctx, run, nil, text); err != nil {
		t.Fatal(err)
	}
	want, _ := json.Marshal(text)
	if api.posts[0] != `/session/ses_run/prompt_async {"model":{"providerID":"p","modelID":"m/x"},"variant":"high","system":"card context","parts":[{"type":"text","text":`+string(want)+`}]}` {
		t.Fatal(api.posts)
	}
	run.Effort = "invented"
	if err := a.Submit(ctx, run, nil, "x"); err != nil || strings.Contains(api.posts[1], "variant") {
		t.Fatal(err, api.posts)
	}
	api.set(func() { api.posts, api.question = nil, oneQuestion })
	if err := a.Interrupt(ctx, run, nil); err != nil ||
		strings.Join(api.posts, ";") != "/session/ses_run/abort;/question/que_1/reject" {
		t.Fatal(err, api.posts)
	}
	if err := a.End(ctx, run); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.runDir(run.ID)); !os.IsNotExist(err) {
		t.Fatal("state kept", err)
	}
	if err := a.Submit(ctx, run, nil, "after the end"); !errors.Is(err, runs.ErrNotSent) {
		t.Fatal(err)
	}
}

// Custom text that reads like an option stays custom text, in selection order,
// also for an adapter started after the reply.
func TestRecapKeepsTheSentReply(t *testing.T) {
	for _, restart := range []bool{false, true} {
		a, api, run, frame := fakeRun(t, "auto")
		api.set(func() { api.question = oneQuestion })
		seen := observe(t, a, run, frame, "")
		answers := []launch.Reply{{Selected: []string{"B"}, Text: "A"}, {Selected: []string{"x"}}}
		if err := a.Respond(context.Background(), run, nil, seen.Records[0].Payload, launch.Answer{Answers: answers}); err != nil {
			t.Fatal(err)
		}
		api.set(func() {
			api.question = ""
			api.messages = `[{"info":{"id":"m","role":"assistant","time":{"created":1}},"parts":[{"id":"p","type":"tool","callID":"c1","tool":"question",
				"state":{"status":"completed","metadata":{"answers":[["B","A"],["x"]]}}}]}]`
		})
		if restart {
			a = NewAdapter(a.dir)
		}
		got := payloads(observe(t, a, run, frame, seen.Cursor))
		if !strings.Contains(got, `"answers":[{"selected":["B"],"text":"A"},{"selected":["x"]}]`) {
			t.Fatal(restart, got)
		}
	}
}

// A result that is empty, incomplete, different from what was sent or failed
// is not recorded as an answer.
func TestUnusableResultsAreNotAnswers(t *testing.T) {
	completed := func(answers string) string {
		return `{"status":"completed","metadata":{"answers":` + answers + `}}`
	}
	for _, c := range []struct {
		name  string
		send  bool
		state string
	}{
		{"no map", false, `{"status":"completed"}`},
		{"empty", false, completed(`[]`)},
		{"short", false, completed(`[["A"]]`)},
		{"blank", false, completed(`[["A"],[]]`)},
		{"unoffered", false, completed(`[["A"],["free"]]`)},
		{"differs", true, completed(`[["A"],["x"]]`)},
		{"empty after sending", true, completed(`[]`)},
		{"tool error", true, `{"status":"error","error":"boom"}`},
	} {
		a, api, run, frame := fakeRun(t, "auto")
		api.set(func() { api.question = oneQuestion })
		seen := observe(t, a, run, frame, "")
		if c.send {
			ans := launch.Answer{Answers: []launch.Reply{{Selected: []string{"B"}}, {Selected: []string{"x"}}}}
			if err := a.Respond(context.Background(), run, nil, seen.Records[0].Payload, ans); err != nil {
				t.Fatal(err)
			}
		}
		api.set(func() {
			api.question = ""
			api.messages = `[{"info":{"id":"m","role":"assistant","time":{"created":1}},"parts":[{"id":"p","type":"tool","callID":"c1","tool":"question","state":` + c.state + `}]}]`
		})
		got := payloads(observe(t, a, run, frame, seen.Cursor))
		if !strings.Contains(got, `resolved {"id":"que_1","error":`) || strings.Contains(got, `"answered"`) {
			t.Fatal(c.name, got)
		}
	}
}

// A question gone before its tool call says how it was answered is retired at
// once and completed later, even across restarts.
func TestRecapArrivingAfterTheQuestionIsGone(t *testing.T) {
	a, api, run, frame := fakeRun(t, "auto")
	api.set(func() { api.question = oneQuestion })
	seen := observe(t, a, run, frame, "")
	part := func(state string) string {
		return `[{"info":{"id":"m","role":"assistant","time":{"created":1}},"parts":[{"id":"p","type":"tool","callID":"c1","tool":"question","state":` + state + `}]}]`
	}
	api.set(func() { api.question, api.messages = "", part(`{"status":"running"}`) })
	gone := observe(t, restarted(a), run, frame, seen.Cursor)
	if gone.Phase != launch.Composer || !strings.Contains(payloads(gone), `resolved {"id":"que_1","outcome":"closed"}`) {
		t.Fatal(payloads(gone))
	}
	api.set(func() { api.messages = part(`{"status":"completed","metadata":{"answers":[["A"],["x"]]}}`) })
	done := observe(t, restarted(a), run, frame, gone.Cursor)
	if !strings.Contains(payloads(done), `"outcome":"answered","answers":[{"selected":["A"]},{"selected":["x"]}]`) ||
		strings.Contains(payloads(done), `"closed"`) || strings.Contains(done.Cursor, "closing") {
		t.Fatal(payloads(done), done.Cursor)
	}
}

// A failed question tool confirms nothing, whether or not an answer was sent.
func TestFailedQuestionToolWithoutAnAnswer(t *testing.T) {
	a, api, run, frame := fakeRun(t, "auto")
	api.set(func() { api.question = oneQuestion })
	seen := observe(t, a, run, frame, "")
	api.set(func() {
		api.question = ""
		api.messages = `[{"info":{"id":"m","role":"assistant","time":{"created":1}},"parts":[{"id":"p","type":"tool","callID":"c1","tool":"question","state":{"status":"error","error":"boom"}}]}]`
	})
	got := payloads(observe(t, a, run, frame, seen.Cursor))
	if !strings.Contains(got, `"error":"OpenCode reported an error for this question."`) || strings.Contains(got, `"closed"`) {
		t.Fatal(got)
	}
}

// An acknowledged decision is recorded by an adapter started after it, whether
// its server is then polled or the run has already ended.
func TestAcknowledgedDecisionsSurviveRestartAndExit(t *testing.T) {
	permission := func(api *fakeAPI) { api.permissions = twoPermissions }
	ask := func(api *fakeAPI) { api.question = oneQuestion }
	for _, c := range []struct {
		name string
		ask  func(*fakeAPI)
		ans  launch.Answer
		want string
	}{
		{"permission", permission, launch.Answer{Outcome: "reject"}, `"outcome":"reject"`},
		{"rejected question", ask, launch.Answer{Outcome: "reject"}, `"outcome":"rejected"`},
		{"answered question", ask, launch.Answer{Answers: []launch.Reply{{Selected: []string{"B", "A"}, Text: "x"}, {Selected: []string{"x"}}}},
			`"outcome":"answered","answers":[{"selected":["B","A"],"text":"x"},{"selected":["x"]}]`},
	} {
		for _, ended := range []bool{false, true} {
			a, api, run, frame := fakeRun(t, "auto")
			api.set(func() { c.ask(api) })
			seen := observe(t, a, run, frame, "")
			if err := a.Respond(context.Background(), run, nil, seen.Records[0].Payload, c.ans); err != nil {
				t.Fatal(err)
			}
			api.set(func() { api.permissions, api.question = "", "" })
			if ended {
				run.State, frame = runs.Ended, ""
			}
			got := payloads(observe(t, restarted(a), run, frame, seen.Cursor))
			if !strings.Contains(got, c.want) || strings.Contains(got, `"closed"`) {
				t.Fatal(c.name, ended, got)
			}
		}
	}
}

// What an interrupt rejected is recorded even if the run ends unpolled.
func TestInterruptRejectionSurvivesExit(t *testing.T) {
	a, api, run, frame := fakeRun(t, "auto")
	api.set(func() { api.question = oneQuestion })
	seen := observe(t, a, run, frame, "")
	if err := a.Interrupt(context.Background(), run, nil); err != nil {
		t.Fatal(err)
	}
	run.State = runs.Ended
	got := payloads(observe(t, restarted(a), run, "", seen.Cursor))
	if !strings.Contains(got, `resolved {"id":"que_1","outcome":"rejected"}`) {
		t.Fatal(got)
	}
}

// An answer recorded on acknowledgment stands unless its tool call, finishing
// later and perhaps after a restart, contradicts it.
func TestResultAfterAcknowledgmentIsReconciled(t *testing.T) {
	part := func(state string) string {
		return `[{"info":{"id":"m","role":"assistant","time":{"created":1}},"parts":[{"id":"p","type":"tool","callID":"c1","tool":"question","state":` + state + `}]}]`
	}
	completed := func(first string) string {
		return `{"status":"completed","metadata":{"answers":[` + first + `,["x"]]}}`
	}
	chose := launch.Reply{Selected: []string{"B"}}
	for _, c := range []struct {
		name  string
		first launch.Reply
		state string
		want  string
	}{
		{"reordered", launch.Reply{Selected: []string{"B"}, Text: "free"}, completed(`["free","B"]`), ""},
		{"text naming the choice", launch.Reply{Selected: []string{"B"}, Text: "B"}, completed(`["B","B"]`), ""},
		{"differs", chose, completed(`["A"]`), "differ from those sent"},
		{"tool error", chose, `{"status":"error","error":"boom"}`, "reported an error"},
	} {
		a, api, run, frame := fakeRun(t, "auto")
		api.set(func() { api.question = oneQuestion })
		seen := observe(t, a, run, frame, "")
		ans := launch.Answer{Answers: []launch.Reply{c.first, {Selected: []string{"x"}}}}
		if err := a.Respond(context.Background(), run, nil, seen.Records[0].Payload, ans); err != nil {
			t.Fatal(c.name, err)
		}
		api.set(func() { api.question, api.messages = "", part(`{"status":"running"}`) })
		told := observe(t, a, run, frame, seen.Cursor)
		if got := payloads(told); !strings.Contains(got, `"outcome":"answered"`) || strings.Contains(got, `"closed"`) {
			t.Fatal(c.name, got)
		}
		api.set(func() { api.messages = part(c.state) })
		a = NewAdapter(a.dir)
		done := observe(t, a, run, frame, told.Cursor)
		got := payloads(done)
		if c.want == "" && strings.Contains(got, "resolved") || c.want != "" && !strings.Contains(got, c.want) ||
			strings.Contains(done.Cursor, "closing") {
			t.Fatal(c.name, got, done.Cursor)
		}
	}
}

// A reply whose acknowledgment was lost leaves its request unconfirmed rather
// than merely closed, until a result says what arrived.
func TestLostAcknowledgmentIsUnconfirmed(t *testing.T) {
	for _, c := range []struct {
		name string
		ask  func(*fakeAPI)
		ans  launch.Answer
	}{
		{"question", func(f *fakeAPI) { f.question = oneQuestion },
			launch.Answer{Answers: []launch.Reply{{Selected: []string{"B"}}, {Selected: []string{"x"}}}}},
		{"permission", func(f *fakeAPI) { f.permissions = twoPermissions }, launch.Answer{Outcome: "once"}},
	} {
		a, api, run, frame := fakeRun(t, "auto")
		api.set(func() { c.ask(api) })
		seen := observe(t, a, run, frame, "")
		api.set(func() { api.drop = true })
		err := a.Respond(context.Background(), run, nil, seen.Records[0].Payload, c.ans)
		if err == nil || errors.Is(err, runs.ErrNotSent) {
			t.Fatal(c.name, err)
		}
		api.set(func() { api.permissions, api.question = "", "" })
		gone := observe(t, restarted(a), run, frame, seen.Cursor)
		if got := payloads(gone); !strings.Contains(got, "has not confirmed it") || strings.Contains(got, `"closed"`) {
			t.Fatal(c.name, got)
		}
		if c.name != "question" {
			continue
		}
		api.set(func() {
			api.messages = `[{"info":{"id":"m","role":"assistant","time":{"created":1}},"parts":[{"id":"p","type":"tool","callID":"c1","tool":"question","state":{"status":"completed","metadata":{"answers":[["B"],["x"]]}}}]}]`
		})
		if got := payloads(observe(t, a, run, frame, gone.Cursor)); !strings.Contains(got, `"outcome":"answered"`) {
			t.Fatal(c.name, got)
		}
	}
}

// What OpenCode stored after the last poll is recorded once the run has ended,
// under the same keys as a poll would have used.
func TestEndedRunIsReadFromStorage(t *testing.T) {
	const (
		user  = `{"info":{"id":"m1","role":"user"},"parts":[{"id":"p1","type":"text","text":"Go on"}]}`
		reply = `{"info":{"id":"m2","role":"assistant","time":{"created":1,"completed":2}},"parts":[
			{"id":"p2","type":"tool","callID":"c1","tool":"question","state":{"status":"completed","output":"ok","metadata":{"answers":[["A"],["x"]]}}},
			{"id":"p3","type":"text","text":"The final reply"}]}`
	)
	a, api, run, frame := fakeRun(t, "auto")
	api.set(func() { api.question, api.messages = oneQuestion, "["+user+"]" })
	polled := observe(t, a, run, frame, "")
	stored(t, a, "["+user+","+reply+"]")
	run.State = runs.Ended
	seen := observe(t, restarted(a), run, "", polled.Cursor)
	got := payloads(seen)
	for _, want := range []string{"The final reply", `tool_result {"id":"p2","output":"ok"}`, `"outcome":"answered"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s in\n%s", want, got)
		}
	}
	if seen.Records[0].SourceKey != polled.Records[0].SourceKey || seen.Records[0].Accepts != "Go on" {
		t.Fatalf("%+v\n%+v", polled.Records[0], seen.Records[0])
	}
}

// An ended run is read from where its own server kept it, whatever the
// environment of the Lunar that reads it.
func TestEndedRunIsReadFromItsOwnStorage(t *testing.T) {
	for _, v := range []struct {
		name   string
		worker []string
		want   string
	}{
		{"its data directory", []string{"HOME=/h", "XDG_DATA_HOME=/its data"}, "/its data||"},
		{"a relative one", []string{"HOME=/h", "XDG_DATA_HOME=its"}, "CWD/its||"},
		{"the default", []string{"HOME=/h"}, "/h/.local/share||"},
		{"a database of its own", []string{"HOME=/h", "OPENCODE_DB=its.db", "OPENCODE_DISABLE_CHANNEL_DB=1"}, "/h/.local/share|its.db|1"},
		{"a run that noted nothing", nil, "/lunar|lunar.db|true"},
	} {
		t.Run(v.name, func(t *testing.T) {
			a, _, run, frame := fakeRun(t, "auto")
			observe(t, a, run, frame, "")
			cwd, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if v.worker != nil {
				argv := []string{"-c", servePass, "lunar", filepath.Join(a.runDir(run.ID), "password"), "/usr/bin/true"}
				worker := exec.Command("/bin/sh", argv...)
				worker.Dir, worker.Env = cwd, v.worker
				if out, err := worker.CombinedOutput(); err != nil || len(out) > 0 {
					t.Fatalf("%v: %s", err, out)
				}
			}
			t.Setenv("XDG_DATA_HOME", "/lunar")
			t.Setenv("OPENCODE_DB", "lunar.db")
			t.Setenv("OPENCODE_DISABLE_CHANNEL_DB", "true")
			script := `#!/bin/sh
printf '{"messages":[{"info":{"id":"m","role":"assistant","time":{"completed":2}},"parts":[{"id":"p","type":"text","text":"%s"}]}]}' \
	"$XDG_DATA_HOME|$OPENCODE_DB|$OPENCODE_DISABLE_CHANNEL_DB"
`
			if err := os.WriteFile(a.Path, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			run.State = runs.Ended
			want := `"` + strings.Replace(v.want, "CWD", cwd, 1) + `"`
			if got := payloads(observe(t, restarted(a), run, "", "")); !strings.Contains(got, want) {
				t.Fatalf("want %s in\n%s", want, got)
			}
		})
	}
}

// An unreadable session is tried again, and in the end the transcript says so.
func TestUnreadableStorageIsReported(t *testing.T) {
	a, _, run, frame := fakeRun(t, "auto")
	polled := observe(t, a, run, frame, "")
	stored(t, a, "truncated")
	run.State = runs.Ended
	for range exportTries - 1 {
		if _, err := a.Observe(context.Background(), run, "", polled.Cursor); err == nil {
			t.Fatal("a failed reading passed for the end")
		}
	}
	if got := payloads(observe(t, a, run, "", polled.Cursor)); !strings.Contains(got, "session ses_run") {
		t.Fatal(got)
	}
}

// A handoff's earlier conversation goes with the briefed turn and no other.
func TestBriefingIsNotKept(t *testing.T) {
	a, api, run, frame := fakeRun(t, "auto")
	ctx := context.Background()
	if _, err := a.Command(ctx, launch.Start{Run: run, System: "card and archive", Standing: "card context"}); err != nil {
		t.Fatal(err)
	}
	observe(t, a, run, frame, "")
	api.set(func() { api.posts = nil })
	if err := restarted(a).SubmitBriefing(ctx, run, nil, "card and archive", "first"); err != nil {
		t.Fatal(err)
	}
	if err := restarted(a).Submit(ctx, run, nil, "second"); err != nil {
		t.Fatal(err)
	}
	if len(api.posts) != 2 || !strings.Contains(api.posts[0], `"system":"card and archive"`) ||
		!strings.Contains(api.posts[1], `"system":"card context"`) || strings.Contains(api.posts[1], "archive") {
		t.Fatal(api.posts)
	}
}

const (
	inheritedMessages = `{"info":{"id":"m1","role":"user"},"parts":[{"id":"p1","type":"text","text":"Old ask"}]},
		{"info":{"id":"m2","role":"assistant","time":{"created":1,"completed":2}},"parts":[{"id":"p2","type":"text","text":"Old reply"}]}`
	newTurn = `{"info":{"id":"m3","role":"user"},"parts":[{"id":"p3","type":"text","text":"New ask"}]}`
)

func forkRun(t *testing.T) (*Adapter, *fakeAPI, runs.Run, string) {
	t.Helper()
	a, api, run, frame := fakeRun(t, "auto")
	source := runs.Run{ID: "r0", Spec: runs.Spec{Runtime: "opencode"}, RuntimeSession: "ses_old"}
	if _, err := a.Command(context.Background(), launch.Start{Run: run, Mode: runs.StartNative, Source: &source}); err != nil {
		t.Fatal(err)
	}
	return a, api, run, frame
}

func TestNativeContinuationForksWithoutATurn(t *testing.T) {
	a, api, run, frame := forkRun(t)
	api.set(func() { api.messages = "[" + inheritedMessages + "]" })
	// Not before this run's server listens.
	if seen := observe(t, a, run, "", ""); seen.Phase != launch.Booting || seen.RuntimeSession != "" || len(api.posts) != 0 {
		t.Fatalf("%+v %v", seen, api.posts)
	}
	seen := observe(t, a, run, frame, "")
	if seen.Phase != launch.Composer || seen.RuntimeSession != "ses_run" || len(seen.Records) != 0 {
		t.Fatalf("%+v\n%s", seen, payloads(seen))
	}
	if len(api.posts) != 1 || !strings.HasPrefix(api.posts[0], "/session/ses_old/fork") {
		t.Fatalf("only the fork may be posted: %v", api.posts)
	}
	// Nothing is forked twice, also after a restart, and the copy stays unrecorded.
	again := observe(t, restarted(a), run, frame, seen.Cursor)
	if again.Phase != launch.Composer || len(again.Records) != 0 || len(api.posts) != 1 {
		t.Fatalf("%+v %v", again, api.posts)
	}
	// Only the run's own turn is recorded.
	api.set(func() { api.messages = "[" + inheritedMessages + "," + newTurn + "]" })
	got := payloads(observe(t, a, run, frame, again.Cursor))
	if !strings.Contains(got, "New ask") || strings.Contains(got, "Old") {
		t.Fatal(got)
	}
	// The first message still carries the saved model and variant.
	if err := a.Submit(context.Background(), run, nil, "New ask"); err != nil {
		t.Fatal(err)
	}
	last := api.posts[len(api.posts)-1]
	if !strings.Contains(last, `"modelID":"m/x"`) || !strings.Contains(last, `"variant":"high"`) {
		t.Fatal(last)
	}
}

func TestForkOfAMissingSessionStaysBooting(t *testing.T) {
	a, api, run, frame := forkRun(t)
	api.set(func() { api.noFork = true })
	seen := observe(t, a, run, frame, "")
	if seen.Phase != launch.Booting || seen.RuntimeSession != "" {
		t.Fatalf("%+v", seen)
	}
}

func TestEndedForkKeepsOnlyItsOwnMessages(t *testing.T) {
	a, api, run, frame := forkRun(t)
	api.set(func() { api.messages = "[" + inheritedMessages + "]" })
	seen := observe(t, a, run, frame, "")
	stored(t, a, "["+inheritedMessages+","+newTurn+"]")
	run.State = runs.Ended
	got := payloads(observe(t, restarted(a), run, "", seen.Cursor))
	if !strings.Contains(got, "New ask") || strings.Contains(got, "Old") {
		t.Fatal(got)
	}
}

// Two forks of one archived session record only their own turns, never the
// inherited ones or each other's.
func TestSiblingForksKeepOnlyTheirOwnMessages(t *testing.T) {
	var got [2]string
	for i, ask := range []string{"Sibling one", "Sibling two"} {
		a, api, run, frame := forkRun(t)
		api.set(func() { api.messages = "[" + inheritedMessages + "]" })
		seen := observe(t, a, run, frame, "")
		if len(api.posts) != 1 || !strings.HasPrefix(api.posts[0], "/session/ses_old/fork") {
			t.Fatalf("fork %d posted %v", i, api.posts)
		}
		own := `{"info":{"id":"m3","role":"user"},"parts":[{"id":"p3","type":"text","text":"` + ask + `"}]}`
		stored(t, a, "["+inheritedMessages+","+own+"]")
		run.State = runs.Ended
		got[i] = payloads(observe(t, restarted(a), run, "", seen.Cursor))
	}
	for i, other := range []string{"Sibling two", "Sibling one"} {
		if !strings.Contains(got[i], []string{"Sibling one", "Sibling two"}[i]) || strings.Contains(got[i], other) || strings.Contains(got[i], "Old") {
			t.Fatalf("fork %d recorded:\n%s", i, got[i])
		}
	}
}

func TestCheckFork(t *testing.T) {
	a, _, _, _ := fakeRun(t, "auto")
	ended := time.UnixMilli(100_000)
	source := runs.Run{ID: "gone", Spec: runs.Spec{Runtime: "opencode"}, RuntimeSession: "ses_old", EndedAt: &ended}
	stored(t, a, `[{"info":{"id":"m1","role":"user","time":{"created":99000}},"parts":[]}]`)
	if err := a.CheckFork(context.Background(), source, ""); err != nil {
		t.Fatal(err)
	}
	stored(t, a, `[{"info":{"id":"m1","role":"user","time":{"created":200000}},"parts":[]}]`)
	if err := a.CheckFork(context.Background(), source, ""); !errors.Is(err, launch.ErrNativeUnavailable) {
		t.Fatalf("a session used since is not the archive: %v", err)
	}
	os.Remove(filepath.Join(filepath.Dir(a.Path), "export"))
	if err := a.CheckFork(context.Background(), source, ""); !errors.Is(err, launch.ErrNativeUnavailable) {
		t.Fatalf("an unreadable session is unavailable: %v", err)
	}
	source.RuntimeSession = ""
	if err := a.CheckFork(context.Background(), source, ""); !errors.Is(err, launch.ErrNativeUnavailable) {
		t.Fatal(err)
	}
}
