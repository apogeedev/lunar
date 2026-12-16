package profile

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/apogeedev/bdd"
	"github.com/apogeedev/lunar/internal/board"
)

// TestMain also serves as the other process of the tests below.
func TestMain(m *testing.M) {
	if mode := os.Getenv("PROFILE_TEST_HELPER"); mode != "" {
		if err := helper(mode, os.Getenv("PROFILE_TEST_ROOT")); err != nil {
			fmt.Println("error", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// helper takes root, says "held <pid of its child, if any>" and keeps it until
// stdin ends. Mode "bdd" instead adds a card as an ordinary bdd client.
func helper(mode, root string) error {
	var err error
	child := 0
	switch mode {
	case "desktop":
		_, err = AcquireDesktop(root)
	case "cli":
		_, err = AcquireCLI(root)
	case "desktop-with-child":
		if _, err = AcquireDesktop(root); err == nil {
			cmd := exec.Command("sleep", "60")
			err = cmd.Start()
			if err == nil {
				child = cmd.Process.Pid
			}
		}
	case "bdd":
		ctx := context.Background()
		db, err := bdd.Open(ctx, bdd.OpenOptions{Path: filepath.Join(root, ".bdd", "bdd.sqlite")})
		if err != nil {
			return err
		}
		defer db.Close()
		_, err = db.CreateCard(ctx, bdd.CreateCard{Title: "from bdd", Type: bdd.CardTypeTask, CreatedBy: "test"})
		return err
	}
	if errors.Is(err, ErrInUse) {
		fmt.Println("busy")
		return nil
	}
	if err != nil {
		return err
	}
	fmt.Println("held", child)
	// Nothing refers to the lock any more, which must not release it.
	runtime.GC()
	_, err = io.Copy(io.Discard, os.Stdin)
	return err
}

func helperCommand(mode, root string) *exec.Cmd {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "PROFILE_TEST_HELPER="+mode, "PROFILE_TEST_ROOT="+root)
	return cmd
}

// other is another process that holds a root.
type other struct {
	cmd   *exec.Cmd
	stdin io.Closer
	child int
}

// start runs a helper and reports whether it got root.
func start(t *testing.T, mode, root string) (*other, bool) {
	t.Helper()
	cmd := helperCommand(mode, root)
	stdin, err := cmd.StdinPipe()
	must(t, err)
	stdout, err := cmd.StdoutPipe()
	must(t, err)
	must(t, cmd.Start())
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	line = strings.TrimSpace(line)
	if line == "busy" {
		return nil, false
	}
	pid, ok := strings.CutPrefix(line, "held ")
	if !ok {
		t.Fatalf("%s helper said %q", mode, line)
	}
	child, err := strconv.Atoi(pid)
	must(t, err)
	return &other{cmd, stdin, child}, true
}

func newRoot(t *testing.T, v Variant) string {
	t.Helper()
	base := filepath.Join(t.TempDir(), "Application Support")
	must(t, os.Mkdir(base, 0o700))
	root, err := RootIn(base, v)
	must(t, err)
	return root
}

func TestExclusionBetweenProcesses(t *testing.T) {
	for _, tc := range []struct {
		first, second string
		together      bool
	}{
		{"desktop", "desktop", false},
		{"desktop", "cli", false},
		{"cli", "desktop", false},
		{"cli", "cli", true},
	} {
		t.Run(tc.first+" then "+tc.second, func(t *testing.T) {
			root := newRoot(t, Production)
			first, ok := start(t, tc.first, root)
			if !ok {
				t.Fatal("a free root is busy")
			}
			if _, ok := start(t, tc.second, root); ok != tc.together {
				t.Fatalf("second process got the root: %v, want %v", ok, tc.together)
			}
			if tc.together {
				return
			}
			must(t, first.stdin.Close())
			must(t, first.cmd.Wait())
			if _, ok := start(t, tc.second, root); !ok {
				t.Fatal("root is still busy after its holder ended")
			}
		})
	}
}

func TestIndependentRoots(t *testing.T) {
	base := t.TempDir()
	for _, v := range []Variant{Production, Development} {
		root, err := RootIn(base, v)
		must(t, err)
		if _, ok := start(t, "desktop", root); !ok {
			t.Errorf("variant %d is blocked by the other", v)
		}
	}
	if _, ok := start(t, "desktop", filepath.Join(t.TempDir(), "fixture")); !ok {
		t.Error("a fixture root is blocked by the app's")
	}
}

// The children of an app that crashed, such as tmux servers, must not keep the
// root locked.
func TestCrashWithLiveChild(t *testing.T) {
	root := newRoot(t, Production)
	first, ok := start(t, "desktop-with-child", root)
	if !ok {
		t.Fatal("a free root is busy")
	}
	defer syscall.Kill(first.child, syscall.SIGKILL)
	must(t, first.cmd.Process.Kill())
	first.cmd.Wait()
	must(t, syscall.Kill(first.child, 0))
	lock, err := AcquireDesktop(root)
	must(t, err)
	must(t, lock.Close())
}

func TestCloseReleasesDespiteCopiedDescriptor(t *testing.T) {
	root := newRoot(t, Production)
	lock, err := AcquireDesktop(root)
	must(t, err)
	dup, err := syscall.Dup(lock.fd)
	must(t, err)
	defer syscall.Close(dup)
	must(t, lock.Close())
	again, err := AcquireDesktop(root)
	must(t, err)
	// A second Close must not close a descriptor that reuses the number.
	must(t, lock.Close())
	if _, ok := start(t, "cli", root); ok {
		t.Error("closing the old lock again released the new one")
	}
	must(t, again.Close())
}

func TestAliasesShareTheLock(t *testing.T) {
	root := newRoot(t, Production)
	lock, err := AcquireDesktop(root)
	must(t, err)
	defer lock.Close()
	alias := filepath.Join(t.TempDir(), "alias")
	must(t, os.Symlink(root, alias))
	for _, path := range []string{alias, root + "/../default/"} {
		for _, mode := range []string{"desktop", "cli"} {
			if _, ok := start(t, mode, path); ok {
				t.Errorf("%s got the root through %q", mode, path)
			}
		}
	}
}

func TestStoresAndBddWorkUnderTheLock(t *testing.T) {
	root := newRoot(t, Production)
	lock, err := AcquireDesktop(root)
	must(t, err)
	defer lock.Close()
	store, err := board.Open(t.Context(), root)
	must(t, err)
	defer store.Close()
	for _, path := range []string{".bdd/bdd.sqlite", "board/db.sqlite"} {
		if _, err := os.Stat(filepath.Join(root, path)); err != nil {
			t.Error(err)
		}
	}
	if out, err := helperCommand("bdd", root).CombinedOutput(); err != nil {
		t.Errorf("bdd client: %v: %s", err, out)
	}
	_, err = store.CreateCard(t.Context(), "", "from the app", "")
	must(t, err)
}

func TestCreatedPrivate(t *testing.T) {
	root := newRoot(t, Production)
	lock, err := AcquireDesktop(root)
	must(t, err)
	must(t, lock.Close())
	for path, want := range map[string]fs.FileMode{
		filepath.Dir(filepath.Dir(root)): 0o700,
		filepath.Dir(root):               0o700,
		root:                             0o700,
		filepath.Join(root, LockName):    0o600,
	} {
		info, err := os.Stat(path)
		must(t, err)
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s has mode %04o, want %04o", path, got, want)
		}
	}
}

func TestRefusesOpenRootForDesktopOnly(t *testing.T) {
	root := t.TempDir()
	must(t, os.Chmod(root, 0o755))
	if _, err := AcquireDesktop(root); !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), root) {
		t.Errorf("desktop: %v", err)
	}
	if got := entries(t, root); len(got) != 0 {
		t.Errorf("the refused root now has %q", got)
	}
	lock, err := AcquireCLI(root)
	must(t, err)
	must(t, lock.Close())
}

