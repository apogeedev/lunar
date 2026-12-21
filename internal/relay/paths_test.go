package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apogeedev/lunar/internal/remote"
)

func pathConn(t *testing.T) (*remote.Conn, string) {
	t.Helper()
	h, err := filepath.EvalSymlinks(home(t))
	must(t, err)
	l := layout(t, idA, h)
	running(t, Options{Layout: l, LiveWork: func() bool { return false }})
	c, err := dialSupervisor(l.Socket, os.Getuid())
	must(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := remote.Dial(ctx, c, remote.Config{Identity: idA})
	must(t, err)
	t.Cleanup(func() { conn.Close() })
	if !conn.Peer().Has(remote.CapabilityPaths) {
		t.Fatalf("capability not advertised: %v", conn.Peer().Capabilities)
	}
	return conn, h
}

func inspect(t *testing.T, c *remote.Conn, base, rel string) remote.PathInfo {
	t.Helper()
	info, err := remote.Inspect(context.Background(), c, remote.PathArgs{Base: base, Rel: rel})
	must(t, err)
	return info
}

func complete(t *testing.T, c *remote.Conn, base, rel string, limit int) remote.PathSuggestions {
	t.Helper()
	b, _ := json.Marshal(remote.PathArgs{Base: base, Rel: rel, Limit: limit})
	r, err := c.Call(context.Background(), remote.Call{Op: remote.OpPathComplete, Args: b})
	must(t, err)
	var s remote.PathSuggestions
	must(t, json.Unmarshal(r.Result, &s))
	return s
}

func TestPathInspect(t *testing.T) {
	c, h := pathConn(t)
	must(t, os.MkdirAll(filepath.Join(h, "proj one", "café 日本"), 0o755))
	must(t, os.WriteFile(filepath.Join(h, "file"), nil, 0o644))
	must(t, os.Symlink(filepath.Join(h, "proj one"), filepath.Join(h, "link")))
	must(t, os.Symlink(filepath.Join(h, "missing"), filepath.Join(h, "dangling")))
	must(t, os.Symlink("loop2", filepath.Join(h, "loop1")))
	must(t, os.Symlink("loop1", filepath.Join(h, "loop2")))
	must(t, os.Mkdir(filepath.Join(h, "locked"), 0o755))
	must(t, os.Mkdir(filepath.Join(h, "locked", "in"), 0o755))
	must(t, os.Chmod(filepath.Join(h, "locked"), 0))
	t.Cleanup(func() { os.Chmod(filepath.Join(h, "locked"), 0o755) })
	noList := filepath.Join(h, "nolist")
	must(t, os.Mkdir(noList, 0o755))
	must(t, os.Chmod(noList, 0o311))
	t.Cleanup(func() { os.Chmod(noList, 0o755) })

	cases := []struct {
		name, base, rel, state, canon string
	}{
		{"home", "~", "", remote.PathOK, h},
		{"spaces", "~", "proj one", remote.PathOK, filepath.Join(h, "proj one")},
		{"unicode", "~", "proj one/café 日本", remote.PathOK, filepath.Join(h, "proj one", "café 日本")},
		{"absolute", "/", strings.TrimPrefix(h, "/"), remote.PathOK, h},
		{"root", "/", "", remote.PathOK, "/"},
		{"symlink resolved", "~", "link", remote.PathOK, filepath.Join(h, "proj one")},
		{"dotdot after symlink", "~", "link/..", remote.PathOK, h},
		{"dotdot above", "~", "proj one/../proj one", remote.PathOK, filepath.Join(h, "proj one")},
		{"absent", "~", "nope", remote.PathAbsent, ""},
		{"dangling", "~", "dangling", remote.PathAbsent, ""},
		{"file", "~", "file", remote.PathNotDirectory, ""},
		{"through file", "~", "file/x", remote.PathNotDirectory, ""},
		{"locked", "~", "locked/in", remote.PathInaccessible, ""},
		{"cannot list", "~", "nolist", remote.PathInaccessible, ""},
		{"loop", "~", "loop1", remote.PathInvalid, ""},
		{"bad base", "$HOME", "", remote.PathInvalid, ""},
		{"nul", "~", "a\x00b", remote.PathInvalid, ""},
		{"absolute rel", "~", "/etc", remote.PathInvalid, ""},
		{"too long", "~", strings.Repeat("a", maxPathBytes+1), remote.PathInvalid, ""},
		{"no expansion", "~", "$HOME", remote.PathAbsent, ""},
		{"no glob", "~", "pro*", remote.PathAbsent, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if os.Getuid() == 0 && tc.state == remote.PathInaccessible {
				t.Skip("root ignores permissions")
			}
			info := inspect(t, c, tc.base, tc.rel)
			if info.State != tc.state || info.Canonical != tc.canon {
				t.Fatalf("got %+v, want %s %q", info, tc.state, tc.canon)
			}
		})
	}
}

