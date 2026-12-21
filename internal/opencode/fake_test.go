package opencode

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// The tests run a fake `opencode` that is this test binary re-executed: the
// wrapper script sets LUNAR_FAKE_OPENCODE and TestMain serves the CLI.
func TestMain(m *testing.M) {
	if os.Getenv("LUNAR_FAKE_OPENCODE") == "1" {
		fakeMain(os.Args[1:])
		return
	}
	os.Exit(m.Run())
}

type profile struct {
	env   []string
	path  string
	dir   string
	data  string // XDG data dir
	state string // dir the fake writes observations to
}

// newProfile returns an empty isolated profile and the fake executable.
func newProfile(t *testing.T, extra ...string) profile {
	t.Helper()
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "opencode")
	script := "#!/bin/sh\nLUNAR_FAKE_OPENCODE=1 exec '" + exe + "' \"$@\"\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	p := profile{path: path, dir: dir, data: filepath.Join(dir, "data"), state: filepath.Join(dir, "state")}
	os.MkdirAll(p.state, 0o755)
	p.env = append([]string{
		"HOME=" + dir, "PATH=/usr/bin:/bin", "TMPDIR=" + os.TempDir(),
		"XDG_CONFIG_HOME=" + dir + "/config", "XDG_DATA_HOME=" + p.data,
		"XDG_CACHE_HOME=" + dir + "/cache", "FAKE_STATE=" + p.state,
	}, extra...)
	return p
}

func (p profile) e() Env { return Env{Path: p.path, Env: p.env} }

func (p profile) writeAuth(t *testing.T, creds map[string]string) {
	t.Helper()
	os.MkdirAll(filepath.Join(p.data, "opencode"), 0o755)
	m := map[string]map[string]string{}
	for id, typ := range creds {
		m[id] = map[string]string{"type": typ}
	}
	b, _ := json.Marshal(m)
	os.WriteFile(filepath.Join(p.data, "opencode", "auth.json"), b, 0o600)
}

// ---- the fake CLI ----

type fprov struct {
	id, name, source, env string
	models                []string
}

var fakeProviders = []fprov{
	{"opencode", "OpenCode", "custom", "OPENCODE_API_KEY", []string{"free-a", "free-b", "pro-a"}},
	{"openai", "OpenAI", "api", "OPENAI_API_KEY", []string{"gpt-5", "gpt-5-mini", "o9"}},
	{"openrouter", "OpenRouter", "env", "OPENROUTER_API_KEY", []string{"gpt-5", "m1", "m2", "m3", "m4", "m5", "m6", "m7", "m8"}},
	{"github-copilot", "GitHub Copilot", "custom", "", []string{"c1"}},
	{"acme", "Acme", "custom", "ACME_KEY", []string{"a1"}},
	{"anthropic", "Anthropic", "custom", "ANTHROPIC_API_KEY", []string{"claude-x"}},
	{"exch", "Exchange Co", "custom", "EXCH_KEY", []string{"e1"}},
	{"weird", "Weird Co", "custom", "WEIRD_KEY", []string{"w1"}},
	{"chain", "Chain Co", "custom", "CHAIN_KEY", []string{"ch1"}},
	{"dup", "Dup Co", "custom", "DUP_KEY", []string{"d1"}},
}

