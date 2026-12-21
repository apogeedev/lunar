package board

import (
	"database/sql"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func openStore(t *testing.T, root string) *Store {
	t.Helper()
	s, err := Open(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestRemoteTargets(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, t.TempDir())

	a, err := s.AddRemoteTarget(ctx, "  lab-box\t", "/srv/app/")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(a.ID), "t") || !strings.HasPrefix(string(a.Machine), "m") || a.Path != "/srv/app" || a.Original != "/srv/app/" || a.Label != "app" {
		t.Errorf("target is %+v", a)
	}
	// Another directory of the same destination is the same machine.
	b, err := s.AddRemoteTarget(ctx, "lab-box", "/home/dev/./work//repo")
	if err != nil {
		t.Fatal(err)
	}
	if b.Machine != a.Machine || b.ID == a.ID || b.Path != "/home/dev/work/repo" {
		t.Errorf("second target is %+v", b)
	}
	// A spelling of a registered directory returns it as it was.
	dup, err := s.AddRemoteTarget(ctx, "lab-box", "/srv//app")
	if err != nil || dup != a {
		t.Errorf("duplicate is %+v, %v; want %+v", dup, err, a)
	}
	// The same path on another destination is another target.
	other, err := s.AddRemoteTarget(ctx, "dev@lab-box.example", "/srv/app")
	if err != nil || other.Machine == a.Machine || other.ID == a.ID {
		t.Errorf("other machine's target is %+v, %v", other, err)
	}

	machines, err := s.RemoteMachines(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(machines) != 2 || machines[0].Destination != "lab-box" || machines[0].Label != "lab-box" ||
		!slices.Equal(machines[0].Targets, []RemoteTarget{a, b}) || machines[1].Destination != "dev@lab-box.example" {
		t.Fatalf("machines are %+v", machines)
	}

	// Display text changes nothing else.
	if err := s.SetRemoteMachineLabel(ctx, a.Machine, " Build server "); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRemoteTargetLabel(ctx, a.ID, "API"); err != nil {
		t.Fatal(err)
	}
	got, m, err := s.RemoteTarget(ctx, a.ID)
	if err != nil || got.ID != a.ID || got.Path != a.Path || got.Label != "API" || m.ID != a.Machine || m.Label != "Build server" || m.Destination != "lab-box" {
		t.Errorf("relabelled: %+v %+v %v", got, m, err)
	}
	if err := s.SetRemoteTargetLabel(ctx, a.ID, ""); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := s.RemoteTarget(ctx, a.ID); got.Label != "app" {
		t.Errorf("cleared label shows %q", got.Label)
	}
	if err := s.SetRemoteMachineLabel(ctx, "m-unknown", "x"); !errors.Is(err, ErrMachineNotFound) {
		t.Errorf("label of unknown machine: %v", err)
	}
	if err := s.SetRemoteTargetLabel(ctx, a.ID, "bad\nlabel"); !errors.Is(err, ErrInvalid) {
		t.Errorf("label with a newline: %v", err)
	}

	installation, err := s.Installation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	launch, err := s.PrepareRemoteLaunch(ctx, b.ID)
	want := RemoteLaunch{Installation: installation, Machine: a.Machine, Destination: "lab-box", Target: b.ID,
		Label: "repo", Dir: "/home/dev/work/repo", PermissionMode: ModeAuto}
	if err != nil || launch != want {
		t.Errorf("launch is %+v, %v; want %+v", launch, err, want)
	}
}

func TestRemoteRemovalKeepsHistory(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, t.TempDir())
	a, err := s.AddRemoteTarget(ctx, "lab", "/srv/a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.AddRemoteTarget(ctx, "lab", "/srv/b")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetRemoteTargetLabel(ctx, a.ID, "Alpha"); err != nil {
		t.Fatal(err)
	}

	if err := s.RemoveRemoteTarget(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveRemoteTarget(ctx, a.ID); err != nil {
		t.Errorf("removing again: %v", err)
	}
	machines, _ := s.RemoteMachines(ctx)
	if len(machines) != 1 || len(machines[0].Targets) != 1 || machines[0].Targets[0].ID != b.ID {
		t.Errorf("after removal: %+v", machines)
	}
	// History can still name it, but nothing launches there.
	got, _, err := s.RemoteTarget(ctx, a.ID)
	if err != nil || !got.Removed || got.Label != "Alpha" || got.Path != "/srv/a" {
		t.Errorf("removed target reads as %+v, %v", got, err)
	}
	if _, err := s.PrepareRemoteLaunch(ctx, a.ID); !errors.Is(err, ErrTargetNotFound) {
		t.Errorf("launch in removed target: %v", err)
	}
	// Adding it again brings back the same identity.
	again, err := s.AddRemoteTarget(ctx, "lab", "/srv/a/")
	if err != nil || again.ID != a.ID || again.Removed || again.Label != "Alpha" {
		t.Errorf("re-added: %+v, %v", again, err)
	}

	if err := s.RemoveRemoteMachine(ctx, a.Machine); err != nil {
		t.Fatal(err)
	}
	if machines, _ := s.RemoteMachines(ctx); len(machines) != 0 {
		t.Errorf("after machine removal: %+v", machines)
	}
	for _, id := range []TargetID{a.ID, b.ID} {
		got, m, err := s.RemoteTarget(ctx, id)
		if err != nil || !got.Removed || !m.Removed || m.Destination != "lab" {
			t.Errorf("target of removed machine: %+v %+v %v", got, m, err)
		}
		if _, err := s.PrepareRemoteLaunch(ctx, id); !errors.Is(err, ErrTargetNotFound) {
			t.Errorf("launch on removed machine: %v", err)
		}
	}
	// One directory brings the machine back, the other stays removed.
	back, err := s.AddRemoteTarget(ctx, "lab", "/srv/b")
	if err != nil || back.ID != b.ID || back.Machine != a.Machine || back.Removed {
		t.Errorf("machine back: %+v, %v", back, err)
	}
	machines, _ = s.RemoteMachines(ctx)
	if len(machines) != 1 || len(machines[0].Targets) != 1 || machines[0].Targets[0].ID != b.ID {
		t.Errorf("after return: %+v", machines)
	}
	if _, _, err := s.RemoteTarget(ctx, "t-unknown"); !errors.Is(err, ErrTargetNotFound) {
		t.Errorf("unknown target: %v", err)
	}
}

func TestRemoteInputIsChecked(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, t.TempDir())
	for _, dest := range []string{"", "   ", "-oProxyCommand=x", "two words", "host\x00", "a\nb", strings.Repeat("h", MaxDestination+1), "\xff"} {
		if _, err := s.AddRemoteTarget(ctx, dest, "/srv"); !errors.Is(err, ErrInvalid) {
			t.Errorf("destination %q: %v", dest, err)
		}
	}
	for _, dir := range []string{"", "relative/dir", "~/work", "/srv/../etc", "/srv/..", "/a\nb", "/a\x00", "\xff"} {
		if _, err := s.AddRemoteTarget(ctx, "lab", dir); !errors.Is(err, ErrInvalid) {
			t.Errorf("directory %q: %v", dir, err)
		}
	}
	if machines, _ := s.RemoteMachines(ctx); len(machines) != 0 {
		t.Errorf("refused input registered %+v", machines)
	}
}

// A destination that carries a password is refused before anything is
// written, and the error does not repeat it, as the destination is copied
// with a profile.
func TestRemoteDestinationRefusesCredentials(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, t.TempDir())
	const secret = "synthetic-secret"
	uri := (&url.URL{Scheme: "ssh", User: url.UserPassword("dev", secret), Host: "lab.example"}).String()
	for _, dest := range []string{
		uri,
		"ssh://dev:" + secret + "@lab.example:2222",
		"dev:" + secret + "@lab.example",
		"ssh://dev%3A" + secret + "@lab.example",
		"dev:" + secret + "@other@lab.example",
	} {
		_, err := s.AddRemoteTarget(ctx, dest, "/srv")
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("credential-bearing destination accepted: %v", err)
		} else if strings.Contains(err.Error(), secret) {
			t.Errorf("error repeats the credential: %v", err)
		}
	}
	if machines, _ := s.RemoteMachines(ctx); len(machines) != 0 {
		t.Fatalf("refused input registered %d machines", len(machines))
	}
	var targets int
	if err := s.catalog.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM remote_machines) + (SELECT count(*) FROM remote_targets)`).Scan(&targets); err != nil || targets != 0 {
		t.Fatalf("refused input left %d rows, %v", targets, err)
	}

	// The supported forms still register.
	for _, dest := range []string{"lab", "dev@lab.example", "ssh://lab.example", "ssh://dev@lab.example:2222", "ssh://dev@lab.example/", "dev@2001:db8::1", "2001:db8::2", "dev_1@10.0.0.2", "lab-01.internal"} {
		got, err := s.AddRemoteTarget(ctx, dest, "/srv")
		if err != nil {
			t.Errorf("%q: %v", dest, err)
			continue
		}
		launch, err := s.PrepareRemoteLaunch(ctx, got.ID)
		if err != nil || launch.Destination != dest {
			t.Errorf("%q launches as %+v, %v", dest, launch, err)
		}
	}
}

// unsupportedDestinations are forms ssh does not take as one destination. An
// IPv6 address is taken only in the plain form: OpenSSH refuses one in an
// ssh:// URI, bracketed or not.
var unsupportedDestinations = []string{
	"lab:22", "ssh://lab:", "ssh://lab:0", "ssh://lab:70000", "ssh://lab/path", "ssh://lab?x=1", "http://lab", "@lab", "dev@", "ssh://[lab]:22", "dev@-lab", "dev%@lab",
	"ssh://dev@[2001:db8::1]:22", "ssh://[2001:db8::1]", "ssh://[2001:db8::1]:", "ssh://dev@[2001:db8::1]", "ssh://[2001:db8::1]/",
	"ssh://dev@2001:db8::1", "ssh://2001:db8::1", "ssh://[2001:db8::1",
}

// An unsupported destination is refused before anything is written, so no
// target is stored that ssh would not launch.
func TestRemoteDestinationRefusesUnsupportedForms(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, t.TempDir())
	for _, dest := range unsupportedDestinations {
		if _, err := s.AddRemoteTarget(ctx, dest, "/srv"); !errors.Is(err, ErrInvalid) {
			t.Errorf("destination %q: %v", dest, err)
		}
	}
	var rows int
	if err := s.catalog.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM remote_machines) + (SELECT count(*) FROM remote_targets)`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("refused input left %d rows, %v", rows, err)
	}
	// Plain IPv6 and host name URIs still register and launch unchanged.
	for _, dest := range []string{"dev@2001:db8::1", "2001:db8::1", "ssh://dev@lab.example:22", "ssh://lab.example"} {
		got, err := s.AddRemoteTarget(ctx, dest, "/srv")
		if err != nil {
			t.Errorf("%q: %v", dest, err)
			continue
		}
		if launch, err := s.PrepareRemoteLaunch(ctx, got.ID); err != nil || launch.Destination != dest {
			t.Errorf("%q launches as %+v, %v", dest, launch, err)
		}
	}
}

