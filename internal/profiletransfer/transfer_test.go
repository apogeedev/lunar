package profiletransfer

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/apogeedev/bdd"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/desktopstate"
	"github.com/apogeedev/lunar/internal/profile"
	"github.com/apogeedev/lunar/internal/runs"
)

func TestTransferMemories(t *testing.T) {
	for _, tc := range []struct {
		name    string
		managed bool
	}{
		{name: "import"},
		{name: "export", managed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			source := fixture{desktop: tc.managed}.build(t)
			cardPath := filepath.Join(".bdd", "bdd.sqlite")
			db, err := bdd.Open(ctx, bdd.OpenOptions{Path: filepath.Join(source, cardPath)})
			must(t, err)
			want, err := db.CreateMemory(ctx, bdd.Remember{
				Key: "board/setup", Body: "Build the sample project.\nUse the test fixtures.", Actor: "test",
			})
			must(t, err)
			must(t, db.Close())

			var managed Managed
			if tc.managed {
				lock, err := profile.AcquireDesktop(source)
				must(t, err)
				defer lock.Close()
				managed = Managed{Root: source, Lock: lock}
			}
			verify := unchanged(t, source)
			dest := filepath.Join(filepath.Dir(source), "copy")
			var staged *Staged
			if tc.managed {
				staged, err = StageManaged(ctx, managed, dest)
			} else {
				staged, err = StageExternal(ctx, source, dest)
			}
			must(t, err)
			defer staged.Discard()
			must(t, staged.Publish())
			verify()

			copied, err := bdd.Open(ctx, bdd.OpenOptions{Path: filepath.Join(dest, cardPath), ReadOnly: true})
			must(t, err)
			defer copied.Close()
			got, err := copied.Memories(ctx, bdd.MemoryQuery{})
			must(t, err)
			if !slices.Equal(got, []bdd.Memory{*want}) {
				t.Errorf("copied memories = %+v, want %+v", got, *want)
			}
		})
	}
}

// sameContent compares the databases of two roots, but for what a transfer is
// meant to change.
func sameContent(t *testing.T, from, to string, desktop bool) {
	t.Helper()
	for _, d := range databases {
		if d.name == desktopDB.name && !desktop {
			continue
		}
		a, b := content(t, filepath.Join(append([]string{from}, d.rel...)...)), content(t, filepath.Join(append([]string{to}, d.rel...)...))
		if d.name == boardDB.name {
			a["settings"], b["settings"] = withoutInstance(a["settings"]), withoutInstance(b["settings"])
		}
		if d.name == runsDB.name {
			for _, m := range []map[string][]string{a, b} {
				m["runs"] = scrubbed(m["runs"])
			}
		}
		for table, rows := range a {
			if !slices.Equal(rows, b[table]) {
				t.Errorf("%s: table %s differs:\nsource %q\ncopy   %q", d.name, table, rows, b[table])
			}
		}
		for table := range b {
			if _, ok := a[table]; !ok {
				t.Errorf("%s: the copy has a table %s that the source lacks", d.name, table)
			}
		}
	}
}

func withoutInstance(rows []string) []string {
	var out []string
	for _, r := range rows {
		if !strings.Contains(r, "key=instance|") && !strings.Contains(r, "key=installation|") {
			out = append(out, r)
		}
	}
	return out
}

func scrubbed(rows []string) []string {
	var out []string
	for _, r := range rows {
		for _, field := range []string{"socket=", "server_pid=", "server_started=", "session_id=", "pane_id=", "pane_pid="} {
			i := strings.Index(r, "|"+field)
			if i < 0 {
				continue
			}
			end := strings.Index(r[i+1:], "|")
			if end < 0 {
				r = r[:i]
			} else {
				r = r[:i] + r[i+1+end:]
			}
		}
		out = append(out, r)
	}
	return out
}

