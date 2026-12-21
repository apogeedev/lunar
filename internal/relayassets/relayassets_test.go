package relayassets

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
)

const testVersion = "1.2.3"

// fakeELF is a file with one segment, which holds all of it, and the entry point
// after the headers. The changes are made to the headers before they are written.
func fakeELF(machine elf.Machine, changes ...func(*elf.Header64, *elf.Prog64)) []byte {
	const headers, address = 64 + 56, 0x400000
	code := strings.Repeat(machine.String(), 1000)
	size := uint64(headers + len(code))
	h := elf.Header64{Type: uint16(elf.ET_EXEC), Machine: uint16(machine), Version: 1, Entry: address + headers,
		Phoff: 64, Ehsize: 64, Phentsize: 56, Phnum: 1, Shentsize: 64}
	copy(h.Ident[:], []byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), 1})
	p := elf.Prog64{Type: uint32(elf.PT_LOAD), Flags: uint32(elf.PF_R | elf.PF_X), Vaddr: address, Paddr: address,
		Filesz: size, Memsz: size, Align: 0x1000}
	for _, change := range changes {
		change(&h, &p)
	}
	var buf bytes.Buffer
	binary.Write(&buf, binary.LittleEndian, h)
	binary.Write(&buf, binary.LittleEndian, p)
	buf.WriteString(code)
	return buf.Bytes()
}

func fakeBinaries() map[string][]byte {
	return map[string][]byte{
		"amd64": fakeELF(elf.EM_X86_64),
		"arm64": fakeELF(elf.EM_AARCH64),
	}
}

func pack(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := Pack(dir, testVersion, fakeBinaries(), []byte("licenses\n")); err != nil {
		t.Fatal(err)
	}
	return dir
}

func openDir(dir string) (*Bundle, error) { return OpenDir(dir, testVersion) }

func TestRoundTrip(t *testing.T) {
	dir := pack(t)
	b, err := openDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Verify(); err != nil {
		t.Fatal(err)
	}
	for arch, want := range fakeBinaries() {
		got, err := b.Binary(arch)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s: %d bytes, %v", arch, len(got), err)
		}
		a, err := b.Artifact(arch)
		if err != nil || a.Size != int64(len(want)) || a.SHA256 != sum(want) {
			t.Errorf("%s: %+v, %v", arch, a, err)
		}
		stored, err := os.ReadFile(filepath.Join(dir, FileName(arch)))
		if err != nil {
			t.Fatal(err)
		}
		if c, err := b.Compressed(arch); err != nil || !bytes.Equal(c, stored) {
			t.Errorf("%s: compressed: %v", arch, err)
		}
	}
	for _, arch := range []string{"", "386", "riscv64"} {
		if _, err := b.Binary(arch); !errors.Is(err, ErrTarget) {
			t.Errorf("%q: %v", arch, err)
		}
	}
	again := pack(t)
	for _, name := range Files() {
		x, _ := os.ReadFile(filepath.Join(dir, name))
		y, _ := os.ReadFile(filepath.Join(again, name))
		if len(x) == 0 || !bytes.Equal(x, y) {
			t.Errorf("%s differs between two runs", name)
		}
	}
}

func TestPackRefusesOtherExecutables(t *testing.T) {
	amd64 := func(change func(*elf.Header64, *elf.Prog64)) []byte { return fakeELF(elf.EM_X86_64, change) }
	for name, amd64 := range map[string][]byte{
		"none":          nil,
		"not ELF":       []byte("#!/bin/sh\n"),
		"other machine": fakeELF(elf.EM_AARCH64),
		"object file":   amd64(func(h *elf.Header64, _ *elf.Prog64) { h.Type = uint16(elf.ET_REL) }),
		"dynamic":       amd64(func(_ *elf.Header64, p *elf.Prog64) { p.Type = uint32(elf.PT_INTERP) }),
		"header only":   amd64(func(h *elf.Header64, _ *elf.Prog64) { h.Phoff, h.Phnum = 0, 0 })[:64],
		"no segment":    amd64(func(_ *elf.Header64, p *elf.Prog64) { p.Type = uint32(elf.PT_NOTE) }),
		"no code":       amd64(func(_ *elf.Header64, p *elf.Prog64) { p.Flags = uint32(elf.PF_R) }),
		"empty segment": amd64(func(_ *elf.Header64, p *elf.Prog64) { p.Filesz = 0 }),
		"entry before":  amd64(func(h *elf.Header64, p *elf.Prog64) { h.Entry = p.Vaddr - 1 }),
		"entry after":   amd64(func(h *elf.Header64, p *elf.Prog64) { h.Entry = p.Vaddr + p.Filesz; p.Memsz *= 2 }),
		"cut off":       fakeELF(elf.EM_X86_64)[:1000],
	} {
		binaries := fakeBinaries()
		binaries["amd64"] = amd64
		dir := t.TempDir()
		if err := Pack(dir, testVersion, binaries, []byte("x")); err == nil {
			t.Errorf("%s: packed", name)
		}
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("%s: wrote %v", name, left)
		}
	}
}

