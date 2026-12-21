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
// It implements only the CLI and HTTP operations used in the relay journey.
func TestOpenCodeFixtureProcess(t *testing.T) {
	i := slices.Index(os.Args, "--")
	if i == -1 {
		return
	}
	args := os.Args[i+1:]
	switch args[0] {
	case "db":
	case "--version":
		fmt.Println("1.19.6")
	case "auth":
		fmt.Println("Credentials\n● Lab API")
	case "serve":
		serveOpenCodeFixture(t, args)
	case "export":
		b, err := os.ReadFile(filepath.Join(os.Getenv("XDG_DATA_HOME"), args[1]+".json"))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = os.Stdout.Write(b)
	default:
		t.Fatalf("unexpected CLI operation %q", args[0])
	}
	os.Exit(0)
}

type ocJSON = map[string]any

func ocMessage(id, role string, complete bool, parts ...ocJSON) ocJSON {
	now := time.Now().UnixMilli()
	times := ocJSON{"created": now}
	if complete {
		times["completed"] = now
	}
	return ocJSON{"info": ocJSON{"id": id, "role": role, "time": times}, "parts": parts}
}

func ocText(id, text string) ocJSON {
	return ocJSON{"id": id, "type": "text", "text": text}
}

func serveOpenCodeFixture(t *testing.T, args []string) {
	if len(args) != 5 || args[1] != "--hostname" || args[2] != "127.0.0.1" || args[3] != "--port" {
		t.Fatal("expected an explicit loopback listener")
	}
	user, pass := os.Getenv("OPENCODE_SERVER_USERNAME"), os.Getenv("OPENCODE_SERVER_PASSWORD")
	if user != "lunar" || len(pass) != 48 || slices.Contains(args, pass) {
		t.Fatal("expected a private server credential")
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(args[2], args[4]))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	session := "ses_" + args[4]
	systemPrefix := os.Getenv("LUNAR_OC_FIXTURE_SYSTEM_PREFIX")
	if systemPrefix == "" {
		systemPrefix = "You were started from Lunar.\n"
	}
	const command = "printf fixture"
	const patch = "--- a/example.txt\n+++ b/example.txt\n@@ -1 +1 @@\n-old\n+new"
	tool := ocJSON{"id": "edit", "callID": "edit-call", "type": "tool", "tool": "edit",
		"state": ocJSON{"status": "completed", "input": ocJSON{"path": "example.txt"}, "output": patch}}
	models := ocJSON{"m": ocJSON{"id": "m", "name": "Lab Model", "variants": ocJSON{"high": ocJSON{}}}}
	var mu sync.Mutex
	var messages []ocJSON
	turnStarted := make(chan struct{})
	turn := 0
	phase := "idle"
	failed := false
	sender := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != user || p != pass {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/event" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-turnStarted:
			}
			mu.Lock()
			firstFailed := failed
			mu.Unlock()
			if firstFailed {
				fmt.Fprintf(w, "data: {\"type\":\"session.error\",\"properties\":{\"sessionID\":%q,\"error\":{\"name\":\"APIError\",\"data\":{\"message\":\"fixture rejected the turn\"}}}}\n\n", session)
			} else {
				fmt.Fprintf(w, "data: {\"type\":\"message.part.updated\",\"properties\":{\"part\":{\"id\":\"reply\",\"sessionID\":%q,\"type\":\"text\"}}}\n\n", session)
				fmt.Fprintf(w, "data: {\"type\":\"message.part.delta\",\"properties\":{\"partID\":\"reply\",\"sessionID\":%q,\"field\":\"text\",\"delta\":\"streaming from SSE\"}}\n\n", session)
			}
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		mu.Lock()
		defer mu.Unlock()
		var result any = true
		switch r.Method + " " + r.URL.Path {
		case "GET /provider":
			result = ocJSON{"connected": []string{"lab"}, "all": []ocJSON{{"id": "lab", "name": "Lab", "source": "api", "models": models}}}
		case "GET /config/providers":
			result = ocJSON{"providers": []ocJSON{{"id": "lab", "models": models}}}
		case "POST /session", "GET /session/" + session:
			result = ocJSON{"id": session}
		case "GET /session/status":
			state := "busy"
			if phase == "idle" {
				state = "idle"
			}
			result = ocJSON{session: ocJSON{"type": state}}
		case "GET /session/" + session + "/message":
			if messages == nil {
				result = []ocJSON{}
			} else {
				result = messages
			}
		case "POST /session/" + session + "/prompt_async":
			var in struct {
				System, Variant string
				Model           struct{ ProviderID, ModelID string }
				Parts           []struct{ Text string }
			}
			cwd, err := os.Getwd()
			bdd, _ := exec.LookPath("bdd")
			if json.NewDecoder(r.Body).Decode(&in) != nil || len(in.Parts) != 1 ||
				!strings.HasPrefix(in.System, systemPrefix) || in.Variant != "high" ||
				in.Model.ProviderID != "lab" || in.Model.ModelID != "m" ||
				err != nil || cwd != os.Getenv("LUNAR_OC_FIXTURE_CWD") ||
				bdd == "" || bdd != os.Getenv("LUNAR_BDD") || os.Getenv("BDD_WORKSPACE") == "" {
				http.Error(w, "fixture launch mismatch", http.StatusBadRequest)
				return
			}
			turn++
			text := in.Parts[0].Text
			messages = append(messages, ocMessage(fmt.Sprint("user", turn), "user", true, ocText(fmt.Sprint("input", turn), text)))
			switch text {
			case "kickoff":
				messages = append(messages, ocMessage("assistant", "assistant", false, ocText("reply", "")))
				close(turnStarted)
				phase = "permission"
			case "interrupt":
				phase = "busy"
			case "fail-turn":
				failed = true
				close(turnStarted)
			default:
				http.Error(w, "unknown prompt", http.StatusBadRequest)
				return
			}
		case "GET /permission":
			result = []ocJSON{}
			if phase == "permission" {
				result = []ocJSON{{"id": "permit", "sessionID": session, "permission": "bash", "patterns": []string{command}, "metadata": ocJSON{"command": command}}}
			}
		case "POST /permission/permit/reply":
			var reply struct{ Reply string }
			if json.NewDecoder(r.Body).Decode(&reply) != nil || reply.Reply != "once" || phase != "permission" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			phase = "question"
		case "GET /question":
			result = []ocJSON{}
			if phase == "question" {
				result = []ocJSON{{"id": "ask", "sessionID": session, "tool": ocJSON{"callID": "ask-call"}, "questions": []ocJSON{
					{"question": "Keep the edit?", "header": "Edit", "options": []ocJSON{{"label": "Keep"}}},
				}}}
			}
		case "POST /question/ask/reply":
			var reply struct{ Answers [][]string }
			if json.NewDecoder(r.Body).Decode(&reply) != nil || len(reply.Answers) != 1 ||
				!slices.Equal(reply.Answers[0], []string{"Keep"}) || phase != "question" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			answered := ocJSON{"id": "question", "callID": "ask-call", "type": "tool", "tool": "question",
				"state": ocJSON{"status": "completed", "metadata": ocJSON{"answers": reply.Answers}}}
			messages[1] = ocMessage("assistant", "assistant", true, ocText("reply", "fixture complete"), tool, answered)
			phase = "idle"
		case "POST /session/" + session + "/abort":
			m := ocMessage("aborted", "assistant", true)
			m["info"].(ocJSON)["error"] = ocJSON{"name": "MessageAbortedError"}
			messages = append(messages, m)
			phase = "idle"
		default:
			from, fork := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/session/"), "/fork")
			if r.Method != "POST" || !fork || !strings.HasPrefix(from, "ses_") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			raw, err := os.ReadFile(filepath.Join(os.Getenv("XDG_DATA_HOME"), from+".json"))
			var archived struct{ Messages []ocJSON }
			if err != nil || json.Unmarshal(raw, &archived) != nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			messages = archived.Messages
			result = ocJSON{"id": session}
		}
		if r.Method == "POST" && turn > 0 {
			final := ocMessage("export", "assistant", true, ocText("export-only", "recovered by export"))
			data, err := json.Marshal(ocJSON{"messages": append(slices.Clone(messages), final)})
			if err != nil || os.WriteFile(filepath.Join(os.Getenv("XDG_DATA_HOME"), session+".json"), data, 0o600) != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	})
	if _, err := os.Stat("fail-start"); err == nil {
		fmt.Println("fixture failed before listening")
		os.Exit(7)
	}
	fmt.Printf("opencode server listening on http://%s\n", listener.Addr())
	t.Fatal(http.Serve(listener, sender))
}
