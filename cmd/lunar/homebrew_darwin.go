//go:build desktop && production && !fixture && !liveweb

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/apogeedev/lunar/internal/desktop"
)

// Only the reviewed restart protocol may be launched. Never discover an
// executable via the receipt, PATH, brew, or a login shell.
const installerDigest = "777100601694f6e64fa5caf9d274fc615aa0bcd6f38185f00038726067dd1ff6"

type homebrew struct {
	home, prefix, target string
	running              os.FileInfo
}

func desktopUpdates(host *desktop.Host) *updates {
	if desktop.HiddenFixture || qaDriverConnected {
		return nil
	}
	account, err := user.Current()
	if err != nil {
		return nil
	}
	home, err := filepath.EvalSymlinks(account.HomeDir)
	if err != nil || !filepath.IsAbs(home) {
		return nil
	}
	path, err := os.Executable()
	if err != nil {
		return nil
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil || !strings.HasSuffix(path, "/Lunar.app/Contents/MacOS/Lunar") {
		return nil
	}
	running, err := os.Stat(path)
	if err != nil {
		return nil
	}
	h := homebrew{home, "/opt/homebrew", strings.TrimSuffix(path, "/Contents/MacOS/Lunar"), running}
	return &updates{inspect: h.inspect, start: h.start, gesture: host.UpdateGesture, restart: host.Restart}
}

func trustedEntry(path string, dir bool) os.FileInfo {
	f, err := os.Lstat(path)
	if err != nil || (dir && !f.IsDir()) || (!dir && !f.Mode().IsRegular()) {
		return nil
	}
	stat := f.Sys().(*syscall.Stat_t)
	if stat.Uid != 0 && int(stat.Uid) != os.Getuid() || f.Mode()&0002 != 0 || f.Mode()&0020 != 0 && !(dir && stat.Gid == 80) {
		return nil
	}
	return f
}

func smallFile(path string, limit int64) []byte {
	info := trustedEntry(path, false)
	if info == nil || info.Size() > limit {
		return nil
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil
	}
	return b
}

func digest(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

func (h homebrew) keg() string {
	p := h.prefix
	keg, err := filepath.EvalSymlinks(p + "/opt/lunar")
	if err != nil || filepath.Dir(keg) != p+"/Cellar/lunar" {
		return ""
	}
	for _, dir := range []string{filepath.Dir(p), p, p + "/bin", p + "/opt", p + "/Cellar", p + "/Cellar/lunar", keg, keg + "/bin", keg + "/libexec"} {
		if trustedEntry(dir, true) == nil {
			return ""
		}
	}
	helper, err := filepath.EvalSymlinks(p + "/bin/lunar-install")
	if err != nil || helper != keg+"/bin/lunar-install" || syscall.Access(helper, 1) != nil || digest(smallFile(helper, 128<<10)) != installerDigest {
		return ""
	}
	var tab struct{ Source struct{ Tap string } }
	if json.Unmarshal(smallFile(keg+"/INSTALL_RECEIPT.json", 1<<20), &tab) != nil || tab.Source.Tap != "apogeedev/tap" {
		return ""
	}
	return keg
}

type brewBuild struct {
	Hash    string `json:"sha256"`
	Version string `json:"version"`
}

func numbers(version string) []uint64 {
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return nil
	}
	var n []uint64
	for _, part := range parts {
		i, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return nil
		}
		n = append(n, i)
	}
	return n
}

