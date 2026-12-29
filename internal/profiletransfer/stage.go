package profiletransfer

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"golang.org/x/sys/unix"
)

// testHook, if set, runs between the steps of staging, with the name of the
// step that is next. A test uses it to cancel or to interfere.
var testHook func(step string)

func step(name string) {
	if testHook != nil {
		testHook(name)
	}
}

// CheckExternal reports, without writing anything, whether source is a Lunar
// data root that no Lunar process is using. It creates no lock file, so it is
// safe on a legacy command line folder. The answer can be out of date at once;
// StageExternal checks again while it holds the source.
func CheckExternal(ctx context.Context, source string) error {
	if err := check(ctx); err != nil {
		return err
	}
	src, err := openSource(source)
	if err != nil {
		return err
	}
	defer src.close()
	if _, err := src.checkShape(); err != nil {
		return err
	}
	return src.lockExternal()
}

// StageExternal copies the Lunar data root source, which no Lunar process may be
// using, into a staging directory beside dest. Nothing is visible at dest until
// Publish. The source is only read, and this process must not have its databases
// open: a SQLite connection of its own would lose its locks.
func StageExternal(ctx context.Context, source, dest string) (*Staged, error) {
	if err := check(ctx); err != nil {
		return nil, err
	}
	src, err := openSource(source)
	if err != nil {
		return nil, err
	}
	defer src.close()
	return stageFrom(ctx, src, dest, src.lockExternal, true)
}

// StageManaged copies a source of the running app that its coordinator has
// quiesced and locked. The coordinator must keep it so until this returns.
func StageManaged(ctx context.Context, source Managed, dest string) (*Staged, error) {
	if err := check(ctx); err != nil {
		return nil, err
	}
	src, err := openSource(source.Root)
	if err != nil {
		return nil, err
	}
	defer src.close()
	return stageFrom(ctx, src, dest, func() error { return src.verifyManaged(source.Lock) }, false)
}

// stageFrom does the work of both. exclude takes the source; external says
// whether its files are copied aside before SQLite reads them.
func stageFrom(ctx context.Context, src *source, dest string, exclude func() error, external bool) (staged *Staged, err error) {
	desktop, err := src.checkShape()
	if err != nil {
		return nil, err
	}
	// Every refusal that needs no staging comes first: a rejected request
	// must leave the source, and the folders beside it, as they were.
	dest, err = resolveDest(dest)
	if err != nil {
		return nil, err
	}
	if err := overlap(src.root, dest); err != nil {
		return nil, err
	}
	st, dest, err := newStaging(dest)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, st.remove())
		} else if rerr := removeOwned(st.scratch, st.scratID); rerr != nil {
			err = rerr
			staged = nil
			st.remove()
		}
	}()
	if err := exclude(); err != nil {
		return nil, err
	}
	// From here to the recheck, nothing of the source may change: every
	// database and every file beside one is looked at before and after.
	window, err := src.capture(!external)
	if err != nil {
		return nil, err
	}
	step("locked")

	// Take every database before reading any of them, so that a failure
	// costs nothing and the copies are of one quiet moment.
	snapshots := map[string]string{}
	for _, d := range databases {
		if d.name == desktopDB.name && !desktop {
			continue
		}
		if err := check(ctx); err != nil {
			return nil, err
		}
		from, readOnly := filepath.Join(append([]string{src.root}, d.rel...)...), true
		aside := external
		if !external {
			// A read-only connection can read through the shared memory and WAL
			// of connections that are open. Without them there is nothing open
			// to disturb, and recovering the files in place would create the
			// shared memory and write the source: they are copied and read aside.
			live, err := src.liveWAL(d)
			if err != nil {
				return nil, err
			}
			aside = !live
		}
		if aside {
			aside := filepath.Join(st.scratch, "copy-"+d.rel[0])
			if err := os.Mkdir(aside, 0o700); err != nil {
				return nil, err
			}
			if from, err = src.copyScratch(ctx, d, aside); err != nil {
				return nil, err
			}
			// The copy is the scratch's own; reading it may recover its WAL.
			readOnly = false
		} else if err := src.checkManagedPath(d); err != nil {
			return nil, err
		}
		to := filepath.Join(append([]string{st.dir}, d.rel...)...)
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			return nil, err
		}
		if err := snapshot(ctx, from, readOnly, to, d.name); err != nil {
			return nil, err
		}
		if err := os.Chmod(to, 0o600); err != nil {
			return nil, err
		}
		snapshots[d.name] = to
		step("snapshot " + d.name)
	}
	if err := src.recheck(external); err != nil {
		return nil, err
	}
	after, err := src.capture(!external)
	if err != nil {
		return nil, err
	}
	if err := sameCapture(window, after); err != nil {
		return nil, err
	}

	summary, err := finish(ctx, st, snapshots, desktop, relocation{from: src.root, to: dest})
	if err != nil {
		return nil, err
	}
	step("validated")
	if err := check(ctx); err != nil {
		return nil, err
	}
	if err := checkTree(st.dir); err != nil {
		return nil, err
	}
	return &Staged{dest: dest, stage: st.dir, id: st.id, summary: summary, identity: identityOf(window, summary)}, nil
}

