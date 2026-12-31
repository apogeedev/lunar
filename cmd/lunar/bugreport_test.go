package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runtimes"
	"github.com/apogeedev/lunar/internal/summaries"
)

// plainAdapter takes any text but one with tabs. It cannot start anything.
type plainAdapter struct{ launch.Adapter }

func (plainAdapter) FirstTurn(system, prompt string) string { return system + prompt }
func (plainAdapter) CheckText(text string) error {
	if strings.Contains(text, "\t") {
		return launch.ErrUnsupportedTabs
	}
	return nil
}

type bugReports struct {
	t      *testing.T
	store  *board.Store
	titles *titler
	mux    *http.ServeMux
}

func newBugReports(t *testing.T, title func(context.Context, string) (string, error)) *bugReports {
	t.Helper()
	return newBugReportsIn(t, title, nil)
}

func newBugReportsIn(t *testing.T, title func(context.Context, string) (string, error), mac *macApp) *bugReports {
	t.Helper()
	root := t.TempDir()
	store, err := board.Open(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	b := &bugReports{t: t, store: store, titles: newTitler(store, func(ctx context.Context, _ board.SummaryTarget, report string) (string, error) {
		return title(ctx, report)
	}), mux: http.NewServeMux()}
	t.Cleanup(b.titles.Close)
	control := launch.New(testRuns(t), store, launch.Options{Workspace: root, Adapters: map[string]launch.Adapter{"plain": plainAdapter{}, "claude": plainAdapter{}, "opencode": plainAdapter{}}})
	registerInteraction(b.mux, "token", control)
	registerBugReports(b.mux, "token", store, control, b.titles, mac)
	return b
}

func (b *bugReports) post(path, token string, body any) *httptest.ResponseRecorder {
	b.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		b.t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "http://127.0.0.1"+path, strings.NewReader(string(raw)))
	req.Header.Set(sessionHeader, token)
	rec := httptest.NewRecorder()
	b.mux.ServeHTTP(rec, req)
	return rec
}

