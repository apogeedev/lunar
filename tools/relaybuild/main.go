// Command relaybuild builds the Linux relays and packs them into the bundle that
// internal/relayassets reads. tools/relay.sh runs it.
//
// Finished bundles are kept by a key of everything that went into them, so that
// a build of Lunar compiles the relays only after they changed. Any number of
// builds can run at once in a checkout.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/apogeedev/lunar/internal/relayassets"
)

const (
	relayPackage = "./cmd/lunar-relay"
	embedDir     = "internal/relayassets/bundle"
	// Bundles unused for this long are removed. No build takes that long.
	keepUnused = 7 * 24 * time.Hour
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "tools/relay.sh:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	flags := flag.NewFlagSet("tools/relay.sh", flag.ExitOnError)
	checkout := flags.String("checkout", "", "the checkout (set by the script)")
	cwd := flags.String("cwd", "", "what relative paths are relative to (set by the script)")
	dir := flags.String("dir", "", "where to keep the builds (default bin/relay in the checkout)")
	overlay := flags.Bool("overlay", false, "print the overlay file for go build, with the replacements of an -overlay in GOFLAGS, instead of the bundle's directory")
	tags := flags.String("tags", "", "with --overlay, first print a line with these build tags and those in GOFLAGS")
	verify := flags.String("verify", "", "check the bundle in this directory instead of building one")
	flags.Parse(args)
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	absolute := func(path string) string {
		if filepath.IsAbs(path) {
			return filepath.Clean(path)
		}
		return filepath.Join(*cwd, path)
	}
	if *tags != "" && !*overlay {
		return errors.New("--tags needs --overlay")
	}
	version, err := lunarVersion(*checkout)
	if err != nil {
		return err
	}
	if *verify != "" {
		return verifyDir(absolute(*verify), version)
	}
	b := builder{checkout: *checkout, dir: filepath.Join(*checkout, "bin", "relay"), version: version}
	if *dir != "" {
		b.dir = absolute(*dir)
	}
	var caller settings
	if *overlay {
		if caller, err = callerSettings(*checkout); err != nil {
			return err
		}
		b.replace = caller.replace
	}
	bundle, overlayFile, err := b.build()
	if err != nil {
		return err
	}
	if *overlay {
		if *tags != "" {
			fmt.Println(mergeTags(*tags, caller.tags))
		}
		fmt.Println(overlayFile)
	} else {
		fmt.Println(bundle)
	}
	return nil
}

var versionLine = regexp.MustCompile(`(?m)^var Version = "([0-9]+\.[0-9]+\.[0-9]+)"$`)

func lunarVersion(checkout string) (string, error) {
	data, err := os.ReadFile(filepath.Join(checkout, "cmd", "lunar", "version.go"))
	if err != nil {
		return "", err
	}
	m := versionLine.FindSubmatch(data)
	if m == nil {
		return "", errors.New("cmd/lunar/version.go states no version of the form 1.2.3")
	}
	return string(m[1]), nil
}

// verifyDir checks a bundle, and that nothing else is in its directory.
func verifyDir(dir, version string) error {
	b, err := relayassets.OpenDir(dir, version)
	if err != nil {
		return err
	}
	if err := b.Verify(); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !slices.Contains(relayassets.Files(), e.Name()) {
			return fmt.Errorf("%s does not belong in %s", e.Name(), dir)
		}
	}
	return nil
}

type builder struct {
	checkout, dir, version string
	replace                map[string]string // what else the overlay file replaces
	env                    []string          // of go; see goTool
	compiled               int               // how often build compiled, for tests
}

