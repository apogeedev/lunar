package main

import (
	"bytes"
	"debug/elf"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/apogeedev/lunar/internal/relayassets"
)

func testBuilder(t *testing.T, dir string) *builder {
	t.Helper()
	checkout, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	version, err := lunarVersion(checkout)
	if err != nil {
		t.Fatal(err)
	}
	return &builder{checkout: checkout, dir: dir, version: version}
}

// Compiles the real relays for both architectures.
func TestBuild(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles the relays")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not on PATH")
	}
	// What a user may have set must not reach the relays.
	t.Setenv("GOFLAGS", "-tags=other")
	t.Setenv("GOARCH", "386")
	t.Setenv("GOAMD64", "v3")
	dir := t.TempDir()

	// Builds at the same time compile once and get the same bundle.
	var builders [3]*builder
	var bundles, overlays [3]string
	var wg sync.WaitGroup
	for i := range builders {
		builders[i] = testBuilder(t, dir)
		wg.Go(func() {
			var err error
			if bundles[i], overlays[i], err = builders[i].build(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	compiled := 0
	for i, b := range builders {
		compiled += b.compiled
		if bundles[i] != bundles[0] || overlays[i] != overlays[0] {
			t.Errorf("%s and %s", bundles[i], bundles[0])
		}
	}
	if compiled != 1 {
		t.Errorf("compiled %d times", compiled)
	}

	b := testBuilder(t, dir)
	bundle, err := relayassets.OpenDir(bundles[0], b.version)
	if err != nil {
		t.Fatal(err)
	}
	for arch, machine := range map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64} {
		data, err := bundle.Binary(arch)
		if err != nil {
			t.Fatal(err)
		}
		f, err := elf.NewFile(bytes.NewReader(data))
		if err != nil || f.Machine != machine {
			t.Errorf("%s: %v, %v", arch, f, err)
		}
		if !bytes.Contains(data, []byte(b.version)) {
			t.Errorf("%s does not hold version %s", arch, b.version)
		}
		if bytes.Contains(data, []byte(b.checkout)) {
			t.Errorf("%s names the checkout", arch)
		}
	}
	notices, err := bundle.Notices()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Lunar " + b.version + ": LICENSE", "\ngo1.", "\ngolang.org/x/sys v"} {
		if !strings.Contains(string(notices), want) {
			t.Errorf("the notices lack %q", want)
		}
	}

	// The overlay adds every file of the bundle to the embedded directory.
	var overlay struct{ Replace map[string]string }
	data, err := os.ReadFile(overlays[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &overlay); err != nil {
		t.Fatal(err)
	}
	for _, name := range relayassets.Files() {
		if got := overlay.Replace[filepath.Join(b.checkout, embedDir, name)]; got != filepath.Join(bundles[0], name) {
			t.Errorf("%s is replaced by %q", name, got)
		}
	}

	// A damaged bundle is built again, with the same result.
	manifest := filepath.Join(bundles[0], relayassets.ManifestName)
	before, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundles[0], relayassets.FileName("amd64")), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A named pipe in it must not be waited for, as the lock is held.
	if err := errors.Join(os.Remove(manifest), unix.Mkfifo(manifest, 0o600)); err != nil {
		t.Fatal(err)
	}
	// And what was not used for long goes, but nothing that is not a build.
	old := time.Now().Add(-2 * keepUnused)
	for _, name := range []string{strings.Repeat("0", 32), "stage-1", "mine"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(dir, name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	again, _, err := b.build()
	if err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(manifest); again != bundles[0] || b.compiled != 1 || err != nil || !bytes.Equal(before, after) {
		t.Errorf("after damage: %s, compiled %d, %v", again, b.compiled, err)
	}
	var names []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if got, want := strings.Join(names, " "), filepath.Base(filepath.Dir(again))+" lock mine"; got != want {
		t.Errorf("left %q, want %q", got, want)
	}

	// Another version is another bundle.
	next := testBuilder(t, dir)
	next.version = "99.0.0"
	other, _, err := next.build()
	if err != nil || other == again || next.compiled != 1 {
		t.Errorf("another version: %s, %v", other, err)
	}
	if err := verifyDir(other, b.version); err == nil {
		t.Error("a bundle of another version passed")
	}
	if err := verifyDir(again, b.version); err != nil {
		t.Error(err)
	}
	if err := os.WriteFile(filepath.Join(again, "extra"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyDir(again, b.version); err == nil || !strings.Contains(err.Error(), "extra") {
		t.Errorf("an extra file: %v", err)
	}
}
