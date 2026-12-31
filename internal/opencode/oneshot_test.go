package opencode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTurnConfig(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	source := `{
 // Preserve sign-in settings, including both local plugin forms.
 "plugins":["./plugin",{"package":"../auth","options":{"key":"fixture"}},"npm:example"],
 "providers":{"fixture":{}},"identities":{},
 "instructions":["PRIVATE"],"agents":{"lunar":{"system":"PRIVATE"}},
 "mcp":{"servers":{"PRIVATE":{}}},
}`
	path := filepath.Join(root, "opencode.jsonc")
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	env, err := turnEnv(Env{Env: []string{"OPENCODE_CONFIG_DIR=" + root, "OPENCODE_DB=store", "OPENCODE_CONFIG_CONTENT=" + `{"providers":{"extra":{}},"instructions":["PRIVATE"]}`}}, dir)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "opencode.jsonc"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "PRIVATE") || !json.Valid(raw) {
		t.Fatalf("unsafe copy: %s", raw)
	}
	for _, want := range []string{filepath.Join(root, "plugin"), filepath.Join(root, "../auth"), "npm:example", "fixture", "identities"} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("missing %q in %s", want, raw)
		}
	}
	if original, err := os.ReadFile(path); err != nil || string(original) != source {
		t.Error("changed original config")
	}
	overlay := env.Env[len(env.Env)-1]
	if !strings.Contains(overlay, "extra") || strings.Contains(overlay, "PRIVATE") {
		t.Error("unexpected config overlay")
	}
}

func TestOneShotConfigErrorIsPrivate(t *testing.T) {
	_, _, err := OneShot(t.Context(), Env{Env: []string{"HOME=" + t.TempDir(), "OPENCODE_CONFIG=PRIVATE-KEY"}}, "stub/model", "instructions", "PRIVATE-INPUT")
	if err == nil || strings.Contains(err.Error(), "PRIVATE") {
		t.Errorf("config error: %v", err)
	}
}