// build returns the directory of the bundle and the overlay file that puts it
// into internal/relayassets.
func (b *builder) build() (bundle, overlay string, err error) {
	if err := os.MkdirAll(b.dir, 0o755); err != nil {
		return "", "", err
	}
	// Held by one build at a time; the others then find its result. The kernel
	// frees it if the build is killed.
	lock, err := os.OpenFile(filepath.Join(b.dir, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return "", "", err
	}
	defer lock.Close()
	for {
		if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != unix.EINTR {
			break
		}
	}
	if err != nil {
		return "", "", fmt.Errorf("lock %s: %w", lock.Name(), err)
	}

	key, err := b.key()
	if err != nil {
		return "", "", err
	}
	home := filepath.Join(b.dir, key)
	bundle = filepath.Join(home, "bundle")
	if verifyDir(bundle, b.version) != nil {
		if key, err = b.make(key); err != nil {
			return "", "", err
		}
		home = filepath.Join(b.dir, key)
		bundle = filepath.Join(home, "bundle")
	}
	if overlay, err = b.writeOverlay(home, bundle); err != nil {
		return "", "", err
	}
	now := time.Now()
	if err := os.Chtimes(home, now, now); err != nil {
		return "", "", err
	}
	b.prune(key)
	return bundle, overlay, nil
}

// make compiles and packs the relays, and puts them in place in one step. It
// returns their key, which is another one if the source was edited meanwhile.
func (b *builder) make(key string) (string, error) {
	for range 3 {
		stage, err := os.MkdirTemp(b.dir, "stage-")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(stage)
		if err := b.compile(stage); err != nil {
			return "", err
		}
		after, err := b.key()
		if err != nil {
			return "", err
		}
		if after != key {
			key = after
			continue
		}
		home := filepath.Join(b.dir, key)
		if err := os.RemoveAll(home); err != nil { // a damaged one
			return "", err
		}
		return key, os.Rename(stage, home)
	}
	return "", errors.New("the relay's source keeps changing during the build")
}

func (b *builder) compile(stage string) error {
	fmt.Fprintf(os.Stderr, "Building the Linux relays, version %s\n", b.version)
	b.compiled++
	bundle := filepath.Join(stage, "bundle")
	if err := os.Mkdir(bundle, 0o755); err != nil {
		return err
	}
	binaries := map[string][]byte{}
	for _, arch := range relayassets.Archs() {
		out := filepath.Join(stage, "lunar-relay-linux-"+arch)
		if _, err := b.goTool(arch, append(append([]string{"build"}, b.flags()...), "-o", out, relayPackage)...); err != nil {
			return err
		}
		data, err := os.ReadFile(out)
		if err != nil {
			return err
		}
		if err := os.Remove(out); err != nil { // only the bundle is kept
			return err
		}
		binaries[arch] = data
	}
	notices, err := b.notices()
	if err != nil {
		return err
	}
	if err := relayassets.Pack(bundle, b.version, binaries, notices); err != nil {
		return err
	}
	return verifyDir(bundle, b.version)
}

// flags make the source and the Go version alone decide the bytes: not the
// checkout's path, nor the commit, which changes without the relay changing.
func (b *builder) flags() []string {
	return []string{"-trimpath", "-buildvcs=false", "-ldflags=-s -w -buildid= -X main.Version=" + b.version}
}

// kept are the Go settings of the caller that only say where things come from
// and where they are kept. tools/relay.sh has the same list.
var kept = []string{"GOTOOLCHAIN", "GOPATH", "GOMODCACHE", "GOCACHE", "GOPROXY", "GONOPROXY", "GOSUMDB", "GONOSUMDB", "GOPRIVATE", "GOINSECURE", "GOVCS", "GOAUTH"}

// goTool runs go for a Linux architecture. The caller's other settings, from the
// environment or "go env -w", do not apply, as they could change the bytes.
func (b *builder) goTool(arch string, args ...string) ([]byte, error) {
	if b.env == nil {
		cmd := exec.Command("go", append([]string{"env", "-json"}, kept...)...)
		cmd.Dir = b.checkout
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("go env: %w", err)
		}
		var values map[string]string
		if err := json.Unmarshal(out, &values); err != nil {
			return nil, fmt.Errorf("go env: %w", err)
		}
		b.env = append(os.Environ(), "GOENV=off", "GOWORK=off", "GOFLAGS=", "GOEXPERIMENT=", "GODEBUG=", "GOFIPS140=",
			"GO111MODULE=", "GOAMD64=", "GOARM64=", "CGO_ENABLED=0", "GOOS=linux")
		for _, name := range kept {
			b.env = append(b.env, name+"="+values[name])
		}
	}
	cmd := exec.Command("go", args...)
	cmd.Dir = b.checkout
	cmd.Env = append(slices.Clip(b.env), "GOARCH="+arch)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go %s for linux/%s: %w\n%s", args[0], arch, err, bytes.TrimSpace(stderr.Bytes()))
	}
	return out, nil
}

