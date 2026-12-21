package main

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeOverlayFile(t *testing.T, replace map[string]string) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "with space.json")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestCallerSettings(t *testing.T) {
	overlay := writeOverlayFile(t, map[string]string{"a.go": "/x/a.go", "/src/b/../b.go": "new/b.go", "gone.go": ""})
	want := map[string]string{"/src/a.go": "/x/a.go", "/src/b.go": "/src/new/b.go", "/src/gone.go": ""}
	for _, tc := range []struct {
		goflags, tags string
		overlay       bool
	}{
		{"", "relayassets", false},
		{"-trimpath -ldflags=-tags=x", "relayassets", false},
		{"-tags=fixture", "relayassets,fixture", false},
		{"--tags=a,b,relayassets", "relayassets,a,b", false},
		{"-tags=a  -mod=mod -tags=b", "relayassets,b", false},
		{"-tags=a -tags=", "relayassets", false},
		{`"-tags=a b" '-overlay=` + overlay + `'`, "relayassets,a,b", true},
		{`'-overlay=` + overlay + `' -overlay=`, "relayassets", false},
	} {
		s, err := parseSettings("/src", tc.goflags)
		if err != nil {
			t.Errorf("%q: %v", tc.goflags, err)
			continue
		}
		if got := mergeTags("relayassets", s.tags); got != tc.tags {
			t.Errorf("%q: tags %q, want %q", tc.goflags, got, tc.tags)
		}
		if tc.overlay && !maps.Equal(s.replace, want) || !tc.overlay && s.replace != nil {
			t.Errorf("%q: replaces %v", tc.goflags, s.replace)
		}
	}
	if _, err := parseSettings("/src", "'-tags=a"); err == nil {
		t.Error("an unterminated quote passed")
	}
}

func TestCallerOverlayRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		replace map[string]string
		want    string
	}{
		"a relay":            {map[string]string{embedDir + "/manifest.json": "/x"}, "Linux relays"},
		"an added relay":     {map[string]string{"/src/" + embedDir + "/other": "/x"}, "Linux relays"},
		"the directory":      {map[string]string{embedDir: "/x"}, "Linux relays"},
		"a directory around": {map[string]string{"internal/relayassets": ""}, "Linux relays"},
		"one file twice":     {map[string]string{"a.go": "/x", "/src/a.go": "/y"}, "twice"},
		"no name":            {map[string]string{"": "/x"}, "without a name"},
	} {
		if _, err := readOverlay("/src", writeOverlayFile(t, tc.replace)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Files beside the relays are the caller's to replace.
	if _, err := readOverlay("/src", writeOverlayFile(t, map[string]string{"internal/relayassets/relayassets.go": "/x", embedDir + "2": "/y"})); err != nil {
		t.Error(err)
	}
	if _, err := readOverlay("/src", "absent.json"); err == nil {
		t.Error("an absent file passed")
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readOverlay("/src", bad); err == nil {
		t.Error("a malformed file passed")
	}
}

// A command built as tools/build.sh does has the relays, and also the tag and
// the overlay in the caller's GOFLAGS.
func TestBuildWithCallerSettings(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles the relays and Lunar")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not on PATH")
	}
	dir := t.TempDir()
	b := testBuilder(t, dir)
	added := filepath.Join(dir, "added.go")
	if err := os.WriteFile(added, []byte("package main\n\nimport \"os\"\n\nfunc init() { os.Stderr.WriteString(\"from the overlay\\n\") }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mine := writeOverlayFile(t, map[string]string{"cmd/lunar/added_by_caller.go": added})
	t.Setenv("GOFLAGS", "-tags=fixture '-overlay="+mine+"'")
	caller, err := callerSettings(b.checkout)
	if err != nil {
		t.Fatal(err)
	}
	bundle, plain, err := b.build()
	if err != nil {
		t.Fatal(err)
	}
	b.replace = caller.replace
	again, overlay, err := b.build()
	if err != nil {
		t.Fatal(err)
	}
	if again != bundle || b.compiled != 1 || overlay == plain {
		t.Errorf("with an overlay: %s and %s, %s, compiled %d", bundle, again, overlay, b.compiled)
	}

	lunar := filepath.Join(dir, "lunar")
	build := exec.Command("go", "build", "-tags", mergeTags("relayassets", caller.tags), "-overlay", overlay, "-o", lunar, "./cmd/lunar")
	build.Dir = b.checkout
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	info, err := exec.Command("go", "version", "-m", lunar).Output()
	if err != nil || !slices.Contains(strings.Fields(string(info)), "-tags=relayassets,fixture") {
		t.Errorf("%v\n%s", err, info)
	}
	check := exec.Command(lunar, "-check-relay")
	check.Env = []string{"HOME=" + dir}
	out, err := check.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "from the overlay\n") || !strings.Contains(string(out), "this executable") {
		t.Errorf("%v\n%s", err, out)
	}
}