// identityOf names the source snapshot that was validated: the state of every
// database file and directory, change times included, that was the same before
// and after the copy, and what the copy holds. A write that restores a file's
// size and modification time still moves its change time.
func identityOf(window map[string]entryState, sum Summary) string {
	names := make([]string, 0, len(window))
	for n := range window {
		names = append(names, n)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		fmt.Fprintf(h, "%s %+v\n", n, window[n])
	}
	fmt.Fprintf(h, "%+v\n", sum)
	return hex.EncodeToString(h.Sum(nil))
}

// checkManagedPath checks that no link is in the way of a database of a managed
// source, without opening it: closing a file would release the locks that the
// coordinator's own SQLite connections hold on it.
func (s *source) checkManagedPath(d database) error {
	var st unix.Stat_t
	dir := s.fd
	for i, name := range d.rel {
		if err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("%s: %w", d.name, err)
		}
		last := i == len(d.rel)-1
		switch {
		case last && st.Mode&unix.S_IFMT == unix.S_IFREG && st.Nlink == 1:
		case !last && st.Mode&unix.S_IFMT == unix.S_IFDIR:
		default:
			return fmt.Errorf("%s: %q is a link or not a plain entry: %w", d.name, name, ErrUnsafePath)
		}
		if !last {
			// Names of the root are followed from it, never from the path.
			fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				return fmt.Errorf("%s: %w: %w", d.name, ErrUnsafePath, err)
			}
			if dir != s.fd {
				unix.Close(dir)
			}
			dir = fd
		}
	}
	if dir != s.fd {
		unix.Close(dir)
	}
	return nil
}

// recheck looks again, after the copy, for what could have made it of a source
// that was in use: a lock file or a writer that appeared.
func (s *source) recheck(external bool) error {
	if !external {
		return nil
	}
	if s.held < 0 {
		// A legacy folder: a command line that creates the lock now is a new
		// writer.
		if ok, err := s.exists("profile.lock"); err != nil || ok {
			return fmt.Errorf("a Lunar process started during the copy: %w", ErrInUse)
		}
	}
	return s.probeWriters()
}