func (b *bugReports) send(report, url string) (card board.Card, prompt string) {
	b.t.Helper()
	rec := b.post("/api/bug-reports", "token", map[string]string{"report": report, "url": url, "runtime": "claude"})
	var out struct {
		Card   board.Card
		Prompt string
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusCreated {
		b.t.Fatalf("status %d, body %q", rec.Code, rec.Body)
	}
	return out.Card, out.Prompt
}

func (b *bugReports) title(id string) string {
	b.t.Helper()
	card, err := b.store.Card(context.Background(), id)
	if err != nil {
		b.t.Fatal(err)
	}
	return card.Title
}

func noTitle(context.Context, string) (string, error) { return "", errors.New("no title") }

func TestBugReportAPI(t *testing.T) {
	b := newBugReports(t, noTitle)
	const report = "  The {{.board}} is <blank>\n\nafter a reload \n"
	const url = "http://127.0.0.1:7420/#conversation=lunar-a1"
	card, prompt := b.send(report, url)
	by := fmt.Sprintf("lunar %s (commit %s)", Version, buildCommit())
	if want := report + "\n\nReported from " + url + " on " + by + "."; card.Description != want {
		t.Errorf("description %q, want %q", card.Description, want)
	}
	if card.Title != "[debug] The {{.board}} is <blank> after a reload" || card.Project != "" || card.Column != board.Draft {
		t.Errorf("card %+v", card)
	}
	if !strings.Contains(prompt, "I was on "+url+" when") || !strings.Contains(prompt, by) ||
		!strings.HasSuffix(prompt, "\n\n"+strings.TrimRight(report, " \n")) {
		t.Errorf("prompt %q", prompt)
	}
	card, prompt = b.send("No address", "")
	if !strings.Contains(prompt, "I was on <unknown> when") || !strings.Contains(card.Description, "Reported from <unknown> on") {
		t.Errorf("without a URL: %q, %q", prompt, card.Description)
	}
}

func TestBugReportFromTheMacApp(t *testing.T) {
	b := newBugReportsIn(t, noTitle, &macApp{Name: "Lunar Dev"})
	by := fmt.Sprintf("lunar %s (commit %s)", Version, buildCommit())
	for url, route := range map[string]string{
		"wails://localhost/#conversation=lunar-a1&run=r": "/#conversation=lunar-a1&run=r",
		"wails://localhost/":                             "/",
		"file:///Users/someone/private":                  "<unknown>",
		"":                                               "<unknown>",
	} {
		card, prompt := b.send("It broke", url)
		if want := "It broke\n\nReported from " + route + " in the Mac app Lunar Dev on " + by + "."; card.Description != want {
			t.Errorf("%s: description %q, want %q", url, card.Description, want)
		}
		if !strings.Contains(prompt, "I was on the page "+route+" of Lunar Dev, lunar's Mac app,") || !strings.Contains(prompt, by) ||
			!strings.HasPrefix(prompt, "help me debug lunar. Investigate only.\n") || !strings.HasSuffix(prompt, "That is the only change you may make.\n\nIt broke") {
			t.Errorf("%s: prompt %q", url, prompt)
		}
		for _, wrong := range []string{"wails:", "same address", "private", "{{"} {
			if strings.Contains(prompt+card.Description, wrong) {
				t.Errorf("%s: %q in the report", url, wrong)
			}
		}
	}

	// A browser's prompt is as it was.
	_, prompt := newBugReports(t, noTitle).send("It broke", "http://127.0.0.1:7420/")
	if !strings.Contains(prompt, "\nI was on http://127.0.0.1:7420/ when I hit this — that's lunar's web page. The running build is "+by+".\n") ||
		!strings.Contains(prompt, " opened read-only. The page's own scripts can be read from the same address. The lunar source") || strings.Contains(prompt, "Mac") {
		t.Errorf("browser prompt %q", prompt)
	}
}

func TestBugReportRefusedBeforeACard(t *testing.T) {
	b := newBugReports(t, noTitle)
	for _, tc := range []struct {
		token, report, runtime string
		status                 int
		code                   string
	}{
		{"wrong", "It broke", "plain", http.StatusForbidden, "no_session"},
		{"token", "", "plain", http.StatusBadRequest, "invalid"},
		{"token", " \n\t ", "plain", http.StatusBadRequest, "invalid"},
		{"token", "It \x1b[31mbroke", "plain", http.StatusBadRequest, "invalid"},
		{"token", "It broke\v", "plain", http.StatusBadRequest, "invalid"},
		{"token", "It\tbroke", "plain", http.StatusBadRequest, "unsupported_tabs"},
		{"token", "It broke", "other", http.StatusUnprocessableEntity, "runtime_unsupported"},
		{"token", strings.Repeat("x", maxCardBytes), "plain", http.StatusRequestEntityTooLarge, "too_large"},
	} {
		rec := b.post("/api/bug-reports", tc.token, map[string]string{"report": tc.report, "runtime": tc.runtime})
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), `"`+tc.code+`"`) {
			t.Errorf("%.20q on %s: status %d, body %q", tc.report, tc.runtime, rec.Code, rec.Body)
		}
	}
	if got, err := b.store.Read(context.Background()); err != nil || got.CardCount != 0 {
		t.Errorf("%d cards were made, %v", got.CardCount, err)
	}
}

// A report is accepted only if the run request that carries its prompt fits the
// run endpoint's limit; one that would not leaves the board unchanged.
func TestBugReportFitsTheLaunch(t *testing.T) {
	b := newBugReports(t, noTitle)
	_, small := b.send("x", "")
	encoded, err := json.Marshal(small)
	if err != nil {
		t.Fatal(err)
	}
	// The longest report of plain letters whose prompt fits.
	longest := maxCardBytes - maxRequestBytes - (len(encoded) - 1)
	cards := func() int {
		got, err := b.store.Read(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return got.CardCount
	}
	for _, size := range []int{longest + 1, maxCardBytes - 512} {
		rec := b.post("/api/bug-reports", "token", map[string]string{"report": strings.Repeat("x", size), "runtime": "plain"})
		if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), `"too_large"`) {
			t.Errorf("%d bytes: status %d, body %.200q", size, rec.Code, rec.Body)
		}
	}
	if n := cards(); n != 1 {
		t.Fatalf("%d cards after refused reports", n)
	}
	card, prompt := b.send(strings.Repeat("x", longest), "")
	// The run request the page sends, with the longest model that the page lets
	// through. The test cannot start a runtime, so a permission mode it was not
	// shown stops the launch just before.
	body := map[string]any{
		"key": strings.Repeat("k", 36), "folderId": board.DataFolder, "runtime": "plain",
		"model": "", "effort": "xhigh", "mode": "shown-elsewhere", "prompt": "",
	}
	fields, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	body["model"], body["prompt"] = strings.Repeat("m", maxRequestBytes-len(fields)), prompt
	rec := b.post("/api/cards/"+card.ID+"/run", "token", body)
	if !strings.Contains(rec.Body.String(), `"mode_changed"`) {
		t.Errorf("the accepted report's launch: status %d, body %.200q", rec.Code, rec.Body)
	}
	if n := cards(); n != 2 {
		t.Errorf("%d cards", n)
	}
	// The page holds the other fields to the room that is left for them here.
	page, err := webFiles.ReadFile("web/bug-report.js")
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("const LAUNCH_FIELDS = %d;", maxRequestBytes); !strings.Contains(string(page), want) {
		t.Errorf("bug-report.js has no %q", want)
	}
}