func TestDamagedFiles(t *testing.T) {
	amd64 := FileName("amd64")
	for _, tc := range []struct {
		name, file string
		change     func([]byte) []byte // nil removes the file
		want       error
	}{
		{"no manifest", ManifestName, nil, ErrMissing},
		{"no relay", amd64, nil, ErrMissing},
		{"no notices", NoticesName, nil, ErrMissing},
		{"manifest is not JSON", ManifestName, func(b []byte) []byte { return b[:len(b)/2] }, ErrCorrupt},
		{"manifest too long", ManifestName, func(b []byte) []byte { return append(b, bytes.Repeat([]byte(" "), maxManifest)...) }, ErrCorrupt},
		{"empty relay", amd64, func([]byte) []byte { return nil }, ErrCorrupt},
		{"short relay", amd64, func(b []byte) []byte { return b[:len(b)-1] }, ErrCorrupt},
		{"long relay", amd64, func(b []byte) []byte { return append(b, 0) }, ErrCorrupt},
		{"changed relay", amd64, func(b []byte) []byte { b[len(b)/2] ^= 1; return b }, ErrCorrupt},
		{"changed notices", NoticesName, func(b []byte) []byte { b[0] ^= 1; return b }, ErrCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := pack(t)
			path := filepath.Join(dir, tc.file)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.change == nil {
				err = os.Remove(path)
			} else {
				err = os.WriteFile(path, tc.change(data), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			b, err := openDir(dir)
			if err == nil {
				err = b.Verify()
				// The other architecture is still usable.
				if _, err := b.Binary("arm64"); err != nil {
					t.Errorf("arm64: %v", err)
				}
			}
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.file) || !strings.Contains(err.Error(), dir) {
				t.Errorf("got %v", err)
			}
		})
	}
}

// Nothing but a regular file is read, and a named pipe is not waited for.
func TestIrregularFiles(t *testing.T) {
	kinds := map[string]func(path string) error{
		"named pipe": func(path string) error { return syscall.Mkfifo(path, 0o600) },
		"directory":  func(path string) error { return os.Mkdir(path, 0o700) },
		"link":       func(path string) error { return os.Symlink(path+".moved", path) },
	}
	for kind, create := range kinds {
		for _, file := range Files() {
			t.Run(kind+" "+file, func(t *testing.T) {
				dir := pack(t)
				path := filepath.Join(dir, file)
				// The intact file stays beside it, as the target of the link.
				if err := os.Rename(path, path+".moved"); err != nil {
					t.Fatal(err)
				}
				if err := create(path); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() {
					b, err := load(testVersion, dir, nil, "")
					if err == nil {
						err = b.Verify()
					}
					done <- err
				}()
				select {
				case err := <-done:
					if !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), file) || !strings.Contains(err.Error(), "not a regular file") {
						t.Errorf("got %v", err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("still waiting for the file")
				}
			})
		}
	}
}