func TestPathInspectSeesChangedDirectory(t *testing.T) {
	c, h := pathConn(t)
	d := filepath.Join(h, "work")
	must(t, os.Mkdir(d, 0o755))
	if s := inspect(t, c, "~", "work").State; s != remote.PathOK {
		t.Fatal(s)
	}
	must(t, os.Remove(d))
	if s := inspect(t, c, "~", "work").State; s != remote.PathAbsent {
		t.Fatalf("removed: %s", s)
	}
	must(t, os.WriteFile(d, nil, 0o644))
	if s := inspect(t, c, "~", "work").State; s != remote.PathNotDirectory {
		t.Fatalf("replaced by file: %s", s)
	}
	must(t, os.Remove(d))
	must(t, os.Symlink(filepath.Join(h, "other"), d))
	must(t, os.Mkdir(filepath.Join(h, "other"), 0o755))
	if info := inspect(t, c, "~", "work"); info.Canonical != filepath.Join(h, "other") {
		t.Fatalf("retargeted: %+v", info)
	}
}

func TestPathComplete(t *testing.T) {
	c, h := pathConn(t)
	for _, d := range []string{"proj one", "proj two", "Proj", "café", "cafe", ".hidden", ".git", "src/app", "src/api"} {
		must(t, os.MkdirAll(filepath.Join(h, d), 0o755))
	}
	must(t, os.WriteFile(filepath.Join(h, "proj file"), nil, 0o644))
	must(t, os.Symlink(filepath.Join(h, "src"), filepath.Join(h, "proj link")))
	must(t, os.Symlink(filepath.Join(h, "proj file"), filepath.Join(h, "proj filelink")))
	must(t, os.Symlink(filepath.Join(h, "gone"), filepath.Join(h, "proj dangling")))

	cases := []struct {
		name, base, rel string
		want            []string
	}{
		{"prefix with spaces", "~", "proj ", []string{"proj link", "proj one", "proj two"}},
		{"directories only", "~", "proj f", nil},
		{"case sensitive", "~", "P", []string{"Proj"}},
		{"unicode", "~", "caf", []string{"cafe", "café"}},
		{"hidden only when asked", "~", ".", []string{".git", ".hidden", ".local"}},
		{"nested", "~", "src/a", []string{"api", "app"}},
		{"trailing slash lists children", "~", "src/", []string{"api", "app"}},
		{"through symlink", "~", "proj link/ap", []string{"api", "app"}},
		{"absolute", "/", strings.TrimPrefix(h, "/") + "/src/ap", []string{"api", "app"}},
		{"absent parent", "~", "nope/x", nil},
		{"file parent", "~", "proj file/x", nil},
		{"bad rel", "~", "/etc/", nil},
		{"bad base", "x", "", nil},
		{"no glob", "~", "pr*", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := complete(t, c, tc.base, tc.rel, 0)
			if got.Names == nil {
				t.Fatal("names must be a list, not null")
			}
			if !slices.Equal(append([]string{}, got.Names...), append([]string{}, tc.want...)) && !(len(got.Names) == 0 && len(tc.want) == 0) {
				t.Fatalf("got %q, want %q", got.Names, tc.want)
			}
		})
	}
}