// The page leaves the instructions out of the message it shows, by how they begin
// and end (withoutInstructions in transcript.js).
func TestBugReportInstructionsCanBeHidden(t *testing.T) {
	page, err := webFiles.ReadFile("web/transcript.js")
	if err != nil {
		t.Fatal(err)
	}
	marker := func(name string) string {
		_, rest, found := strings.Cut(string(page), "\nconst "+name+" = ")
		literal, _, ended := strings.Cut(rest, ";\n")
		var value string
		if err := json.Unmarshal([]byte(literal), &value); !found || !ended || err != nil || value == "" {
			t.Fatalf("transcript.js has no string %s: %v", name, err)
		}
		return value
	}
	start, end := marker("INSTRUCTIONS_START")+"\n", marker("INSTRUCTIONS_END")+"\n\n"
	const report = "The board is blank\n\nafter a reload"
	_, prompt := newBugReports(t, noTitle).send(report, "http://127.0.0.1:7420/")
	if !strings.HasPrefix(prompt, start) {
		t.Errorf("the prompt does not start with %q: %q", start, prompt)
	}
	if _, shown, _ := strings.Cut(prompt, end); shown != report {
		t.Errorf("after the first %q comes %q, want %q", end, shown, report)
	}
}

// A missing folder is not taken for the data folder.
func TestRunNeedsAFolder(t *testing.T) {
	b := newBugReports(t, noTitle)
	card, prompt := b.send("It broke", "")
	for _, body := range []map[string]any{
		{"key": "a", "runtime": "plain", "prompt": prompt},
		{"key": "b", "runtime": "plain", "prompt": prompt, "folderId": 0},
	} {
		rec := b.post("/api/cards/"+card.ID+"/run", "token", body)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "folder_not_found") {
			t.Errorf("%v: status %d, body %q", body, rec.Code, rec.Body)
		}
	}
}

func TestBugReportTitle(t *testing.T) {
	type answer struct {
		title string
		err   error
	}
	answers, asked := make(chan answer), make(chan string, 1)
	b := newBugReports(t, func(_ context.Context, report string) (string, error) {
		asked <- report
		a := <-answers
		return a.title, a.err
	})
	ctx := context.Background()

	// The response does not wait for the title.
	card, _ := b.send(" The board is blank\n", "")
	if got := <-asked; got != " The board is blank\n" {
		t.Errorf("asked for a title of %q", got)
	}
	if got := b.title(card.ID); got != "[debug] The board is blank" {
		t.Errorf("first title %q", got)
	}
	answers <- answer{title: "Board stays blank after a reload"}
	b.titles.jobs.Wait()
	if got := b.title(card.ID); got != "[debug] Board stays blank after a reload" {
		t.Errorf("generated title %q", got)
	}

	card, _ = b.send("It broke", "")
	<-asked
	if err := b.store.Retitle(ctx, card.ID, "[debug] It broke", "Mine"); err != nil {
		t.Fatal(err)
	}
	answers <- answer{title: "Generated"}
	b.titles.jobs.Wait()
	if got := b.title(card.ID); got != "Mine" {
		t.Errorf("an edited title became %q", got)
	}

	card, _ = b.send("It failed", "")
	<-asked
	answers <- answer{err: errors.New("no answer")}
	b.titles.jobs.Wait()
	if got := b.title(card.ID); got != "[debug] It failed" {
		t.Errorf("after a failure the title is %q", got)
	}
}

// The prefix is added once, beyond the length of a title, and does not make a
// blank generated title pass for one.
func TestBugReportTitlePrefix(t *testing.T) {
	var generated string
	b := newBugReports(t, func(context.Context, string) (string, error) { return generated, nil })
	long := strings.Repeat("x", board.MaxTitle)
	for _, tc := range []struct{ report, generated, first, last string }{
		{"It broke", "[debug] Board is blank", "[debug] It broke", "[debug] Board is blank"},
		{"[debug] It broke", "Board is blank", "[debug] It broke", "[debug] Board is blank"},
		{long, long, "[debug] " + long, "[debug] " + long},
		{long + "x", " ", "[debug] " + long[1:] + "…", "[debug] " + long[1:] + "…"},
	} {
		generated = tc.generated
		card, _ := b.send(tc.report, "")
		b.titles.jobs.Wait()
		if got := b.title(card.ID); card.Title != tc.first || got != tc.last {
			t.Errorf("%q titled %q: first %q, then %q", tc.report, tc.generated, card.Title, got)
		}
	}
}