func TestManifestMismatch(t *testing.T) {
	other := fakeELF(elf.EM_AARCH64)
	for _, tc := range []struct {
		name   string
		change func(*Manifest)
		want   error
	}{
		{"schema", func(m *Manifest) { m.Schema++ }, ErrMismatch},
		{"version", func(m *Manifest) { m.Version = "1.2.4" }, ErrMismatch},
		{"newer protocol", func(m *Manifest) { m.Protocol = Protocol{remote.MaxProtocol + 1, remote.MaxProtocol + 1} }, ErrMismatch},
		{"no protocol", func(m *Manifest) { m.Protocol = Protocol{} }, ErrCorrupt},
		{"a target missing", func(m *Manifest) { m.Artifacts = m.Artifacts[:1] }, ErrCorrupt},
		{"a target twice", func(m *Manifest) { m.Artifacts[1] = m.Artifacts[0] }, ErrCorrupt},
		{"an unknown target", func(m *Manifest) { m.Artifacts = append(m.Artifacts, Artifact{Target: "linux/386"}) }, ErrCorrupt},
		{"targets swapped", func(m *Manifest) {
			m.Artifacts[0].Target, m.Artifacts[1].Target = m.Artifacts[1].Target, m.Artifacts[0].Target
		}, ErrCorrupt},
		{"a path", func(m *Manifest) { m.Artifacts[0].Compressed.Name = "../" + FileName("amd64") }, ErrCorrupt},
		{"digest of the executable", func(m *Manifest) { m.Artifacts[0].SHA256 = sum(other) }, ErrCorrupt},
		{"malformed digest", func(m *Manifest) { m.Artifacts[0].SHA256 = "abc" }, ErrCorrupt},
		{"digest of the file", func(m *Manifest) { m.Artifacts[0].Compressed.SHA256 = sum(other) }, ErrCorrupt},
		{"smaller executable", func(m *Manifest) { m.Artifacts[0].Size-- }, ErrCorrupt},
		{"larger executable", func(m *Manifest) { m.Artifacts[0].Size++ }, ErrCorrupt},
		{"huge executable", func(m *Manifest) { m.Artifacts[0].Size = maxFile + 1 }, ErrCorrupt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := pack(t)
			b, err := openDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			tc.change(&b.Manifest)
			data, _ := json.Marshal(b.Manifest)
			if err := os.WriteFile(filepath.Join(dir, ManifestName), data, 0o600); err != nil {
				t.Fatal(err)
			}
			if b, err = openDir(dir); err == nil {
				err = b.Verify()
			}
			if !errors.Is(err, tc.want) {
				t.Errorf("got %v", err)
			}
		})
	}
}

// A manifest that agrees with a relay for another machine is still refused.
func TestWrongMachine(t *testing.T) {
	dir := pack(t)
	b, err := openDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	arm := b.Manifest.Artifacts[1]
	arm.Target, arm.Compressed.Name = "linux/amd64", FileName("amd64")
	b.Manifest.Artifacts[0] = arm
	data, err := os.ReadFile(filepath.Join(dir, FileName("arm64")))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, FileName("amd64")), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Binary("amd64"); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "EM_AARCH64") {
		t.Errorf("got %v", err)
	}
}

func TestLoadOrder(t *testing.T) {
	explicit, inside := pack(t), pack(t)
	contents := filepath.Join(t.TempDir(), "Lunar.app", "Contents")
	resources := filepath.Join(contents, "Resources", "relay")
	if err := os.MkdirAll(resources, 0o700); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(contents, "MacOS", "Lunar")
	bare := filepath.Join(t.TempDir(), "lunar")

	if _, err := load(testVersion, "", nil, bare); !errors.Is(err, ErrMissing) || !strings.Contains(err.Error(), EnvDir) || !strings.Contains(err.Error(), "tools/build.sh") {
		t.Errorf("bare build: %v", err)
	}
	if _, err := load(testVersion, "", nil, ""); !errors.Is(err, ErrMissing) {
		t.Errorf("unknown executable: %v", err)
	}
	if _, err := load(testVersion, "", nil, app); !errors.Is(err, ErrMissing) || !strings.Contains(err.Error(), "install Lunar again") {
		t.Errorf("app without relays: %v", err)
	}
	if err := Pack(resources, testVersion, fakeBinaries(), []byte("x")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, dir, executable, source string
		inside                        bool
	}{
		{"app", "", app, resources, false},
		{"embedded", "", app, "this executable", true},
		{"explicit", explicit, app, explicit, true},
	} {
		files := os.DirFS(inside)
		if !tc.inside {
			files = nil
		}
		b, err := load(testVersion, tc.dir, files, tc.executable)
		if err != nil || b.Source != tc.source {
			t.Errorf("%s: %+v, %v", tc.name, b, err)
		}
	}
	// A bad explicit directory is an error, not a reason to use another bundle.
	if _, err := load(testVersion, t.TempDir(), os.DirFS(inside), app); !errors.Is(err, ErrMissing) {
		t.Errorf("empty explicit directory: %v", err)
	}
	if _, err := load(testVersion, "relative", os.DirFS(inside), app); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("relative explicit directory: %v", err)
	}
}