func TestPathCompleteIsBounded(t *testing.T) {
	c, h := pathConn(t)
	big := filepath.Join(h, "big")
	must(t, os.Mkdir(big, 0o755))
	for i := 0; i < 120; i++ {
		must(t, os.Mkdir(filepath.Join(big, "d"+string(rune('a'+i%26))+strings.Repeat("x", i/26)), 0o755))
	}
	if s := complete(t, c, "~", "big/", 0); len(s.Names) != defaultSuggestions || !s.Truncated {
		t.Fatalf("default: %d truncated=%v", len(s.Names), s.Truncated)
	}
	if s := complete(t, c, "~", "big/", 3); len(s.Names) != 3 || !s.Truncated {
		t.Fatalf("limit 3: %d", len(s.Names))
	}
	if s := complete(t, c, "~", "big/", 100000); len(s.Names) != maxSuggestions {
		t.Fatalf("cap: %d", len(s.Names))
	}
	if s := complete(t, c, "~", "big/dz", 0); len(s.Names) == 0 || s.Truncated {
		t.Fatalf("small result truncated: %+v", s)
	}
}

func TestPathCompleteInaccessible(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores permissions")
	}
	c, h := pathConn(t)
	must(t, os.MkdirAll(filepath.Join(h, "locked", "in"), 0o755))
	must(t, os.Chmod(filepath.Join(h, "locked"), 0))
	t.Cleanup(func() { os.Chmod(filepath.Join(h, "locked"), 0o755) })
	if s := complete(t, c, "~", "locked/", 0); len(s.Names) != 0 {
		t.Fatalf("listed an inaccessible directory: %v", s.Names)
	}
}

func TestPathOpsRejectBadArgs(t *testing.T) {
	c, _ := pathConn(t)
	for _, op := range []string{remote.OpPathInspect, remote.OpPathComplete} {
		_, err := c.Call(context.Background(), remote.Call{Op: op, Args: json.RawMessage(`[1]`)})
		re, ok := err.(*remote.Error)
		if !ok || re.Code != remote.CodeInvalidArgs || re.Outcome != remote.NotApplied {
			t.Fatalf("%s: %v", op, err)
		}
	}
}

func TestValidateDir(t *testing.T) {
	c, h := pathConn(t)
	must(t, os.Mkdir(filepath.Join(h, "ok"), 0o755))
	got, err := remote.ValidateDir(context.Background(), c, remote.PathArgs{Base: "~", Rel: "ok"})
	if err != nil || got != filepath.Join(h, "ok") {
		t.Fatalf("%q %v", got, err)
	}
	_, err = remote.ValidateDir(context.Background(), c, remote.PathArgs{Base: "~", Rel: "nope"})
	var pe *remote.PathError
	if !errorsAs(err, &pe) || pe.State != remote.PathAbsent {
		t.Fatalf("%v", err)
	}
}

func errorsAs(err error, target any) bool { return errors.As(err, target) }