// Where an OpenSSH client is installed, its own parser agrees with
// CanonicalDestination. ssh -G only prints the configuration it would use, and
// -F /dev/null keeps the user's configuration out: nothing connects.
func TestRemoteDestinationsAgreeWithOpenSSH(t *testing.T) {
	ssh, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh client")
	}
	accepted := []string{"lab", "dev@lab.example", "ssh://lab.example", "ssh://dev@lab.example:2222", "ssh://dev@lab.example/", "dev@2001:db8::1", "2001:db8::2", "dev_1@10.0.0.2"}
	for _, dest := range append(accepted, unsupportedDestinations...) {
		_, ourErr := CanonicalDestination(dest)
		cmd := exec.CommandContext(t.Context(), ssh, "-G", "-F", "/dev/null", "--", dest)
		cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
		sshErr := cmd.Run()
		// ssh may accept more than Lunar stores, never less.
		if ourErr == nil && sshErr != nil {
			t.Errorf("%q is stored, but ssh refuses it: %v", dest, sshErr)
		}
	}
}

// Remote paths are text: one that does not exist here registers, and one that
// does is not looked at, so no local state can make it differ.
func TestRemotePathsAreNotLookedAtLocally(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, t.TempDir())
	local := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(local, link); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"/no/such/directory/here", link} {
		got, err := s.AddRemoteTarget(ctx, "lab", dir)
		if err != nil || got.Path != dir {
			t.Errorf("%q registered as %+v, %v", dir, got, err)
		}
		if launch, err := s.PrepareRemoteLaunch(ctx, got.ID); err != nil || launch.Dir != dir {
			t.Errorf("%q launches as %+v, %v", dir, launch, err)
		}
	}
	// Remote targets are not local folders.
	if settings, err := s.Settings(ctx); err != nil || len(settings.Folders) != 0 {
		t.Errorf("settings list %+v, %v", settings.Folders, err)
	}
}

