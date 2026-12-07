package codexrpc

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as a protocol fixture server: when LUNAR_FAKE_CODEX
// is set it speaks just enough app-server JSON-RPC for the tests, driven by
// the scenario name.
func TestMain(m *testing.M) {
	if sc := os.Getenv("LUNAR_FAKE_CODEX"); sc != "" {
		fakeServer(sc)
		return
	}
	os.Exit(m.Run())
}

func fakeServer(scenario string) {
	if scenario == "stuck" {
		time.Sleep(time.Hour) // never reads stdin
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 0, 1<<16), 1<<22)
	out := func(s string) { fmt.Println(s) }
	for in.Scan() {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		if len(m.ID) == 0 {
			continue // notifications
		}
		id := string(m.ID)
		switch m.Method {
		case "initialize":
			out(`{"unrelated":true}`)
			out("not json at all")
			out(`{"method":"remoteControl/status/changed","params":{}}`)
			out(`{"id":` + id + `,"result":{"codexHome":"/x"}}`)
		case "account/read":
			if strings.Contains(scenario, "signedin") {
				out(`{"id":` + id + `,"result":{"account":{"type":"chatgpt","email":"a@b.c","planType":"plus"},"requiresOpenaiAuth":true}}`)
			} else {
				out(`{"id":` + id + `,"result":{"account":null,"requiresOpenaiAuth":true}}`)
			}
		case "account/login/start":
			switch m.Params["type"] {
			case "apiKey":
				if scenario == "keyecho" {
					out(`{"id":` + id + `,"error":{"code":-32000,"message":"bad key ` + fmt.Sprint(m.Params["apiKey"]) + `"}}`)
				} else if scenario == "wrongtype" {
					out(`{"id":` + id + `,"result":{"type":"chatgpt","loginId":"L","authUrl":"https://x"}}`)
				} else {
					out(`{"id":` + id + `,"result":{"type":"apiKey"}}`)
				}
			case "chatgpt":
				if scenario == "flood" || scenario == "floodboth" || scenario == "overflow" {
					// Completions arrive before the start response: many
					// unrelated IDs, then the matching one.
					for i := 0; i < 40; i++ {
						out(fmt.Sprintf(`{"method":"account/login/completed","params":{"loginId":"U%d","success":true}}`, i))
					}
					out(`{"method":"account/login/completed","params":{"loginId":"L1","success":true}}`)
				}
				if scenario == "overflow" {
					for i := 0; i < 1100; i++ {
						out(fmt.Sprintf(`{"method":"account/login/completed","params":{"loginId":"W%d","success":true}}`, i))
					}
				}
				out(`{"id":` + id + `,"result":{"type":"chatgpt","loginId":"L1","authUrl":"https://auth.openai.com/oauth/authorize?x=1"}}`)
				if scenario == "floodboth" {
					for i := 0; i < 64; i++ {
						out(fmt.Sprintf(`{"method":"account/login/completed","params":{"loginId":"V%d","success":true}}`, i))
					}
				}
				noise(out, scenario)
			case "chatgptDeviceCode":
				if scenario == "badresp" {
					out(`{"id":` + id + `,"result":{"type":"chatgptDeviceCode","loginId":"L2"}}`)
					break
				}
				out(`{"id":` + id + `,"result":{"type":"chatgptDeviceCode","loginId":"L2","verificationUrl":"https://auth.openai.com/codex/device","userCode":"ABCD-12345"}}`)
				noise(out, scenario)
			}
		case "account/login/cancel":
			if f := os.Getenv("LUNAR_FAKE_CANCEL_FILE"); f != "" {
				os.WriteFile(f, []byte(fmt.Sprint(m.Params["loginId"])), 0o600)
			}
			out(`{"id":` + id + `,"result":{"status":"canceled"}}`)
		case "model/list":
			cur, _ := m.Params["cursor"].(string)
			if scenario == "cursorloop" {
				out(`{"id":` + id + `,"result":{"data":[],"nextCursor":"c1"}}`)
				break
			}
			switch cur {
			case "":
				out(`{"id":` + id + `,"result":{"data":[{"id":"a","displayName":"Model A","hidden":false,"supportedReasoningEfforts":[{"reasoningEffort":"low"},{"reasoningEffort":"high"}],"defaultReasoningEffort":"high"},{"id":"h","displayName":"Hidden","hidden":true}],"nextCursor":"c1"}}`)
			case "c1":
				out(`{"id":` + id + `,"result":{"data":[{"id":"b","displayName":"","hidden":false},{"id":"a","displayName":"dup","hidden":false}],"nextCursor":null}}`)
			}
		default:
			out(`{"id":` + id + `,"error":{"code":-32601,"message":"nope"}}`)
		}
	}
}

// noise emits notifications that must not complete the pending login, then
// (for the "complete*" scenarios) the real one.
func noise(out func(string), scenario string) {
	out(`{"method":"account/login/completed","params":{"success":true}}`)                   // no loginId
	out(`{"method":"account/login/completed","params":{"loginId":null,"success":true}}`)    // null loginId
	out(`{"method":"account/login/completed","params":{"loginId":"OTHER","success":true}}`) // other login
	out(`{"method":"account/login/completed","params":{"loginId":"L1"}}`)                   // no success
	out(`{"method":"account/login/completed","params":"garbage"}`)                          // malformed
	out(`{"id":99,"method":"account/chatgptAuthTokens/refresh","params":{}}`)               // server request
	switch scenario {
	case "malformederr":
		out(`{"jsonrpc":7,"method":"account/login/completed","params":{"loginId":"L1","success":true}}`)
		out(`{"jsonrpc":"1.0","method":"account/login/completed","params":{"loginId":"L1","success":true}}`)
		// Response-shaped envelopes are not notifications, even when the params match.
		out(`{"method":"account/login/completed","result":{},"params":{"loginId":"L1","success":true}}`)
		out(`{"method":"account/login/completed","error":{"code":1},"params":{"loginId":"L1","success":true}}`)
		out(`{"method":"account/login/completed","error":"x","params":{"loginId":"L1","success":true}}`)
		out(`{"method":"account/login/completed","params":{"loginId":"L1","success":true,"error":{"unexpected":true}}}`)
		out(`{"method":"account/login/completed","params":{"loginId":"L1","success":true,"error":7}}`)
		out(`{"method":"account/login/completed","params":{"loginId":"L1","success":false,"error":null}}`)
	case "complete":
		out(`{"method":"account/login/completed","params":{"loginId":"L1","success":true}}`)
		out(`{"method":"account/login/completed","params":{"loginId":"L2","success":true}}`)
	case "completefail":
		out(`{"method":"account/login/completed","params":{"loginId":"L1","success":false,"error":"token_expired secret"}}`)
	}
}