func TestRoundTrip(t *testing.T) {
	for _, desktop := range []bool{true, false} {
		name := "without desktop state"
		if desktop {
			name = "with desktop state"
		}
		t.Run(name, func(t *testing.T) {
			source := fixture{desktop: desktop}.build(t)
			choices := board.Summarization{Codex: "disabled", Claude: "opencode", OpenCode: "claude", OpenCodeModel: "p/org/m"}
			src, err := board.Open(t.Context(), source)
			must(t, err)
			must(t, src.SetSummarization(t.Context(), choices, nil))
			must(t, src.Close())
			strewn := strew(t, source)
			verify := unchanged(t, source)
			staged, dest := stage(t, source)
			if _, err := os.Lstat(dest); err == nil {
				t.Fatal("the destination is visible before Publish")
			}
			must(t, staged.Publish())
			verify()

			// Exactly the allowlist, private.
			must(t, checkTree(dest))
			info, err := os.Stat(dest)
			must(t, err)
			if info.Mode().Perm() != 0o700 {
				t.Errorf("destination has mode %v", info.Mode())
			}
			filepath.WalkDir(dest, func(p string, d os.DirEntry, err error) error {
				for _, n := range strewn {
					if strings.HasSuffix(filepath.ToSlash(p), "/"+n) && !strings.HasPrefix(n, ".bdd/") || filepath.Base(p) == "profile.lock" {
						t.Errorf("%s was copied", p)
					}
				}
				return nil
			})
			sameContent(t, source, dest, desktop)

			sum := staged.Summary()
			if sum.Cards != 3 || sum.Runs != 2 || sum.Events != 6 || sum.Projects != 2 || sum.Folders != 1 || sum.DesktopData != desktop || sum.PermissionMode != "yolo" {
				t.Errorf("summary is %+v", sum)
			}

			// The copy opens with the real stores and keeps what mattered.
			ctx := t.Context()
			store, err := board.Open(ctx, dest)
			must(t, err)
			settings, err := store.Settings(ctx)
			must(t, err)
			if settings.Summarization != choices || settings.PermissionMode != board.ModeYOLO || len(settings.Folders) != 1 || !settings.Folders[0].Available {
				t.Errorf("settings are %+v", settings)
			}
			original, err := board.Open(ctx, source)
			must(t, err)
			was, err := original.Settings(ctx)
			must(t, err)
			wasInstallation, err := original.Installation(ctx)
			must(t, err)
			must(t, original.Close())
			if settings.Instance == "" || settings.Instance == was.Instance {
				t.Errorf("instance %q must differ from %q", settings.Instance, was.Instance)
			}
			// The remote targets come along, but not the namespace they ran in.
			installation, err := store.Installation(ctx)
			must(t, err)
			if installation == "" || installation == wasInstallation {
				t.Errorf("installation %q must differ from %q", installation, wasInstallation)
			}
			machines, err := store.RemoteMachines(ctx)
			must(t, err)
			if len(machines) != 1 || machines[0].Destination != "lab-box" || len(machines[0].Targets) != 1 || machines[0].Targets[0].Path != "/srv/work" {
				t.Errorf("remote machines are %+v", machines)
			}
			remote, err := store.PrepareRemoteLaunch(ctx, machines[0].Targets[0].ID)
			must(t, err)
			if remote.Installation != installation || remote.Dir != "/srv/work" {
				t.Errorf("remote launch is %+v", remote)
			}
			if !strings.Contains(strings.Join(content(t, filepath.Join(dest, "board", "db.sqlite"))["projects"], "\n"), "hidden=1") {
				t.Error("the hidden project is gone")
			}
			launch, err := store.PrepareLaunch(ctx, board.DataFolder)
			must(t, err)
			wantDir, _ := filepath.EvalSymlinks(dest)
			if launch.Dir != wantDir {
				t.Errorf("new launches go to %q, want %q", launch.Dir, wantDir)
			}
			must(t, store.Close())

			m, err := runs.Open(ctx, dest, runs.Options{})
			must(t, err)
			run, err := m.Run(ctx, "run-ended-1")
			must(t, err)
			if run.Cwd != source || run.State != runs.Ended || run.Socket != "" || run.RuntimeSession != "session-run-ended-1" {
				t.Errorf("run is %+v", run)
			}
			must(t, m.Close())

			if desktop {
				d, err := desktopstate.Open(ctx, dest)
				must(t, err)
				_, records, err := d.OpenPage(ctx)
				must(t, err)
				prefs, err := d.Notifications(ctx)
				must(t, err)
				if len(records) != 2 || !prefs.Input {
					t.Errorf("desktop state is %v %+v", records, prefs)
				}
				must(t, d.Close())
			}

			// Independent: the source can go.
			must(t, os.RemoveAll(source))
			store, err = board.Open(ctx, dest)
			must(t, err)
			must(t, store.Close())
			if err := staged.Publish(); !errors.Is(err, ErrClosed) {
				t.Errorf("second Publish: %v", err)
			}
			must(t, staged.Discard())
			if _, err := os.Stat(dest); err != nil {
				t.Error("Discard after Publish removed the copy")
			}
		})
	}
}

func TestRoundTripDropsSidebarRecoveryAndKeepsFallback(t *testing.T) {
	ctx := t.Context()
	source := (fixture{}).build(t)
	db, err := rawDB(filepath.Join(source, "runs", "db.sqlite"))
	must(t, err)
	_, err = db.Exec(`UPDATE runs SET interrupted = 1 WHERE id = 'run-ended-1';
		UPDATE runs SET recovery = 3, request_key = 'recovery-key', parent_run_id = 'run-ended-1',
			resume_kind = 'handoff', source_seq = 3,
			card_id = (SELECT card_id FROM runs WHERE id = 'run-ended-1')
			WHERE id = 'run-ended-2'`)
	must(t, err)
	must(t, db.Close())
	verify := unchanged(t, source)
	staged, dest := stage(t, source)
	must(t, staged.Publish())
	verify()
	copied, err := runs.Open(ctx, dest, runs.Options{})
	must(t, err)
	defer copied.Close()
	entries, err := copied.Interrupted(ctx)
	must(t, err)
	if len(entries) != 0 {
		t.Fatalf("copied interruptions: %+v", entries)
	}
	child, err := copied.Run(ctx, "run-ended-2")
	must(t, err)
	if child.Lineage == nil || !child.Lineage.AutomaticFallback || child.Lineage.ParentID != "run-ended-1" || child.Lineage.SourceSeq != 3 {
		t.Fatalf("copied lineage: %+v", child.Lineage)
	}
	key, err := copied.RequestKey(ctx, child.ID)
	must(t, err)
	if key != "" {
		t.Fatalf("copied recovery key %q", key)
	}
}