func fakeAuth() map[string]map[string]string {
	m := map[string]map[string]string{}
	b, err := os.ReadFile(filepath.Join(os.Getenv("XDG_DATA_HOME"), "opencode", "auth.json"))
	if err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

func fakeSave(id, typ string) {
	m := fakeAuth()
	m[id] = map[string]string{"type": typ}
	os.MkdirAll(filepath.Join(os.Getenv("XDG_DATA_HOME"), "opencode"), 0o755)
	b, _ := json.Marshal(m)
	os.WriteFile(filepath.Join(os.Getenv("XDG_DATA_HOME"), "opencode", "auth.json"), b, 0o600)
}

func fakeObserve(name, content string) {
	f, err := os.OpenFile(filepath.Join(os.Getenv("FAKE_STATE"), name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		fmt.Fprintln(f, content)
		f.Close()
	}
}

func fakeMain(args []string) {
	switch {
	case len(args) == 1 && args[0] == "--version":
		fmt.Println("1.19.6")
	case len(args) == 2 && args[0] == "auth" && args[1] == "list":
		fakeList()
	case len(args) > 0 && args[0] == "serve":
		fakeObserve("argv", strings.Join(args, " "))
		fakeServe(args)
	case len(args) == 6 && args[0] == "auth" && args[1] == "login" && args[2] == "--provider" && args[4] == "--method":
		fakeTerminalLogin(args[3], args[5])
	case len(args) > 0 && args[0] == "upgrade":
		fakeObserve("upgrade", strings.Join(args, " "))
	default:
		os.Exit(2)
	}
}

func fakeList() {
	auth := fakeAuth()
	fmt.Println("┌  Credentials ~/data/opencode/auth.json\n│")
	var ids []string
	for id := range auth {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		for _, p := range fakeProviders {
			if p.id == id {
				fmt.Printf("●  %s %s\n│\n", p.name, auth[id]["type"])
			}
		}
	}
	fmt.Printf("└  %d credentials\n\n", len(ids))
	var envs []string
	for _, p := range fakeProviders {
		if p.env != "" && p.id != "opencode" && os.Getenv(p.env) != "" {
			envs = append(envs, fmt.Sprintf("●  %s %s\n│", p.name, p.env))
		}
	}
	if len(envs) > 0 {
		fmt.Printf("┌  Environment\n│\n%s\n└  %d environment variables\n", strings.Join(envs, "\n"), len(envs))
	}
}

func fakeServe(args []string) {
	port := ""
	for i, a := range args {
		if a == "--port" && i+1 < len(args) {
			port = args[i+1]
		}
	}
	if dir := os.Getenv("FAKE_STATE"); dir != "" {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("pid-%d", os.Getpid())), nil, 0o600)
	}
	var mu sync.Mutex
	mux := http.NewServeMux()
	write := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /provider", func(w http.ResponseWriter, r *http.Request) {
		auth := fakeAuth()
		var all []map[string]any
		connected := []string{}
		for _, p := range fakeProviders {
			models := map[string]any{}
			for i, m := range p.models {
				models[m] = map[string]any{"id": m, "name": strings.ToUpper(m), "status": "active", "release_date": fmt.Sprintf("2026-01-%02d", i+1), "cost": map[string]any{"input": map[bool]float64{true: 0, false: 1}[strings.HasPrefix(m, "free-")], "output": map[bool]float64{true: 0, false: 2}[strings.HasPrefix(m, "free-")]}}
			}
			src := p.source
			if _, ok := auth[p.id]; ok && auth[p.id]["type"] == "api" {
				src = "api"
			} else if p.env != "" && os.Getenv(p.env) != "" && p.id != "opencode" {
				src = "env"
			}
			all = append(all, map[string]any{"id": p.id, "name": p.name, "source": src, "env": []string{p.env}, "models": models})
			_, stored := auth[p.id]
			if p.id == os.Getenv("FAKE_NOT_CONNECTED") {
				continue // a saved key the server does not connect
			}
			if p.id == "opencode" || stored || (p.env != "" && os.Getenv(p.env) != "") {
				connected = append(connected, p.id)
			}
		}
		write(w, map[string]any{"all": all, "connected": connected, "default": map[string]string{}})
	})
	mux.HandleFunc("GET /provider/auth", func(w http.ResponseWriter, r *http.Request) {
		write(w, map[string]any{
			"openai": []map[string]any{{"type": "oauth", "label": "Browser"}, {"type": "oauth", "label": "Headless"}, {"type": "api", "label": "Manually enter API Key"}},
			"github-copilot": []map[string]any{{"type": "oauth", "label": "GitHub", "prompts": []map[string]any{
				{"type": "select", "key": "deploymentType", "message": "Deployment", "options": []map[string]string{{"label": "GitHub.com", "value": "github.com"}, {"label": "Enterprise", "value": "enterprise"}}},
				{"type": "text", "key": "enterpriseUrl", "message": "Enterprise URL", "when": map[string]string{"key": "deploymentType", "op": "eq", "value": "enterprise"}},
			}}},
			"acme": []map[string]any{{"type": "api", "label": "Acme key", "prompts": []map[string]any{
				{"type": "text", "key": "tenant", "message": "Tenant"},
				{"type": "select", "key": "region", "message": "Region", "options": []map[string]string{{"label": "US", "value": "us"}, {"label": "EU", "value": "eu"}}},
			}}},
			"exch":  []map[string]any{{"type": "api", "label": "Exchange key"}},
			"weird": []map[string]any{{"type": "api", "label": "Weird key"}},
			"chain": []map[string]any{{"type": "oauth", "label": "Chain", "prompts": []map[string]any{
				{"type": "select", "key": "kind", "message": "Kind", "options": []map[string]string{{"label": "Public", "value": "public"}, {"label": "Enterprise", "value": "enterprise"}}},
				{"type": "text", "key": "tenant", "message": "Tenant", "when": map[string]string{"key": "kind", "op": "eq", "value": "enterprise"}},
				{"type": "text", "key": "sub", "message": "Sub", "when": map[string]string{"key": "tenant", "op": "neq", "value": "other"}},
			}}},
			"dup": []map[string]any{{"type": "api", "label": "API key"}, {"type": "api", "label": "API Key"}},
		})
	})
	mux.HandleFunc("POST /provider/{id}/oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Method int               `json:"method"`
			Inputs map[string]string `json:"inputs"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		b, _ := json.Marshal(in.Inputs)
		fakeObserve("authorize", fmt.Sprintf("%s %d %s", r.PathValue("id"), in.Method, b))
		method := "auto"
		if r.PathValue("id") == "openai" && in.Method == 1 {
			method = "code"
		}
		u := "https://auth.example.test/authorize?state=abc"
		if os.Getenv("FAKE_BAD_URL") != "" {
			u = "http://auth.example.test/"
		}
		write(w, map[string]string{"url": u, "method": method, "instructions": "Approve in the browser"})
	})
	mux.HandleFunc("POST /provider/{id}/oauth/callback", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Method int    `json:"method"`
			Code   string `json:"code"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		if hold := os.Getenv("FAKE_HOLD_CALLBACK"); hold != "" {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Minute):
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if r.PathValue("id") == "openai" && in.Method == 1 && in.Code != "CODE-OK" {
			write(w, false)
			return
		}
		fakeSave(r.PathValue("id"), "oauth")
		write(w, true)
	})
	mux.HandleFunc("PUT /auth/{id}", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Type, Key string }
		json.NewDecoder(r.Body).Decode(&in)
		if in.Type != "api" || in.Key == "" {
			http.Error(w, "bad", 400)
			return
		}
		fakeSave(r.PathValue("id"), "api")
		write(w, true)
	})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != os.Getenv("OPENCODE_SERVER_USERNAME") || p != os.Getenv("OPENCODE_SERVER_PASSWORD") || p == "" {
			http.Error(w, "unauthorized", 401)
			return
		}
		mux.ServeHTTP(w, r)
	})
	// Listen before saying so: the client connects at once.
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		os.Exit(1)
	}
	fmt.Printf("opencode server listening on http://127.0.0.1:%s\n", port)
	if err := http.Serve(ln, h); err != nil {
		os.Exit(1)
	}
}