// Two profiles, or two command line roots, with the same alias and directory
// share no identity.
func TestRemoteIdentityIsPerRoot(t *testing.T) {
	ctx := t.Context()
	var launches []RemoteLaunch
	for range 2 {
		s := openStore(t, t.TempDir())
		target, err := s.AddRemoteTarget(ctx, "lab", "/srv/app")
		if err != nil {
			t.Fatal(err)
		}
		launch, err := s.PrepareRemoteLaunch(ctx, target.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(launch.Installation), "i") || len(launch.Installation) != 33 {
			t.Errorf("installation %q", launch.Installation)
		}
		launches = append(launches, launch)
	}
	a, b := launches[0], launches[1]
	if a.Installation == b.Installation || a.Machine == b.Machine || a.Target == b.Target {
		t.Errorf("roots share an identity: %+v %+v", a, b)
	}
	if a.Destination != b.Destination || a.Dir != b.Dir {
		t.Errorf("same input differs: %+v %+v", a, b)
	}
}

// The installation stays as it is, whatever happens to the root's name, place
// or settings.
func TestInstallationPersists(t *testing.T) {
	ctx := t.Context()
	base := t.TempDir()
	root := filepath.Join(base, "Profile A")
	s, err := Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.Installation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetPermissionMode(ctx, ModeYOLO); err != nil {
		t.Fatal(err)
	}
	s.Close()
	moved := filepath.Join(base, "Renamed profile")
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	s = openStore(t, moved)
	if again, err := s.Installation(ctx); err != nil || again != first {
		t.Errorf("installation %q after a move, was %q, %v", again, first, err)
	}
	settings, err := s.Settings(ctx)
	if err != nil || string(first) == settings.Instance {
		t.Errorf("installation %q is the instance %q, %v", first, settings.Instance, err)
	}
}

