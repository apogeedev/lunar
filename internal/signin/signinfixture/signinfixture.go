// Package signinfixture has stand-ins for the sign-in of Claude Code, Codex and
// OpenCode. They contact nobody: the pages that they ask for are never opened, and
// a test plays the provider with files. Only tests import it.
//
// All is in $HOME/fixture of the CLI:
//
//	<runtime>.mode  how the sign-in goes; without it well
//	approved        the user has approved at the provider (Codex, OpenCode)
//	<runtime>.account  the stored account, with the code or key it was made from
//	started         a line for each login, with its process ID
//	turns           anything that is no part of a sign-in or a check
//
// Modes: "denied" (the provider refuses), "expired" (so does it, for the code),
// "unknown" (a prompt that Lunar does not know), "evil" (a page elsewhere),
// "loopback" (OpenCode: OpenAI's page is itself on the machine's loopback).
package signinfixture

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const openCodeEnv = "LUNAR_SIGNIN_FIXTURE_OPENCODE"

// Code is the authorization code that Claude Code and OpenCode's Acme take.
const Code = "good-SYNTHETIC-code"

// Pages that the stand-ins ask for.
const (
	// ClaudePage is that of a subscription.
	ClaudePage   = "https://claude.ai/oauth/authorize?code=true&redirect_uri=https%3A%2F%2Fplatform.claude.com%2Foauth%2Fcode%2Fcallback&state=mock-state"
	CodexPage    = "https://auth.openai.com/codex/device"
	CodexCode    = "ABCD-12345"
	OpenCodePage = "https://auth.acme.example/authorize?state=mock-state"
)

const claude = `#!/bin/sh
f="$HOME/fixture"; mode=$(cat "$f/claude.mode" 2>/dev/null)
case "$1 $2" in
"--version ") echo "2.1.400 (Claude Code)";;
"auth status") if [ -e "$f/claude.account" ]; then echo '{"loggedIn":true}'; else echo '{"loggedIn":false}'; exit 1; fi;;
"auth login")
  echo "claude $$" >> "$f/started"
  page='` + ClaudePage + `'; [ "$3" = --console ] && page='https://platform.claude.com/oauth/authorize?state=mock-state'
  [ -n "$DISPLAY$WAYLAND_DISPLAY" ] && echo "display" >> "$f/turns"
  case "$mode" in
  unknown) echo "Choose an organization to continue:"; read -r x; exit 1;;
  evil) echo "If the browser didn't open, visit: https://claude.ai.evil.example/oauth/authorize";;
  *) echo "Opening browser to sign in..."; echo "If the browser didn't open, visit: $page";;
  esac
  read -r code || exit 1
  if [ "$mode" != "" ] || [ "$code" != "` + Code + `" ]; then echo "Login failed: $code" >&2; exit 1; fi
  echo "$code" > "$f/claude.account"; echo "Login successful.";;
"-p "*) exit 1;;
*) echo "claude $*" >> "$f/turns";;
esac
`

const codex = `#!/bin/sh
f="$HOME/fixture"; mode=$(cat "$f/codex.mode" 2>/dev/null)
case "$1 $2" in
"--version ") echo "codex-cli 0.200.0";;
"login status") if [ -e "$f/codex.account" ]; then echo "Logged in using ChatGPT"; else echo "Not logged in"; exit 1; fi;;
"app-server "*)
  finish() { echo "{\"method\":\"account/login/completed\",\"params\":{\"loginId\":\"L1\",\"success\":$1,\"error\":$2}}"; }
  while IFS= read -r l; do
    id=$(printf %s "$l" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
    case "$l" in
    *'"initialize"'*) echo "{\"id\":$id,\"result\":{}}";;
    *'"initialized"'*) ;;
    *'"model/list"'*) echo "{\"id\":$id,\"result\":{\"data\":[{\"id\":\"m\",\"displayName\":\"M\"}],\"nextCursor\":null}}";;
    *'"account/login/cancel"'*) echo cancelled >> "$f/codex.cancelled"; echo "{\"id\":$id,\"result\":{}}";;
    *'"apiKey"'*)
      echo "codex $$" >> "$f/started"
      printf %s "$l" | sed -n 's/.*"apiKey":"\([^"]*\)".*/\1/p' > "$f/codex.account"
      echo "{\"id\":$id,\"result\":{\"type\":\"apiKey\"}}";;
    *'"chatgptDeviceCode"'*)
      echo "codex $$" >> "$f/started"
      page=` + CodexPage + `; [ "$mode" = evil ] && page=https://evil.example/codex/device
      echo "{\"id\":$id,\"result\":{\"type\":\"chatgptDeviceCode\",\"loginId\":\"L1\",\"verificationUrl\":\"$page\",\"userCode\":\"` + CodexCode + `\"}}"
      case "$mode" in
      denied) (sleep 0.3; finish false '"access denied"') &;;
      expired) (sleep 0.3; finish false '"the device code has expired"') &;;
      *) (while [ ! -e "$f/approved" ]; do sleep 0.05; done; echo device > "$f/codex.account"; finish true null) &;;
      esac;;
    *) echo "codex $l" >> "$f/turns";;
    esac
  done;;
*) echo "codex $*" >> "$f/turns";;
esac
`