// Codex's answers go through the real check of a title: one with Markdown is not
// used, and the card keeps its first title.
func TestBugReportKeepsItsTitleOverMarkdown(t *testing.T) {
	bin := t.TempDir()
	answer := filepath.Join(bin, "answer")
	script := `#!/bin/sh
case "$1" in
--version) echo 'codex-cli 0.174.0';;
login) echo 'Logged in using ChatGPT';;
debug) echo '{"models":[{"slug":"gpt-6-luna"}]}';;
app-server)
while IFS= read -r l; do
  id=$(printf %s "$l" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$l" in
  *'"initialize"'*) echo "{\"id\":$id,\"result\":{}}";;
  *'"config/read"'*) echo "{\"id\":$id,\"result\":{\"config\":{}}}";;
  *'"model/list"'*) echo "{\"id\":$id,\"result\":{\"data\":[{\"id\":\"gpt-6-luna\",\"supportedReasoningEfforts\":[{\"reasoningEffort\":\"medium\"}]}]}}";;
  esac
done;;
exec)
while [ "$1" != --output-last-message ]; do shift; done
cat '` + answer + `' > "$2";;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	codex := summaries.Codex{Runtimes: runtimes.Options{Path: bin, Env: []string{}, Timeout: 30 * time.Second}}
	var made error
	b := newBugReports(t, func(ctx context.Context, report string) (title string, err error) {
		title, made = codex.Title(ctx, report)
		return title, made
	})
	for _, tc := range []struct{ answer, want string }{
		{"Board stays blank\n", "[debug] Board stays blank"},
		{"- Board stays blank\n", "[debug] It broke"},
		{"1. Board stays blank\n", "[debug] It broke"},
		{"Board [stays blank](https://example.com)\n", "[debug] It broke"},
		{"Board [Lunar [beta]](https://example.com) stays blank\n", "[debug] It broke"},
		{"Board hides column[0]\n", "[debug] Board hides column[0]"},
	} {
		if err := os.WriteFile(answer, []byte(tc.answer), 0o600); err != nil {
			t.Fatal(err)
		}
		card, _ := b.send("It broke", "")
		b.titles.jobs.Wait()
		if got := b.title(card.ID); got != tc.want || errors.Is(made, summaries.ErrUnavailable) {
			t.Errorf("after the answer %q the title is %q, %v", tc.answer, got, made)
		}
	}
}

func TestClosedTitlerStopsItsWork(t *testing.T) {
	ended := false
	b := newBugReports(t, func(ctx context.Context, _ string) (string, error) {
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond) // as a process takes to end
		ended = true
		return "Late", nil
	})
	card, _ := b.send("It broke", "")
	b.titles.Close()
	if !ended {
		t.Error("Close returned while a title was being made")
	}
	if got := b.title(card.ID); got != "[debug] It broke" {
		t.Errorf("title %q", got)
	}
	ended = false
	b.send("Another", "")
	b.titles.Close()
	if ended {
		t.Error("a title was begun after Close")
	}
}

func TestBugReportTitleRouting(t *testing.T) {
	b := newBugReports(t, noTitle)
	var targets []board.SummaryTarget
	b.titles.make = func(_ context.Context, target board.SummaryTarget, _ string) (string, error) {
		targets = append(targets, target)
		return "", summaries.ErrUnavailable
	}
	for _, runtime := range []string{"claude", "opencode", "plain"} {
		rec := b.post("/api/bug-reports", "token", map[string]string{"runtime": runtime, "report": "It broke"})
		var out struct{ Card board.Card }
		if rec.Code != 201 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatal(rec.Body)
		}
		b.titles.jobs.Wait()
		if got := b.title(out.Card.ID); got != "[debug] It broke" {
			t.Error(got)
		}
	}
	if err := b.store.SetSummarization(t.Context(), board.Summarization{Codex: "disabled", Claude: "opencode", OpenCode: "disabled", OpenCodeModel: "p/m"}, nil); err != nil {
		t.Fatal(err)
	}
	b.send("It broke", "")
	b.titles.jobs.Wait()
	if len(targets) != 2 || targets[0] != (board.SummaryTarget{Backend: "claude"}) || targets[1] != (board.SummaryTarget{Backend: "opencode", Model: "p/m"}) {
		t.Error(targets)
	}
}