// overlap refuses a destination in the source, and the source itself.
func overlap(source, dest string) error {
	srcInfo, err := os.Stat(source)
	if err != nil {
		return err
	}
	for dir := filepath.Dir(dest); ; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil && os.SameFile(info, srcInfo) {
			return fmt.Errorf("destination %q is inside the source %q: %w", dest, source, ErrOverlap)
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	if info, err := os.Stat(dest); err == nil && os.SameFile(info, srcInfo) {
		return fmt.Errorf("destination %q is the source: %w", dest, ErrOverlap)
	}
	// The source below the destination is as unsafe, and the destination does
	// not exist yet, so only an alias of the same directory can show it.
	for dir := filepath.Dir(source); ; dir = filepath.Dir(dir) {
		if dir == dest {
			return fmt.Errorf("source %q is inside the destination %q: %w", source, dest, ErrOverlap)
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	return nil
}

// finish validates the snapshots, prepares them for their new root and checks
// them against the real stores.
func finish(ctx context.Context, st *staging, snapshots map[string]string, desktop bool, move relocation) (Summary, error) {
	var sum Summary
	sum.DesktopData = desktop
	boardRef, runsRef, desktopRef, err := reference(ctx, filepath.Join(st.scratch, "reference"))
	if err != nil {
		return sum, fmt.Errorf("build reference schema: %w", err)
	}
	if err := checkCards(ctx, snapshots[cardsDB.name]); err != nil {
		return sum, err
	}
	for _, c := range []struct {
		d   database
		ref schema
	}{{boardDB, boardRef}, {runsDB, runsRef}, {desktopDB, desktopRef}} {
		path, ok := snapshots[c.d.name]
		if !ok {
			continue
		}
		err := withDB(ctx, path, c.d.name, func(db *sql.DB) error { return checkSchema(ctx, db, c.d, c.ref) })
		if err != nil {
			return sum, err
		}
	}
	// Upgrade the staged stores before scrubbing, so legacy stores can use the
	// same queries as current ones. Opening stores does not start services.
	if err := openRealStores(ctx, st.dir, desktop); err != nil {
		return sum, err
	}
	err = withDB(ctx, snapshots[runsDB.name], runsDB.name, func(db *sql.DB) error {
		if err := checkIdle(ctx, db); err != nil {
			return err
		}
		if err := scrubRemoteRuns(ctx, db); err != nil {
			return classify(ctx, runsDB.name, err)
		}
		// Older stores have no interruption column to scrub.
		var hasInterrupted bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('runs')
			WHERE name = 'interrupted')`).Scan(&hasInterrupted); err != nil {
			return classify(ctx, runsDB.name, err)
		}
		if hasInterrupted {
			if _, err := db.ExecContext(ctx, `UPDATE runs SET interrupted = NULL WHERE interrupted IS NOT NULL`); err != nil {
				return classify(ctx, runsDB.name, err)
			}
		}
		var hasRecovery bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('runs')
			WHERE name = 'recovery')`).Scan(&hasRecovery); err != nil {
			return classify(ctx, runsDB.name, err)
		}
		if hasRecovery {
			if _, err := db.ExecContext(ctx, `UPDATE runs SET request_key = NULL WHERE recovery IS NOT NULL`); err != nil {
				return classify(ctx, runsDB.name, err)
			}
		}
		// What names the tmux of the source root is of no use, and a risk, in
		// a copy: no ended run is attached to again.
		if _, err := db.ExecContext(ctx, `UPDATE runs SET socket = '', server_pid = 0, server_started = '',
			session_id = '', pane_id = '', pane_pid = 0`); err != nil {
			return classify(ctx, runsDB.name, err)
		}
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM runs`).Scan(&sum.Runs); err != nil {
			return classify(ctx, runsDB.name, err)
		}
		return db.QueryRowContext(ctx, `SELECT count(*) FROM events`).Scan(&sum.Events)
	})
	if err != nil {
		return sum, err
	}
	step("scrubbed")
	err = withDB(ctx, snapshots[boardDB.name], boardDB.name, func(db *sql.DB) error {
		if _, err := db.ExecContext(ctx, `PRAGMA secure_delete = ON`); err != nil {
			return classify(ctx, boardDB.name, err)
		}
		// A browser keeps its memory under the instance, and must find none of
		// the source's. The installation names the relay and tmux namespace on
		// remote machines, which a copy must never share with its source.
		for _, key := range []string{"instance", "installation"} {
			if err := renewIdentity(ctx, db, key); err != nil {
				return err
			}
		}
		if err := checkRemoteDestinations(ctx, db); err != nil {
			return err
		}
		if err := relocateFolders(ctx, db, move); err != nil {
			return err
		}
		sum.PermissionMode = "auto"
		var mode string
		switch err := db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'permission_mode'`).Scan(&mode); {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return classify(ctx, boardDB.name, err)
		case mode == "yolo":
			sum.PermissionMode = "yolo"
		}
		for table, into := range map[string]*int{"projects": &sum.Projects, "folders": &sum.Folders} {
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(into); err != nil {
				return classify(ctx, boardDB.name, err)
			}
		}
		return classify(ctx, boardDB.name, db.QueryRowContext(ctx,
			`SELECT count(*) FROM remote_targets WHERE removed = 0`).Scan(&sum.RemoteTargets))
	})
	if err != nil {
		return sum, err
	}
	err = withDB(ctx, snapshots[cardsDB.name], cardsDB.name, func(db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count(*) FROM cards`).Scan(&sum.Cards)
	})
	if err != nil {
		return sum, err
	}
	// Last, a check of what is to be published.
	for _, d := range databases {
		path, ok := snapshots[d.name]
		if !ok {
			continue
		}
		if err := withDB(ctx, path, d.name, func(db *sql.DB) error { return integrity(ctx, db, d.name) }); err != nil {
			return sum, err
		}
	}
	return sum, nil
}

// scrubRemoteRuns keeps historic target display data and transcript events.
// The operation column is unique even for history. Its replacement is outside
// the relay launch ID format and stable across repeated transfers.
func scrubRemoteRuns(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, `PRAGMA secure_delete = ON`); err != nil {
		return err
	}
	for _, table := range []string{"remote_stops", "remote_opening_launch", "remote_trust", "remote_prompts", "remote_decisions", "remote_inputs", "remote_notes"} {
		if _, err := db.ExecContext(ctx, `DELETE FROM `+table); err != nil {
			return err
		}
	}
	for _, table := range []string{"interactions", "inputs", "sends", "queued_ids", "withdrawals", "answers", "sent_answers", "openings"} {
		if _, err := db.ExecContext(ctx, `DELETE FROM `+table+` WHERE run_id IN (SELECT run_id FROM remote_runs)`); err != nil {
			return err
		}
	}
	_, err := db.ExecContext(ctx, `
		UPDATE runs SET disconnected = 0, cwd = '', runtime_session = '', request_key = NULL
			WHERE id IN (SELECT run_id FROM remote_runs);
		UPDATE events SET source_key = 'portable:' || seq WHERE run_id IN (SELECT run_id FROM remote_runs);
		UPDATE remote_runs SET installation = '', operation = 'history:' || run_id, generation = 0,
			relay_instance = '', sync_cursor = '', synced_seq = 0, remote_identity = '';
	`)
	return err
}

// renewIdentity replaces the random identity stored under key in the board
// settings with a new one of the same form.
func renewIdentity(ctx context.Context, db *sql.DB, key string) error {
	var old, fresh string
	if err := db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&old); err != nil {
		return classify(ctx, boardDB.name, err)
	}
	prefix := ""
	if key == "installation" {
		prefix = "i"
	}
	for range 3 {
		err := db.QueryRowContext(ctx, `UPDATE settings SET value = ? || lower(hex(randomblob(16)))
			WHERE key = ? RETURNING value`, prefix, key).Scan(&fresh)
		if err != nil {
			return classify(ctx, boardDB.name, err)
		}
		if fresh != old {
			return nil
		}
	}
	return fmt.Errorf("could not make a new %s identity: %w", key, ErrCorrupt)
}

// withDB runs fn on a read-write connection to a staged database and then
// closes it, which also removes the side files of a WAL database.
func withDB(ctx context.Context, path, what string, fn func(*sql.DB) error) error {
	db, err := openSQLite(path, false)
	if err != nil {
		return classify(ctx, what, err)
	}
	err = fn(db)
	return errors.Join(err, db.Close())
}

// liveWAL reports whether a read-only connection can read db in place: its WAL
// and shared memory are there, as only open connections leave them, and no
// rollback journal needs a recovery that would write.
func (s *source) liveWAL(d database) (bool, error) {
	for suffix, want := range map[string]bool{"-wal": true, "-shm": true, "-journal": false} {
		_, ok, err := s.statBelow(withSuffix(d.rel, suffix))
		if err != nil {
			return false, fmt.Errorf("%s: %w", d.name, err)
		}
		if ok != want {
			return false, nil
		}
	}
	return true, nil
}

// relocation says where a copy will live, and where it comes from.
type relocation struct{ from, to string }

// relocateFolders moves every registered folder that is the source root, or
// lies inside it, to the same place in the copy. Its ID and the working
// directories that runs recorded are kept for display, but a new launch must
// never be sent back into the source: PrepareLaunch takes the path stored here.
// Such a folder is then the copy's root, or a directory the copy does not hold,
// which it reports as unavailable.
func relocateFolders(ctx context.Context, db *sql.DB, move relocation) error {
	rootInfo, err := os.Stat(move.from)
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, `SELECT id, path FROM folders`)
	if err != nil {
		return classify(ctx, boardDB.name, err)
	}
	type update struct {
		id   int64
		path string
	}
	var updates []update
	for rows.Next() {
		var id int64
		var path string
		if err := rows.Scan(&id, &path); err != nil {
			rows.Close()
			return classify(ctx, boardDB.name, err)
		}
		if rel, inside := below(rootInfo, path); inside {
			updates = append(updates, update{id, filepath.Join(move.to, rel)})
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return classify(ctx, boardDB.name, err)
	}
	for _, u := range updates {
		if _, err := db.ExecContext(ctx, `UPDATE folders SET path = ? WHERE id = ?`, u.path, u.id); err != nil {
			return classify(ctx, boardDB.name, err)
		}
	}
	return nil
}

// below reports whether path is the directory root or inside it, by what the
// directories are and not by how they are spelled, and the part below it.
func below(root os.FileInfo, path string) (string, bool) {
	for dir := filepath.Clean(path); ; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil && os.SameFile(info, root) {
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return "", false
			}
			return rel, true
		}
		if dir == filepath.Dir(dir) {
			return "", false
		}
	}
}
