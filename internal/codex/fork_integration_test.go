//go:build integration

package codex

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
	"github.com/apogeedev/lunar/internal/tmuxtest"
)

// TestIntegrationCodexSiblingForks forks one ended run of the installed codex
// twice through the shared controller, with the loopback model and a
// disposable CODEX_HOME. Each child is `codex fork` of the recorded session:
// it opens with no model turn, binds a session of its own, and neither its
// request to the model nor its record holds its sibling's message.
func TestIntegrationCodexSiblingForks(t *testing.T) {
	for _, bin := range []string{"codex", "tmux", "git"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("NO_COLOR", "1")
	t.Run("low", func(t *testing.T) {
		testIntegrationCodexSiblingForks(t, "gpt-5.5", "low", "›")
	})
	t.Run("ultra", func(t *testing.T) {
		testIntegrationCodexSiblingForks(t, "gpt-6.2-sol", "ultra", "»")
	})
}

func testIntegrationCodexSiblingForks(t *testing.T, modelName, effort, mark string) {
	t.Helper()
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodPost && !strings.Contains(string(raw), "Generate a concise") {
			mu.Lock()
			requests = append(requests, string(raw))
			mu.Unlock()
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		model(w, r)
	}))
	defer server.Close()
	calls := func() (int, string) {
		mu.Lock()
		defer mu.Unlock()
		if len(requests) == 0 {
			return 0, ""
		}
		return len(requests), requests[len(requests)-1]
	}
	ctx := context.Background()
	home, dir, root := t.TempDir(), t.TempDir(), t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	config := fmt.Sprintf(`model_provider = "mock"
cli_auth_credentials_store = "file"
[model_providers.mock]
name = "mock"
base_url = %q
wire_api = "responses"
[analytics]
enabled = false
`, server.URL+"/v1")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	sockets := tmuxtest.Dir(t, "lunar-it-")
	store, err := board.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m, err := runs.Open(ctx, root, runs.Options{SocketDir: sockets})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	folder, err := store.AddFolder(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	card, err := store.CreateCard(ctx, "", "Fork Codex", "details")
	if err != nil {
		t.Fatal(err)
	}
	options := launch.Options{Workspace: root, Adapters: map[string]launch.Adapter{"codex": New(Options{Home: home, Dir: filepath.Join(root, "codex")})}}
	s := &session{t: t, ctx: ctx, m: m, c: launch.New(m, store, options)}
	defer func() {
		if live, err := m.Live(ctx); err == nil {
			for _, run := range live {
				m.End(ctx, run.ID)
			}
		}
	}()
	// Whatever stands between a session and its composer: the trust dialog
	// and the announcement of a newer model.
	settle := func() {
		t.Helper()
		for {
			v := s.until("ready", func(v launch.View) bool {
				return v.Run.State == runs.Ready || v.Trust != nil || v.Blocked != ""
			})
			switch {
			case v.Trust != nil:
				if err := s.c.Trust(ctx, s.run.ID, v.Trust.ID); err != nil {
					t.Fatal("trust: ", err)
				}
				s.until("trusted", func(v launch.View) bool { return v.Trust == nil })
			case v.Blocked != "":
				s.press("Down")
				s.until("existing model highlighted", func(launch.View) bool { return strings.Contains(s.frame(), "› 2. Use existing") })
				s.press("Enter")
				s.until("past the announcement", func(v launch.View) bool { return v.Blocked == "" })
			default:
				return
			}
		}
	}
	s.run, err = s.c.Launch(ctx, launch.Request{Key: "k", CardID: card.ID, FolderID: folder.ID, Runtime: "codex",
		Model: modelName, Effort: effort, Prompt: "PARENT-TURN"})
	if err != nil {
		t.Fatal(err)
	}
	settle()
	s.idle("kickoff")
	end := func() runs.Run {
		t.Helper()
		if _, err := s.c.End(ctx, s.run.ID); err != nil {
			t.Fatal(err)
		}
		s.c.Wait()
		run, err := m.Run(ctx, s.run.ID)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	parent := end()
	if parent.RuntimeSession == "" {
		t.Fatalf("parent has no session: %+v", parent)
	}
	archive := s.events()

	// child forks the parent, sends said and ends the child. It returns the
	// child, the first request the model got after said was sent, and the
	// child's finalized record.
	child := func(key, said string) (runs.Run, string, string) {
		t.Helper()
		// The baseline comes before Continue, so a request the child makes
		// while it starts counts against it.
		before, _ := calls()
		run, err := s.c.Continue(ctx, launch.Continuation{Key: key, CardID: card.ID, SourceID: parent.ID, Mode: runs.StartNative})
		if err != nil {
			t.Fatal(err)
		}
		if run.Model != parent.Model || run.Effort != parent.Effort || run.Cwd != parent.Cwd {
			t.Fatalf("child %+v of %+v", run, parent)
		}
		s.run, s.sent = run, 0
		settle()
		frame := s.frame()
		sc := parse(frame)
		if sc.kind != composerScreen || len(sc.inputRows) == 0 || !strings.HasPrefix(sc.inputRows[0], mark) {
			t.Fatalf("expected a %s composer in %s fork:\n%s", mark, effort, frame)
		}
		ready, _ := calls()
		if ready != before {
			t.Fatalf("%d model turns before the user spoke", ready-before)
		}
		s.send(said)
		s.until(said+" delivered and over", func(v launch.View) bool {
			activity, err := m.Activity(ctx, v.Run)
			return err == nil && v.Queue != nil && v.Queue.State == runs.Delivered && activity.State == runs.ActivityIdle
		})
		mu.Lock()
		var request string
		if len(requests) > ready {
			request = requests[ready]
		}
		mu.Unlock()
		if request == "" {
			t.Fatalf("the model got no request after %s", said)
		}
		run = end()
		return run, request, s.events()
	}
	one, first, firstRecord := child("fork-1", "CHILD-ONE")
	two, second, secondRecord := child("fork-2", "CHILD-TWO")
	sessions := map[string]bool{parent.RuntimeSession: true, one.RuntimeSession: true, two.RuntimeSession: true}
	if len(sessions) != 3 || one.RuntimeSession == "" || two.RuntimeSession == "" {
		t.Fatalf("sessions: parent %q, children %q %q", parent.RuntimeSession, one.RuntimeSession, two.RuntimeSession)
	}
	// What the model was given for each child's first turn: the parent's
	// turn and the child's own message, never its sibling's.
	if !strings.Contains(first, "PARENT-TURN") || !strings.Contains(first, "CHILD-ONE") || strings.Contains(first, "CHILD-TWO") {
		t.Fatalf("first child's request:\n%s", first)
	}
	if !strings.Contains(second, "PARENT-TURN") || !strings.Contains(second, "CHILD-TWO") || strings.Contains(second, "CHILD-ONE") {
		t.Fatalf("second child's request:\n%s", second)
	}
	// What each child recorded: its own message only, neither the inherited
	// history nor its sibling's turn.
	if !strings.Contains(firstRecord, "CHILD-ONE") || strings.Contains(firstRecord, "PARENT-TURN") || strings.Contains(firstRecord, "CHILD-TWO") {
		t.Fatalf("first child's record:\n%s", firstRecord)
	}
	if !strings.Contains(secondRecord, "CHILD-TWO") || strings.Contains(secondRecord, "PARENT-TURN") || strings.Contains(secondRecord, "CHILD-ONE") {
		t.Fatalf("second child's record:\n%s", secondRecord)
	}
	s.run = parent
	if s.events() != archive {
		t.Fatal("the parent's archive changed")
	}
}
