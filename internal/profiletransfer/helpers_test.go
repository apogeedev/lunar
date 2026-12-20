package profiletransfer

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"

	"github.com/apogeedev/lunar/internal/board"
	"github.com/apogeedev/lunar/internal/desktopstate"
	"github.com/apogeedev/lunar/internal/profile"
	"github.com/apogeedev/lunar/internal/runs"
)

// TestMain also serves as the other processes of the tests.
func TestMain(m *testing.M) {
	if mode := os.Getenv("TRANSFER_HELPER"); mode != "" {
		if err := helper(mode, os.Getenv("TRANSFER_ROOT")); err != nil {
			fmt.Println("error", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func rawDB(path string, pragmas ...string) (*sql.DB, error) {
	q := url.Values{}
	for _, p := range pragmas {
		q.Add("_pragma", p)
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}
	return sql.Open("sqlite", dsn.String())
}

// helper acts as another Lunar process. It says "held" and then keeps what it
// has until stdin ends. Mode "wal" instead commits to a WAL and dies with it.
func helper(mode, root string) error {
	ctx := context.Background()
	switch mode {
	case "desktop", "cli":
		acquire := profile.AcquireDesktop
		if mode == "cli" {
			acquire = profile.AcquireCLI
		}
		if _, err := acquire(root); err != nil {
			return err
		}
	case "reader":
		// An open connection of a legacy command line, which holds file locks.
		db, err := rawDB(filepath.Join(root, "board", "db.sqlite"), "journal_mode(WAL)")
		if err != nil {
			return err
		}
		db.SetMaxOpenConns(1)
		rows, err := db.QueryContext(ctx, `SELECT slug FROM projects`)
		if err != nil {
			return err
		}
		defer rows.Close()
		rows.Next()
	case "wal", "cardwal":
		// Commits that no checkpoint has moved to the database, and no clean close.
		path, stmt := filepath.Join(root, "board", "db.sqlite"), `INSERT INTO projects(slug, label, color) VALUES ('walled', 'Only in the WAL', '#000000')`
		if mode == "cardwal" {
			path, stmt = filepath.Join(root, ".bdd", "bdd.sqlite"), `UPDATE cards SET title = title || ' (walled)'`
		}
		db, err := rawDB(path, "journal_mode(WAL)", "wal_autocheckpoint(0)")
		if err != nil {
			return err
		}
		db.SetMaxOpenConns(1)
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return err
		}
		fmt.Println("held")
		os.Exit(0)
	}
	fmt.Println("held")
	_, err := io.Copy(io.Discard, os.Stdin)
	return err
}

type other struct{ cmd *exec.Cmd }

func (o *other) stop() { o.cmd.Process.Kill(); o.cmd.Wait() }

// startOther runs a helper process and waits until it holds what it should.
func startOther(t *testing.T, mode, root string) *other {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "TRANSFER_HELPER="+mode, "TRANSFER_ROOT="+root)
	stdin, err := cmd.StdinPipe()
	must(t, err)
	stdout, err := cmd.StdoutPipe()
	must(t, err)
	must(t, cmd.Start())
	o := &other{cmd}
	t.Cleanup(o.stop)
	_ = stdin
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	if strings.TrimSpace(line) != "held" {
		t.Fatalf("%s helper said %q", mode, line)
	}
	if mode == "wal" || mode == "cardwal" {
		cmd.Wait()
	}
	return o
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// fixture makes a data root as the app would, with the options it needs.
type fixture struct {
	desktop bool
	// ran, if set, puts a run in this state in the store; ended ones are always there.
	state        string
	disconnected bool
}

// newRoot returns the path of a root that does not exist yet, below a
// directory with spaces and non-ASCII names.
func newRoot(t *testing.T) string {
	t.Helper()
	base := filepath.Join(t.TempDir(), "Application Support — Åpp", "プロファイル")
	must(t, os.MkdirAll(base, 0o700))
	return filepath.Join(base, "source")
}

func (f fixture) build(t *testing.T) string {
	t.Helper()
	root := newRoot(t)
	ctx := t.Context()
	must(t, os.Mkdir(root, 0o700))
	store, err := board.Open(ctx, root)
	must(t, err)
	_, err = store.CreateProject(ctx, "Alpha")
	must(t, err)
	hidden, err := store.CreateProject(ctx, "Beta ✓")
	must(t, err)
	var cards []string
	for _, c := range [][2]string{{"alpha", "First card ✓"}, {"", "Unassigned card"}, {hidden.Slug, "Hidden project card"}} {
		card, err := store.CreateCard(ctx, c[0], c[1], "details of "+c[1])
		must(t, err)
		cards = append(cards, card.ID)
	}
	must(t, store.RemoveProject(ctx, hidden.Slug))
	must(t, store.SetPermissionMode(ctx, board.ModeYOLO))
	repo := filepath.Join(t.TempDir(), "working repository")
	must(t, os.MkdirAll(repo, 0o700))
	must(t, os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main"), 0o600))
	_, err = store.AddFolder(ctx, repo)
	must(t, err)
	_, err = store.AddRemoteTarget(ctx, "lab-box", "/srv/work/")
	must(t, err)
	must(t, store.Close())

	m, err := runs.Open(ctx, root, runs.Options{})
	must(t, err)
	must(t, m.Close())
	db, err := rawDB(filepath.Join(root, "runs", "db.sqlite"))
	must(t, err)
	insert := func(id, card, state string, disconnected bool) {
		_, err := db.Exec(`INSERT INTO runs(id, card_id, cwd, runtime, model, effort, mode, state, end_reason, disconnected, socket,
			server_pid, server_started, session_id, pane_id, pane_pid, runtime_session, created_at, ended_at)
			VALUES (?, ?, ?, 'claude', 'm', 'e', 'auto', ?, 'exited', ?, '/tmp/old-socket', 42, 'started', '$1', '%1', 43, 'session-'||?, 1000, 2000)`,
			id, card, root, state, disconnected, id)
		must(t, err)
		for i := 1; i <= 3; i++ {
			_, err := db.Exec(`INSERT INTO events(run_id, seq, source_key, kind, payload, created_at) VALUES (?, ?, ?, 'message', '{"id":"x"}', 1)`,
				id, i, fmt.Sprint("k", i))
			must(t, err)
		}
		_, err = db.Exec(`INSERT INTO interactions(run_id, folder_id, accepted_seq) VALUES (?, -1, 2)`, id)
		must(t, err)
	}
	insert("run-ended-1", cards[0], "ended", false)
	insert("run-ended-2", cards[1], "ended", false)
	if f.state != "" {
		insert("run-live", cards[2], f.state, f.disconnected)
	}
	must(t, db.Close())

	if f.desktop {
		d, err := desktopstate.Open(ctx, root)
		must(t, err)
		page, _, err := d.OpenPage(ctx)
		must(t, err)
		must(t, d.Save(ctx, desktopstate.Change{Record: desktopstate.Record{Kind: desktopstate.Draft, ID: cards[0],
			Value: []byte(`{"text":"unsent draft ✓"}`)}, Page: page, Seq: 1}))
		must(t, d.Save(ctx, desktopstate.Change{Record: desktopstate.Record{Kind: desktopstate.Choices,
			Value: []byte(`{"folderId":1,"runtime":"claude","models":{}}`)}, Page: page, Seq: 2}))
		must(t, d.SetNotifications(ctx, desktopstate.Notifications{Input: true}))
		must(t, d.Close())
	}
	return root
}

// strew puts what a transfer must never copy into root.
func strew(t *testing.T, root string) []string {
	t.Helper()
	files := map[string]string{
		"hooks/pre-run.sh":            "#!/bin/sh\necho SECRETHOOK",
		"cache/blob":                  "SECRETCACHE",
		"runs/claims/claim-1":         "SECRETCLAIM",
		"runs/summaries.lock":         "",
		"runs/lock":                   "",
		"profile.lock":                "",
		"credentials.json":            `{"token":"SECRETTOKEN"}`,
		"keychain/login.keychain":     "SECRETKEY",
		"catalog.json":                "SECRETCATALOG",
		"notes.txt":                   "unrelated",
		".bdd/config.yaml":            "SECRETBDDCONFIG",
		"board/db.sqlite.bak":         "SECRETBAK",
		"desktop/window-state":        "SECRETWINDOW",
		"tmux-socket-dir/placeholder": "",
	}
	var names []string
	for name, content := range files {
		path := filepath.Join(root, name)
		must(t, os.MkdirAll(filepath.Dir(path), 0o700))
		must(t, os.WriteFile(path, []byte(content), 0o600))
		names = append(names, name)
	}
	return names
}

// treeState lists every entry below root with its identity and content.
func treeState(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		info, err := d.Info()
		if err != nil {
			return err
		}
		line := fmt.Sprintf("%s %v %d %d", rel, info.Mode(), info.Size(), info.ModTime().UnixNano())
		if info.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(b)
			line += " " + hex.EncodeToString(sum[:8])
		}
		out = append(out, line)
		return nil
	})
	must(t, err)
	return out
}

func unchanged(t *testing.T, root string) func() {
	t.Helper()
	before := treeState(t, root)
	return func() {
		t.Helper()
		if after := treeState(t, root); !slices.Equal(before, after) {
			t.Errorf("the source changed:\nbefore %q\nafter  %q", before, after)
		}
	}
}

// content dumps the rows of every table of a database, sorted.
func content(t *testing.T, path string) map[string][]string {
	t.Helper()
	db, err := rawDB(path)
	must(t, err)
	defer db.Close()
	rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\'`)
	must(t, err)
	var tables []string
	for rows.Next() {
		var n string
		must(t, rows.Scan(&n))
		tables = append(tables, n)
	}
	must(t, rows.Err())
	rows.Close()
	out := map[string][]string{}
	for _, table := range tables {
		rows, err := db.Query(`SELECT * FROM ` + table)
		must(t, err)
		cols, _ := rows.Columns()
		var lines []string
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			must(t, rows.Scan(ptrs...))
			parts := make([]string, len(cols))
			for i, v := range vals {
				parts[i] = fmt.Sprintf("%s=%v", cols[i], v)
			}
			lines = append(lines, strings.Join(parts, "|"))
		}
		must(t, rows.Err())
		rows.Close()
		sort.Strings(lines)
		out[table] = lines
	}
	return out
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	list, err := os.ReadDir(dir)
	must(t, err)
	var names []string
	for _, e := range list {
		names = append(names, e.Name())
	}
	return names
}

func stage(t *testing.T, source string) (*Staged, string) {
	t.Helper()
	dest := filepath.Join(filepath.Dir(source), "copy")
	s, err := StageExternal(t.Context(), source, dest)
	must(t, err)
	t.Cleanup(func() { s.Discard() })
	return s, dest
}

var _ = syscall.EINTR
