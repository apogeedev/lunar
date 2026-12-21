// Command bundle builds the fixture relays (go build -tags fixture
// ./cmd/lunar-relay) for both Linux targets and packs them into a bundle that a
// Lunar of this checkout installs with LUNAR_RELAY_ASSETS=<out>. Run it from the
// repository root. Never ship its output.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sync"

	"github.com/apogeedev/lunar/internal/relayassets"
)

func main() {
	out := flag.String("out", "", "a directory for the bundle, absent or empty")
	root := flag.String("test-root", "", "where the relays keep everything on the machine: a directory directly in /tmp")
	flag.Parse()
	if err := run(*out, *root); err != nil {
		fmt.Fprintln(os.Stderr, "bundle:", err)
		os.Exit(1)
	}
}

func run(out, root string) error {
	if out == "" || !regexp.MustCompile(`^/tmp/[A-Za-z0-9_-]+$`).MatchString(root) {
		return fmt.Errorf("needs -out <directory> and -test-root /tmp/<name>")
	}
	source, err := os.ReadFile("cmd/lunar/version.go")
	if err != nil {
		return err
	}
	version := regexp.MustCompile(`(?m)^var Version = "([0-9.]+)"$`).FindSubmatch(source)
	if version == nil {
		return fmt.Errorf("cmd/lunar/version.go states no version")
	}
	stage, err := os.MkdirTemp("", "lunar-fixture-relay")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	archs := relayassets.Archs()
	built, errs := make([][]byte, len(archs)), make([]error, len(archs))
	var group sync.WaitGroup
	for i, arch := range archs {
		group.Go(func() {
			file := filepath.Join(stage, arch)
			cmd := exec.Command("go", "build", "-tags", "fixture", "-trimpath", "-buildvcs=false",
				"-ldflags", "-s -w -X main.Version="+string(version[1])+" -X main.testRoot="+root, "-o", file, "./cmd/lunar-relay")
			cmd.Env = append(os.Environ(), "GOFLAGS=", "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
			cmd.Stderr = os.Stderr
			if err := cmd.Run(); err != nil {
				errs[i] = fmt.Errorf("build for linux/%s: %w", arch, err)
				return
			}
			built[i], errs[i] = os.ReadFile(file)
		})
	}
	group.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	binaries := map[string][]byte{}
	for i, arch := range archs {
		binaries[arch] = built[i]
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	return relayassets.Pack(out, string(version[1]), binaries, []byte("Fixture relays for tests. Not for distribution.\n"))
}