// key identifies the inputs of a bundle: Go's own hashes of every package in
// the relays, which cover the source, the Go version and the flags; the versions
// of the modules, which the executables record; the linker's flags; this program,
// which packs them; and Lunar's license.
func (b *builder) key() (string, error) {
	h := sha256.New()
	fmt.Fprintln(h, runtime.Version(), b.flags())
	for _, arch := range relayassets.Archs() {
		out, err := b.goTool(arch, "list", "-deps", "-export", "-trimpath", "-buildvcs=false",
			"-f", "{{.ImportPath}} {{.BuildID}}{{with .Module}} {{.Path}} {{.Version}} {{.GoVersion}}{{end}}", relayPackage)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s\n%s\n", arch, out)
	}
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	for _, name := range []string{self, filepath.Join(b.checkout, "LICENSE")} {
		data, err := os.ReadFile(name)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%x\n", sha256.Sum256(data))
	}
	return hex.EncodeToString(h.Sum(nil))[:32], nil
}

// writeOverlay writes the file even for a kept bundle, as the checkout may have
// moved, but leaves an equal one alone for the builds that are reading it.
// One with replacements of the caller has a name of its own, so that builds with
// different ones do not get each other's.
func (b *builder) writeOverlay(home, bundle string) (string, error) {
	replace := map[string]string{}
	maps.Copy(replace, b.replace)
	for _, name := range relayassets.Files() {
		replace[filepath.Join(b.checkout, filepath.FromSlash(embedDir), name)] = filepath.Join(bundle, name)
	}
	data, err := json.MarshalIndent(map[string]any{"Replace": replace}, "", "  ")
	if err != nil {
		return "", err
	}
	file := filepath.Join(home, "overlay.json")
	if len(b.replace) > 0 {
		file = filepath.Join(home, fmt.Sprintf("overlay-%x.json", sha256.Sum256(data)))
	}
	if old, err := os.ReadFile(file); err == nil && bytes.Equal(old, data) {
		return file, nil
	}
	if err := os.WriteFile(file+".new", data, 0o644); err != nil {
		return "", err
	}
	return file, os.Rename(file+".new", file)
}

var keyName = regexp.MustCompile(`^([0-9a-f]{32}|stage-[0-9]+)$`)

// prune removes what no build has used for long. A failure only leaves files.
func (b *builder) prune(key string) {
	entries, _ := os.ReadDir(b.dir)
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !e.IsDir() || e.Name() == key || !keyName.MatchString(e.Name()) {
			continue
		}
		if time.Since(info.ModTime()) > keepUnused {
			os.RemoveAll(filepath.Join(b.dir, e.Name()))
		}
	}
}

var licenseName = regexp.MustCompile(`(?i)licen[sc]e|copying|notice|^patents|^authors`)

// notices are the licenses of Lunar, of Go and of every module in the relays.
func (b *builder) notices() ([]byte, error) {
	var out bytes.Buffer
	out.WriteString("The Linux relay of Lunar includes the following software, under the licenses shown.\n")
	add := func(title, file string) error {
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		fmt.Fprintf(&out, "\n%s\n%s: %s\n\n%s", strings.Repeat("=", 80), title, filepath.Base(file), data)
		return nil
	}
	addAll := func(title, dir string) (int, error) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return 0, err
		}
		n := 0
		for _, e := range entries {
			if e.IsDir() || !licenseName.MatchString(e.Name()) {
				continue
			}
			if err := add(title, filepath.Join(dir, e.Name())); err != nil {
				return n, err
			}
			n++
		}
		return n, nil
	}
	if err := add("Lunar "+b.version, filepath.Join(b.checkout, "LICENSE")); err != nil {
		return nil, err
	}

	env, err := b.goTool("amd64", "env", "GOVERSION", "GOROOT")
	if err != nil {
		return nil, err
	}
	goVersion, goroot, _ := strings.Cut(strings.TrimSpace(string(env)), "\n")
	if _, err := addAll(goVersion, goroot); err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(goroot, "LICENSE")); errors.Is(err, fs.ErrNotExist) {
		// Homebrew keeps it one level up.
		if err := add(goVersion, filepath.Join(goroot, "..", "LICENSE")); err != nil {
			return nil, err
		}
	}

	modules := map[string]string{} // "path version" to directory
	for _, arch := range relayassets.Archs() {
		list, err := b.goTool(arch, "list", "-deps", "-f", "{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}\t{{.Dir}}{{end}}{{end}}", relayPackage)
		if err != nil {
			return nil, err
		}
		for line := range strings.Lines(string(list)) {
			if title, dir, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "\t"); ok {
				modules[title] = dir
			}
		}
	}
	titles := make([]string, 0, len(modules))
	for title := range modules {
		titles = append(titles, title)
	}
	slices.Sort(titles)
	for _, title := range titles {
		n, err := addAll(title, modules[title])
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, fmt.Errorf("no license found for %s", title)
		}
	}
	return out.Bytes(), nil
}