// A board created before remote targets opens with its folders, their IDs and
// its instance unchanged, and later folders continue the numbering.
func TestOlderBoardUpgrades(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, "board", "db.sqlite")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path}).String())
	if err != nil {
		t.Fatal(err)
	}
	// The catalog as the previous build made it, with folder 2 removed.
	_, err = db.Exec(`CREATE TABLE projects(slug TEXT PRIMARY KEY, label TEXT NOT NULL, hint TEXT NOT NULL DEFAULT '',
		color TEXT NOT NULL, ordering INTEGER NOT NULL DEFAULT 0, hidden INTEGER NOT NULL DEFAULT 0,
		created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP);
	CREATE TABLE folders(id INTEGER PRIMARY KEY AUTOINCREMENT, path TEXT NOT NULL UNIQUE);
	CREATE TABLE settings(key TEXT PRIMARY KEY, value TEXT NOT NULL);
	INSERT INTO settings VALUES ('instance', 'old-instance'), ('permission_mode', 'yolo');
	INSERT INTO folders(path) VALUES ('/gone/one'), ('/gone/two'), ('/gone/three');
	DELETE FROM folders WHERE id = 2`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	s := openStore(t, root)
	settings, err := s.Settings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, f := range settings.Folders {
		ids = append(ids, f.ID)
	}
	if !slices.Equal(ids, []int64{1, 3}) || settings.Instance != "old-instance" || settings.PermissionMode != ModeYOLO {
		t.Errorf("settings after upgrade: %+v", settings)
	}
	if id, err := s.Installation(ctx); err != nil || id == "" {
		t.Errorf("installation %q, %v", id, err)
	}
	if machines, err := s.RemoteMachines(ctx); err != nil || machines == nil || len(machines) != 0 {
		t.Errorf("machines %+v, %v", machines, err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	folder, err := s.AddFolder(ctx, dir)
	if err != nil || folder.ID != 4 {
		t.Errorf("new folder %+v, %v", folder, err)
	}
	// A remote target takes no folder ID, and DataFolder still launches in the root.
	if _, err := s.AddRemoteTarget(ctx, "lab", "/srv"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PrepareLaunch(ctx, DataFolder); err != nil {
		t.Errorf("data folder: %v", err)
	}
	if next, err := s.AddFolder(ctx, root); err != nil || next.ID != 5 {
		t.Errorf("folder after a remote target: %+v, %v", next, err)
	}
}

func TestAddRemoteMachine(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, t.TempDir())
	if _, err := s.MachineByDestination(ctx, "lab"); !errors.Is(err, ErrMachineNotFound) {
		t.Errorf("unknown machine: %v", err)
	}
	id, err := NewMachineID()
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.AddRemoteMachine(ctx, id, " lab "); err != nil {
			t.Fatal(err)
		}
	}
	// A directory joins the machine, and keeps the text it was named with.
	a, err := s.AddRemoteTargetAs(ctx, "lab", "/home/me/app", "~/app")
	if err != nil || a.Machine != id || a.Path != "/home/me/app" || a.Original != "~/app" {
		t.Fatalf("target %+v, %v", a, err)
	}
	other, _ := NewMachineID()
	if err := s.AddRemoteMachine(ctx, other, "lab"); !errors.Is(err, ErrMachineExists) {
		t.Errorf("a second ID for one destination: %v", err)
	}
	if err := s.AddRemoteMachine(ctx, "", "elsewhere"); !errors.Is(err, ErrInvalid) {
		t.Errorf("no ID: %v", err)
	}
	// A removed machine returns under its ID, without its directories.
	if err := s.RemoveRemoteMachine(ctx, id); err != nil {
		t.Fatal(err)
	}
	if m, err := s.MachineByDestination(ctx, "lab"); err != nil || !m.Removed || m.ID != id {
		t.Errorf("removed machine %+v, %v", m, err)
	}
	if err := s.AddRemoteMachine(ctx, id, "lab"); err != nil {
		t.Fatal(err)
	}
	all, err := s.RemoteMachines(ctx)
	if err != nil || len(all) != 1 || all[0].ID != id || len(all[0].Targets) != 0 {
		t.Errorf("machines %+v, %v", all, err)
	}
}
