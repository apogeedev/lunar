package relay

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
)

func TestOwnCommandsAreReadAsBddReadsThem(t *testing.T) {
	for line, want := range map[string]*ownCommand{
		"prime":                                {verb: "prime"},
		"--json prime":                         {verb: "prime", json: true},
		"show c1":                              {verb: "show", card: "c1"},
		"show --json c1":                       {verb: "show", card: "c1", json: true},
		"note c1 text":                         {verb: "note", card: "c1", body: "text"},
		"note c1 -":                            {verb: "note", card: "c1", body: "-"},
		"note c1 --stdin":                      {verb: "note", card: "c1", stdin: true},
		"--silent note --stdin=true c1 --json": {verb: "note", card: "c1", stdin: true, json: true},
		"note c1 text --stdin=false":           {verb: "note", card: "c1", body: "text"},
		"":                                     nil,
		"prime --full":                         nil,
		"prime c1":                             nil,
		"show":                                 nil,
		"show c1 c2":                           nil,
		"show c1 --silent":                     nil,
		"show c1 --stdin":                      nil,
		"show c1 --actor":                      nil,
		"-C /tmp show c1":                      nil,
		"note c1":                              nil,
		"note c1 a b":                          nil,
		"note c1 text --stdin":                 nil,
		"note c1 -- text":                      nil,
		"note c1 -x":                           nil,
		"note c1 text --no-hooks":              nil,
		"note c1 --help":                       nil,
		"list":                                 nil,
		"update c1":                            nil,
	} {
		got, ok := parseOwn(strings.Fields(line))
		if ok != (want != nil) || ok && got != *want {
			t.Errorf("%q: %+v, %v", line, got, ok)
		}
	}
}

func TestMarkedJSONStaysJSON(t *testing.T) {
	at := time.Unix(1, 0).UTC()
	note := remote.BoardNote{Body: []byte("a \"note\" }\n"), Queued: &at}
	got := markJSON([]byte(`{"id":"c1","n":12345678901234567890,"d":"<}>"}`+"\n"), at, []remote.BoardNote{note}, []string{"op1"})
	if !strings.HasPrefix(string(got), `{"id":"c1","n":12345678901234567890,"d":"<}>","lunar":{"stale":true,`) || !json.Valid(got) || !strings.Contains(string(got), `"op1"`) {
		t.Errorf("%s", got)
	}
	for _, odd := range []string{"", "[]", "{}", "words"} {
		if got := string(markJSON([]byte(odd), at, nil, nil)); got != odd {
			t.Errorf("%q became %q", odd, got)
		}
	}
}