// Install puts the three CLIs into dir, and makes the fixture directory in home.
// The test binary has to call RunIfOpenCode first of all.
func Install(dir, home string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	for _, d := range []string{dir, filepath.Join(home, "fixture")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	for name, text := range map[string]string{"claude": claude, "codex": codex,
		"opencode": "#!/bin/sh\n" + openCodeEnv + "=1 exec '" + exe + "' \"$@\"\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o755); err != nil {
			return err
		}
	}
	return nil
}

// RunIfOpenCode makes the process the stand-in for OpenCode, if it was started as
// that, and then does not return.
func RunIfOpenCode() {
	if os.Getenv(openCodeEnv) == "" {
		return
	}
	openCode(os.Args[1:])
	os.Exit(0)
}

func file(name string) string { return filepath.Join(os.Getenv("HOME"), "fixture", name) }

func read(name string) string {
	b, _ := os.ReadFile(file(name))
	return strings.TrimSpace(string(b))
}

func exists(name string) bool {
	_, err := os.Stat(file(name))
	return err == nil
}

func appendTo(name, line string) {
	if f, err := os.OpenFile(file(name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		fmt.Fprintln(f, line)
		f.Close()
	}
}

func openCode(args []string) {
	switch cmd := strings.Join(args[:min(2, len(args))], " "); {
	case cmd == "--version":
		fmt.Println("1.19.6")
	case cmd == "auth list":
		fmt.Print("┌  Credentials ~/auth.json\n│\n")
		if provider, _, ok := strings.Cut(read("opencode.account"), " "); ok {
			fmt.Printf("●  %s oauth\n│\n", names[provider])
		}
		fmt.Print("└  credentials\n")
	case args[0] == "serve":
		openCodeServer(args[len(args)-1])
	default:
		appendTo("turns", "opencode "+strings.Join(args, " "))
	}
}

var names = map[string]string{"acme": "Acme", "openai": "OpenAI"}

func openCodeServer(port string) {
	mode := read("opencode.mode")
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, v any) { json.NewEncoder(w).Encode(v) }
	store := func(provider, secret string) {
		os.WriteFile(file("opencode.account"), []byte(provider+" "+secret), 0o600)
	}
	mux.HandleFunc("GET /provider", func(w http.ResponseWriter, r *http.Request) {
		connected := []string{}
		if provider, _, ok := strings.Cut(read("opencode.account"), " "); ok {
			connected = append(connected, provider)
		}
		var all []map[string]any
		for _, id := range []string{"acme", "openai"} {
			all = append(all, map[string]any{"id": id, "name": names[id], "source": "custom", "env": []string{},
				"models": map[string]any{"m": map[string]any{"id": "m", "name": "M", "status": "active"}}})
		}
		write(w, map[string]any{"all": all, "connected": connected, "default": map[string]string{}})
	})
	mux.HandleFunc("GET /provider/auth", func(w http.ResponseWriter, r *http.Request) {
		acme := map[string]any{"type": "oauth", "label": "Acme account"}
		if mode == "unknown" {
			acme["prompts"] = []map[string]any{{"type": "captcha", "key": "k", "message": "Pick the traffic lights"}}
		}
		write(w, map[string]any{"acme": []map[string]any{acme},
			"openai": []map[string]any{{"type": "oauth", "label": "Browser"}, {"type": "oauth", "label": "Headless"}, {"type": "api", "label": "Manually enter API Key"}}})
	})
	mux.HandleFunc("POST /provider/{id}/oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Method int }
		json.NewDecoder(r.Body).Decode(&in)
		appendTo("started", fmt.Sprintf("opencode %d", os.Getpid()))
		out := map[string]string{"url": OpenCodePage, "method": "code", "instructions": "Paste the code"}
		switch {
		case r.PathValue("id") == "openai" && in.Method == 0 && mode == "loopback":
			out = map[string]string{"url": "http://localhost:1455/authorize?state=mock-state", "method": "auto"}
		case r.PathValue("id") == "openai" && in.Method == 0:
			out = map[string]string{"url": "https://auth.openai.com/oauth/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth%2Fcallback", "method": "auto"}
		case r.PathValue("id") == "openai":
			out = map[string]string{"url": CodexPage, "method": "auto", "instructions": "Enter code: " + CodexCode}
		case mode == "evil":
			out["url"] = "https://127.0.0.1/authorize"
		}
		write(w, out)
	})
	mux.HandleFunc("POST /provider/{id}/oauth/callback", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Code string }
		json.NewDecoder(r.Body).Decode(&in)
		if r.PathValue("id") == "openai" {
			for !exists("approved") && mode == "" {
				select {
				case <-time.After(50 * time.Millisecond):
				case <-r.Context().Done():
					return
				}
			}
			in.Code = Code
		}
		if mode != "" || in.Code != Code {
			write(w, false)
			return
		}
		store(r.PathValue("id"), in.Code)
		write(w, true)
	})
	mux.HandleFunc("PUT /auth/{id}", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Key string }
		json.NewDecoder(r.Body).Decode(&in)
		store(r.PathValue("id"), in.Key)
		write(w, true)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		appendTo("turns", "opencode "+r.Method+" "+r.URL.Path)
		http.NotFound(w, r)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		os.Exit(1)
	}
	fmt.Printf("opencode server listening on http://127.0.0.1:%s\n", port)
	http.Serve(ln, mux)
}
