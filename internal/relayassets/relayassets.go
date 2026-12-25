// Package relayassets holds the Linux relays that ship with Lunar: one gzip
// file for each target, a manifest that describes them, and their licenses.
// tools/relay.sh builds such a bundle, the Mac app carries it in its resources,
// and a command built by tools/build.sh has the same bytes inside it. Load finds
// the bundle of the running program. See docs/SSH_RELAY_SUPERVISOR.md.
package relayassets

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/apogeedev/lunar/internal/remote"
)

const (
	// Schema is the version of the manifest's own format.
	Schema = 1
	// ManifestName and NoticesName are files of every bundle.
	ManifestName = "manifest.json"
	NoticesName  = "ThirdPartyNotices.txt"
	// EnvDir names a bundle directory to use instead of the program's own.
	EnvDir = "LUNAR_RELAY_ASSETS"

	maxManifest = 1 << 20
	maxFile     = 256 << 20
)

// The kinds of failure. Every error of this package but one of a canceled read
// is one of these, with a message that says what to do or what is wrong.
var (
	// ErrMissing means this program has no bundle, or a file of it is absent.
	ErrMissing = errors.New("the Linux relay files are missing")
	// ErrCorrupt means a file is not what the manifest says.
	ErrCorrupt = errors.New("the Linux relay files are damaged")
	// ErrMismatch means an intact bundle that is for another Lunar.
	ErrMismatch = errors.New("the Linux relay files are for another version of Lunar")
	// ErrTarget means that no relay is built for the target.
	ErrTarget = errors.New("no Linux relay is built for this target")
)

// Rebuild is what to do about a program that has no bundle.
const Rebuild = "build Lunar with tools/build.sh or make app, or run tools/relay.sh in a checkout of this version and set " + EnvDir + " to the directory it prints"

// Archs are the Go architectures of the targets; each target is "linux/<arch>".
func Archs() []string { return []string{"amd64", "arm64"} }

var machines = map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64}

// FileName is the name of an architecture's compressed relay in a bundle.
func FileName(arch string) string { return "lunar-relay-linux-" + arch + ".gz" }

// Manifest describes a bundle.
type Manifest struct {
	Schema int `json:"schema"`
	// Version is Lunar's version, which every relay reports as its own. Builds
	// of one version may differ during development; SHA256 tells them apart.
	Version string `json:"version"`
	// Protocol is the range of protocol versions the relays speak.
	Protocol  Protocol   `json:"protocol"`
	Artifacts []Artifact `json:"artifacts"`
	Notices   File       `json:"notices"`
}

// Protocol is a range of protocol versions, both ends included.
type Protocol struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

// Artifact is the relay for one target.
type Artifact struct {
	Target string `json:"target"`
	// Size and SHA256 are those of the executable.
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	// Compressed is the gzip file that holds it.
	Compressed File `json:"compressed"`
}

