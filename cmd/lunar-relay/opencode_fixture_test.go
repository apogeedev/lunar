package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestOpenCodeFixtureProcess is re-executed by the disposable opencode script.
func TestOpenCodeFixtureProcess(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i == -1 {
		return
	}
	args := os.Args[i+1:]
	switch args[0] {
	case "--version":
		fmt.Println("2.5.1")
	case "serve":
		serveOpenCodeFixture(t, args)
	default:
		t.Fatalf("unexpected CLI operation %q", args[0])
	}
	os.Exit(0)
}

type ocJSON = map[string]any

func ocMessage(id, kind string, complete bool, content ...ocJSON) ocJSON {
	now := time.Now().UnixMilli()
	times := ocJSON{"created": now}
	if complete {
		times["completed"] = now
	}
	return ocJSON{"id": id, "type": kind, "time": times, "content": content}
}

func ocText(text string) ocJSON {
	return ocJSON{"type": "text", "text": text}
}

func serveOpenCodeFixture(t *testing.T, args []string) {
	if len(args) != 5 || args[1] != "--hostname" || args[2] != "127.0.0.1" || args[3] != "--port" {
		t.Fatal("expected an explicit loopback listener")
	}
	pass := os.Getenv("OPENCODE_PASSWORD")
	if len(pass) != 48 || slices.Contains(args, pass) || os.Getenv("OPENCODE_SERVER_PASSWORD") != "" {
		t.Fatal("expected a private server credential")
	}
	if _, err := os.Stat("fail-start"); err == nil {
		fmt.Println("fixture failed before listening")
		os.Exit(7)
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(args[2], args[4]))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	systemPrefix := os.Getenv("LUNAR_OC_FIXTURE_SYSTEM_PREFIX")
	if systemPrefix == "" {
		systemPrefix = "You were started from Lunar.\n"
	}
	const command = "printf fixture"
	const patch = "--- a/example.txt\n+++ b/example.txt\n@@ -1 +1 @@\n-old\n+new"
	tool := ocJSON{"id": "edit", "type": "tool", "name": "edit",
		"state": ocJSON{"status": "completed", "input": ocJSON{"path": "example.txt"}, "content": []ocJSON{ocText(patch)}}}
	models := []ocJSON{{"id": "m", "name": "Lab Model", "providerID": "lab", "enabled": true, "variants": []ocJSON{{"id": "high"}}}}
	type archive struct {
		Updated  int64
		Messages []ocJSON
	}
	file := func(id string) string { return filepath.Join(os.Getenv("XDG_DATA_HOME"), id+".json") }
	load := func(id string) (a archive, err error) {
		raw, err := os.ReadFile(file(id))
		if err == nil {
			err = json.Unmarshal(raw, &a)
		}
		return a, err
	}
	var mu sync.Mutex
	var session, standing string
	messages := []ocJSON{}
	turnStarted := make(chan struct{})
	phase := "idle"
	var formAnswer ocJSON
	save := func() error {
		final := ocMessage("archive-tail", "assistant", true, ocText("recovered from storage"))
		raw, err := json.Marshal(archive{time.Now().UnixMilli(), append(slices.Clone(messages), final)})
		if err != nil {
			return err
		}
		return os.WriteFile(file(session), raw, 0o600)
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "opencode" || p != pass {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		path, ok := strings.CutPrefix(r.URL.Path, "/api")
		if !ok {
			http.NotFound(w, r)
			return
		}
		if path == "/event" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-turnStarted:
			}
			mu.Lock()
			id := session
			mu.Unlock()
			fmt.Fprintf(w, "data: {\"type\":\"session.text.started\",\"data\":{\"sessionID\":%q,\"assistantMessageID\":\"assistant\",\"ordinal\":0}}\n\n", id)
			fmt.Fprintf(w, "data: {\"type\":\"session.text.delta\",\"data\":{\"sessionID\":%q,\"assistantMessageID\":\"assistant\",\"ordinal\":0,\"delta\":\"streaming from SSE\"}}\n\n", id)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		mu.Lock()
		defer mu.Unlock()
		send := func(data any) { _ = json.NewEncoder(w).Encode(ocJSON{"data": data}) }
		sessionRoute := "/session/" + session
		if id, rest, found := strings.Cut(strings.TrimPrefix(path, "/session/"), "/"); strings.HasPrefix(path, "/session/") && id != session && id != "active" {
			a, err := load(id)
			if err != nil {
				http.NotFound(w, r)
				return
			}
			switch {
			case r.Method == "GET" && !found:
				send(ocJSON{"id": id, "time": ocJSON{"updated": a.Updated}})
			case r.Method == "GET" && rest == "message":
				if r.URL.Query().Get("order") == "desc" {
					slices.Reverse(a.Messages)
				}
				send(a.Messages)
			case r.Method == "POST" && rest == "fork":
				session, messages = "ses_fork_"+port, a.Messages
				send(ocJSON{"id": session})
			default:
				http.NotFound(w, r)
			}
			return
		}
		switch r.Method + " " + path {
		case "GET /experimental/migration/v1":
			fmt.Fprint(w, `{"status":"completed"}`)
		case "GET /plugin", "GET /integration":
			send([]ocJSON{{"id": "lab"}})
		case "GET /provider":
			send([]ocJSON{{"id": "lab", "name": "Lab"}})
		case "GET /model":
			send(models)
		case "GET /session":
			send([]ocJSON{})
		case "POST /session":
			var in struct {
				ID    string
				Model struct{ ID, ProviderID, Variant string }
			}
			if json.NewDecoder(r.Body).Decode(&in) != nil || in.ID == "" ||
				in.Model.ID != "m" || in.Model.ProviderID != "lab" || in.Model.Variant != "high" {
				http.Error(w, "fixture model mismatch", http.StatusBadRequest)
				return
			}
			session = in.ID
			send(ocJSON{"id": session})
		case "GET /session/active":
			active := ocJSON{}
			if phase != "idle" {
				active[session] = ocJSON{}
			}
			send(active)
		case "GET " + sessionRoute + "/message":
			out := slices.Clone(messages)
			if r.URL.Query().Get("order") == "desc" {
				slices.Reverse(out)
			}
			send(out)
		case "PUT /experimental" + sessionRoute + "/instructions/entries/lunar.standing":
			var in struct{ Value string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			standing = in.Value
			send(true)
		case "POST " + sessionRoute + "/prompt":
			var in struct{ ID, Text string }
			cwd, err := os.Getwd()
			bdd, _ := exec.LookPath("bdd")
			if json.NewDecoder(r.Body).Decode(&in) != nil || !strings.HasPrefix(standing, systemPrefix) ||
				err != nil || cwd != os.Getenv("LUNAR_OC_FIXTURE_CWD") ||
				bdd == "" || bdd != os.Getenv("LUNAR_BDD") || os.Getenv("BDD_WORKSPACE") == "" {
				http.Error(w, "fixture launch mismatch", http.StatusBadRequest)
				return
			}
			user := ocMessage(in.ID, "user", true)
			user["text"] = in.Text
			messages = append(messages, user)
			switch in.Text {
			case "kickoff":
				messages = append(messages, ocMessage("assistant", "assistant", false, ocText("")))
				close(turnStarted)
				phase = "permission"
			case "interrupt":
				phase = "busy"
			case "fail-turn":
				idle := ocMessage("failed", "idle", true)
				idle["error"] = ocJSON{"message": "fixture rejected the turn"}
				messages = append(messages, idle)
			default:
				http.Error(w, "unknown prompt", http.StatusBadRequest)
				return
			}
			if err := save(); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			send(true)
		case "GET " + sessionRoute + "/permission":
			out := []ocJSON{}
			if phase == "permission" {
				out = append(out, ocJSON{"id": "permit", "sessionID": session, "action": "bash", "resources": []string{command}})
			}
			send(out)
		case "POST " + sessionRoute + "/permission/permit/reply":
			var reply struct{ Decision string }
			if json.NewDecoder(r.Body).Decode(&reply) != nil || reply.Decision != "once" || phase != "permission" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			phase = "question"
			send(true)
		case "GET " + sessionRoute + "/form":
			out := []ocJSON{}
			if phase == "question" {
				out = append(out, ocJSON{"id": "ask", "sessionID": session, "metadata": ocJSON{"kind": "question"}, "fields": []ocJSON{
					{"key": "edit", "type": "string", "title": "Edit", "description": "Keep the edit?",
						"options": []ocJSON{{"label": "Keep", "value": "Keep"}}},
				}})
			}
			send(out)
		case "GET " + sessionRoute + "/form/ask":
			if formAnswer == nil {
				http.NotFound(w, r)
				return
			}
			send(ocJSON{"state": ocJSON{"status": "answered", "answer": formAnswer}})
		case "POST " + sessionRoute + "/form/ask/reply":
			var reply struct{ Answer ocJSON }
			if json.NewDecoder(r.Body).Decode(&reply) != nil || reply.Answer["edit"] != "Keep" || phase != "question" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			formAnswer = reply.Answer
			messages[1] = ocMessage("assistant", "assistant", true, ocText("fixture complete"), tool)
			messages = append(messages, ocMessage("done", "idle", true))
			phase = "idle"
			if err := save(); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			send(true)
		case "POST " + sessionRoute + "/interrupt":
			m := ocMessage("aborted", "assistant", true)
			m["error"] = ocJSON{"message": "Interrupted."}
			messages = append(messages, m, ocMessage("stopped", "idle", true))
			phase = "idle"
			if err := save(); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			send(true)
		default:
			http.NotFound(w, r)
		}
	})
	fmt.Printf("server listening on http://%s\n", listener.Addr())
	t.Fatal(http.Serve(listener, handler))
}