// BenchmarkPathComplete measures one suggestion round trip over a real relay
// socket. See docs/SSH_RELAY_PROTOCOL.md, "Path operations".
func BenchmarkPathComplete(b *testing.B) {
	h, err := os.MkdirTemp("/tmp", "lrb")
	if err != nil {
		b.Fatal(err)
	}
	defer os.RemoveAll(h)
	h, _ = filepath.EvalSymlinks(h)
	for i := 0; i < 200; i++ {
		os.MkdirAll(filepath.Join(h, "projects", "app"+strings.Repeat("x", i%7)+string(rune('a'+i%26))), 0o755)
	}
	l, err := NewLayout(idA, h, "/tmp", os.Getuid())
	if err != nil {
		b.Fatal(err)
	}
	s, err := Start(Options{Layout: l, LiveWork: func() bool { return false }})
	if err != nil {
		b.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	defer func() { stop(); <-done }()
	c, err := dialSupervisor(l.Socket, os.Getuid())
	if err != nil {
		b.Fatal(err)
	}
	// LUNAR_BENCH_RTT injects a round-trip delay on the transport and
	// LUNAR_BENCH_DEBOUNCE a typing debounce; see the protocol doc.
	rtt, _ := time.ParseDuration(os.Getenv("LUNAR_BENCH_RTT"))
	debounce, _ := time.ParseDuration(os.Getenv("LUNAR_BENCH_DEBOUNCE"))
	var rw io.ReadWriteCloser = c
	if rtt > 0 {
		rw = &delayConn{ReadWriteCloser: c, oneWay: rtt / 2}
	}
	conn, err := remote.Dial(ctx, rw, remote.Config{Identity: idA})
	if err != nil {
		b.Fatal(err)
	}
	defer conn.Close()
	sg := &remote.Suggester{Caller: conn, Debounce: debounce}
	b.ResetTimer()
	var worst time.Duration
	late := 0
	for i := 0; i < b.N; i++ {
		t0 := time.Now()
		_, err := sg.Suggest(ctx, t0, remote.PathArgs{Base: "~", Rel: "projects/app"})
		if errors.Is(err, remote.ErrTooLate) {
			late++
		} else if err != nil {
			b.Fatal(err)
		}
		worst = max(worst, time.Since(t0))
	}
	b.ReportMetric(float64(worst.Microseconds()), "worst-us")
	b.ReportMetric(float64(late)/float64(b.N), "late-frac")
}

// delayConn delays every write, and every read that returned data, by oneWay,
// modelling a slow link under the existing connection without any SSH.
type delayConn struct {
	io.ReadWriteCloser
	oneWay time.Duration
}

func (d *delayConn) Write(p []byte) (int, error) {
	time.Sleep(d.oneWay)
	return d.ReadWriteCloser.Write(p)
}

func (d *delayConn) Read(p []byte) (int, error) {
	n, err := d.ReadWriteCloser.Read(p)
	if n > 0 {
		time.Sleep(d.oneWay)
	}
	return n, err
}

func TestPathInspectChecksSpellingAsTyped(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores permissions")
	}
	c, h := pathConn(t)
	ns := filepath.Join(h, "sub", "no-search")
	must(t, os.MkdirAll(ns, 0o755))
	must(t, os.MkdirAll(filepath.Join(h, "sub", "other", "deep"), 0o755))
	must(t, os.Chmod(ns, 0o600))
	t.Cleanup(func() { os.Chmod(ns, 0o755) })
	if got := inspect(t, c, "~", "sub/no-search/.."); got.State != remote.PathInaccessible {
		t.Fatalf("inspect through no-search dir: %+v", got)
	}
	if s := complete(t, c, "~", "sub/no-search/../o", 0); len(s.Names) != 0 {
		t.Fatalf("completion through no-search dir: %v", s.Names)
	}
	// Traversable spellings, including .. after a symlink, still resolve.
	must(t, os.Symlink(filepath.Join(h, "sub", "other", "deep"), filepath.Join(h, "lnk")))
	if got := inspect(t, c, "~", "lnk/.."); got.State != remote.PathOK || got.Canonical != filepath.Join(h, "sub", "other") {
		t.Fatalf("symlink then ..: %+v", got)
	}
	if s := complete(t, c, "~", "sub/other/../o", 0); len(s.Names) != 1 || s.Names[0] != "other" {
		t.Fatalf("traversable ..: %v", s.Names)
	}
}

func TestScanDirsStopsAtBudget(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < maxScan+300; i++ {
		must(t, os.WriteFile(filepath.Join(dir, "f"+strconv.Itoa(i)), nil, 0o644))
	}
	f, err := os.Open(dir)
	must(t, err)
	defer f.Close()
	names, scanned, truncated, err := scanDirs(context.Background(), f, dir, "")
	must(t, err)
	if scanned != maxScan || !truncated || len(names) != 0 {
		t.Fatalf("scanned %d truncated %v names %d, want exactly %d", scanned, truncated, len(names), maxScan)
	}
}

func TestPathInspectRefusesUnrepresentableCanonical(t *testing.T) {
	c, h := pathConn(t)
	raw := filepath.Join(h, "raw\xff")
	if err := os.Mkdir(raw, 0o755); err != nil {
		t.Skip("filesystem rejects invalid UTF-8 names")
	}
	must(t, os.Mkdir(filepath.Join(h, "raw\uFFFD"), 0o755))
	must(t, os.Symlink(raw, filepath.Join(h, "alias")))
	if got := inspect(t, c, "~", "alias"); got.State != remote.PathInvalid || got.Canonical != "" {
		t.Fatalf("alias to non-UTF-8 directory: %+v", got)
	}
}