// File is a file of the bundle as it is stored.
type File struct {
	Name   string `json:"file"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Bundle is a bundle whose manifest has been checked.
type Bundle struct {
	Manifest Manifest
	// Source says where the bundle is, for messages.
	Source string
	files  fs.FS
}

// Load finds the bundle of the running program and checks its manifest against
// version, which is Lunar's. The first of these that exists is used, and if it
// is bad the others are not tried:
//
//  1. the directory in LUNAR_RELAY_ASSETS
//  2. the files inside the executable
//  3. Contents/Resources/relay of the app that the executable is in
func Load(version string) (*Bundle, error) {
	executable, err := os.Executable()
	if err == nil {
		executable, err = filepath.EvalSymlinks(executable)
	}
	if err != nil {
		executable = ""
	}
	return load(version, os.Getenv(EnvDir), embedded(), executable)
}

func load(version, dir string, inside fs.FS, executable string) (*Bundle, error) {
	if dir != "" {
		if !filepath.IsAbs(dir) {
			return nil, fmt.Errorf("%w: %s must be an absolute path, not %q", ErrMissing, EnvDir, dir)
		}
		return OpenDir(dir, version)
	}
	if inside != nil {
		return open(inside, "this executable", version)
	}
	if macos := filepath.Dir(executable); filepath.Base(macos) == "MacOS" && filepath.Base(filepath.Dir(macos)) == "Contents" {
		dir := filepath.Join(filepath.Dir(macos), "Resources", "relay")
		b, err := OpenDir(dir, version)
		if err != nil {
			return nil, fmt.Errorf("%w; install Lunar again", err)
		}
		return b, nil
	}
	return nil, fmt.Errorf("%w: this build of Lunar has none; %s", ErrMissing, Rebuild)
}

// OpenDir checks the manifest of the bundle in dir against version. The other
// files are checked when they are read. None of them may be a link or anything
// else but a regular file, and what is there instead is never waited for.
func OpenDir(dir, version string) (*Bundle, error) {
	return open(directory(dir), dir, version)
}

func open(files fs.FS, source, version string) (*Bundle, error) {
	data, err := read(files, source, ManifestName, maxManifest)
	if err != nil {
		return nil, err
	}
	b := &Bundle{Source: source, files: files}
	// First on its own, as another schema may have other types of fields.
	var schema struct {
		Schema int `json:"schema"`
	}
	if err := json.Unmarshal(data, &schema); err != nil {
		return nil, fmt.Errorf("%w: %s in %s: %v", ErrCorrupt, ManifestName, source, err)
	}
	if schema.Schema != Schema {
		return nil, fmt.Errorf("%w: %s in %s has schema %d, not %d", ErrMismatch, ManifestName, source, schema.Schema, Schema)
	}
	if err := json.Unmarshal(data, &b.Manifest); err != nil {
		return nil, fmt.Errorf("%w: %s in %s: %v", ErrCorrupt, ManifestName, source, err)
	}
	m := &b.Manifest
	if m.Version != version {
		return nil, fmt.Errorf("%w: %s holds version %q, and this is %q", ErrMismatch, source, m.Version, version)
	}
	if m.Protocol.Min < 1 || m.Protocol.Max < m.Protocol.Min {
		return nil, fmt.Errorf("%w: %s in %s has an invalid protocol range", ErrCorrupt, ManifestName, source)
	}
	if m.Protocol.Min > remote.MaxProtocol || m.Protocol.Max < remote.MinProtocol {
		return nil, fmt.Errorf("%w: the relays in %s speak protocol versions %d to %d, and this Lunar %d to %d",
			ErrMismatch, source, m.Protocol.Min, m.Protocol.Max, remote.MinProtocol, remote.MaxProtocol)
	}
	if err := m.check(); err != nil {
		return nil, fmt.Errorf("%w: %s in %s: %v", ErrCorrupt, ManifestName, source, err)
	}
	return b, nil
}

// check makes sure that there is exactly one relay for each target, in the file
// of that target. So no name in a manifest leads out of the bundle.
func (m *Manifest) check() error {
	seen := map[string]bool{}
	for _, a := range m.Artifacts {
		if seen[a.Target] {
			return fmt.Errorf("%q is listed twice", a.Target)
		}
		seen[a.Target] = true
	}
	for _, arch := range Archs() {
		a, ok := m.artifact(arch)
		if !ok {
			return fmt.Errorf("linux/%s is not listed", arch)
		}
		if a.Size <= 0 || a.Size > maxFile || !validSum(a.SHA256) {
			return fmt.Errorf("the size or digest of linux/%s is invalid", arch)
		}
		if err := a.Compressed.check(FileName(arch)); err != nil {
			return err
		}
	}
	if len(m.Artifacts) != len(Archs()) {
		return errors.New("an unknown target is listed")
	}
	return m.Notices.check(NoticesName)
}

func (m *Manifest) artifact(arch string) (Artifact, bool) {
	for _, a := range m.Artifacts {
		if a.Target == "linux/"+arch {
			return a, true
		}
	}
	return Artifact{}, false
}

func (f File) check(name string) error {
	if f.Name != name {
		return fmt.Errorf("the file is named %q, not %q", f.Name, name)
	}
	if f.Size <= 0 || f.Size > maxFile || !validSum(f.SHA256) {
		return fmt.Errorf("the size or digest of %s is invalid", name)
	}
	return nil
}

func validSum(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size && hex.EncodeToString(b) == s
}

func sum(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

// Artifact describes the relay for a Go architecture, as openssh.GoArch gives
// it.
func (b *Bundle) Artifact(arch string) (Artifact, error) {
	a, ok := b.Manifest.artifact(arch)
	if !ok {
		return Artifact{}, fmt.Errorf("%w: linux/%s", ErrTarget, arch)
	}
	return a, nil
}

// Compressed returns the gzip file of an architecture's relay, checked against
// the manifest.
func (b *Bundle) Compressed(arch string) ([]byte, error) {
	a, err := b.Artifact(arch)
	if err != nil {
		return nil, err
	}
	return b.file(a.Compressed)
}

// Notices returns the licenses of the software in the relays.
func (b *Bundle) Notices() ([]byte, error) { return b.file(b.Manifest.Notices) }

func (b *Bundle) file(f File) ([]byte, error) {
	data, err := read(b.files, b.Source, f.Name, f.Size)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != f.Size || sum(data) != f.SHA256 {
		return nil, fmt.Errorf("%w: %s in %s does not match its size and digest", ErrCorrupt, f.Name, b.Source)
	}
	return data, nil
}

// Binary returns the executable relay of an architecture, checked against the
// manifest and for being a static Linux executable of that architecture.
func (b *Bundle) Binary(arch string) ([]byte, error) {
	a, err := b.Artifact(arch)
	if err != nil {
		return nil, err
	}
	compressed, err := b.file(a.Compressed)
	if err != nil {
		return nil, err
	}
	bad := func(why any) error {
		return fmt.Errorf("%w: %s in %s: %v", ErrCorrupt, a.Compressed.Name, b.Source, why)
	}
	r, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, bad(err)
	}
	// One byte more than expected is enough to tell that it is too long.
	data, err := io.ReadAll(io.LimitReader(r, a.Size+1))
	if err != nil {
		return nil, bad(err)
	}
	if int64(len(data)) != a.Size || sum(data) != a.SHA256 {
		return nil, bad("the executable does not match its size and digest")
	}
	if err := checkELF(data, arch); err != nil {
		return nil, bad(err)
	}
	return data, nil
}

// Verify checks every file of the bundle.
func (b *Bundle) Verify() error {
	for _, arch := range Archs() {
		if _, err := b.Binary(arch); err != nil {
			return err
		}
	}
	_, err := b.Notices()
	return err
}

// directory is the file system of a bundle on disk. Unlike that of os.DirFS, it
// opens regular files only.
type directory string

func (d directory) Open(name string) (fs.File, error) {
	path := filepath.Join(string(d), name)
	// Before the open, which can have effects on a device.
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if err := checkRegular(info); err != nil {
		return nil, err
	}
	// The file may have been replaced since, and opening or reading a named pipe
	// would wait for a writer. So this neither waits nor follows a link, and the
	// check is repeated on what was opened.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	if info, err = f.Stat(); err == nil {
		err = checkRegular(info)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func checkRegular(info fs.FileInfo) error {
	if !info.Mode().IsRegular() {
		return fmt.Errorf("it is not a regular file (%v)", info.Mode())
	}
	return nil
}

// read reads a file of at most max bytes; a longer one is cut one byte after.
func read(files fs.FS, source, name string, max int64) ([]byte, error) {
	f, err := files.Open(name)
	if err == nil {
		defer f.Close()
		var data []byte
		if data, err = io.ReadAll(io.LimitReader(f, max+1)); err == nil {
			if int64(len(data)) > max {
				return nil, fmt.Errorf("%w: %s in %s is too long", ErrCorrupt, name, source)
			}
			return data, nil
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: no %s in %s", ErrMissing, name, source)
	}
	return nil, fmt.Errorf("%w: cannot read %s in %s: %w", ErrCorrupt, name, source, err)
}

func checkELF(data []byte, arch string) error {
	return CheckExecutable(bytes.NewReader(data), int64(len(data)), arch)
}

// CheckExecutable validates the format of an installed or bundled Linux relay.
func CheckExecutable(executable io.ReaderAt, size int64, arch string) error {
	machine, supported := machines[arch]
	if !supported {
		return fmt.Errorf("unsupported relay architecture %q", arch)
	}
	if size <= 0 || size > maxFile {
		return errors.New("relay executable has an invalid size")
	}
	f, err := elf.NewFile(executable)
	if err != nil {
		return err
	}
	if f.Class != elf.ELFCLASS64 || f.Data != elf.ELFDATA2LSB || f.Machine != machine {
		return fmt.Errorf("an executable for %v, %v, not for linux/%s", f.Machine, f.Class, arch)
	}
	if f.Type != elf.ET_EXEC {
		return fmt.Errorf("the ELF type is %v, not a fixed-address executable", f.Type)
	}
	// The headers alone would do for all of the above, but not to run.
	entry := false
	for _, p := range f.Progs {
		switch p.Type {
		case elf.PT_INTERP:
			return errors.New("the executable needs a dynamic loader")
		case elf.PT_LOAD:
			if length := uint64(size); p.Off > length || p.Filesz > length-p.Off || p.Filesz > p.Memsz {
				return errors.New("a segment of the executable is not within the file")
			}
			// The bytes at the entry point have to come from the file.
			if p.Flags&elf.PF_X != 0 && f.Entry >= p.Vaddr && f.Entry-p.Vaddr < p.Filesz {
				entry = true
			}
		}
	}
	if !entry {
		return errors.New("the executable has no code at its entry point")
	}
	return nil
}

// Pack writes a bundle of the given executables, by architecture, into dir,
// which must be empty. The same input gives the same bytes.
func Pack(dir, version string, binaries map[string][]byte, notices []byte) error {
	m := Manifest{Schema: Schema, Version: version, Protocol: Protocol{remote.MinProtocol, remote.MaxProtocol},
		Notices: File{NoticesName, int64(len(notices)), sum(notices)}}
	files := map[string][]byte{NoticesName: notices}
	for _, arch := range Archs() {
		binary := binaries[arch]
		if err := checkELF(binary, arch); err != nil {
			return fmt.Errorf("the relay for linux/%s: %w", arch, err)
		}
		var buf bytes.Buffer
		// The header has no name or time.
		w, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		if err != nil {
			return err
		}
		if _, err := w.Write(binary); err != nil {
			return err
		}
		if err := w.Close(); err != nil {
			return err
		}
		name := FileName(arch)
		files[name] = buf.Bytes()
		m.Artifacts = append(m.Artifacts, Artifact{Target: "linux/" + arch, Size: int64(len(binary)), SHA256: sum(binary),
			Compressed: File{name, int64(buf.Len()), sum(buf.Bytes())}})
	}
	if err := m.check(); err != nil {
		return err
	}
	manifest, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	files[ManifestName] = append(manifest, '\n')
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// Files are the names of all files of a bundle.
func Files() []string {
	names := []string{ManifestName, NoticesName}
	for _, arch := range Archs() {
		names = append(names, FileName(arch))
	}
	return names
}
