//go:build integration

package opencode

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/launch"
	"github.com/apogeedev/lunar/internal/runs"
)

func TestIntegrationOpenCode2SiblingForks(t *testing.T) {
	w := newWorld(t)
	parent := w.launch("PARENT-TURN")
	parent = w.until(parent.ID, "the parent's reply", has("Hello world", idle)).Run
	_, parentServer, err := w.adapter.open(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	before, err := parentServer.messages(w.ctx, parent.RuntimeSession, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.control.End(w.ctx, parent.ID); err != nil {
		t.Fatal(err)
	}
	w.control.Wait()
	archive := w.events(parent.ID)
	sessions := map[string]bool{parent.RuntimeSession: true}

	for _, text := range []string{"FIRST-FORK-TURN", "SECOND-FORK-TURN"} {
		beforeModel := w.model.seen()
		child, err := w.control.Continue(w.ctx, launch.Continuation{
			Key: text, CardID: parent.CardID, SourceID: parent.ID, Mode: runs.StartNative,
		})
		if err != nil {
			t.Fatal(err)
		}
		w.restart() // The fork can still be waiting for its first observation.
		child = w.until(child.ID, "the fork's composer", func(v launch.View, _ string) bool {
			return v.Run.State == runs.Ready
		}).Run
		w.restart() // The copied history still must not reach the transcript.
		if child.RuntimeSession == "" || sessions[child.RuntimeSession] || w.model.seen() != beforeModel {
			t.Fatalf("fork session %q, previous sessions %v, turns before user input: %v",
				child.RuntimeSession, sessions, w.model.seen() != beforeModel)
		}
		sessions[child.RuntimeSession] = true
		if child.Model != parent.Model || child.Effort != parent.Effort || child.Cwd != parent.Cwd {
			t.Fatalf("unexpected fork settings: %+v", child.Spec)
		}
		if err := w.control.Send(w.ctx, child.ID, launch.Input{ID: "first", Text: text}); err != nil {
			t.Fatal(err)
		}
		w.until(child.ID, "the fork's own reply", has(text, "Hello world", idle))
		if _, err := w.control.End(w.ctx, child.ID); err != nil {
			t.Fatal(err)
		}
		w.control.Wait()
		modelInput := strings.TrimPrefix(w.model.seen(), beforeModel)
		events := w.events(child.ID)
		if !strings.Contains(modelInput, "PARENT-TURN") || !strings.Contains(modelInput, text) ||
			!strings.Contains(events, text) || strings.Contains(events, "PARENT-TURN") ||
			strings.Count(events, `"partial":false,"role":"assistant","text":"Hello world"`) != 1 {
			t.Fatalf("fork model input (%.1024s), transcript:\n%s", modelInput, events)
		}
		if text == "SECOND-FORK-TURN" && (strings.Contains(modelInput, "FIRST-FORK-TURN") || strings.Contains(events, "FIRST-FORK-TURN")) {
			t.Fatal("second fork includes the first fork's conversation")
		}
	}
	srv, closeServer, err := w.adapter.readServer(w.ctx, parent)
	if err != nil {
		t.Fatal(err)
	}
	defer closeServer()
	after, err := srv.messages(w.ctx, parent.RuntimeSession, "")
	if err != nil || !reflect.DeepEqual(after, before) || w.events(parent.ID) != archive {
		t.Fatalf("parent changed: %v, native before %+v, after %+v", err, before, after)
	}
}

func TestIntegrationOpenCode2UnavailableFork(t *testing.T) {
	w := newWorld(t)
	parent := w.launch("Archive this")
	parent = w.until(parent.ID, "the reply", has("Hello world", idle)).Run
	parent, err := w.control.End(w.ctx, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	w.control.Wait()
	srv, err := StartServer(w.ctx, Env{Path: "opencode"})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	// A later native turn was sent outside Lunar. This can happen within
	// the clock slack used for older archives without an exact boundary.
	if err := srv.call(w.ctx, http.MethodPost, sessionPath(parent.RuntimeSession)+"/prompt",
		map[string]string{"id": newID("msg_"), "text": "Changed outside Lunar"}, nil); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(15 * time.Second); ; {
		messages, err := srv.messages(w.ctx, parent.RuntimeSession, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(messages) > 0 && messages[len(messages)-1].Type == "idle" &&
			slices.ContainsFunc(messages, func(m message) bool { return m.Text == "Changed outside Lunar" }) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the external turn did not complete")
		}
		select {
		case <-w.ctx.Done():
			t.Fatal(w.ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}

	refused := func(key string) {
		t.Helper()
		model := w.model.seen()
		child, err := w.control.Continue(w.ctx, launch.Continuation{
			Key: key, CardID: parent.CardID, SourceID: parent.ID, Mode: runs.StartNative,
		})
		if !errors.Is(err, launch.ErrNativeUnavailable) || child.ID != "" || w.model.seen() != model {
			t.Fatalf("%s: child %+v, error %v", key, child, err)
		}
	}
	refused("changed")
	if err := srv.call(w.ctx, http.MethodDelete, sessionPath(parent.RuntimeSession), nil, nil); err != nil {
		t.Fatal(err)
	}
	refused("deleted")
}

func TestIntegrationOpenCode2MigratedFork(t *testing.T) {
	legacyDB := os.Getenv("LUNAR_OPENCODE2_LEGACY_DB")
	if legacyDB == "" {
		t.Skip("set LUNAR_OPENCODE2_LEGACY_DB to a checkpointed OpenCode 1.x fixture with conversation history")
	}
	db, err := os.ReadFile(legacyDB)
	if err != nil {
		t.Fatal(err)
	}
	home, path := openCode2Profile(t)
	writeFixture(t, filepath.Join(os.Getenv("XDG_DATA_HOME"), "opencode", "opencode.db"), string(db), 0o600)

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	a := NewAdapter(t.TempDir())
	a.Path = path
	source := runs.Run{ID: "legacy", State: runs.Ended, Spec: runs.Spec{Cwd: home}}
	reader, closeReader, err := a.readServer(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	defer closeReader()
	var sessions []sessionInfo
	if err := dataCall(ctx, reader, http.MethodGet, "/session", nil, &sessions); err != nil {
		t.Fatal(err)
	}
	for _, session := range sessions {
		messages, err := reader.messages(ctx, session.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(messages, func(m message) bool { return m.Type == "user" }) {
			source.RuntimeSession = session.ID
			break
		}
	}
	closeReader()
	// A v2 run may refer to a session that OpenCode itself imported.
	if err := os.MkdirAll(a.runDir(source.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := a.save(source.ID, runState{API: 2, Session: source.RuntimeSession}); err != nil {
		t.Fatal(err)
	}
	if err := a.CheckFork(ctx, source, ""); err != nil {
		t.Fatal(err)
	}
	writer, err := StartServer(ctx, Env{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	const id = "child"
	if err := os.MkdirAll(a.runDir(id), 0o700); err != nil {
		t.Fatal(err)
	}
	child, err := a.prepareFork(ctx, id, runState{API: 2, Fork: source.RuntimeSession}, writer)
	if err != nil || !child.Created || child.Session == "" || child.Session == source.RuntimeSession || len(child.Inherited) == 0 {
		t.Fatalf("migrated fork: %+v, %v", child, err)
	}
}