func (h homebrew) env() []string {
	return []string{"HOME=" + h.home, "PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
}

func (h homebrew) bundle(ctx context.Context, path string) brewBuild {
	var empty brewBuild
	// Bound traversal and reject links, devices and oversized trees before
	// letting the system signature verifier read the sealed resources.
	count, size := 0, int64(0)
	err := filepath.WalkDir(path, func(name string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info := trustedEntry(name, d.IsDir())
		count++
		if info == nil || count > 4096 || ctx.Err() != nil {
			return os.ErrInvalid
		}
		size += info.Size()
		if size > 512<<20 {
			return os.ErrInvalid
		}
		return nil
	})
	if err != nil {
		return empty
	}
	plist := path + "/Contents/Info.plist"
	if smallFile(plist, 64<<10) == nil {
		return empty
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/plutil", "-convert", "json", "-o", "-", plist)
	cmd.Env = h.env()
	data, err := cmd.Output()
	var m struct {
		CFBundleIdentifier, CFBundleName            string
		CFBundleExecutable, CFBundlePackageType     string
		CFBundleVersion, CFBundleShortVersionString string
		CFBundleSupportedPlatforms                  []string
	}
	if err != nil || json.Unmarshal(data, &m) != nil || m.CFBundleIdentifier != "io.github.apogeedev.lunar" ||
		m.CFBundleName != "Lunar" || m.CFBundleExecutable != "Lunar" ||
		m.CFBundlePackageType != "APPL" || !slices.Equal(m.CFBundleSupportedPlatforms, []string{"MacOSX"}) ||
		m.CFBundleVersion != m.CFBundleShortVersionString || numbers(m.CFBundleVersion) == nil {
		return empty
	}
	exe := path + "/Contents/MacOS/Lunar"
	if syscall.Access(exe, 1) != nil {
		return empty
	}
	f, err := os.OpenFile(exe, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return empty
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || path == h.target && !os.SameFile(info, h.running) {
		return empty
	}
	var header [8]byte
	if _, err := io.ReadFull(f, header[:]); err != nil || header != [8]byte{0xcf, 0xfa, 0xed, 0xfe, 12, 0, 0, 1} {
		return empty
	}
	cmd = exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "--deep", "--strict", `-R=identifier "io.github.apogeedev.lunar"`, path)
	cmd.Env = h.env()
	if cmd.Run() != nil {
		return empty
	}
	sum := sha256.New()
	sum.Write(header[:])
	n, err := io.Copy(sum, io.LimitReader(f, 256<<20))
	if err != nil || n >= 256<<20 || n+8 != info.Size() || ctx.Err() != nil {
		return empty
	}
	return brewBuild{fmt.Sprintf("%x", sum.Sum(nil)), m.CFBundleVersion}
}

func (h homebrew) inspect(ctx context.Context) preparedUpdate {
	var empty preparedUpdate
	dir := h.home + "/.lunar-homebrew"
	base := dir + "/" + digest([]byte(h.target))
	private := trustedEntry(dir, true)
	if private == nil || private.Mode().Perm() != 0700 || int(private.Sys().(*syscall.Stat_t).Uid) != os.Getuid() {
		return empty
	}
	record := trustedEntry(base+".json", false)
	if record == nil || record.Mode().Perm() != 0600 || int(record.Sys().(*syscall.Stat_t).Uid) != os.Getuid() || record.Sys().(*syscall.Stat_t).Nlink != 1 {
		return empty
	}
	target := trustedEntry(h.target, true)
	parent := filepath.Dir(h.target)
	if target == nil || trustedEntry(parent, true) == nil {
		return empty
	}
	inode := target.Sys().(*syscall.Stat_t).Ino
	installed := h.bundle(ctx, h.target)
	if installed.Version != Version || installed.Hash == "" {
		return empty
	}
	var expected bytes.Buffer
	encoder := json.NewEncoder(&expected)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(map[string]any{"schema": 1, "formula": "apogeedev/tap/lunar", "target": h.target, "prefix": h.prefix, "build": installed, "inode": inode})
	if !bytes.Equal(bytes.TrimSuffix(expected.Bytes(), []byte("\n")), smallFile(base+".json", 16<<10)) {
		return empty
	}
	keg := h.keg()
	if keg == "" {
		return empty
	}
	candidate := h.bundle(ctx, keg+"/libexec/Lunar.app")
	if slices.Compare(numbers(candidate.Version), numbers(Version)) <= 0 || h.keg() != keg {
		return empty
	}
	manual := "lunar-install"
	if parent != "/Applications" {
		manual += " --destination-dir '" + strings.ReplaceAll(parent, "'", "'\\''") + "'"
	}
	previous, _, _ := strings.Cut(string(smallFile(base+".error", 4096)), " ")
	if previous != "" {
		previous = installerCode(previous)
	}
	return preparedUpdate{target: h.target, keg: keg, version: candidate.Version, hash: candidate.Hash, inode: inode, manual: manual, previous: previous}
}

func installerCode(code string) string {
	switch code {
	case "usage", "parent", "contact", "cancelled", "timeout", "busy", "permission", "homebrew", "candidate", "receipt", "target", "invalid", "replace", "launch", "io":
		return code
	}
	return "io"
}

func (h homebrew) start(ctx context.Context, p preparedUpdate) (*installer, string) {
	if p.keg == "" || h.keg() != p.keg || ctx.Err() != nil {
		return nil, "homebrew"
	}
	// Invoke the checked keg path directly so a concurrent relink cannot
	// redirect execution. The helper independently checks both stable links.
	cmd := exec.Command(p.keg+"/bin/lunar-install", "--restart", h.target, strconv.Itoa(os.Getpid()), p.version, p.hash)
	cmd.Env = h.env()
	cmd.Dir = "/"
	return awaitInstaller(ctx, cmd)
}

func awaitInstaller(ctx context.Context, cmd *exec.Cmd) (*installer, string) {
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, "io"
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, "io"
	}
	if cmd.Start() != nil {
		in.Close()
		out.Close()
		return nil, "io"
	}
	lost := make(chan struct{})
	result := make(chan string, 1)
	go func() {
		reader := bufio.NewReaderSize(out, 128)
		line, err := reader.ReadSlice('\n')
		if err != nil {
			result <- "contact"
		} else if string(line) == "READY\n" && reader.Buffered() == 0 {
			result <- ""
		} else if bytes.HasPrefix(line, []byte("ERROR ")) {
			result <- installerCode(string(line[6 : len(line)-1]))
		} else {
			result <- "contact"
		}
		// Anything further before the decision (even EOF) revokes readiness.
		_, _ = reader.ReadByte()
		close(lost)
		io.Copy(io.Discard, reader)
		cmd.Wait()
	}()
	var code string
	select {
	case code = <-result:
	case <-ctx.Done():
		code = "timeout"
	}
	if code != "" {
		in.Close()
		return nil, code
	}
	return &installer{lost: lost, finish: func(ok bool) {
		if ok {
			_, _ = in.Write([]byte("A"))
		}
		in.Close()
	}}, ""
}