// fakeTerminalLogin emulates `opencode auth login --provider ID --method
// LABEL` on a terminal with clack-style prompts. It records the non-secret
// answers it received and stores a credential only after the whole exchange.
func fakeTerminalLogin(provider, method string) {
	fakeObserve("terminal", "argv "+provider+" "+method)
	fakeObserve("pid", fmt.Sprint(os.Getpid()))
	in := bufio.NewReader(os.Stdin)
	line := func() string {
		l, _ := in.ReadString('\n')
		return strings.TrimRight(l, "\r\n")
	}
	fmt.Print("\x1b[90m┌\x1b[39m  Add credential\r\n│\r\n")
	switch provider {
	case "acme":
		fmt.Print("\x1b[36m◆\x1b[39m  Tenant\r\n│  _\r\n└\r\n")
		tenant := line()
		fmt.Print("\x1b[32m◇\x1b[39m  Tenant\r\n│  " + tenant + "\r\n│\r\n")
		if strings.Contains(tenant, "https://") {
			time.Sleep(400 * time.Millisecond) // the echoed URL sits on screen while the CLI pauses
		}
		fmt.Print("◆  Region\r\n│  ● US\r\n│  ○ EU\r\n└\r\n")
		region := "US"
		if strings.Count(line(), "\x1b[B") > 0 {
			region = "EU"
		}
		fmt.Print("◇  Region\r\n│  " + region + "\r\n│\r\n")
		fakeObserve("terminal", "tenant="+tenant+" region="+region)
		fmt.Print("◆  Enter your API key\r\n│  _\r\n└\r\n")
		line()
		if strings.Contains(tenant, "https://") || tenant == "example" || tenant == "a" {
			fmt.Print("◇  Enter your API key\r\n│  ▪▪▪▪\r\n│\r\n│  Verify at https://auth.example.test/verify?s=2\r\n")
			time.Sleep(300 * time.Millisecond)
		}
	case "overlap":
		// "US" and "US Government" both appear; the cursor starts on "US".
		fmt.Print("◆  Region\r\n│  ● US\r\n│  ○ US Government\r\n└\r\n")
		fakeObserve("terminal", fmt.Sprintf("downs=%d", strings.Count(line(), "\x1b[B")))
		fmt.Print("◇  Region\r\n")
	case "flood":
		fmt.Print("◆  Enter your API key\r\n│  _\r\n└\r\n")
		time.Sleep(400 * time.Millisecond)
		chunk := strings.Repeat("x", 4000) + "\r\n"
		for i := 0; i < 2000; i++ {
			fmt.Print(chunk)
		}
		select {}
	case "exch":
		fmt.Print("◆  Enter your API key\r\n│  _\r\n└\r\n")
		line()
		if _, err := os.Stat(filepath.Join(os.Getenv("FAKE_STATE"), "refuse")); err == nil {
			// OpenCode reports a failed plugin exchange and still exits 0.
			fmt.Print("▲  Failed to authorize\r\n└  Done\r\n")
			return
		}
		page := os.Getenv("FAKE_VERIFY_URL")
		if page == "" {
			page = "https://auth.example.test/verify?s=1"
		}
		fmt.Print("◇  Enter your API key\r\n│  ▪▪▪▪\r\n│\r\n│  Verify at " + page + "\r\n")
		time.Sleep(300 * time.Millisecond)
		if os.Getenv("FAKE_NO_BROWSER") != "" { // nobody reached the CLI's own page
			fmt.Print("▲  Failed to authorize\r\n└  Done\r\n")
			return
		}
	default:
		fmt.Print("◆  Something unexpected\r\n│  _\r\n└\r\n")
		select {} // waits until the caller stops it
	}
	fakeSave(provider, "api")
	fmt.Print("└  Login successful\r\n")
}