func TestFailedAcquire(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	must(t, os.WriteFile(file, nil, 0o600))
	dangling := filepath.Join(dir, "dangling")
	must(t, os.Symlink(filepath.Join(dir, "missing"), dangling))
	lockLink, lockDir, lockFIFO := filepath.Join(dir, "link"), filepath.Join(dir, "dir"), filepath.Join(dir, "fifo")
	for _, root := range []string{lockLink, lockDir, lockFIFO} {
		must(t, os.Mkdir(root, 0o700))
	}
	must(t, os.Symlink(file, filepath.Join(lockLink, LockName)))
	must(t, os.Mkdir(filepath.Join(lockDir, LockName), 0o700))
	must(t, syscall.Mkfifo(filepath.Join(lockFIFO, LockName), 0o600))
	before := len(entries(t, dir))
	for _, root := range []string{"", "relative", filepath.Join(dir, "what?"), file, filepath.Join(file, "below"),
		dangling, lockLink, lockDir, lockFIFO} {
		for name, acquire := range map[string]func(string) (*Lock, error){"desktop": AcquireDesktop, "cli": AcquireCLI} {
			if lock, err := acquire(root); err == nil || lock != nil || errors.Is(err, ErrInUse) {
				t.Errorf("%s %q: %v, %v", name, root, lock, err)
			}
		}
	}
	if got := entries(t, dir); len(got) != before {
		t.Errorf("refused roots left %q", got)
	}
}

func TestUnwritableParentAndLockFile(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores permissions")
	}
	base := t.TempDir()
	must(t, os.Chmod(base, 0o500))
	t.Cleanup(func() { os.Chmod(base, 0o700) })
	root, err := RootIn(base, Production)
	must(t, err)
	if _, err := AcquireDesktop(root); !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), base) {
		t.Errorf("unwritable parent: %v", err)
	}
	locked := t.TempDir()
	must(t, os.Chmod(locked, 0o700))
	must(t, os.WriteFile(filepath.Join(locked, LockName), nil, 0o400))
	if _, err := AcquireDesktop(locked); !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), LockName) {
		t.Errorf("unwritable lock file: %v", err)
	}
}
