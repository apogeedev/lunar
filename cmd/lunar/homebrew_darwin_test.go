//go:build desktop && production && !fixture && !liveweb

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestHomebrewReceipt(t *testing.T) {
	if runtime.GOARCH != "arm64" {
		t.Skip("Apple silicon installer")
	}
	old := Version
	Version = "2.2.9"
	defer func() { Version = old }()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mkdir := func(path string) { must(os.MkdirAll(path, 0755)) }
	write := func(path, data string) { must(os.WriteFile(path, []byte(data), 0644)) }
	run := func(tool string, args ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, tool, args...)
		cmd.Env = []string{"HOME=" + root, "CFFIXED_USER_HOME=" + root, "PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", tool, err, out)
		}
	}
	p := root + "/brew"
	dest := root + "/User's Apps & Tools"
	h := homebrew{home: root, prefix: p, target: dest + "/Lunar.app"}
	keg := p + "/Cellar/lunar/current"
	source := keg + "/libexec/Lunar.app"
	helper := keg + "/bin/lunar-install"
	for _, dir := range []string{dest, p + "/bin", p + "/opt", keg + "/bin"} {
		mkdir(dir)
	}
	must(os.Symlink(keg, p+"/opt/lunar"))
	must(os.Symlink("../opt/lunar/bin/lunar-install", p+"/bin/lunar-install"))
	run("/bin/cp", "../../packaging/homebrew/lunar-install", helper)
	write(keg+"/INSTALL_RECEIPT.json", `{"source":{"tap":"apogeedev/tap"}}`)
	write(root+"/test.c", "int main(void){return 0;}")
	run("/usr/bin/clang", root+"/test.c", "-o", root+"/test")
	const id = "io.github.apogeedev.lunar"
	build := func(version, identity string) {
		must(os.RemoveAll(source))
		mkdir(source + "/Contents/MacOS")
		run("/bin/cp", root+"/test", source+"/Contents/MacOS/Lunar")
		write(source+"/Contents/Info.plist", fmt.Sprintf(`<plist version="1.0"><dict>
 <key>CFBundleIdentifier</key><string>%s</string>
 <key>CFBundleName</key><string>Lunar</string>
 <key>CFBundleExecutable</key><string>Lunar</string>
 <key>CFBundlePackageType</key><string>APPL</string>
 <key>CFBundleSupportedPlatforms</key><array><string>MacOSX</string></array>
 <key>CFBundleShortVersionString</key><string>%s</string>
 <key>CFBundleVersion</key><string>%s</string></dict></plist>`, identity, version, version))
		run("/usr/bin/codesign", "--force", "--sign", "-", "--identifier", identity, source)
	}
	build(Version, id)
	run(helper, "--destination-dir", dest)
	h.running, err = os.Stat(h.target + "/Contents/MacOS/Lunar")
	must(err)
	quiet := func(reason string) {
		t.Helper()
		if got := h.inspect(t.Context()); got.version != "" {
			t.Fatalf("offered %s for %s", got.version, reason)
		}
	}
	quiet("equal")
	for _, version := range []string{"2.2.8", "2.2.10-beta", "2.3"} {
		build(version, id)
		quiet(version)
	}
	build("2.2.10", "fyi.lunar.Lunar")
	quiet("wrong identity")
	build("2.2.10", id)
	got := h.inspect(t.Context())
	if got.version != "2.2.10" || !strings.HasSuffix(got.manual, `/User'\''s Apps & Tools'`) {
		t.Fatalf("expected custom offer, got %+v", got)
	}
	record := root + "/.lunar-homebrew/" + digest([]byte(h.target)) + ".json"
	data, err := os.ReadFile(record)
	must(err)
	must(os.Remove(record))
	quiet("unknown")
	write(record, string(data)+" ")
	must(os.Chmod(record, 0600))
	quiet("bad receipt")
	write(record, string(data))
	must(os.Chmod(helper, 0777))
	quiet("unsafe helper")
	must(os.Chmod(helper, 0755))
	must(os.Rename(h.target, h.target+".old"))
	run("/usr/bin/ditto", h.target+".old", h.target)
	quiet("replaced while running")
	h.running, err = os.Stat(h.target + "/Contents/MacOS/Lunar")
	must(err)
	quiet("same build from a DMG")

	must(os.RemoveAll(h.target))
	must(os.Rename(h.target+".old", h.target))
	h.running, err = os.Stat(h.target + "/Contents/MacOS/Lunar")
	must(err)
	must(os.Remove(p + "/opt/lunar"))
	quiet("uninstalled")
}

func TestInstallerChannel(t *testing.T) {
	for _, tc := range []struct {
		line, code string
		approve    bool
	}{
		{"READY", "", true}, {"READY", "", false}, {"ERROR permission", "permission", false}, {"unexpected", "contact", false}, {"", "timeout", false},
	} {
		t.Run(tc.line+tc.code, func(t *testing.T) {
			result := t.TempDir() + "/decision"
			cmd := exec.Command("/bin/sh", "-c", `if [ -n "$1" ]; then echo "$1"; fi; /bin/cat > "$2"; touch "$2.done"`, "fixture", tc.line, result)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			child, code := awaitInstaller(ctx, cmd)
			if code != tc.code {
				t.Fatalf("code %s", code)
			}
			if child != nil {
				child.finish(tc.approve)
			}
			for deadline := time.Now().Add(2 * time.Second); ; {
				if _, err := os.Stat(result + ".done"); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("installer blocked")
				}
				time.Sleep(10 * time.Millisecond)
			}
			data, err := os.ReadFile(result)
			if err != nil || tc.approve && string(data) != "A" || !tc.approve && len(data) != 0 {
				t.Fatalf("decision %q, %v", data, err)
			}
		})
	}
}
